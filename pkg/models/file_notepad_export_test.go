package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/sirupsen/logrus"
)

const testNotepadImage = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8AAAwAB/wEB6g2RAAAAAElFTkSuQmCC"

// The fragment comes from the client, so the sanitizer decides what may reach
// the converter at all.
func TestSanitizeNotepadHTML(t *testing.T) {
	tests := []struct {
		name        string
		fragment    string
		wantKeep    []string
		wantDropped []string
		wantEmpty   bool
	}{
		{
			name:        "default notepad markup survives",
			fragment:    `<h1>Title</h1><p><strong>bold</strong> <em>italic</em> <u>under</u> <code>x</code></p><ul><li>one</li></ul><blockquote>q</blockquote><pre>code()</pre><hr>`,
			wantKeep:    []string{"<h1>Title</h1>", "<strong>bold</strong>", "<em>italic</em>", "<ul>", "<li>one</li>", "<blockquote>q</blockquote>", "<pre>code()</pre>", "<hr"},
			wantDropped: nil,
		},
		{
			name:        "tables and cell spans survive",
			fragment:    `<table><thead><tr><th colspan="2">h</th></tr></thead><tbody><tr><td>a</td><td>b</td></tr></tbody></table>`,
			wantKeep:    []string{"<table>", "<thead>", "<th colspan=\"2\">h</th>", "<td>a</td>"},
			wantDropped: nil,
		},
		{
			name:        "scripts and their content are dropped",
			fragment:    `<p>safe</p><script>alert("x")</script>`,
			wantKeep:    []string{"<p>safe</p>"},
			wantDropped: []string{"script", "alert"},
		},
		{
			name:        "iframes and remote targets are dropped",
			fragment:    `<iframe src="https://evil.example/frame"></iframe><p>safe</p>`,
			wantKeep:    []string{"<p>safe</p>"},
			wantDropped: []string{"iframe", "evil.example"},
		},
		{
			name:        "forms, inputs and buttons are dropped",
			fragment:    `<form action="https://evil.example/post"><input name="a" value="b"><button>go</button></form><p>safe</p>`,
			wantKeep:    []string{"<p>safe</p>"},
			wantDropped: []string{"form", "input", "button", "evil.example"},
		},
		{
			// the exact blocksToFullHTML() shape of a BlockNote checklist
			name:        "checklist items keep a printable marker",
			fragment:    `<ul><li><input type="checkbox" checked=""><p>done</p></li><li><input type="checkbox"><p>todo</p></li></ul>`,
			wantKeep:    []string{"<ul>", "☑ done", "☐ todo"},
			wantDropped: []string{"input", "checkbox"},
		},
		{
			name:        "checkbox outside a list item is dropped",
			fragment:    `<p>safe<input type="checkbox" checked=""></p>`,
			wantKeep:    []string{"<p>safe</p>"},
			wantDropped: []string{"input", "checkbox", "☑"},
		},
		{
			name:        "event handlers are dropped",
			fragment:    `<p onclick="alert(1)" onmouseover="alert(2)">safe</p>`,
			wantKeep:    []string{"<p>safe</p>"},
			wantDropped: []string{"onclick", "onmouseover", "alert"},
		},
		{
			name:        "javascript and relative links are dropped but the text stays",
			fragment:    `<a href="javascript:alert(1)">a</a><a href="/relative">b</a><a href="data:image/png;base64,AAAA">d</a><a href="https://example.com/doc">c</a>`,
			wantKeep:    []string{"abd", `<a href="https://example.com/doc">c</a>`},
			wantDropped: []string{"javascript:", "/relative", "data:image"},
		},
		{
			name:        "embedded data images survive",
			fragment:    fmt.Sprintf(`<p><img src="%s" alt="shot"></p>`, testNotepadImage),
			wantKeep:    []string{testNotepadImage, `alt="shot"`},
			wantDropped: nil,
		},
		{
			name:        "remote, file and svg images are dropped",
			fragment:    `<img src="https://evil.example/a.png"><img src="file:///etc/passwd"><img src="data:image/svg+xml;base64,PHN2Zz48L3N2Zz4="><img srcset="https://evil.example/b.png 1x">`,
			wantDropped: []string{"evil.example", "/etc/passwd", "svg", "srcset"},
		},
		{
			name:        "text alignment and plain colors survive",
			fragment:    `<p style="text-align: center; color: rgb(230, 0, 0)">centered</p>`,
			wantKeep:    []string{"text-align: center", "color: rgb(230, 0, 0)"},
			wantDropped: nil,
		},
		{
			name:        "arbitrary css is dropped",
			fragment:    `<p style="text-align: center; position: fixed; background-image: url(https://evil.example/x.png)">x</p>`,
			wantKeep:    []string{"text-align: center"},
			wantDropped: []string{"position", "url(", "evil.example"},
		},
		{
			name:        "style blocks never leak into the document",
			fragment:    `<html><head><style>@import url(https://evil.example/x.css);</style></head><body><p>safe</p></body></html>`,
			wantKeep:    []string{"<p>safe</p>"},
			wantDropped: []string{"@import", "evil.example", "<style"},
		},
		{
			name:      "markup with no notepad content is empty",
			fragment:  `<script>alert(1)</script>`,
			wantEmpty: true,
		},
		{
			name:      "blank fragment is empty",
			fragment:  "  \n\t ",
			wantEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sanitizeNotepadHTML(tt.fragment)
			if err != nil {
				t.Fatalf("sanitizeNotepadHTML() error = %v", err)
			}
			if tt.wantEmpty {
				if got != "" {
					t.Fatalf("sanitizeNotepadHTML() = %q, want an empty fragment", got)
				}
				return
			}
			for _, keep := range tt.wantKeep {
				if !strings.Contains(got, keep) {
					t.Errorf("sanitized fragment lost %q:\n%s", keep, got)
				}
			}
			for _, drop := range tt.wantDropped {
				if strings.Contains(strings.ToLower(got), strings.ToLower(drop)) {
					t.Errorf("sanitized fragment kept %q:\n%s", drop, got)
				}
			}
		})
	}
}

