package models

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
	dbservice "github.com/mynaparrot/plugnmeet-server/pkg/services/db"
	"github.com/sirupsen/logrus"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// newEmptyListTestDb opens an in-memory sqlite database with the given tables
// from sql_dump/install.sql and no rows in them.
func newEmptyListTestDb(t *testing.T, tables ...string) (*dbservice.DatabaseService, *gorm.DB) {
	t.Helper()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("failed to open sqlite test db: %v", err)
	}
	createTestSchemaFromInstallDump(t, gdb, tables...)

	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	return dbservice.New(dbservice.Args{Ctx: context.Background(), Db: gdb, Logger: logger}), gdb
}

// closeTestDb makes every later query fail like a real database outage.
func closeTestDb(t *testing.T, gdb *gorm.DB) {
	t.Helper()

	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("failed to get sql db: %v", err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatalf("failed to close test db: %v", err)
	}
}

func newEmptyListLogger() *logrus.Entry {
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)
	return logger.WithField("model", "test")
}

func newEmptyListRoomModel(ds *dbservice.DatabaseService) *RoomModel {
	return &RoomModel{ds: ds, logger: newEmptyListLogger()}
}

func newEmptyListArtifactModel(ds *dbservice.DatabaseService) *ArtifactModel {
	return &ArtifactModel{ds: ds, log: newEmptyListLogger()}
}

// TestGetActiveRoomsInfoWithoutActiveRooms proves that an empty active room
// collection is a success while the returned slice stays nil so that the BBB
// getMeetings handler keeps answering noMeetings.
func TestGetActiveRoomsInfoWithoutActiveRooms(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_info")
	m := newEmptyListRoomModel(ds)

	status, msg, code, rooms := m.GetActiveRoomsInfo(context.Background())
	if !status || msg != config.MsgSuccess || code != plugnmeet.StatusCode_SUCCESS {
		t.Fatalf("got (%v, %q, %v), want a successful empty answer", status, msg, code)
	}
	if rooms != nil {
		t.Fatalf("rooms = %v, want nil so BBB still answers noMeetings", rooms)
	}

	closeTestDb(t, gdb)
	status, msg, code, rooms = m.GetActiveRoomsInfo(context.Background())
	if status || msg != config.ErrRoomUnexpectedError.Error() || code != plugnmeet.StatusCode_INTERNAL_SERVER_ERROR {
		t.Fatalf("got (%v, %q, %v), want the database error to stay a failure", status, msg, code)
	}
	if rooms != nil {
		t.Fatalf("rooms = %v, want nil", rooms)
	}
}

func TestFetchPastRoomsWithoutRows(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "room_info")
	m := newEmptyListRoomModel(ds)

	code, result, err := m.FetchPastRooms(context.Background(), &plugnmeet.FetchPastRoomsReq{Limit: 500})
	if err != nil {
		t.Fatalf("FetchPastRooms returned an error: %v", err)
	}
	if code != plugnmeet.StatusCode_SUCCESS {
		t.Fatalf("status code = %v, want SUCCESS", code)
	}
	if result == nil {
		t.Fatal("result = nil, want a non-nil empty result")
	}
	if result.GetTotalRooms() != 0 || result.GetLimit() != 100 || result.GetOrderBy() != "DESC" {
		t.Fatalf("result = %+v, want 0 total with a normalized limit and order", result)
	}
	if result.GetRoomsList() == nil || len(result.GetRoomsList()) != 0 {
		t.Fatalf("rooms list = %v, want an initialized empty list", result.GetRoomsList())
	}
}

func TestFetchPastRoomsKeepsDatabaseErrors(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_info")
	m := newEmptyListRoomModel(ds)
	closeTestDb(t, gdb)

	code, result, err := m.FetchPastRooms(context.Background(), &plugnmeet.FetchPastRoomsReq{})
	if err == nil {
		t.Fatal("err = nil, want the database error")
	}
	if code != plugnmeet.StatusCode_INTERNAL_SERVER_ERROR || result != nil {
		t.Fatalf("got (%v, %v), want an INTERNAL_SERVER_ERROR without result", code, result)
	}
}

func TestFetchRecordingsWithoutRows(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "recordings")
	m := &RecordingModel{ds: ds, logger: newEmptyListLogger()}

	result, err := m.FetchRecordings(&plugnmeet.FetchRecordingsReq{})
	if err != nil {
		t.Fatalf("FetchRecordings returned an error: %v", err)
	}
	if result == nil {
		t.Fatal("result = nil, want a non-nil empty result")
	}
	if result.GetTotalRecordings() != 0 || result.GetLimit() != 20 || result.GetOrderBy() != "DESC" {
		t.Fatalf("result = %+v, want 0 total with a normalized limit and order", result)
	}
	if result.GetRecordingsList() == nil || len(result.GetRecordingsList()) != 0 {
		t.Fatalf("recordings list = %v, want an initialized empty list", result.GetRecordingsList())
	}
}

func TestFetchRecordingsKeepsDatabaseErrors(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "recordings")
	m := &RecordingModel{ds: ds, logger: newEmptyListLogger()}
	closeTestDb(t, gdb)

	if _, err := m.FetchRecordings(&plugnmeet.FetchRecordingsReq{}); err == nil {
		t.Fatal("err = nil, want the database error")
	}
}

