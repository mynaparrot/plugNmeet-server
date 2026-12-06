package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/models"
	dbservice "github.com/mynaparrot/plugnmeet-server/pkg/services/db"
	"github.com/sirupsen/logrus"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// emptyListTestDDL holds the minimal sqlite tables the list endpoints query.
var emptyListTestDDL = map[string]string{
	"room_info": `CREATE TABLE room_info (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		room_title TEXT,
		roomId TEXT,
		sid TEXT,
		joined_participants INTEGER,
		is_running INTEGER,
		is_recording INTEGER,
		is_active_rtmp INTEGER,
		webhook_url TEXT,
		is_breakout_room INTEGER,
		parent_room_id TEXT,
		creation_time INTEGER,
		created DATETIME,
		ended DATETIME,
		modified DATETIME
	)`,
	"recordings": `CREATE TABLE recordings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		record_id TEXT,
		room_id TEXT,
		room_sid TEXT,
		file_path TEXT,
		size REAL,
		metadata TEXT,
		creation_time INTEGER,
		room_creation_time INTEGER
	)`,
	"room_artifacts": `CREATE TABLE room_artifacts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		artifact_id TEXT,
		room_table_id INTEGER,
		room_id TEXT,
		type TEXT,
		metadata TEXT,
		created DATETIME
	)`,
	"room_analytics": `CREATE TABLE room_analytics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		room_table_id INTEGER,
		room_id TEXT,
		file_id TEXT,
		file_name TEXT,
		file_size REAL,
		room_creation_time INTEGER,
		creation_time INTEGER
	)`,
}

// newEmptyListTestDb opens an in-memory sqlite database with empty tables.
func newEmptyListTestDb(t *testing.T, tables ...string) (*dbservice.DatabaseService, *gorm.DB) {
	t.Helper()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("failed to open sqlite test db: %v", err)
	}
	for _, table := range tables {
		ddl, ok := emptyListTestDDL[table]
		if !ok {
			t.Fatalf("no test schema for table %q", table)
		}
		if err = gdb.Exec(ddl).Error; err != nil {
			t.Fatalf("failed to create %s test table: %v", table, err)
		}
	}

	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	return dbservice.New(dbservice.Args{Ctx: context.Background(), Db: gdb, Logger: logger}), gdb
}

func closeEmptyListTestDb(t *testing.T, gdb *gorm.DB) {
	t.Helper()

	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("failed to get sql db: %v", err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatalf("failed to close test db: %v", err)
	}
}

// postAsIntegrator posts body to handler like a request on the /auth group:
// the caller is marked as an integrator, so responses must be curated English
// with the i18n key in msg_key.
func postAsIntegrator(t *testing.T, handler fiber.Handler, body string) (*http.Response, string) {
	t.Helper()

	app := fiber.New()
	app.Post("/auth/test", func(c fiber.Ctx) error {
		c.Locals(config.LocalsCallerKey, config.CallerIntegrator)
		return c.Next()
	}, handler)

	req := httptest.NewRequest(http.MethodPost, "/auth/test", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	res, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	return resp, string(res)
}

// emptyListResponse is the envelope shared by the list responses.
type emptyListResponse struct {
	Status     bool    `json:"status"`
	Msg        string  `json:"msg"`
	MsgKey     *string `json:"msg_key"`
	StatusCode string  `json:"status_code"`
}

func decodeEmptyListResponse(t *testing.T, body string) emptyListResponse {
	t.Helper()

	res := emptyListResponse{}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("body %q is not a JSON response: %v", body, err)
	}
	return res
}

type authListCase struct {
	name string
	// handler is the /auth list endpoint of one collection.
	handler fiber.Handler
	// lists are the JSON fragments which must be present on an empty answer.
	lists []string
}

