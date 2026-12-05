package natsservice

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/sirupsen/logrus"
)

// admissionJetStream is an in-memory JetStream serving one shared key-value map.
type admissionJetStream struct {
	jetstream.JetStream
	mu            sync.Mutex
	entries       map[string]string
	rev           uint64
	listKeysCalls int
}

func (j *admissionJetStream) KeyValue(context.Context, string) (jetstream.KeyValue, error) {
	return admissionKV{js: j}, nil
}

func (j *admissionJetStream) status(t *testing.T, userId string) string {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.entries[admissionStatusKey(userId)]
}

func (j *admissionJetStream) listKeysCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.listKeysCalls
}

type admissionKV struct {
	jetstream.KeyValue
	js *admissionJetStream
}

func (kv admissionKV) Get(_ context.Context, key string) (jetstream.KeyValueEntry, error) {
	kv.js.mu.Lock()
	defer kv.js.mu.Unlock()
	value, ok := kv.js.entries[key]
	if !ok {
		return nil, jetstream.ErrKeyNotFound
	}
	return admissionEntry{raw: []byte(value)}, nil
}

func (kv admissionKV) PutString(_ context.Context, key, value string) (uint64, error) {
	kv.js.mu.Lock()
	defer kv.js.mu.Unlock()
	kv.js.entries[key] = value
	// like NATS, every put gets a strictly increasing revision
	kv.js.rev++
	return kv.js.rev, nil
}

// ListKeys mirrors the real server: an empty bucket has no keys at all.
func (kv admissionKV) ListKeys(context.Context, ...jetstream.WatchOpt) (jetstream.KeyLister, error) {
	kv.js.mu.Lock()
	defer kv.js.mu.Unlock()
	kv.js.listKeysCalls++
	if len(kv.js.entries) == 0 {
		return nil, jetstream.ErrNoKeysFound
	}
	keys := make(chan string, len(kv.js.entries))
	for key := range kv.js.entries {
		keys <- key
	}
	close(keys)
	return admissionKeyLister{keys: keys}, nil
}

type admissionKeyLister struct{ keys <-chan string }

func (l admissionKeyLister) Keys() <-chan string { return l.keys }
func (l admissionKeyLister) Stop() error         { return nil }

type admissionEntry struct {
	jetstream.KeyValueEntry
	raw []byte
}

func (e admissionEntry) Value() []byte { return e.raw }

func admissionStatusKey(userId string) string {
	return UserKeyPrefix + userId + UserKeyFieldPrefix + UserStatusKey
}

func newAdmissionTestService(t *testing.T) (*NatsService, *admissionJetStream) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// real room buckets always contain info_* keys, so ListKeys never comes back empty
	js := &admissionJetStream{entries: map[string]string{RoomInfoKeyPrefix + "room_id": "test-room"}}
	log := logrus.New().WithField("service", "nats")

	return &NatsService{ctx: ctx, js: js, cs: newNatsCacheService(ctx, log), logger: log}, js
}

// seedUserStatus writes the status to the fake bucket and returns its revision.
func seedUserStatus(t *testing.T, js *admissionJetStream, userId, status string) uint64 {
	t.Helper()
	js.mu.Lock()
	defer js.mu.Unlock()
	js.entries[admissionStatusKey(userId)] = status
	js.rev++
	return js.rev
}

// admissionMode describes how a room's state is exposed to AdmitParticipant.
type admissionMode struct {
	name         string
	seed         func(t *testing.T, s *NatsService, js *admissionJetStream, roomId string, users map[string]string)
	wantFallback bool
}

var admissionModes = []admissionMode{
	{name: "cache-first", seed: seedSyncedRoom},
	{name: "unsynced-cache", seed: seedUnsyncedRoom, wantFallback: true},
	{name: "no-cache", seed: seedKVOnly, wantFallback: true},
}

