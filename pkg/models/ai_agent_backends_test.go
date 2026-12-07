package models

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type submittedClientAPI struct {
	roomID       string
	targetUserID string
	route        string
	payload      proto.Message
	argsJSON     string
}

const aiAgentTestRoomSid = "RM_test_room_1"

// newRoomInfoNatsService returns a NATS service whose bucket holds the info of
// room-1, so the room lookups of the backends find an active room.
func newRoomInfoNatsService() *natsservice.NatsService {
	ttl := 2 * time.Hour
	return natsservice.New(natsservice.Args{
		Ctx: context.Background(),
		App: &config.AppConfig{NatsInfo: config.NatsInfo{DefaultTTL: &ttl}},
		Js: &memoryJetStream{entries: map[string][]byte{
			natsservice.RoomInfoKeyPrefix + natsservice.RoomSidKey:    []byte(aiAgentTestRoomSid),
			natsservice.RoomInfoKeyPrefix + natsservice.RoomStatusKey: []byte(natsservice.RoomStatusActive),
		}},
		Logger: logrus.New(),
	})
}

// newClientAPITestModel wires the client API submitter to a recorder, so the
// backends can be tested without a browser round-trip.
func newClientAPITestModel(t *testing.T) (*AIAgentModel, *[]submittedClientAPI) {
	t.Helper()

	calls := make([]submittedClientAPI, 0, 2)
	model := newAIAgentTestModel(newAIAgentTestRedis(t))
	model.natsService = newRoomInfoNatsService()
	model.clientAPISubmitter = func(_ context.Context, roomID, targetUserID, route string, payload proto.Message) error {
		argsJSON, err := buildClientAPISubmitArgs(route, payload)
		if err != nil {
			return err
		}
		calls = append(calls, submittedClientAPI{
			roomID:       roomID,
			targetUserID: targetUserID,
			route:        route,
			payload:      payload,
			argsJSON:     argsJSON,
		})
		return nil
	}

	return model, &calls
}

func lastClientAPICall(t *testing.T, calls *[]submittedClientAPI) submittedClientAPI {
	t.Helper()

	if len(*calls) == 0 {
		t.Fatal("no client_api_submit call was dispatched")
	}
	return (*calls)[len(*calls)-1]
}