// The converter must not be handed an unbounded amount of embedded image data.
func TestCheckNotepadImageBudget(t *testing.T) {
	image := func(n int) string {
		return fmt.Sprintf(`<img src="%s">`, testNotepadImage)
	}
	fragment := func(count int) string {
		return strings.Repeat(image(count), count)
	}

	if err := checkNotepadImageBudget(fragment(notepadExportMaxImageCount)); err != nil {
		t.Errorf("checkNotepadImageBudget() at the image count limit = %v, want nil", err)
	}
	if err := checkNotepadImageBudget(fragment(notepadExportMaxImageCount + 1)); !errors.Is(err, errNotepadPayloadTooLarge) {
		t.Errorf("checkNotepadImageBudget() above the image count limit = %v, want errNotepadPayloadTooLarge", err)
	}

	oversized := fmt.Sprintf(`<img src="data:image/png;base64,%s">`, strings.Repeat("A", notepadExportMaxImageBytes*4/3+16))
	if err := checkNotepadImageBudget(oversized); !errors.Is(err, errNotepadPayloadTooLarge) {
		t.Errorf("checkNotepadImageBudget() above the size limit = %v, want errNotepadPayloadTooLarge", err)
	}
}

func TestNotepadExportBaseName(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		want     string
	}{
		{name: "plain name keeps its words", fileName: "Class notes", want: "Class notes"},
		{name: "extension is dropped", fileName: "notes.pdf", want: "notes"},
		{name: "parent traversal is stripped", fileName: "../../etc/passwd", want: "passwd"},
		{name: "backslashes never form a path", fileName: `..\..\windows\system32`, want: "_"},
		{name: "flag like prefix is trimmed", fileName: "--convert-to=evil", want: "convert-to=evil"},
		{name: "empty name falls back to a uuid", fileName: "  ", want: ""},
		{name: "only dots fall back to a uuid", fileName: "...", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := notepadExportBaseName(tt.fileName)
			if tt.want == "" {
				// the fallback must be a plain uuid, never an empty name
				if len(got) != 36 || strings.ContainsAny(got, `/\.`) {
					t.Fatalf("notepadExportBaseName(%q) = %q, want a uuid fallback", tt.fileName, got)
				}
				return
			}
			if got != tt.want {
				t.Errorf("notepadExportBaseName(%q) = %q, want %q", tt.fileName, got, tt.want)
			}
		})
	}
}