// seedKVOnly populates only the NATS KV bucket, i.e. no room cache at all.
func seedKVOnly(t *testing.T, _ *NatsService, js *admissionJetStream, roomId string, users map[string]string) {
	t.Helper()
	for id, status := range users {
		seedUserStatus(t, js, id, status)
	}
}

// seedSyncedRoom populates KV and mirrors it into a fully synced room cache.
func seedSyncedRoom(t *testing.T, s *NatsService, js *admissionJetStream, roomId string, users map[string]string) {
	t.Helper()
	seedRoomCache(t, s, js, roomId, users, true)
}

// seedUnsyncedRoom populates KV and mirrors it into a room cache that is still
// marked as not synced, as if the watcher was replaying history.
func seedUnsyncedRoom(t *testing.T, s *NatsService, js *admissionJetStream, roomId string, users map[string]string) {
	t.Helper()
	seedRoomCache(t, s, js, roomId, users, false)
}

func seedRoomCache(t *testing.T, s *NatsService, js *admissionJetStream, roomId string, users map[string]string, synced bool) {
	t.Helper()

	s.cs.roomLock.Lock()
	s.cs.roomsInfoStore[roomId] = CachedRoomEntry{synced: synced}
	s.cs.roomUsersInfoStore[roomId] = make(map[string]CachedUserInfoEntry)
	s.cs.roomLock.Unlock()

	for id, status := range users {
		rev := seedUserStatus(t, js, id, status)
		s.cs.setUserInfoCache(roomId, id, UserStatusKey, status, rev)
	}
}

func TestAdmitParticipantConcurrentRace(t *testing.T) {
	const (
		roomId          = "room-race"
		maxParticipants = uint64(2)
		attempts        = 20
	)

	for _, mode := range admissionModes {
		t.Run(mode.name, func(t *testing.T) {
			s, js := newAdmissionTestService(t)
			mode.seed(t, s, js, roomId, nil)

			var wg sync.WaitGroup
			results := make([]error, attempts)
			for i := 0; i < attempts; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					userId := fmt.Sprintf("racer-%d", i)
					results[i] = s.AdmitParticipant(roomId, userId, maxParticipants, func() error {
						return s.UpdateUserStatus(roomId, userId, UserStatusAdded)
					})
				}(i)
			}
			wg.Wait()

			var admitted, rejected int
			for i, err := range results {
				switch {
				case err == nil:
					admitted++
					if got := js.status(t, fmt.Sprintf("racer-%d", i)); got != UserStatusAdded {
						t.Errorf("admitted racer-%d has status %q, want %q", i, got, UserStatusAdded)
					}
				case errors.Is(err, config.ErrAuthMaxParticipants):
					rejected++
				default:
					t.Fatalf("racer-%d got unexpected error: %v", i, err)
				}
			}

			if admitted != int(maxParticipants) {
				t.Fatalf("admitted = %d, want %d", admitted, maxParticipants)
			}
			if rejected != attempts-int(maxParticipants) {
				t.Fatalf("rejected = %d, want %d", rejected, attempts-int(maxParticipants))
			}

			if got := js.listKeysCount(); (got > 0) != mode.wantFallback {
				t.Fatalf("ListKeys calls = %d, want a fallback: %v", got, mode.wantFallback)
			}
		})
	}
}