// TestFetchRecordingMissingRow guards the single-item contract which stays a
// NotFoundErr even though the list endpoint answers an empty success.
func TestFetchRecordingMissingRow(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "recordings")
	m := &RecordingModel{ds: ds, logger: newEmptyListLogger()}

	recording, err := m.FetchRecording("missing-record")
	if recording != nil || err != config.NotFoundErr {
		t.Fatalf("got (%v, %v), want (nil, NotFoundErr)", recording, err)
	}
}

func TestFetchArtifactsWithoutRows(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "room_artifacts")
	m := newEmptyListArtifactModel(ds)

	result, err := m.FetchArtifacts(&plugnmeet.FetchArtifactsReq{})
	if err != nil {
		t.Fatalf("FetchArtifacts returned an error: %v", err)
	}
	if result == nil {
		t.Fatal("result = nil, want a non-nil empty result")
	}
	if result.GetTotalArtifacts() != 0 || result.GetLimit() != 20 || result.GetOrderBy() != "DESC" {
		t.Fatalf("result = %+v, want 0 total with a normalized limit and order", result)
	}
	if result.GetArtifactsList() == nil || len(result.GetArtifactsList()) != 0 {
		t.Fatalf("artifacts list = %v, want an initialized empty list", result.GetArtifactsList())
	}
}

func TestFetchArtifactsKeepsDatabaseErrors(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_artifacts")
	m := newEmptyListArtifactModel(ds)
	closeTestDb(t, gdb)

	if _, err := m.FetchArtifacts(&plugnmeet.FetchArtifactsReq{}); err == nil {
		t.Fatal("err = nil, want the database error")
	}
}

func newEmptyListAnalyticsModel(ds *dbservice.DatabaseService) *AnalyticsModel {
	return &AnalyticsModel{
		ds:            ds,
		artifactModel: newEmptyListArtifactModel(ds),
		logger:        newEmptyListLogger(),
	}
}

func TestFetchAnalyticsWithoutAnyRows(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "room_artifacts", "room_analytics")
	m := newEmptyListAnalyticsModel(ds)

	result, err := m.FetchAnalytics(&plugnmeet.FetchAnalyticsReq{})
	if err != nil {
		t.Fatalf("FetchAnalytics returned an error: %v", err)
	}
	if result == nil {
		t.Fatal("result = nil, want a non-nil empty result")
	}
	if result.GetTotalAnalytics() != 0 {
		t.Fatalf("total analytics = %d, want 0", result.GetTotalAnalytics())
	}
	if result.GetAnalyticsList() == nil || len(result.GetAnalyticsList()) != 0 {
		t.Fatalf("analytics list = %v, want an initialized empty list", result.GetAnalyticsList())
	}
}

// TestFetchAnalyticsFallsBackToLegacyTable proves that empty artifacts no
// longer stop the deprecated endpoint before the legacy table is queried.
func TestFetchAnalyticsFallsBackToLegacyTable(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_artifacts", "room_analytics")
	legacy := &dbmodels.Analytics{
		RoomTableID:      1,
		RoomID:           "room-1",
		FileID:           "file-1",
		FileName:         "analytics.json",
		FileSize:         42,
		RoomCreationTime: 100,
		CreationTime:     200,
	}
	if err := gdb.Create(legacy).Error; err != nil {
		t.Fatalf("failed to insert the legacy analytics row: %v", err)
	}

	m := newEmptyListAnalyticsModel(ds)
	result, err := m.FetchAnalytics(&plugnmeet.FetchAnalyticsReq{})
	if err != nil {
		t.Fatalf("FetchAnalytics returned an error: %v", err)
	}
	if result.GetTotalAnalytics() != 1 || len(result.GetAnalyticsList()) != 1 {
		t.Fatalf("result = %+v, want the single legacy row", result)
	}
	if got := result.GetAnalyticsList()[0].GetFileId(); got != "file-1" {
		t.Fatalf("file id = %q, want the legacy row %q", got, "file-1")
	}
}

func TestFetchAnalyticsKeepsDatabaseErrors(t *testing.T) {
	ds, gdb := newEmptyListTestDb(t, "room_artifacts", "room_analytics")
	m := newEmptyListAnalyticsModel(ds)
	closeTestDb(t, gdb)

	if _, err := m.FetchAnalytics(&plugnmeet.FetchAnalyticsReq{}); err == nil {
		t.Fatal("err = nil, want the database error")
	}
}

// TestFetchAnalyticsKeepsLegacyDatabaseErrors proves that a failure of the
// legacy table query still surfaces when the artifact query succeeded.
func TestFetchAnalyticsKeepsLegacyDatabaseErrors(t *testing.T) {
	ds, _ := newEmptyListTestDb(t, "room_artifacts")
	m := newEmptyListAnalyticsModel(ds)

	if _, err := m.FetchAnalytics(&plugnmeet.FetchAnalyticsReq{}); err == nil {
		t.Fatal("err = nil, want the missing legacy table error")
	}
}