// newAuthListCases wires the five list endpoints against ds.
func newAuthListCases(ds *dbservice.DatabaseService) []authListCase {
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	roomModel := models.NewRoomModel(models.RoomModelArgs{Ds: ds, Logger: logger})
	recordingModel := models.NewRecordingModel(models.RecordingModelArgs{Ds: ds, Logger: logger})
	artifactModel := models.NewArtifactModel(models.ArtifactModelArgs{Ds: ds, Logger: logger})
	analyticsModel := models.NewAnalyticsModel(models.AnalyticsModelArgs{Ds: ds, Logger: logger})
	analyticsModel.SetArtifactModel(artifactModel)

	rc := &RoomController{RoomModel: roomModel}
	rec := &RecordingController{recordingModel: recordingModel, logger: logrus.NewEntry(logger)}

	return []authListCase{
		{
			name:    "active rooms",
			handler: rc.HandleGetActiveRoomsInfo,
			lists:   []string{`"rooms":[]`},
		},
		{
			// proto3 JSON renders 64 bit counters as strings
			name:    "past rooms",
			handler: rc.HandleFetchPastRooms,
			lists:   []string{`"total_rooms":"0"`, `"rooms_list":[]`},
		},
		{
			name:    "recordings",
			handler: rec.HandleFetchRecordings,
			lists:   []string{`"total_recordings":"0"`, `"recordings_list":[]`},
		},
		{
			name:    "artifacts",
			handler: (&ArtifactController{ArtifactModel: artifactModel}).HandleFetchArtifacts,
			lists:   []string{`"total_artifacts":"0"`, `"artifacts_list":[]`},
		},
		{
			name:    "analytics",
			handler: (&AnalyticsController{AnalyticsModel: analyticsModel}).HandleFetchAnalytics,
			lists:   []string{`"total_analytics":"0"`, `"analytics_list":[]`},
		},
	}
}

// TestAuthEmptyListContracts pins the external contract of the /auth list
// endpoints: an empty collection is HTTP 200 success with the list field
// present as an empty JSON array, never null and never an error.
func TestAuthEmptyListContracts(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "room_info", "recordings", "room_artifacts", "room_analytics")

	for _, c := range newAuthListCases(ds) {
		t.Run(c.name, func(t *testing.T) {
			resp, body := postAsIntegrator(t, c.handler, "{}")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusOK)
			}

			res := decodeEmptyListResponse(t, body)
			if !res.Status || res.StatusCode != "SUCCESS" {
				t.Fatalf("body = %q, want a successful answer", body)
			}
			if res.Msg != config.MsgIntegratorSuccess {
				t.Errorf("msg = %q, want %q", res.Msg, config.MsgIntegratorSuccess)
			}
			if res.MsgKey == nil || *res.MsgKey != config.MsgSuccess {
				t.Errorf("msg_key = %v, want %q", res.MsgKey, config.MsgSuccess)
			}
			for _, want := range c.lists {
				if !strings.Contains(body, want) {
					t.Errorf("body %q does not contain %q", body, want)
				}
			}
		})
	}
}

// TestAuthEmptyListDatabaseErrors proves the change only affects empty
// collections: a real database failure is still an error answer.
func TestAuthEmptyListDatabaseErrors(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_info", "recordings", "room_artifacts", "room_analytics")

	for _, c := range newAuthListCases(ds) {
		t.Run(c.name, func(t *testing.T) {
			closeEmptyListTestDb(t, gdb)

			resp, body := postAsIntegrator(t, c.handler, "{}")
			if resp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
			}

			res := decodeEmptyListResponse(t, body)
			if res.Status || res.StatusCode == "SUCCESS" {
				t.Fatalf("body = %q, want a failure answer", body)
			}
		})
	}
}

// newAuthControllers wires the recording, artifact, analytics and polls handlers
// against ds.
func newAuthControllers(ds *dbservice.DatabaseService) (rec *RecordingController, art *ArtifactController, ana *AnalyticsController, polls *PollsController) {
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	artifactModel := models.NewArtifactModel(models.ArtifactModelArgs{Ds: ds, Logger: logger})
	analyticsModel := models.NewAnalyticsModel(models.AnalyticsModelArgs{Ds: ds, Logger: logger})

	rec = &RecordingController{
		recordingModel: models.NewRecordingModel(models.RecordingModelArgs{Ds: ds, Logger: logger}),
		logger:         logrus.NewEntry(logger),
	}
	art = &ArtifactController{ArtifactModel: artifactModel, logger: logrus.NewEntry(logger)}
	ana = &AnalyticsController{AnalyticsModel: analyticsModel, artifactModel: artifactModel}
	// only the request validation of the auth handler is exercised here, so the
	// poll, room and redis dependencies are not needed.
	polls = &PollsController{logger: logrus.NewEntry(logger)}

	return rec, art, ana, polls
}