func TestAdmitParticipantStatusSemantics(t *testing.T) {
	tests := []struct {
		name    string
		seeded  map[string]string
		userId  string
		max     uint64
		wantErr bool
	}{
		{
			name:    "added user occupies a slot",
			seeded:  map[string]string{"user-0": UserStatusAdded},
			userId:  "newcomer",
			max:     1,
			wantErr: true,
		},
		{
			name:    "online user occupies a slot",
			seeded:  map[string]string{"user-0": UserStatusOnline},
			userId:  "newcomer",
			max:     1,
			wantErr: true,
		},
		{
			name:    "disconnected user occupies a slot",
			seeded:  map[string]string{"user-0": UserStatusDisconnected},
			userId:  "newcomer",
			max:     1,
			wantErr: true,
		},
		{
			name:    "admin occupies a slot",
			seeded:  map[string]string{"admin": UserStatusOnline},
			userId:  "newcomer",
			max:     1,
			wantErr: true,
		},
		{
			name:    "admin is rejected when the room is full",
			seeded:  map[string]string{"user-0": UserStatusOnline},
			userId:  "admin",
			max:     1,
			wantErr: true,
		},
		{
			name:   "offline user releases the slot",
			seeded: map[string]string{"user-0": UserStatusOffline},
			userId: "newcomer",
			max:    1,
		},
		{
			name:   "removed user releases the slot",
			seeded: map[string]string{"user-0": UserStatusRemoved},
			userId: "newcomer",
			max:    1,
		},
		{
			name:    "offline user re-entering a full room is rejected",
			seeded:  map[string]string{"user-0": UserStatusOnline, "user-2": UserStatusOnline, "user-1": UserStatusOffline},
			userId:  "user-1",
			max:     2,
			wantErr: true,
		},
		{
			name:   "offline user re-entering a room with a free slot is admitted",
			seeded: map[string]string{"user-0": UserStatusOnline, "user-1": UserStatusOffline},
			userId: "user-1",
			max:    3,
		},
		{
			name:   "user already marked added keeps its own slot",
			seeded: map[string]string{"user-0": UserStatusOnline, "user-1": UserStatusAdded},
			userId: "user-1",
			max:    2,
		},
		{
			name:   "online user keeps its own slot",
			seeded: map[string]string{"user-0": UserStatusOnline, "user-1": UserStatusOnline},
			userId: "user-1",
			max:    2,
		},
		{
			name:   "disconnected user keeps its own slot",
			seeded: map[string]string{"user-0": UserStatusOnline, "user-1": UserStatusDisconnected},
			userId: "user-1",
			max:    2,
		},
		{
			name:   "unlimited room bypasses the check",
			seeded: map[string]string{"user-0": UserStatusOnline, "user-1": UserStatusOnline},
			userId: "newcomer",
			max:    0,
		},
	}

	for _, mode := range admissionModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					s, js := newAdmissionTestService(t)
					mode.seed(t, s, js, "room", tt.seeded)

					reserved := false
					err := s.AdmitParticipant("room", tt.userId, tt.max, func() error {
						reserved = true
						return s.UpdateUserStatus("room", tt.userId, UserStatusAdded)
					})

					if tt.wantErr {
						if !errors.Is(err, config.ErrAuthMaxParticipants) {
							t.Fatalf("err = %v, want %v", err, config.ErrAuthMaxParticipants)
						}
						if reserved {
							t.Fatal("reserve must not run when the room is full")
						}
					} else {
						if err != nil {
							t.Fatalf("unexpected error: %v", err)
						}
						if !reserved {
							t.Fatal("reserve was not called")
						}
					}

					if tt.max > 0 {
						if got := js.listKeysCount(); (got > 0) != mode.wantFallback {
							t.Fatalf("ListKeys calls = %d, want a fallback: %v", got, mode.wantFallback)
						}
					}
				})
			}
		})
	}
}