// Two exports of the same notepad must never share a stored file, otherwise the
// later one would replace the download target of an older chat message.
func TestNotepadExportStoredName(t *testing.T) {
	first := notepadExportStoredName("Class notes", "pdf")
	second := notepadExportStoredName("Class notes", "pdf")

	if first == second {
		t.Fatalf("notepadExportStoredName() returned %q twice, want unique names", first)
	}
	for _, name := range []string{first, second} {
		if !strings.HasPrefix(name, "Class notes-") || !strings.HasSuffix(name, ".pdf") {
			t.Errorf("notepadExportStoredName() = %q, want the base name plus extension", name)
		}
		if strings.ContainsAny(name, `/\`) {
			t.Errorf("notepadExportStoredName() = %q, want a plain file name", name)
		}
	}
}

func TestNotepadExportTarget(t *testing.T) {
	tests := []struct {
		format        plugnmeet.NotepadExportFormat
		wantExtension string
		wantVariant   string
		wantOK        bool
	}{
		{format: plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_PDF, wantExtension: "pdf", wantVariant: "pdf:writer_web_pdf_Export", wantOK: true},
		{format: plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_DOCX, wantExtension: "docx", wantVariant: "docx:MS Word 2007 XML", wantOK: true},
		{format: plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_UNKNOWN},
	}

	for _, tt := range tests {
		t.Run(tt.format.String(), func(t *testing.T) {
			extension, variant, ok := notepadExportTarget(tt.format)
			if ok != tt.wantOK || extension != tt.wantExtension || variant != tt.wantVariant {
				t.Errorf("notepadExportTarget(%s) = (%q, %q, %v), want (%q, %q, %v)",
					tt.format, extension, variant, ok, tt.wantExtension, tt.wantVariant, tt.wantOK)
			}
		})
	}
}

// The server owns the page layout, so the wrapper must carry it whatever the
// client sent.
func TestBuildNotepadDocument(t *testing.T) {
	doc := buildNotepadDocument(`<p>hello</p>`)
	for _, want := range []string{"<!DOCTYPE html>", "@page { size: A4 portrait; margin: 18mm 16mm; }", "<p>hello</p>", "</body>"} {
		if !strings.Contains(doc, want) {
			t.Errorf("buildNotepadDocument() lost %q", want)
		}
	}
}

func TestExportNotepadRejectsInvalidRequests(t *testing.T) {
	m := &FileModel{logger: logrus.New().WithField("model", "file")}
	pdf := plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_PDF

	tests := []struct {
		name    string
		req     *plugnmeet.NotepadExportReq
		roomId  string
		roomSid string
		userId  string
		wantErr error
	}{
		{
			name:    "missing room identity",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: "<p>x</p>"},
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "missing room sid",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: "<p>x</p>"},
			roomId:  "room-1",
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "missing user",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: "<p>x</p>"},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "unknown format",
			req:     &plugnmeet.NotepadExportReq{Html: "<p>x</p>"},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "empty html",
			req:     &plugnmeet.NotepadExportReq{Format: pdf},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "blank html",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: " \n\t "},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "html above the payload limit",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: strings.Repeat("a", notepadExportMaxHTMLBytes+1)},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, statusCode, err := m.ExportNotepad(context.Background(), tt.req, tt.roomId, tt.roomSid, tt.userId, true)
			if res != nil {
				t.Fatalf("ExportNotepad() result = %v, want nil", res)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("ExportNotepad() error = %v, want %v", err, tt.wantErr)
			}
			if statusCode != plugnmeet.StatusCode_INVALID_PARAMETERS {
				t.Errorf("ExportNotepad() status code = %v, want %v", statusCode, plugnmeet.StatusCode_INVALID_PARAMETERS)
			}
		})
	}
}

// A normal room may only export for an admin who is also the current presenter;
// a 1-on-1 AI agent session room only for its human participant.
func TestCanExportNotepad(t *testing.T) {
	normalRoom := func() *plugnmeet.RoomMetadata {
		return &plugnmeet.RoomMetadata{
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				InsightsFeatures: &plugnmeet.InsightsFeatures{},
			},
		}
	}
	agentRoom := func(mode plugnmeet.AIAgentSessionMode, allowed []string) *plugnmeet.RoomMetadata {
		return &plugnmeet.RoomMetadata{
			IsBreakoutRoom: true,
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				InsightsFeatures: &plugnmeet.InsightsFeatures{
					AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{
						IsAllow:     true,
						SessionMode: mode,
						AutoSessionConfig: &plugnmeet.AIAgentAutoSessionConfig{
							AllowedParticipantIds: allowed,
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name        string
		meta        *plugnmeet.RoomMetadata
		userId      string
		isPresenter bool
		isAdmin     bool
		want        bool
	}{
		{
			name:        "admin presenter of a normal room",
			meta:        normalRoom(),
			userId:      "admin-1",
			isPresenter: true,
			isAdmin:     true,
			want:        true,
		},
		{
			name:    "admin without the presenter role",
			meta:    normalRoom(),
			userId:  "admin-1",
			isAdmin: true,
		},
		{
			name:        "presenter without the admin role",
			meta:        normalRoom(),
			userId:      "presenter-1",
			isPresenter: true,
		},
		{
			name:   "participant of a normal room",
			meta:   normalRoom(),
			userId: "user-1",
		},
		{
			name:        "missing user id",
			meta:        normalRoom(),
			isPresenter: true,
			isAdmin:     true,
		},
		{
			name:        "missing metadata",
			userId:      "admin-1",
			isPresenter: true,
			isAdmin:     true,
		},
		{
			name:        "internal identity never qualifies",
			meta:        normalRoom(),
			userId:      "pnm_agent-ai_agent-1",
			isPresenter: true,
			isAdmin:     true,
		},
		{
			name:        "named participant of a 1-on-1 session room",
			meta:        agentRoom(plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"learner-1"}),
			userId:      "learner-1",
			isPresenter: true,
			want:        true,
		},
		{
			name:    "observing admin of a 1-on-1 session room",
			meta:    agentRoom(plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"learner-1"}),
			userId:  "admin-1",
			isAdmin: true,
		},
		{
			name:        "internal identity of a 1-on-1 session room",
			meta:        agentRoom(plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_CONTROLLED_USERS, []string{"pnm_agent-ai_agent-1"}),
			userId:      "pnm_agent-ai_agent-1",
			isPresenter: true,
			isAdmin:     true,
		},
		{
			name:   "participant of an open per-user session room",
			meta:   agentRoom(plugnmeet.AIAgentSessionMode_AI_AGENT_SESSION_MODE_OPEN_PER_USER, nil),
			userId: "learner-1",
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanExportNotepad(tt.meta, tt.userId, tt.isPresenter, tt.isAdmin); got != tt.want {
				t.Errorf("CanExportNotepad() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The handoff is stricter than an export: it needs the export gate of a normal
// room, so an agent session room and a workspace the AI agent controls both lose.
func TestCanHandoffNotepadToWhiteboard(t *testing.T) {
	tests := []struct {
		name                   string
		exportAllowed          bool
		publicChat             bool
		agentControlsWorkspace bool
		want                   bool
	}{
		{name: "admin presenter of a normal room", exportAllowed: true, publicChat: true, want: true},
		{name: "admin only", publicChat: true},
		{name: "presenter only", publicChat: true},
		{name: "1-on-1 agent session room", exportAllowed: true},
		{name: "normal room under agent control", exportAllowed: true, publicChat: true, agentControlsWorkspace: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CanHandoffNotepadToWhiteboard(tt.exportAllowed, tt.publicChat, tt.agentControlsWorkspace)
			if got != tt.want {
				t.Errorf("CanHandoffNotepadToWhiteboard() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The handoff hands the exported PDF straight to the whiteboard PDF page
// pipeline, so both halves must fit together: the file stays on the local upload
// path and mutool can count and draw its pages.
func TestExportNotepadForConversionFeedsWhiteboardPipeline(t *testing.T) {
	for _, tool := range []string{"soffice", "mutool"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to convert the notepad into whiteboard pages", tool)
		}
	}

	uploadPath := t.TempDir()
	m := &FileModel{
		app:    &config.AppConfig{UploadFileSettings: config.UploadFileSettings{Path: uploadPath}},
		logger: logrus.New().WithField("model", "file"),
	}

	req := &plugnmeet.NotepadExportReq{
		// a whiteboard page is always rendered from a PDF
		Format:   plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_DOCX,
		Html:     `<h1>Agenda</h1><p>one</p><ul><li>two</li></ul><table><tr><td>a</td><td>b</td></tr></table>`,
		FileName: "notes",
	}
	res, statusCode, err := m.ExportNotepadForConversion(context.Background(), req, "room-1", "room-sid-1", "user-1")
	if err != nil {
		t.Fatalf("ExportNotepadForConversion() error = %v, status code = %v", err, statusCode)
	}
	if res.GetFileExtension() != "pdf" {
		t.Fatalf("file extension = %q, want pdf", res.GetFileExtension())
	}
	if !strings.HasPrefix(res.GetFilePath(), "room-sid-1") {
		t.Fatalf("file path = %q, want it below the room sid", res.GetFilePath())
	}

	// The intermediate file must stay local: nothing may upload or announce it.
	pdfPath := filepath.Join(uploadPath, res.GetFilePath())
	if _, err := os.Stat(pdfPath); err != nil {
		t.Fatalf("the exported notepad pdf is not on the local upload path: %v", err)
	}

	log := m.logger
	totalPages, err := getPDFPageCount(context.Background(), pdfPath, log)
	if err != nil {
		t.Fatalf("getPDFPageCount() error = %v", err)
	}
	if totalPages < 1 {
		t.Fatalf("total pages = %d, want at least one", totalPages)
	}

	outputDir := t.TempDir()
	if err := convertPDFToImages(context.Background(), pdfPath, outputDir, "room-1", totalPages, log); err != nil {
		t.Fatalf("convertPDFToImages() error = %v", err)
	}
	pages, err := countPages(outputDir)
	if err != nil {
		t.Fatalf("countPages() error = %v", err)
	}
	if pages != totalPages {
		t.Fatalf("counted pages = %d, want %d", pages, totalPages)
	}
	if err := writePageMetaFiles(outputDir, pages, log); err != nil {
		t.Fatalf("writePageMetaFiles() error = %v", err)
	}

	metaBytes, err := os.ReadFile(filepath.Join(outputDir, "page_1_meta.json"))
	if err != nil {
		t.Fatalf("failed to read the page meta: %v", err)
	}
	var meta whiteboardPageMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		t.Fatalf("failed to decode the page meta: %v", err)
	}
	if meta.Page != 1 || meta.Orientation != pageOrientationPortrait || meta.Width < 1 || meta.Height < 1 {
		t.Errorf("page meta = %+v, want a portrait page 1 with dimensions", meta)
	}
}
