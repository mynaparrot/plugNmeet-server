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

			_, body := postAsIntegrator(t, c.handler, "{}")
			res := decodeEmptyListResponse(t, body)
			if res.Status || res.StatusCode == "SUCCESS" {
				t.Fatalf("body = %q, want a failure answer", body)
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
			_, body := postAsIntegrator(t, tt.handler, tt.body)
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
