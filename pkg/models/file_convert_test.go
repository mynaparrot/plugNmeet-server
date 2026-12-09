package models

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

// Only the notepad handoff limits the page count; the ordinary whiteboard file
// conversion keeps its existing unlimited behavior.
func TestWhiteboardConvertPageLimit(t *testing.T) {
	tests := []struct {
		name    string
		opts    whiteboardConvertOptions
		pages   int
		wantErr error
	}{
		{name: "ordinary conversion is unlimited", opts: whiteboardConvertOptions{}, pages: 100_000},
		{name: "handoff at the page limit", opts: whiteboardConvertOptions{maxPDFPages: notepadHandoffMaxPDFPages}, pages: 100},
		{name: "handoff above the page limit", opts: whiteboardConvertOptions{maxPDFPages: notepadHandoffMaxPDFPages}, pages: 101, wantErr: config.ErrFileTooLarge},
		{name: "zero page limit is unlimited", opts: whiteboardConvertOptions{maxPDFPages: 0}, pages: 101},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.opts.validatePageCount(tt.pages); !errors.Is(err, tt.wantErr) {
				t.Errorf("validatePageCount(%d) = %v, want %v", tt.pages, err, tt.wantErr)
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
	// The conversion owns the intermediate: the caller never sees a result while
	// the exported notepad PDF is still there.
	if _, err := os.Stat(uploadedPath(uploadPath, exported.GetFilePath())); !os.IsNotExist(err) {
		t.Fatalf("the local intermediate was not removed after the conversion: %v", err)
	}

	// The local handoff removed the intermediate, so the ordinary conversion below
	// needs a fresh export of the same notepad.
	exported, statusCode, err = m.ExportNotepadForConversion(context.Background(), req, "room-1", "room-sid-1", "user-1")
	if err != nil {
		t.Fatalf("ExportNotepadForConversion() error = %v, status code = %v", err, statusCode)
	}
	ordinarySource := uploadedPath(uploadPath, exported.GetFilePath())
	if _, err := os.Stat(ordinarySource); err != nil {
		t.Fatalf("the fresh export must exist before the ordinary conversion: %v", err)
	}

	// The same file through the ordinary conversion must still go through the hook.
	if _, err := m.ConvertAndBroadcastWhiteboardFile(context.Background(), "room-1", "room-sid-1", exported.GetFilePath(), &requestedUserId, nil, m.logger); err == nil {
		t.Fatal("ConvertAndBroadcastWhiteboardFile() must report the download hook failure")
	}
	if _, err := os.Stat(callFile); err != nil {
		t.Fatalf("the download hook was expected to run for the ordinary conversion: %v", err)
	}
	// An ordinary conversion never deletes the file it converts.
	if _, err := os.Stat(ordinarySource); err != nil {
		t.Fatalf("the ordinary conversion removed its source: %v", err)
	}
}

// uploadedPath is the on disk path of a relative upload path of a room.
func uploadedPath(uploadPath, relativePath string) string {
	return filepath.Join(uploadPath, filepath.FromSlash(relativePath))
}

// The merged whiteboard PDF is announced in the chat to the user that requested it
// only, and registered like any other room file.
func TestMergeWhiteboardPdfExportAnnouncesToTheRequester(t *testing.T) {
	if _, err := exec.LookPath("img2pdf"); err != nil {
		t.Skipf("img2pdf is required to merge whiteboard PDF export slices")
	}

	// the room event recorder of the notepad export tests serves here too
	natsService, recorder := newNotepadRecorderNatsService(t)
	m := &FileModel{
		ctx:         context.Background(),
		app:         &config.AppConfig{UploadFileSettings: config.UploadFileSettings{Path: t.TempDir()}},
		natsService: natsService,
		logger:      logrus.New().WithField("model", "file"),
	}

	const (
		roomId   = "room-1"
		roomSid  = "room-sid-1"
		exportId = "export-pdf-file-1"
	)
	slicesDir := m.getWhiteboardPdfExportSlicesDir(roomSid, exportId)
	if err := os.MkdirAll(slicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	var page bytes.Buffer
	if err := png.Encode(&page, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slicesDir, "1_1.png"), page.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}

	req := &plugnmeet.UploadedFileMergeReq{
		RoomId:              roomId,
		RoomSid:             roomSid,
		ResumableIdentifier: exportId,
		ResumableFilename:   "whiteboard",
	}
	if _, statusCode, err := m.MergeWhiteboardPdfExport(req, "user-1"); err != nil {
		t.Fatalf("MergeWhiteboardPdfExport() error = %v, status code = %v", err, statusCode)
	}

	const requesterSubject = "pnm.system.private.room-1.user-1.system"
	if got := recorder.publishedSubjects(); strings.Join(got, ",") != requesterSubject {
		t.Errorf("published subjects = %v, want [%s]", got, requesterSubject)
	}
	if keys := recorder.storedRoomFiles(); len(keys) != 1 {
		t.Errorf("stored room files = %v, want one registration", keys)
	}
}

// The cleanup belongs to the conversion, not to the successful path only: a
// conversion that fails after the wrapper resolved the intermediate still removes it.
func TestLocalWhiteboardConversionRemovesIntermediateOnError(t *testing.T) {
	uploadPath := t.TempDir()
	roomDir := filepath.Join(uploadPath, "room-sid-1")
	if err := os.MkdirAll(roomDir, 0755); err != nil {
		t.Fatal(err)
	}

	// A source whose type the conversion rejects right after the path and mime
	// detection, so no converter binary is involved.
	sourcePath := filepath.Join(roomDir, "notes-0f1e2d3c.pdf")
	if err := os.WriteFile(sourcePath, []byte("<html><body>not a pdf</body></html>"), 0644); err != nil {
		t.Fatal(err)
	}

	m := &FileModel{
		ctx: context.Background(),
		app: &config.AppConfig{
			UploadFileSettings: config.UploadFileSettings{
				Path:         uploadPath,
				AllowedTypes: []string{"pdf"},
			},
		},
		natsService: newOfflineNatsService(),
		logger:      logrus.New().WithField("model", "file"),
	}

	requestedUserId := "user-1"
	_, err := m.ConvertLocalAndBroadcastWhiteboardFile(context.Background(), "room-1", "room-sid-1", "room-sid-1/notes-0f1e2d3c.pdf", &requestedUserId, nil, m.logger)
	if !errors.Is(err, config.ErrFileTypeNotAllowed) {
		t.Fatalf("ConvertLocalAndBroadcastWhiteboardFile() error = %v, want config.ErrFileTypeNotAllowed", err)
	}
	if _, err := os.Stat(sourcePath); !os.IsNotExist(err) {
		t.Fatalf("the intermediate was not removed after the failed conversion: %v", err)
	}
}

// A path outside the upload directory of the room is not owned by the conversion,
// so nothing is ever deleted there.
func TestLocalWhiteboardConversionKeepsForeignPaths(t *testing.T) {
	uploadPath := t.TempDir()
	foreignDir := t.TempDir()
	foreignPath := filepath.Join(foreignDir, "kept.pdf")
	if err := os.WriteFile(foreignPath, []byte("kept"), 0644); err != nil {
		t.Fatal(err)
	}

	m := &FileModel{
		ctx: context.Background(),
		app: &config.AppConfig{
			UploadFileSettings: config.UploadFileSettings{
				Path:         uploadPath,
				AllowedTypes: []string{"pdf"},
			},
		},
		natsService: newOfflineNatsService(),
		logger:      logrus.New().WithField("model", "file"),
	}

	requestedUserId := "user-1"
	// The room sid of the request does not match the leading segment, so the
	// wrapper rejects the path and never claims it for cleanup.
	if _, err := m.ConvertLocalAndBroadcastWhiteboardFile(context.Background(), "room-1", "room-sid-1", "other-room/kept.pdf", &requestedUserId, nil, m.logger); !errors.Is(err, config.ErrInvalidFilePath) {
		t.Fatalf("ConvertLocalAndBroadcastWhiteboardFile() error = %v, want config.ErrInvalidFilePath", err)
	}
	if _, err := os.Stat(foreignPath); err != nil {
		t.Fatalf("a file outside the room upload directory was touched: %v", err)
	}
}

// TestExecuteCommandKillsTheProcessTree checks the cancellation contract of a
// conversion subprocess: the context deadline has to end the wait AND take the
// children of the direct child down with it.
func TestExecuteCommandKillsTheProcessTree(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to spawn a child process")
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// The shell starts a long lived child in its own process group, records the
	// pid and then blocks, so only a process group kill reaches the child.
	script := "sleep 300 & echo $! > " + pidFile + "; wait"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- executeCommand(ctx, logrus.New().WithField("test", "process-group"), "sh", "-c", script)
	}()

	childPid := waitForTestChildPid(t, pidFile)
	// A failed assertion below must still not leak the sleep process.
	t.Cleanup(func() { _ = syscall.Kill(childPid, syscall.SIGKILL) })

	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("executeCommand() did not return after the context deadline")
	}

	if err == nil {
		t.Fatal("executeCommand() = nil, want a timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("executeCommand() error = %v, want a timeout error", err)
	}

	assertTestProcessGone(t, childPid)
}

// TestNewCommandContextCancelsTheProcessGroup pins the parts of the cancellation
// setup itself: the process group, the bounded pipe wait and the process-done
// errors the exec package expects.
func TestNewCommandContextCancelsTheProcessGroup(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to run the test command")
	}

	cmd := newCommandContext(context.Background(), "sh", "-c", "exit 0")
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatal("newCommandContext() did not put the command into its own process group")
	}
	if cmd.WaitDelay != 5*time.Second {
		t.Errorf("WaitDelay = %s, want %s", cmd.WaitDelay, 5*time.Second)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("Cancel() before the command started = %v, want os.ErrProcessDone", err)
	}

	cmd = newCommandContext(context.Background(), "sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatalf("running the test command failed: %v", err)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("Cancel() after the process exited = %v, want os.ErrProcessDone", err)
	}
}

// waitForTestChildPid waits until the test command reported the pid of the child
// it spawned, so the test never races the shell startup.
func waitForTestChildPid(t *testing.T, pidFile string) int {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the test command never wrote its child pid into %s", pidFile)
	return 0
}

// assertTestProcessGone polls until the pid is gone. A zombie counts as dead,
// because it no longer runs but may stay visible until it is reaped.
func assertTestProcessGone(t *testing.T, pid int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !testProcessRunning(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child process %d survived the cancellation", pid)
}

// testProcessRunning reports whether pid is still a live process.
func testProcessRunning(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The state follows the parenthesized command name, which may itself contain
	// spaces or parentheses.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 || end+2 >= len(data) {
		return false
	}
	switch data[end+2] {
	case 'Z', 'X', 'x':
		return false
	}
	return true
}
