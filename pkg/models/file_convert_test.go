package models

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/sirupsen/logrus"
)

func TestSanitizeRelativeFilePath(t *testing.T) {
	tests := []struct {
		name     string
		filePath string
		want     string
		wantErr  bool
	}{
		{
			name:     "room sid prefix",
			filePath: "room-sid-1/file.txt",
			want:     "room-sid-1/file.txt",
		},
		{
			name:     "third party prefix with room sid",
			filePath: "custom-prefix/room-sid-1/file.txt",
			want:     "custom-prefix/room-sid-1/file.txt",
		},
		{
			name:     "third party prefix without room sid",
			filePath: "custom-prefix/file.txt",
			want:     "custom-prefix/file.txt",
		},
		{
			name:     "path is normalized",
			filePath: "room-sid-1/./sub//file.txt",
			want:     "room-sid-1/sub/file.txt",
		},
		{
			name:     "parent traversal",
			filePath: "../../../../etc/passwd",
			wantErr:  true,
		},
		{
			name:     "traversal after prefix",
			filePath: "room-sid-1/../../etc/passwd",
			wantErr:  true,
		},
		{
			name:     "absolute path",
			filePath: "/etc/passwd",
			wantErr:  true,
		},
		{
			name:     "windows separator",
			filePath: `room-sid-1\..\..\etc\passwd`,
			wantErr:  true,
		},
		{
			name:     "temp upload dir",
			filePath: "room-sid-1/" + config.UploadFileTempDir + "/part1",
			wantErr:  true,
		},
		{
			name:     "single segment",
			filePath: "file.txt",
			wantErr:  true,
		},
		{
			name:     "current dir",
			filePath: ".",
			wantErr:  true,
		},
		{
			name:     "empty path",
			filePath: "",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sanitizeRelativeFilePath(tt.filePath)
			if tt.wantErr {
				assertInvalidFilePath(t, tt.filePath, got, err)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("cleanPath = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateLocalRoomFilePath(t *testing.T) {
	const roomSid = "room-sid-1"

	tests := []struct {
		name     string
		roomSid  string
		filePath string
		want     string
		wantErr  bool
	}{
		{
			name:     "valid path in room dir",
			roomSid:  roomSid,
			filePath: "room-sid-1/file.txt",
			want:     "room-sid-1/file.txt",
		},
		{
			name:     "valid path is normalized",
			roomSid:  roomSid,
			filePath: "room-sid-1/./sub//file.txt",
			want:     "room-sid-1/sub/file.txt",
		},
		{
			name:     "other room dir",
			roomSid:  roomSid,
			filePath: "other-room-sid/file.txt",
			wantErr:  true,
		},
		{
			name:     "sibling prefix dir",
			roomSid:  roomSid,
			filePath: "room-sid-1-evil/file.txt",
			wantErr:  true,
		},
		{
			name:     "third party prefix dir",
			roomSid:  roomSid,
			filePath: "custom-prefix/room-sid-1/file.txt",
			wantErr:  true,
		},
		{
			name:     "traversal after room dir",
			roomSid:  roomSid,
			filePath: "room-sid-1/../../etc/passwd",
			wantErr:  true,
		},
		{
			name:     "temp upload dir",
			roomSid:  roomSid,
			filePath: "room-sid-1/" + config.UploadFileTempDir + "/part1",
			wantErr:  true,
		},
		{
			name:     "file directly in upload root",
			roomSid:  roomSid,
			filePath: "file.txt",
			wantErr:  true,
		},
		{
			name:     "empty path",
			roomSid:  roomSid,
			filePath: "",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateLocalRoomFilePath(tt.roomSid, tt.filePath)
			if tt.wantErr {
				assertInvalidFilePath(t, tt.filePath, got, err)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("cleanPath = %q, want %q", got, tt.want)
			}
		})
	}
}

func assertInvalidFilePath(t *testing.T, filePath, got string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error for %q, got path %q", filePath, got)
	}
	if !errors.Is(err, config.ErrInvalidFilePath) {
		t.Fatalf("err = %v, want config.ErrInvalidFilePath", err)
	}
}

// newFailingDownloadHookConfig returns a one-shot download_hook that answers like a
// storage provider which does not have the file and records every call in callFile.
func newFailingDownloadHookConfig(t *testing.T, callFile string) *hooks.Config {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\ncat > /dev/null\necho called >> " + callFile + "\necho '{\"error\":\"file not found in remote storage\"}'\n"

	path := filepath.Join(dir, "download_hook.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &hooks.Config{DownloadHook: &hooks.HookScriptConfig{
		Scripts: []hooks.HookScript{{Script: path, IsOneShot: true}},
	}}
	if err := cfg.Initialize(context.Background(), hooks.InitOptions{
		RootWorkingDir: dir,
		DefaultTimeout: 10 * time.Second,
		Logger:         logrus.New(),
	}, hooks.Category{Name: hooks.HookNameDownload, Config: cfg.DownloadHook}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The intermediate notepad PDF of the whiteboard handoff is never uploaded, so a
// configured download hook cannot serve it. The local conversion variant must skip
// the hook, while the ordinary conversion still asks remote storage first.
func TestLocalWhiteboardConversionSkipsTheDownloadHook(t *testing.T) {
	for _, tool := range []string{"soffice", "mutool"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to convert the notepad into whiteboard pages", tool)
		}
	}

	uploadPath := t.TempDir()
	callFile := filepath.Join(t.TempDir(), "download-hook-calls.log")

	m := &FileModel{
		ctx: context.Background(),
		app: &config.AppConfig{
			UploadFileSettings: config.UploadFileSettings{
				Path:         uploadPath,
				AllowedTypes: []string{"pdf"},
			},
			Hooks: newFailingDownloadHookConfig(t, callFile),
		},
		natsService: newOfflineNatsService(),
		logger:      logrus.New().WithField("model", "file"),
	}

	req := &plugnmeet.NotepadExportReq{
		Html:     `<h1>Agenda</h1><p>one</p>`,
		FileName: "notes",
	}
	exported, statusCode, err := m.ExportNotepadForConversion(context.Background(), req, "room-1", "room-sid-1", "user-1")
	if err != nil {
		t.Fatalf("ExportNotepadForConversion() error = %v, status code = %v", err, statusCode)
	}

	requestedUserId := "user-1"
	res, err := m.ConvertLocalAndBroadcastWhiteboardFile(context.Background(), "room-1", "room-sid-1", exported.GetFilePath(), &requestedUserId, nil, m.logger)
	if err != nil {
		t.Fatalf("ConvertLocalAndBroadcastWhiteboardFile() error = %v", err)
	}
	if res.TotalPages < 1 {
		t.Fatalf("total pages = %d, want at least one", res.TotalPages)
	}
	if _, err := os.Stat(callFile); !os.IsNotExist(err) {
		t.Fatalf("the download hook ran for a file that only exists locally: %v", err)
	}

	// The same file through the ordinary conversion must still go through the hook.
	if _, err := m.ConvertAndBroadcastWhiteboardFile(context.Background(), "room-1", "room-sid-1", exported.GetFilePath(), &requestedUserId, nil, m.logger); err == nil {
		t.Fatal("ConvertAndBroadcastWhiteboardFile() must report the download hook failure")
	}
	if _, err := os.Stat(callFile); err != nil {
		t.Fatalf("the download hook was expected to run for the ordinary conversion: %v", err)
	}
}
