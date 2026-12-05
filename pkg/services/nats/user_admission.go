package natsservice

import (
	"sync"

	"github.com/mynaparrot/plugnmeet-server/pkg/config"
)

// isExemptFromParticipantLimit reports whether userId never consumes a max_participants slot.
// Internal bots are excluded from the limit entirely; admins are participants like everyone else and do count.
func isExemptFromParticipantLimit(userId string) bool {
	return userId == config.RecorderBot || userId == config.RtmpBot || config.IsUserIdInternal(userId)
}

// isOccupyingParticipantStatus reports whether a user in that status holds a slot. A disconnected user is still admitted
// and may reconnect, while an offline user has left the room and freed the slot.
func isOccupyingParticipantStatus(status string) bool {
	switch status {
	case UserStatusAdded, UserStatusOnline, UserStatusDisconnected:
		return true
	default:
		return false
	}
}

// roomAdmissionLock maps a roomId to one of the striped admission mutexes.
func (s *NatsService) roomAdmissionLock(roomId string) *sync.Mutex {
	// FNV-1a, 64 bit
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(roomId); i++ {
		h ^= uint64(roomId[i])
		h *= prime64
	}

	return &s.roomAdmissionLocks[h%uint64(len(s.roomAdmissionLocks))]
}

// AdmitParticipant runs reserve while holding the room's admission lock, and only if the room still has a free participant
// slot for userId. reserve must make the user occupy a slot (add the user or mark it added) before returning.
func (s *NatsService) AdmitParticipant(roomId, userId string, maxParticipants uint64, reserve func() error) error {
	if maxParticipants == 0 || isExemptFromParticipantLimit(userId) {
		return reserve()
	}

	mu := s.roomAdmissionLock(roomId)
	mu.Lock()
	defer mu.Unlock()

	// Cache-first: the room watcher keeps a full picture of the room bucket and the reserve step updates the cache synchronously,
	// so this avoids listing the bucket keys on every join.
	if occupied, alreadyOccupying, ok := s.cs.getCachedParticipantOccupancy(roomId, userId); ok {
		if alreadyOccupying || occupied < maxParticipants {
			return reserve()
		}
		return config.ErrAuthMaxParticipants
	}

	// The cache is not there yet or still replaying its history, so count from KV.
	entries, err := s.GetRoomUserStatusEntries(roomId)
	if err != nil {
		return err
	}

	var occupied uint64
	for id, entry := range entries {
		if entry == nil || isExemptFromParticipantLimit(id) || !isOccupyingParticipantStatus(string(entry.Value())) {
			continue
		}
		if id == userId {
			// the user already holds a slot, e.g. reconnecting
			return reserve()
		}
		occupied++
	}

	if occupied >= maxParticipants {
		return config.ErrAuthMaxParticipants
	}

	return reserve()
}