// TestAuthHandlerInvalidRequestsReturn400 pins the transport mapping of the
// /auth handlers: a request which cannot be parsed or validated is a client
// error, while the domain outcomes keep answering HTTP 200.
func TestAuthHandlerInvalidRequestsReturn400(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "recordings", "room_artifacts", "room_analytics")
	rec, art, ana, polls := newAuthControllers(ds)

	tests := []struct {
		name    string
		handler fiber.Handler
		msgKey  string
	}{
		{name: "recordings", handler: rec.HandleFetchRecordings, msgKey: config.ErrRecordingInvalidRequest.Error()},
		{name: "recording info", handler: rec.HandleRecordingInfo, msgKey: config.ErrRecordingInvalidRequest.Error()},
		{name: "recording metadata", handler: rec.HandleUpdateRecordingMetadata, msgKey: config.ErrRecordingInvalidRequest.Error()},
		{name: "recording merge", handler: rec.HandleMergeRecordings, msgKey: config.ErrRecordingInvalidRequest.Error()},
		{name: "recording delete", handler: rec.HandleDeleteRecording, msgKey: config.ErrRecordingInvalidRequest.Error()},
		{name: "recording download token", handler: rec.HandleGetDownloadToken, msgKey: config.ErrRecordingInvalidRequest.Error()},
		{name: "artifacts", handler: art.HandleFetchArtifacts, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "artifact info", handler: art.HandleGetArtifactInfo, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "artifact download token", handler: art.HandleGetArtifactDownloadToken, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "artifact delete", handler: art.HandleDeleteArtifact, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "analytics", handler: ana.HandleFetchAnalytics, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "analytics download token", handler: ana.HandleGetAnalyticsDownloadToken, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "analytics delete", handler: ana.HandleDeleteAnalytics, msgKey: config.ErrArtifactInvalidRequest.Error()},
		{name: "polls", handler: polls.HandleCreatePollAuth, msgKey: config.ErrRoomInvalidRequest.Error()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := postAsIntegrator(t, tt.handler, "not-json")
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}
			res := decodeEmptyListResponse(t, body)
			if res.Status || res.StatusCode != "INVALID_PARAMETERS" {
				t.Fatalf("body = %q, want INVALID_PARAMETERS", body)
			}
			if res.MsgKey == nil || *res.MsgKey != tt.msgKey {
				t.Errorf("msg_key = %v, want %q", res.MsgKey, tt.msgKey)
			}
		})
	}
}