func TestAdmitParticipantBotsAreExempt(t *testing.T) {
	bots := []string{
		config.RecorderBot,
		config.RtmpBot,
		config.AgentUserUserIdPrefix + "1",
		config.IngressUserIdPrefix + "1",
		config.TTSAgentUserIdPrefix + "1",
		config.SipUserIdPrefix + "1",
	}

	t.Run("a bot joins a full room", func(t *testing.T) {
		for _, mode := range admissionModes {
			t.Run(mode.name, func(t *testing.T) {
				for _, bot := range bots {
					t.Run(bot, func(t *testing.T) {
						s, js := newAdmissionTestService(t)
						mode.seed(t, s, js, "room", map[string]string{"user-0": UserStatusOnline})

						if err := s.AdmitParticipant("room", bot, 1, func() error {
							return s.UpdateUserStatus("room", bot, UserStatusAdded)
						}); err != nil {
							t.Fatalf("bot %q was rejected: %v", bot, err)
						}
						if got := js.listKeysCount(); got != 0 {
							t.Fatalf("a bot must never trigger a key listing, got %d calls", got)
						}
					})
				}
			})
		}
	})

	t.Run("a bot does not consume a human slot", func(t *testing.T) {
		for _, mode := range admissionModes {
			t.Run(mode.name, func(t *testing.T) {
				s, js := newAdmissionTestService(t)
				mode.seed(t, s, js, "room", map[string]string{config.RecorderBot: UserStatusOnline})

				if err := s.AdmitParticipant("room", "user-0", 1, func() error {
					return s.UpdateUserStatus("room", "user-0", UserStatusAdded)
				}); err != nil {
					t.Fatalf("human was rejected because of a bot slot: %v", err)
				}
				if got := js.listKeysCount(); (got > 0) != mode.wantFallback {
					t.Fatalf("ListKeys calls = %d, want a fallback: %v", got, mode.wantFallback)
				}
			})
		}
	})
}

func TestGetCachedParticipantOccupancy(t *testing.T) {
	s, js := newAdmissionTestService(t)
	const roomId = "room-cache"

	if _, _, ok := s.cs.getCachedParticipantOccupancy(roomId, "newcomer"); ok {
		t.Fatal("a missing room cache must report ok = false")
	}

	seedSyncedRoom(t, s, js, roomId, map[string]string{
		"online":           UserStatusOnline,
		"added":            UserStatusAdded,
		"disconnected":     UserStatusDisconnected,
		"offline":          UserStatusOffline,
		"removed":          UserStatusRemoved,
		config.RecorderBot: UserStatusOnline,
	})

	tests := []struct {
		name         string
		userId       string
		wantAlready  bool
		wantOccupied uint64 // only checked when wantAlready is false
	}{
		{name: "unknown user counts the occupants", userId: "newcomer", wantOccupied: 3},
		{name: "offline user does not hold a slot", userId: "offline", wantOccupied: 3},
		{name: "bot is exempt", userId: config.RecorderBot, wantOccupied: 3},
		{name: "online user already holds a slot", userId: "online", wantAlready: true},
		{name: "added user already holds a slot", userId: "added", wantAlready: true},
		{name: "disconnected user already holds a slot", userId: "disconnected", wantAlready: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			occupied, already, ok := s.cs.getCachedParticipantOccupancy(roomId, tt.userId)
			if !ok {
				t.Fatal("a synced room cache must report ok = true")
			}
			if already != tt.wantAlready {
				t.Fatalf("alreadyOccupying = %v, want %v", already, tt.wantAlready)
			}
			if !tt.wantAlready && occupied != tt.wantOccupied {
				t.Fatalf("occupied = %d, want %d", occupied, tt.wantOccupied)
			}
		})
	}
}

func TestMarkRoomCacheSynced(t *testing.T) {
	s, js := newAdmissionTestService(t)
	const roomId = "room-sync"

	// an unknown room must not be created
	s.cs.markRoomCacheSynced(roomId)
	s.cs.roomLock.RLock()
	_, found := s.cs.roomsInfoStore[roomId]
	s.cs.roomLock.RUnlock()
	if found {
		t.Fatal("markRoomCacheSynced must not create a room cache entry")
	}

	seedUnsyncedRoom(t, s, js, roomId, map[string]string{"user-0": UserStatusOnline})
	if _, _, ok := s.cs.getCachedParticipantOccupancy(roomId, "newcomer"); ok {
		t.Fatal("an unsynced room cache must report ok = false")
	}

	s.cs.markRoomCacheSynced(roomId)

	occupied, already, ok := s.cs.getCachedParticipantOccupancy(roomId, "newcomer")
	if !ok || already || occupied != 1 {
		t.Fatalf("after sync: occupied = %d, already = %v, ok = %v", occupied, already, ok)
	}
}