// assertClientAPIArgsJSON compares two JSON documents semantically.
func assertClientAPIArgsJSON(t *testing.T, got, want string) {
	t.Helper()

	var gotVal, wantVal any
	if err := json.Unmarshal([]byte(got), &gotVal); err != nil {
		t.Fatalf("the dispatched arguments are not valid JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal([]byte(want), &wantVal); err != nil {
		t.Fatalf("the expected arguments are not valid JSON: %v", err)
	}
	if !reflect.DeepEqual(gotVal, wantVal) {
		t.Errorf("dispatched arguments = %s, want %s", got, want)
	}
}

func TestBuildClientAPISubmitArgs(t *testing.T) {
	if clientAPISubmitToolName != "client_api_submit" {
		t.Errorf("tool name = %q, want client_api_submit", clientAPISubmitToolName)
	}

	args, err := buildClientAPISubmitArgs(clientAPIRouteTranscriptionConfigure, &plugnmeet.InsightsTranscriptionConfigReq{
		IsEnabled:            true,
		IsEnabledTranslation: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertClientAPIArgsJSON(t, args,
		`{"route":"insights/transcription/configure","payload":{"isEnabled":true,"isEnabledTranslation":true}}`)

	args, err = buildClientAPISubmitArgs(clientAPIRouteRecording, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertClientAPIArgsJSON(t, args, `{"route":"recording"}`)
}

func TestCreateBreakoutRoomsSubmitsClientAPI(t *testing.T) {
	model, calls := newClientAPITestModel(t)
	backend := aiAgentBreakoutBackend{m: model, actorUserID: "admin-1"}

	created, err := backend.CreateBreakoutRooms(context.Background(), "room-1", "", 15, "  Welcome  ", []string{"Group A", "Group B"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if created != 2 {
		t.Errorf("created = %d, want 2", created)
	}
	if len(*calls) != 1 {
		t.Fatalf("dispatched %d client API calls, want 1", len(*calls))
	}

	call := lastClientAPICall(t, calls)
	if call.roomID != "room-1" || call.targetUserID != "admin-1" || call.route != clientAPIRouteBreakoutCreate {
		t.Errorf("dispatched call = %+v, want room-1/admin-1/%s", call, clientAPIRouteBreakoutCreate)
	}

	req, ok := call.payload.(*plugnmeet.CreateBreakoutRoomsReq)
	if !ok {
		t.Fatalf("payload = %T, want *plugnmeet.CreateBreakoutRoomsReq", call.payload)
	}
	if req.GetRoomId() != "room-1" || req.GetRequestedUserId() != "admin-1" || req.GetDuration() != 15 {
		t.Errorf("request = %+v, want room-1/admin-1/15min", req)
	}
	if !req.GetAllowReturnToMainRoom() || req.GetWelcomeMsg() != "Welcome" {
		t.Errorf("request = %+v, want allow_return_to_main_room and the trimmed welcome message", req)
	}
	if len(req.GetRooms()) != 2 || req.GetRooms()[0].GetId() != "1" || req.GetRooms()[1].GetTitle() != "Group B" {
		t.Errorf("rooms = %+v, want one uniquely identified room per title", req.GetRooms())
	}
	assertClientAPIArgsJSON(t, call.argsJSON,
		`{"route":"breakoutRoom/create","payload":{"roomId":"room-1","requestedUserId":"admin-1","duration":"15","rooms":[{"id":"1","title":"Group A","duration":"15"},{"id":"2","title":"Group B","duration":"15"}],"allowReturnToMainRoom":true,"welcomeMsg":"Welcome"}}`)

	if _, err := backend.CreateBreakoutRooms(context.Background(), "room-1", "admin-1", 10, "", nil); err == nil {
		t.Error("an empty title list must be rejected")
	}
	if len(*calls) != 1 {
		t.Error("a rejected request must not be dispatched")
	}
}

func TestConfigureSpeechToTextSubmitsClientAPI(t *testing.T) {
	model, calls := newClientAPITestModel(t)
	backend := aiAgentInsightsBackend{m: model, actorUserID: "admin-1"}
	ctx := context.Background()

	err := backend.ConfigureSpeechToText(ctx, "room-1", "start_or_update", []string{"en-US"}, []string{"es"}, []string{"user-1"}, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	call := lastClientAPICall(t, calls)
	if call.targetUserID != "admin-1" || call.route != clientAPIRouteTranscriptionConfigure {
		t.Errorf("dispatched call = %+v, want admin-1/%s", call, clientAPIRouteTranscriptionConfigure)
	}
	req, ok := call.payload.(*plugnmeet.InsightsTranscriptionConfigReq)
	if !ok {
		t.Fatalf("payload = %T, want *plugnmeet.InsightsTranscriptionConfigReq", call.payload)
	}
	if !req.GetIsEnabled() || !req.GetIsEnabledTranslation() || !req.GetIsEnabledSpeechSynthesis() {
		t.Errorf("request = %+v, want transcription, translation and synthesis enabled", req)
	}
	if req.GetDefaultSubtitleLang() != "en-US" {
		t.Errorf("default subtitle lang = %q, want en-US", req.GetDefaultSubtitleLang())
	}
	if !reflect.DeepEqual(req.GetAllowedSpeechUsers(), []string{"user-1"}) {
		t.Errorf("allowed speech users = %v, want [user-1]", req.GetAllowedSpeechUsers())
	}

	if err := backend.ConfigureSpeechToText(ctx, "room-1", "stop", nil, nil, nil, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call = lastClientAPICall(t, calls)
	if call.route != clientAPIRouteTranscriptionEnd || call.payload != nil {
		t.Errorf("stop call = %+v, want route %s without payload", call, clientAPIRouteTranscriptionEnd)
	}
	assertClientAPIArgsJSON(t, call.argsJSON, `{"route":"insights/transcription/end"}`)

	dispatched := len(*calls)
	if err := backend.ConfigureSpeechToText(ctx, "room-1", "start_or_update", nil, nil, nil, false); err == nil {
		t.Error("an empty participant selection must be rejected")
	}
	if err := backend.ConfigureSpeechToText(ctx, "room-1", "pause", nil, nil, nil, false); err == nil {
		t.Error("an unknown action must be rejected")
	}
	if len(*calls) != dispatched {
		t.Error("rejected requests must not be dispatched")
	}
}

func TestConfigureChatTranslationSubmitsClientAPI(t *testing.T) {
	model, calls := newClientAPITestModel(t)
	backend := aiAgentInsightsBackend{m: model, actorUserID: "admin-1"}
	ctx := context.Background()

	if err := backend.ConfigureChatTranslation(ctx, "room-1", "start_or_update", []string{"es", "fr"}, "es"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call := lastClientAPICall(t, calls)
	if call.targetUserID != "admin-1" || call.route != clientAPIRouteChatTranslationConfigure {
		t.Errorf("dispatched call = %+v, want admin-1/%s", call, clientAPIRouteChatTranslationConfigure)
	}
	req, ok := call.payload.(*plugnmeet.InsightsChatTranslationConfigReq)
	if !ok {
		t.Fatalf("payload = %T, want *plugnmeet.InsightsChatTranslationConfigReq", call.payload)
	}
	if !req.GetIsEnabled() || req.GetDefaultLang() != "es" || !reflect.DeepEqual(req.GetAllowedTransLangs(), []string{"es", "fr"}) {
		t.Errorf("request = %+v, want enabled translation to es/fr with es default", req)
	}

	if err := backend.ConfigureChatTranslation(ctx, "room-1", "stop", nil, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call = lastClientAPICall(t, calls)
	if call.route != clientAPIRouteChatTranslationEnd || call.payload != nil {
		t.Errorf("stop call = %+v, want route %s without payload", call, clientAPIRouteChatTranslationEnd)
	}
}

func TestConfigureMeetingSummarizationSubmitsClientAPI(t *testing.T) {
	model, calls := newClientAPITestModel(t)
	backend := aiAgentInsightsBackend{m: model, actorUserID: "admin-1"}
	ctx := context.Background()

	if err := backend.ConfigureMeetingSummarization(ctx, "room-1", "start_or_update", "Focus on grammar"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call := lastClientAPICall(t, calls)
	if call.targetUserID != "admin-1" || call.route != clientAPIRouteMeetingSummarizationConfigure {
		t.Errorf("dispatched call = %+v, want admin-1/%s", call, clientAPIRouteMeetingSummarizationConfigure)
	}
	req, ok := call.payload.(*plugnmeet.InsightsAIMeetingSummarizationConfigReq)
	if !ok {
		t.Fatalf("payload = %T, want *plugnmeet.InsightsAIMeetingSummarizationConfigReq", call.payload)
	}
	if !req.GetIsEnabled() || req.GetSummarizationPrompt() != "Focus on grammar" {
		t.Errorf("request = %+v, want the enabled summarization prompt", req)
	}

	if err := backend.ConfigureMeetingSummarization(ctx, "room-1", "stop", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call = lastClientAPICall(t, calls)
	if call.route != clientAPIRouteMeetingSummarizationEnd || call.payload != nil {
		t.Errorf("stop call = %+v, want route %s without payload", call, clientAPIRouteMeetingSummarizationEnd)
	}
}

func TestManageRecordingSubmitsClientAPI(t *testing.T) {
	model, calls := newClientAPITestModel(t)
	backend := aiAgentRoomOpsBackend{m: model, actorUserID: "admin-1"}
	ctx := context.Background()

	if err := backend.ManageRecording(ctx, "room-1", "start"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call := lastClientAPICall(t, calls)
	if call.targetUserID != "admin-1" || call.route != clientAPIRouteRecording {
		t.Errorf("dispatched call = %+v, want admin-1/%s", call, clientAPIRouteRecording)
	}
	req, ok := call.payload.(*plugnmeet.RecordingReq)
	if !ok {
		t.Fatalf("payload = %T, want *plugnmeet.RecordingReq", call.payload)
	}
	if req.GetTask() != plugnmeet.RecordingTasks_START_RECORDING || req.GetRoomId() != "room-1" {
		t.Errorf("request = %+v, want a start recording task for room-1", req)
	}
	if req.GetRecordingVariant() != plugnmeet.CloudRecordingVariants_FULL_SCREEN_CLOUD_RECORDING {
		t.Errorf("variant = %v, want full screen cloud recording", req.GetRecordingVariant())
	}
	if req.GetSid() != aiAgentTestRoomSid {
		t.Errorf("sid = %q, want the sid of the active room", req.GetSid())
	}
	// START_RECORDING is the enum default, so protojson omits it and the
	// browser's schema falls back to it.
	assertClientAPIArgsJSON(t, call.argsJSON,
		`{"route":"recording","payload":{"roomId":"room-1","sid":"RM_test_room_1","recordingVariant":"FULL_SCREEN_CLOUD_RECORDING"}}`)

	if err := backend.ManageRecording(ctx, "room-1", "stop"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req, ok = lastClientAPICall(t, calls).payload.(*plugnmeet.RecordingReq)
	if !ok || req.GetTask() != plugnmeet.RecordingTasks_STOP_RECORDING {
		t.Errorf("stop request = %+v, want a stop recording task", req)
	}

	dispatched := len(*calls)
	if err := backend.ManageRecording(ctx, "room-1", "pause"); err == nil {
		t.Error("an unknown action must be rejected")
	}
	if len(*calls) != dispatched {
		t.Error("a rejected request must not be dispatched")
	}
}

func speechTestUsers() []*plugnmeet.NatsKvUserInfo {
	return []*plugnmeet.NatsKvUserInfo{
		{UserId: "user-1", Name: "Alice"},
		{UserId: "user-2", Name: "Bob"},
		{UserId: config.RecorderBot, Name: "Recorder"},
		{UserId: config.RtmpBot, Name: "RTMP"},
		{UserId: config.AgentUserUserIdPrefix + "transcription", Name: "Agent"},
	}
}

func TestResolveSpeechUsers(t *testing.T) {
	users := speechTestUsers()

	cases := []struct {
		name    string
		allowed []string
		users   []*plugnmeet.NatsKvUserInfo
		want    []string
	}{
		{
			name:    "everyone resolves to the online humans",
			allowed: []string{"everyone"},
			users:   users,
			want:    []string{"user-1", "user-2"},
		},
		{
			name:    "all alias is case-insensitive",
			allowed: []string{" ALL "},
			users:   users,
			want:    []string{"user-1", "user-2"},
		},
		{
			name:    "names and ids are matched",
			allowed: []string{" alice ", "user-2"},
			users:   users,
			want:    []string{"user-1", "user-2"},
		},
		{
			name:    "internal users are skipped",
			allowed: []string{config.RecorderBot, config.RtmpBot, config.AgentUserUserIdPrefix + "transcription", "Bob"},
			users:   users,
			want:    []string{"user-2"},
		},
		{
			name:    "unknown participants are dropped",
			allowed: []string{"nobody"},
			users:   users,
			want:    []string{},
		},
		{
			name:    "duplicates are removed",
			allowed: []string{"Alice", "user-1"},
			users:   users,
			want:    []string{"user-1"},
		},
		{
			name:    "raw ids are kept without an online list",
			allowed: []string{"user-9"},
			want:    []string{"user-9"},
		},
		{
			name:    "everyone needs the online list",
			allowed: []string{"everyone"},
			want:    []string{},
		},
		{
			name:    "empty selection stays empty",
			allowed: nil,
			want:    nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveSpeechUsers(tc.allowed, tc.users)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("resolveSpeechUsers(%v) = %v, want %v", tc.allowed, got, tc.want)
			}
		})
	}
}

// memoryJetStream serves and stores the key-value entries of one room bucket and
// records the broadcasts that pass through it.
type memoryJetStream struct {
	jetstream.JetStream
	mu        sync.Mutex
	entries   map[string][]byte
	published [][]byte
	revision  atomic.Uint64
}

// publishedWith reports whether a broadcast carried the given text.
func (j *memoryJetStream) publishedWith(text string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, data := range j.published {
		if bytes.Contains(data, []byte(text)) {
			return true
		}
	}
	return false
}

// value returns the stored value for key.
func (j *memoryJetStream) value(key string) ([]byte, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	value, ok := j.entries[key]
	return value, ok
}

func (j *memoryJetStream) KeyValue(context.Context, string) (jetstream.KeyValue, error) {
	return memoryKV{js: j}, nil
}

func (j *memoryJetStream) CreateOrUpdateKeyValue(context.Context, jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	return memoryKV{js: j}, nil
}

func (j *memoryJetStream) Publish(_ context.Context, _ string, data []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.published = append(j.published, append([]byte(nil), data...))

	return &jetstream.PubAck{}, nil
}

type memoryKV struct {
	jetstream.KeyValue
	js *memoryJetStream
}

func (kv memoryKV) Get(_ context.Context, key string) (jetstream.KeyValueEntry, error) {
	value, ok := kv.js.value(key)
	if !ok {
		return nil, jetstream.ErrKeyNotFound
	}
	return memoryEntry{raw: value}, nil
}

func (kv memoryKV) PutString(_ context.Context, key, value string) (uint64, error) {
	js := kv.js
	js.mu.Lock()
	defer js.mu.Unlock()

	js.entries[key] = []byte(value)
	return js.revision.Add(1), nil
}

// WatchAll returns a watcher that closes only when the context is canceled or
// Stop is called, so the room cache keeps its entries for the test run.
func (kv memoryKV) WatchAll(ctx context.Context, _ ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	watcher := &openKeyWatcher{
		updates: make(chan jetstream.KeyValueEntry),
		done:    make(chan struct{}),
	}
	go func() {
		defer close(watcher.updates)
		select {
		case <-ctx.Done():
		case <-watcher.done:
		}
	}()

	return watcher, nil
}

type openKeyWatcher struct {
	jetstream.KeyWatcher
	updates chan jetstream.KeyValueEntry
	done    chan struct{}
	once    sync.Once
}

func (w *openKeyWatcher) Updates() <-chan jetstream.KeyValueEntry { return w.updates }

func (w *openKeyWatcher) Stop() error {
	w.once.Do(func() { close(w.done) })
	return nil
}

// memoryJetStreamContext is canceled when the test ends, which stops the room
// watchers of the NATS service.
func memoryJetStreamContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return ctx
}

func (kv memoryKV) ListKeys(context.Context, ...jetstream.WatchOpt) (jetstream.KeyLister, error) {
	kv.js.mu.Lock()
	keys := make(chan string, len(kv.js.entries))
	for key := range kv.js.entries {
		keys <- key
	}
	kv.js.mu.Unlock()
	close(keys)

	return memoryKeyLister{keys: keys}, nil
}

type memoryKeyLister struct {
	keys <-chan string
}

func (l memoryKeyLister) Keys() <-chan string { return l.keys }
func (l memoryKeyLister) Stop() error         { return nil }

type memoryEntry struct {
	jetstream.KeyValueEntry
	raw []byte
}

func (e memoryEntry) Value() []byte { return e.raw }

// newWorkspaceUnlockTestModel returns a model whose room metadata lives in
// memory, so the workspace unlock can be inspected after a stop.
func newWorkspaceUnlockTestModel(t *testing.T, meta *plugnmeet.RoomMetadata) (*AIAgentModel, *memoryJetStream) {
	t.Helper()

	raw, err := protojson.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal room metadata: %v", err)
	}
	js := &memoryJetStream{
		entries: map[string][]byte{natsservice.RoomInfoKeyPrefix + natsservice.RoomMetadataKey: raw},
	}
	ttl := 2 * time.Hour
	m := newAIAgentTestModel(newAIAgentTestRedis(t))
	m.stopTimers = make(map[string]*time.Timer)
	m.natsService = natsservice.New(natsservice.Args{
		Ctx:    memoryJetStreamContext(t),
		App:    &config.AppConfig{NatsInfo: config.NatsInfo{DefaultTTL: &ttl}},
		Js:     js,
		Logger: logrus.New(),
	})

	return m, js
}

func lockedWorkspaceRoom() *plugnmeet.RoomMetadata {
	return &plugnmeet.RoomMetadata{
		RoomFeatures: &plugnmeet.RoomCreateFeatures{
			WhiteboardFeatures:    &plugnmeet.WhiteboardFeatures{IsAllow: true},
			SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: true},
		},
		DefaultLockSettings: &plugnmeet.LockSettings{
			LockWhiteboard:    proto.Bool(true),
			LockSharedNotepad: proto.Bool(true),
		},
	}
}

func storedRoomMetadata(t *testing.T, js *memoryJetStream) *plugnmeet.RoomMetadata {
	t.Helper()

	raw, ok := js.value(natsservice.RoomInfoKeyPrefix + natsservice.RoomMetadataKey)
	if !ok {
		t.Fatal("room metadata was not stored")
	}
	meta := new(plugnmeet.RoomMetadata)
	if err := protojson.Unmarshal(raw, meta); err != nil {
		t.Fatalf("unmarshal room metadata: %v", err)
	}

	return meta
}

func TestAfterAgentStoppedUnlocksTheWorkspace(t *testing.T) {
	m, js := newWorkspaceUnlockTestModel(t, lockedWorkspaceRoom())
	m.afterAgentStopped("room-1", "user_stopped", nil)

	locks := storedRoomMetadata(t, js).GetDefaultLockSettings()
	if locks.GetLockWhiteboard() || locks.GetLockSharedNotepad() {
		t.Errorf("locks = %v/%v, want both unlocked", locks.GetLockWhiteboard(), locks.GetLockSharedNotepad())
	}
}

func TestAfterAgentStoppedKeepsTheWorkspaceLockedWhenTheRoomCloses(t *testing.T) {
	for _, reason := range []string{aiAgentStopReasonEmptyRoom, aiAgentStopReasonBudget} {
		t.Run(reason, func(t *testing.T) {
			m, js := newWorkspaceUnlockTestModel(t, lockedWorkspaceRoom())
			m.afterAgentStopped("room-1", reason, nil)

			locks := storedRoomMetadata(t, js).GetDefaultLockSettings()
			if !locks.GetLockWhiteboard() || !locks.GetLockSharedNotepad() {
				t.Errorf("locks = %v/%v, want both locked for a closing room", locks.GetLockWhiteboard(), locks.GetLockSharedNotepad())
			}
		})
	}
}

// fakeWorkspaceNats keeps the room metadata in memory and counts broadcasts.
type fakeWorkspaceNats struct {
	meta      *plugnmeet.RoomMetadata
	broadcast int
}

func (f *fakeWorkspaceNats) GetRoomMetadataStruct(string) (*plugnmeet.RoomMetadata, error) {
	return f.meta, nil
}

func (f *fakeWorkspaceNats) UpdateAndBroadcastRoomMetadata(string, interface{}) error {
	f.broadcast++
	return nil
}

func roomWithWorkspaceSurfaces() *plugnmeet.RoomMetadata {
	unlocked := false

	return &plugnmeet.RoomMetadata{
		RoomFeatures: &plugnmeet.RoomCreateFeatures{
			WhiteboardFeatures:    &plugnmeet.WhiteboardFeatures{IsAllow: true},
			SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: true},
		},
		DefaultLockSettings: &plugnmeet.LockSettings{
			LockWhiteboard:    &unlocked,
			LockSharedNotepad: &unlocked,
		},
	}
}

func TestEnsureWhiteboardVisibleKeepsTheBoardLocked(t *testing.T) {
	meta := roomWithWorkspaceSurfaces()
	meta.RoomFeatures.SharedNotePadFeatures.Visible = true
	nats := &fakeWorkspaceNats{meta: meta}

	if err := (aiAgentWhiteboardBackend{nats: nats}).EnsureWhiteboardVisible(context.Background(), "room-1"); err != nil {
		t.Fatalf("EnsureWhiteboardVisible: %v", err)
	}

	if !meta.RoomFeatures.WhiteboardFeatures.Visible {
		t.Error("the whiteboard must become visible")
	}
	// The notepad docks beside the board, so it stays visible side-by-side.
	if !meta.RoomFeatures.SharedNotePadFeatures.Visible {
		t.Error("the shared notepad must stay visible when the whiteboard opens")
	}
	// Opening the board must never hand the pen to the participant.
	if meta.DefaultLockSettings.GetLockWhiteboard() {
		t.Error("opening the whiteboard must not change its lock")
	}
	if meta.DefaultLockSettings.LockWhiteboard == nil || *meta.DefaultLockSettings.LockWhiteboard {
		t.Error("the whiteboard lock value must stay untouched")
	}
	if nats.broadcast != 1 {
		t.Errorf("broadcast = %d, want 1", nats.broadcast)
	}

	// A second call has nothing left to change.
	if err := (aiAgentWhiteboardBackend{nats: nats}).EnsureWhiteboardVisible(context.Background(), "room-1"); err != nil {
		t.Fatalf("EnsureWhiteboardVisible: %v", err)
	}
	if nats.broadcast != 1 {
		t.Errorf("an unchanged board must not broadcast again: %d", nats.broadcast)
	}
}

func TestEnsureNotepadActiveKeepsTheNotepadLocked(t *testing.T) {
	meta := roomWithWorkspaceSurfaces()
	nats := &fakeWorkspaceNats{meta: meta}

	if err := (aiAgentNotepadBackend{nats: nats}).EnsureNotepadActive(context.Background(), "room-1"); err != nil {
		t.Fatalf("EnsureNotepadActive: %v", err)
	}

	np := meta.RoomFeatures.SharedNotePadFeatures
	if np.NotePadId == "" {
		t.Error("the shared notepad needs an id")
	}
	// A normal room's participants follow the presenter's visibility.
	if !np.IsActive || !np.Visible {
		t.Errorf("the shared notepad must be active and visible: %+v", np)
	}
	if meta.DefaultLockSettings.GetLockSharedNotepad() {
		t.Error("opening the shared notepad must not change its lock")
	}
	if meta.DefaultLockSettings.LockSharedNotepad == nil || *meta.DefaultLockSettings.LockSharedNotepad {
		t.Error("the shared notepad lock value must stay untouched")
	}
	if nats.broadcast != 1 {
		t.Errorf("broadcast = %d, want 1", nats.broadcast)
	}
}

func TestEnsureNotepadActiveSkipsVisibilityInAISessionRoom(t *testing.T) {
	meta := roomWithWorkspaceSurfaces()
	meta.IsBreakoutRoom = true
	meta.RoomFeatures.InsightsFeatures = &plugnmeet.InsightsFeatures{
		AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{IsAllow: true},
	}
	nats := &fakeWorkspaceNats{meta: meta}

	if err := (aiAgentNotepadBackend{nats: nats}).EnsureNotepadActive(context.Background(), "room-1"); err != nil {
		t.Fatalf("EnsureNotepadActive: %v", err)
	}

	np := meta.RoomFeatures.SharedNotePadFeatures
	if !np.IsActive {
		t.Error("the shared notepad must become active")
	}
	// The 1-on-1 session room opens the pad locally instead of broadcasting it.
	if np.Visible {
		t.Error("a 1-on-1 ai session room must not broadcast the notepad visibility")
	}
	if nats.broadcast != 1 {
		t.Errorf("broadcast = %d, want 1", nats.broadcast)
	}
}

func TestAIAgentControlsWorkspace(t *testing.T) {
	oneOnOne := &plugnmeet.RoomMetadata{
		IsBreakoutRoom: true,
		RoomFeatures: &plugnmeet.RoomCreateFeatures{
			InsightsFeatures: &plugnmeet.InsightsFeatures{
				AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{IsAllow: true},
			},
		},
	}

	tests := []struct {
		name     string
		model    *RoomModel
		roomMeta *plugnmeet.RoomMetadata
		want     bool
	}{
		{
			name:     "1-on-1 ai session room",
			model:    &RoomModel{},
			roomMeta: oneOnOne,
			want:     true,
		},
		{
			name:     "a normal room without an agent",
			model:    &RoomModel{},
			roomMeta: &plugnmeet.RoomMetadata{},
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.model.aiAgentControlsWorkspace("room-1", tt.roomMeta); got != tt.want {
				t.Fatalf("aiAgentControlsWorkspace() = %v, want %v", got, tt.want)
			}
		})
	}
}

// runningPollIDs selects the polls a 1-on-1 AI session room sweep has to close.
func TestRunningPollIDs(t *testing.T) {
	got := runningPollIDs([]*plugnmeet.PollInfo{
		{Id: "running-1", IsRunning: true},
		{Id: "closed-1", IsRunning: false},
		{Id: "", IsRunning: true},
		nil,
		{Id: "running-2", IsRunning: true},
	})

	if want := []string{"running-1", "running-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("runningPollIDs() = %v, want %v", got, want)
	}
}

// pollLifecycleRoomMeta returns a room with polls allowed and already active.
// The 1-on-1 variant is the only room type where a new poll replaces the
// running one.
func pollLifecycleRoomMeta(oneOnOne bool) *plugnmeet.RoomMetadata {
	meta := &plugnmeet.RoomMetadata{
		RoomFeatures: &plugnmeet.RoomCreateFeatures{
			PollsFeatures: &plugnmeet.PollsFeatures{IsAllow: true, IsActive: true},
		},
	}
	if oneOnOne {
		meta.IsBreakoutRoom = true
		meta.RoomFeatures.InsightsFeatures = &plugnmeet.InsightsFeatures{
			AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{IsAllow: true},
		}
	}

	return meta
}

// newPollLifecycleTestModel wires the real Redis poll store and a room the
// backends can read; a nil meta models a room without metadata.
func newPollLifecycleTestModel(t *testing.T, meta *plugnmeet.RoomMetadata) *AIAgentModel {
	t.Helper()

	var m *AIAgentModel
	if meta == nil {
		m = newAIAgentTestModel(newAIAgentTestRedis(t))
	} else {
		m, _ = newWorkspaceUnlockTestModel(t, meta)
	}

	logger := logrus.New()
	m.pollModel = &PollModel{
		natsService:    m.natsService,
		rs:             redisservice.New(redisservice.Args{Ctx: context.Background(), Rc: m.rds, App: m.appConfig, Logger: logger}),
		analyticsModel: &AnalyticsModel{app: m.appConfig},
		logger:         logger.WithField("model", "poll"),
	}

	return m
}

// pollRunningStates maps every stored poll of the room to its running flag.
func pollRunningStates(t *testing.T, m *AIAgentModel, roomID string) map[string]bool {
	t.Helper()

	polls, err := m.pollModel.rs.GetRoomPolls(roomID)
	if err != nil {
		t.Fatalf("GetRoomPolls(%s): %v", roomID, err)
	}
	states := make(map[string]bool, len(polls))
	for _, p := range polls {
		states[p.GetId()] = p.GetIsRunning()
	}

	return states
}

func assertPollsRunning(t *testing.T, states map[string]bool, wantIDs ...string) {
	t.Helper()

	want := make(map[string]bool, len(wantIDs))
	for _, id := range wantIDs {
		want[id] = true
		if !states[id] {
			t.Fatalf("poll %s running = %v (stored = %v), want running", id, states[id], states)
		}
	}
	for id, running := range states {
		if running && !want[id] {
			t.Fatalf("poll %s is running, stored polls = %v, want only %v", id, states, wantIDs)
		}
	}
}

// The reported normal-room sequence: a text chat creates one quiz after the
// other, and every quiz must stay running because only a 1-on-1 AI session
// room replaces the open poll.
func TestCreateQuizInANormalRoomKeepsEveryQuizRunning(t *testing.T) {
	m := newPollLifecycleTestModel(t, pollLifecycleRoomMeta(false))
	backend := aiAgentPollBackend{m: m}
	ctx := context.Background()

	ids := make([]string, 0, 5)
	for i := 1; i <= 5; i++ {
		id, err := backend.CreateQuiz(ctx, "room-1", fmt.Sprintf("quiz %d", i), []string{"a", "b"}, 0)
		if err != nil {
			t.Fatalf("CreateQuiz %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	assertPollsRunning(t, pollRunningStates(t, m, "room-1"), ids...)

	// An explicit close still closes exactly the requested quiz.
	if err := backend.ClosePoll(ctx, "room-1", ids[0]); err != nil {
		t.Fatalf("ClosePoll: %v", err)
	}
	states := pollRunningStates(t, m, "room-1")
	if states[ids[0]] {
		t.Fatal("ClosePoll must close the requested quiz")
	}
	assertPollsRunning(t, states, ids[1:]...)

	// The general helper stays unconditional: an explicit close-all closes
	// everything even in a normal room, where creation closed nothing.
	backend.closeRunningPolls(ctx, "room-1")
	assertPollsRunning(t, pollRunningStates(t, m, "room-1"))
}

// In a 1-on-1 AI session room the next quiz replaces the running one, so the
// board never piles up quizzes.
func TestCreateQuizInAnAISessionRoomClosesThePreviousQuiz(t *testing.T) {
	m := newPollLifecycleTestModel(t, pollLifecycleRoomMeta(true))
	backend := aiAgentPollBackend{m: m}
	ctx := context.Background()

	first, err := backend.CreateQuiz(ctx, "room-1", "first", []string{"a", "b"}, 0)
	if err != nil {
		t.Fatalf("first CreateQuiz: %v", err)
	}
	second, err := backend.CreateQuiz(ctx, "room-1", "second", []string{"a", "b"}, 1)
	if err != nil {
		t.Fatalf("second CreateQuiz: %v", err)
	}

	states := pollRunningStates(t, m, "room-1")
	if states[first] {
		t.Fatal("the previous quiz must be closed by the new one")
	}
	assertPollsRunning(t, states, second)
}

// A normal-room poll goes through the same shared policy: the running quiz is
// left untouched.
func TestCreatePollInANormalRoomKeepsTheRunningQuiz(t *testing.T) {
	m := newPollLifecycleTestModel(t, pollLifecycleRoomMeta(false))
	backend := aiAgentPollBackend{m: m}
	ctx := context.Background()

	quizID, err := backend.CreateQuiz(ctx, "room-1", "quiz", []string{"a", "b"}, 0)
	if err != nil {
		t.Fatalf("CreateQuiz: %v", err)
	}
	pollID, err := backend.CreatePoll(ctx, "room-1", "poll", []string{"a", "b"}, false)
	if err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}

	assertPollsRunning(t, pollRunningStates(t, m, "room-1"), quizID, pollID)

	// The close-before-create policy alone skips the room; the general helper
	// still closes both polls.
	backend.closeRunningPolls(ctx, "room-1")
	assertPollsRunning(t, pollRunningStates(t, m, "room-1"))
}

// Without room metadata the policy fails safe and closes nothing.
func TestCreateInARoomWithoutMetadataKeepsPollsRunning(t *testing.T) {
	m := newPollLifecycleTestModel(t, nil)
	backend := aiAgentPollBackend{m: m}
	ctx := context.Background()

	quizID, err := backend.CreateQuiz(ctx, "room-1", "quiz", []string{"a", "b"}, 0)
	if err != nil {
		t.Fatalf("CreateQuiz: %v", err)
	}
	pollID, err := backend.CreatePoll(ctx, "room-1", "poll", []string{"a", "b"}, false)
	if err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}

	assertPollsRunning(t, pollRunningStates(t, m, "room-1"), quizID, pollID)
}