// TestAuthArtifactDownloadTokenOutcomes pins the conflict classification of the
// download token and delete handlers of the artifact and analytics endpoints.
func TestAuthArtifactDownloadTokenOutcomes(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_artifacts")

	// MEETING_SUMMARY_USAGE is neither downloadable nor deletable, while
	// MEETING_ANALYTICS is downloadable but has no file attached.
	insert := `INSERT INTO room_artifacts (artifact_id, room_table_id, room_id, type, metadata) VALUES
		('usage', 1, 'room-1', 'MEETING_SUMMARY_USAGE', '{}'),
		('no-file', 1, 'room-1', 'MEETING_ANALYTICS', '{}')`
	if err := gdb.Exec(insert).Error; err != nil {
		t.Fatalf("failed to insert test artifacts: %v", err)
	}

	_, art, ana, _ := newAuthControllers(ds)

	tests := []struct {
		name       string
		handler    fiber.Handler
		body       string
		wantStatus int
		wantCode   string
		wantKey    string
	}{
		{
			name:       "artifact not downloadable",
			handler:    art.HandleGetArtifactDownloadToken,
			body:       `{"artifact_id":"usage"}`,
			wantStatus: http.StatusOK,
			wantCode:   "CONFLICT",
			wantKey:    config.ErrArtifactNotDownloadable.Error(),
		},
		{
			name:       "analytics not downloadable",
			handler:    ana.HandleGetAnalyticsDownloadToken,
			body:       `{"file_id":"usage"}`,
			wantStatus: http.StatusOK,
			wantCode:   "CONFLICT",
			wantKey:    config.ErrArtifactNotDownloadable.Error(),
		},
		{
			name:       "artifact without file",
			handler:    art.HandleGetArtifactDownloadToken,
			body:       `{"artifact_id":"no-file"}`,
			wantStatus: http.StatusOK,
			wantCode:   "NOT_FOUND",
			wantKey:    config.ErrArtifactNoDownloadableFile.Error(),
		},
		{
			name:       "artifact download token not found",
			handler:    art.HandleGetArtifactDownloadToken,
			body:       `{"artifact_id":"missing"}`,
			wantStatus: http.StatusOK,
			wantCode:   "NOT_FOUND",
			wantKey:    config.ErrArtifactNotFound.Error(),
		},
		{
			name:       "artifact delete not allowed",
			handler:    art.HandleDeleteArtifact,
			body:       `{"artifact_id":"usage"}`,
			wantStatus: http.StatusForbidden,
			wantCode:   "PERMISSION_DENIED",
			wantKey:    config.ErrArtifactDeleteNotAllowed.Error(),
		},
		{
			name:       "analytics delete not allowed",
			handler:    ana.HandleDeleteAnalytics,
			body:       `{"file_id":"usage"}`,
			wantStatus: http.StatusForbidden,
			wantCode:   "PERMISSION_DENIED",
			wantKey:    config.ErrArtifactDeleteNotAllowed.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := postAsIntegrator(t, tt.handler, tt.body)
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("http status = %d, want %d, body = %q", resp.StatusCode, tt.wantStatus, body)
			}
			res := decodeEmptyListResponse(t, body)
			if res.Status || res.StatusCode != tt.wantCode {
				t.Fatalf("body = %q, want %s", body, tt.wantCode)
			}
			if res.MsgKey == nil || *res.MsgKey != tt.wantKey {
				t.Errorf("msg_key = %v, want %q", res.MsgKey, tt.wantKey)
			}
		})
	}
}

// TestAuthSingleItemNotFoundStaysNotFound guards the single item endpoints,
// which keep answering NOT_FOUND for a missing record.
func TestAuthSingleItemNotFoundStaysNotFound(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "recordings", "room_artifacts")

	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)
	rec := &RecordingController{
		recordingModel: models.NewRecordingModel(models.RecordingModelArgs{Ds: ds, Logger: logger}),
		logger:         logrus.NewEntry(logger),
	}
	art := &ArtifactController{
		ArtifactModel: models.NewArtifactModel(models.ArtifactModelArgs{Ds: ds, Logger: logger}),
		logger:        logrus.NewEntry(logger),
	}

	tests := []struct {
		name    string
		handler fiber.Handler
		body    string
		msgKey  string
	}{
		{name: "recording info", handler: rec.HandleRecordingInfo, body: `{"record_id":"missing"}`, msgKey: config.ErrRecordingNotFound.Error()},
		{name: "artifact info", handler: art.HandleGetArtifactInfo, body: `{"artifact_id":"missing"}`, msgKey: config.ErrArtifactNotFound.Error()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := postAsIntegrator(t, tt.handler, tt.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusOK)
			}
			res := decodeEmptyListResponse(t, body)
			if res.Status || res.StatusCode != "NOT_FOUND" {
				t.Fatalf("body = %q, want NOT_FOUND", body)
			}
			if res.MsgKey == nil || *res.MsgKey != tt.msgKey {
				t.Errorf("msg_key = %v, want %q", res.MsgKey, tt.msgKey)
			}
		})
	}
}
