package models

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/sirupsen/logrus"
)

const testNotepadImage = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAAEUlEQVR4nAAEAPv/Av8AAAMAAwkBAvk/Y+MAAAAASUVORK5CYII="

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

const testNotepadWebPBase64 = "UklGRhwAAABXRUJQVlA4TA8AAAAvAUAAAAcQ/Y/+ByKi/wEA"

func notepadImageFragment(subtype string, data []byte) string {
	return fmt.Sprintf(`<img src="data:image/%s;base64,%s">`, subtype, base64.StdEncoding.EncodeToString(data))
}

func encodedNotepadImage(t *testing.T, format string, width, height int) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	var buf bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	default:
		t.Fatalf("unsupported test image format %q", format)
	}
	if err != nil {
		t.Fatalf("failed to encode %s test image: %v", format, err)
	}
	return buf.Bytes()
}

// pngIHDR is a PNG without pixel data: enough for DecodeConfig, never for Decode.
func pngIHDR(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], width)
	binary.BigEndian.PutUint32(ihdr[4:], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA

	_ = binary.Write(&buf, binary.BigEndian, uint32(len(ihdr)))
	buf.WriteString("IHDR")
	buf.Write(ihdr)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...)))
	return buf.Bytes()
}

// The converter must not be handed an unbounded amount of embedded image data.
func TestCheckNotepadImageBudgetBoundaries(t *testing.T) {
	pngFragment := notepadImageFragment("png", encodedNotepadImage(t, "png", 2, 2))

	if err := checkNotepadImageBudget(strings.Repeat(pngFragment, notepadExportMaxImageCount)); err != nil {
		t.Errorf("checkNotepadImageBudget() at the image count limit = %v, want nil", err)
	}
	if err := checkNotepadImageBudget(strings.Repeat(pngFragment, notepadExportMaxImageCount+1)); !errors.Is(err, errNotepadPayloadTooLarge) {
		t.Errorf("checkNotepadImageBudget() above the image count limit = %v, want errNotepadPayloadTooLarge", err)
	}

	oversizedPayload := ((notepadExportMaxImageBytes*4/3+16)/4 + 1) * 4
	oversized := fmt.Sprintf(`<img src="data:image/png;base64,%s">`, strings.Repeat("A", oversizedPayload))
	if err := checkNotepadImageBudget(oversized); !errors.Is(err, errNotepadPayloadTooLarge) {
		t.Errorf("checkNotepadImageBudget() above the size limit = %v, want errNotepadPayloadTooLarge", err)
	}
}

func TestCheckNotepadImageBudgetAcceptsSupportedFormats(t *testing.T) {
	tests := []struct {
		subtype string
		data    []byte
	}{
		{subtype: "png", data: encodedNotepadImage(t, "png", 2, 3)},
		{subtype: "jpeg", data: encodedNotepadImage(t, "jpeg", 2, 3)},
		{subtype: "gif", data: encodedNotepadImage(t, "gif", 2, 3)},
		{subtype: "webp", data: mustDecodeNotepadBase64(t, testNotepadWebPBase64)},
	}

	for _, tt := range tests {
		t.Run(tt.subtype, func(t *testing.T) {
			if err := checkNotepadImageBudget(notepadImageFragment(tt.subtype, tt.data)); err != nil {
				t.Errorf("checkNotepadImageBudget() for a valid %s image = %v, want nil", tt.subtype, err)
			}
		})
	}
}

func mustDecodeNotepadBase64(t *testing.T, payload string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatalf("failed to decode test base64: %v", err)
	}
	return data
}

func TestCheckNotepadImageBudgetRejectsInvalidImages(t *testing.T) {
	pngData := encodedNotepadImage(t, "png", 2, 2)

	tests := []struct {
		name     string
		fragment string
		wantErr  error
	}{
		{
			name:     "declared subtype does not match the data",
			fragment: notepadImageFragment("jpeg", pngData),
			wantErr:  errNotepadImageInvalid,
		},
		{
			name:     "malformed base64",
			fragment: `<img src="data:image/png;base64,A">`,
			wantErr:  errNotepadImageInvalid,
		},
		{
			name:     "truncated after a valid header",
			fragment: notepadImageFragment("png", pngIHDR(10, 10)),
			wantErr:  errNotepadImageInvalid,
		},
		{
			name:     "zero dimension",
			fragment: notepadImageFragment("png", pngIHDR(0, 10)),
			wantErr:  errNotepadImageInvalid,
		},
		{
			name:     "per image pixel limit",
			fragment: notepadImageFragment("png", pngIHDR(5001, 5000)),
			wantErr:  errNotepadPayloadTooLarge,
		},
		{
			name:     "total pixel limit is rejected before any full decode",
			fragment: strings.Repeat(notepadImageFragment("png", pngIHDR(4000, 4000)), 4),
			wantErr:  errNotepadPayloadTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkNotepadImageBudget(tt.fragment); !errors.Is(err, tt.wantErr) {
				t.Errorf("checkNotepadImageBudget() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestCheckNotepadExportOutputSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notepad.pdf")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := f.Truncate(notepadExportMaxOutputBytes); err != nil {
		t.Fatal(err)
	}
	if err := checkNotepadExportOutputSize(path); err != nil {
		t.Errorf("checkNotepadExportOutputSize() at the output limit = %v, want nil", err)
	}

	if err := f.Truncate(notepadExportMaxOutputBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := checkNotepadExportOutputSize(path); !errors.Is(err, config.ErrFileTooLarge) {
		t.Errorf("checkNotepadExportOutputSize() above the output limit = %v, want config.ErrFileTooLarge", err)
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

// A long client supplied name must not reach LibreOffice or the filesystem in a
// length that breaks the derived names. The cap applies to the base name only and
// keeps the string valid UTF-8.
func TestNotepadExportBaseNameLengthCap(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
	}{
		{name: "long ascii name", fileName: strings.Repeat("a", 500)},
		{name: "long multibyte name", fileName: strings.Repeat("界", 200)},
		{name: "long accented name", fileName: strings.Repeat("é", 250)},
		{name: "cap splits a rune", fileName: strings.Repeat("a", notepadExportMaxBaseNameBytes-1) + strings.Repeat("界", 50)},
		{name: "cap leaves a trailing hyphen", fileName: strings.Repeat("a", notepadExportMaxBaseNameBytes-1) + "-" + strings.Repeat("b", 10)},
		{name: "name at the cap is kept", fileName: strings.Repeat("a", notepadExportMaxBaseNameBytes)},
	}

	dir := t.TempDir()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := notepadExportBaseName(tt.fileName)
			if got == "" {
				t.Fatal("notepadExportBaseName() = empty, want a usable base name")
			}
			if len(got) > notepadExportMaxBaseNameBytes {
				t.Errorf("base name is %d bytes, want at most %d", len(got), notepadExportMaxBaseNameBytes)
			}
			if !utf8.ValidString(got) {
				t.Errorf("base name %q is not valid UTF-8", got)
			}
			if strings.HasSuffix(got, "-") || strings.HasSuffix(got, " ") || strings.HasSuffix(got, ".") {
				t.Errorf("base name %q ends with a separator", got)
			}

			for _, extension := range []string{"pdf", "docx"} {
				stored := notepadExportStoredName(got, extension)
				if len(stored) > 255 {
					t.Errorf("stored %s name is %d bytes, want at most 255", extension, len(stored))
				}
				// The real filesystem is the final judge of the length.
				path := filepath.Join(dir, stored)
				f, err := os.Create(path)
				if err != nil {
					t.Fatalf("creating the stored %s name failed: %v", extension, err)
				}
				if err := f.Close(); err != nil {
					t.Fatalf("closing the stored %s name failed: %v", extension, err)
				}
				if info, err := os.Stat(path); err != nil || info.Name() != stored {
					t.Fatalf("the stored %s name did not survive the filesystem: %v", extension, err)
				}
			}
		})
	}

	if got := notepadExportBaseName(strings.Repeat("a", notepadExportMaxBaseNameBytes)); len(got) != notepadExportMaxBaseNameBytes {
		t.Errorf("a name at the cap is %d bytes, want %d", len(got), notepadExportMaxBaseNameBytes)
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
		{
			name:    "malformed embedded image",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: `<img src="data:image/png;base64,A">`},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "embedded image subtype mismatch",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: notepadImageFragment("jpeg", encodedNotepadImage(t, "png", 2, 2))},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileInvalidRequest,
		},
		{
			name:    "embedded image above the pixel budget",
			req:     &plugnmeet.NotepadExportReq{Format: pdf, Html: notepadImageFragment("png", pngIHDR(5001, 5000))},
			roomId:  "room-1",
			roomSid: "room-sid-1",
			userId:  "user-1",
			wantErr: config.ErrFileTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, statusCode, err := m.ExportNotepad(context.Background(), tt.req, tt.roomId, tt.roomSid, tt.userId, nil)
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

// notepadNatsRecorder is the jetstream seam of the notepad export tests: it
// records the subjects an export publishes to and the room file keys it stores,
// so a test can prove where the chat message of an export went.
type notepadNatsRecorder struct {
	jetstream.JetStream
	mu        sync.Mutex
	subjects  []string
	roomFiles []string
}

func (r *notepadNatsRecorder) KeyValue(context.Context, string) (jetstream.KeyValue, error) {
	return notepadRoomFileStore{recorder: r}, nil
}

func (r *notepadNatsRecorder) CreateOrUpdateKeyValue(context.Context, jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	return notepadRoomFileStore{recorder: r}, nil
}

func (r *notepadNatsRecorder) Publish(_ context.Context, subject string, _ []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subjects = append(r.subjects, subject)

	return &jetstream.PubAck{}, nil
}

func (r *notepadNatsRecorder) publishedSubjects() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.subjects...)
}

func (r *notepadNatsRecorder) storedRoomFiles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.roomFiles...)
}

// notepadRoomFileStore keeps the keys an export registers as room file entries.
type notepadRoomFileStore struct {
	jetstream.KeyValue
	recorder *notepadNatsRecorder
}

func (s notepadRoomFileStore) Put(_ context.Context, key string, _ []byte) (uint64, error) {
	s.recorder.mu.Lock()
	defer s.recorder.mu.Unlock()
	s.recorder.roomFiles = append(s.recorder.roomFiles, key)

	return 1, nil
}

func newNotepadRecorderNatsService(t *testing.T) (*natsservice.NatsService, *notepadNatsRecorder) {
	t.Helper()

	recorder := &notepadNatsRecorder{}
	ttl := 2 * time.Hour
	natsService := natsservice.New(natsservice.Args{
		Ctx: memoryJetStreamContext(t),
		App: &config.AppConfig{NatsInfo: config.NatsInfo{
			DefaultTTL:     &ttl,
			RoomStreamName: "pnm-room-stream",
			Subjects: config.NatsSubjects{
				SystemPublic:  "pnm.system",
				SystemPrivate: "pnm.system.private",
			},
		}},
		Js:     recorder,
		Logger: logrus.New(),
	})

	return natsService, recorder
}

// A normal room announces an exported notepad room wide, a 1-on-1 AI agent session
// room only to the participant that requested it, and both register the file,
// while a conversion intermediate neither publishes nor registers.
func TestPublishNotepadExport(t *testing.T) {
	const (
		publicSubject  = "pnm.system.room-1.system"
		privateSubject = "pnm.system.private.room-1.user-1.system"
	)
	agentUserId := "user-1"

	tests := []struct {
		name         string
		publish      bool
		recipient    *string
		wantSubjects []string
		wantRoomFile bool
	}{
		{
			name:         "normal room publishes room wide",
			publish:      true,
			wantSubjects: []string{publicSubject},
			wantRoomFile: true,
		},
		{
			name:         "agent session room targets the requesting user",
			publish:      true,
			recipient:    &agentUserId,
			wantSubjects: []string{privateSubject},
			wantRoomFile: true,
		},
		{
			name:         "unpublished conversion",
			wantSubjects: nil,
			wantRoomFile: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			natsService, recorder := newNotepadRecorderNatsService(t)
			m := &FileModel{natsService: natsService, logger: logrus.New().WithField("model", "file")}
			meta := &plugnmeet.RoomUploadedFileMetadata{
				FileType: plugnmeet.RoomUploadedFileType_CHAT_FILE,
				FileId:   "file-1",
				FileName: "notes.pdf",
				FilePath: "room-sid-1/notes.pdf",
				MimeType: "application/pdf",
			}

			m.publishNotepadExport("room-1", meta, tt.publish, tt.recipient, m.logger)

			if got := recorder.publishedSubjects(); strings.Join(got, ",") != strings.Join(tt.wantSubjects, ",") {
				t.Errorf("published subjects = %v, want %v", got, tt.wantSubjects)
			}
			roomFileKeys := recorder.storedRoomFiles()
			if (len(roomFileKeys) > 0) != tt.wantRoomFile {
				t.Fatalf("stored room files = %v, want a registration: %v", roomFileKeys, tt.wantRoomFile)
			}
			if tt.wantRoomFile && roomFileKeys[0] != natsservice.FileKeyPrefix+meta.FileId {
				t.Errorf("stored room file key = %q, want %q", roomFileKeys[0], natsservice.FileKeyPrefix+meta.FileId)
			}
		})
	}
}

// The export entry point decides the publication: a normal room passes no
// recipient, an agent session room passes its participant, and both keep the file
// in the room files so the chat link resolves.
func TestExportNotepadPublishesToItsRecipient(t *testing.T) {
	if _, err := exec.LookPath("soffice"); err != nil {
		t.Skipf("soffice is required to export the notepad")
	}

	const publicSubject = "pnm.system.room-1.system"
	agentUserId := "user-1"

	tests := []struct {
		name         string
		recipient    *string
		wantSubjects []string
	}{
		{name: "normal room publishes room wide", wantSubjects: []string{publicSubject}},
		{
			name:         "agent session room targets the requesting user",
			recipient:    &agentUserId,
			wantSubjects: []string{"pnm.system.private.room-1.user-1.system"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			natsService, recorder := newNotepadRecorderNatsService(t)
			m := &FileModel{
				app:         &config.AppConfig{UploadFileSettings: config.UploadFileSettings{Path: t.TempDir()}},
				natsService: natsService,
				logger:      logrus.New().WithField("model", "file"),
			}
			req := &plugnmeet.NotepadExportReq{
				Format:   plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_PDF,
				Html:     `<h1>Agenda</h1><p>one</p>`,
				FileName: "notes",
			}

			res, statusCode, err := m.ExportNotepad(context.Background(), req, "room-1", "room-sid-1", "user-1", tt.recipient)
			if err != nil {
				t.Fatalf("ExportNotepad() error = %v, status code = %v", err, statusCode)
			}
			if !res.GetStatus() {
				t.Fatalf("ExportNotepad() status = false, want true")
			}

			if got := recorder.publishedSubjects(); strings.Join(got, ",") != strings.Join(tt.wantSubjects, ",") {
				t.Errorf("published subjects = %v, want %v", got, tt.wantSubjects)
			}
			roomFileKeys := recorder.storedRoomFiles()
			if len(roomFileKeys) != 1 || roomFileKeys[0] != natsservice.FileKeyPrefix+res.GetFileId() {
				t.Errorf("stored room files = %v, want %q", roomFileKeys, natsservice.FileKeyPrefix+res.GetFileId())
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
				SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: true},
				InsightsFeatures:      &plugnmeet.InsightsFeatures{},
			},
		}
	}
	agentRoom := func(mode plugnmeet.AIAgentSessionMode, allowed []string) *plugnmeet.RoomMetadata {
		return &plugnmeet.RoomMetadata{
			IsBreakoutRoom: true,
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: true},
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
			name:        "missing room features",
			meta:        &plugnmeet.RoomMetadata{},
			userId:      "admin-1",
			isPresenter: true,
			isAdmin:     true,
		},
		{
			name: "missing shared notepad feature",
			meta: &plugnmeet.RoomMetadata{
				RoomFeatures: &plugnmeet.RoomCreateFeatures{},
			},
			userId:      "admin-1",
			isPresenter: true,
			isAdmin:     true,
		},
		{
			name: "shared notepad disabled",
			meta: &plugnmeet.RoomMetadata{
				RoomFeatures: &plugnmeet.RoomCreateFeatures{
					SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: false},
				},
			},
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
// room, so a 1-on-1 AI agent session room and a workspace the AI agent controls
// both lose, whatever the exporter's role in the room is.
func TestCanHandoffNotepadToWhiteboard(t *testing.T) {
	meta := func(whiteboard bool) *plugnmeet.RoomMetadata {
		return &plugnmeet.RoomMetadata{
			RoomFeatures: &plugnmeet.RoomCreateFeatures{
				SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: true},
				WhiteboardFeatures:    &plugnmeet.WhiteboardFeatures{IsAllow: whiteboard},
			},
		}
	}
	agentSessionRoom := func() *plugnmeet.RoomMetadata {
		room := meta(true)
		room.IsBreakoutRoom = true
		room.RoomFeatures.InsightsFeatures = &plugnmeet.InsightsFeatures{
			AiAgentFeatures: &plugnmeet.InsightsAIAgentFeatures{IsAllow: true},
		}
		return room
	}

	tests := []struct {
		name                   string
		meta                   *plugnmeet.RoomMetadata
		exportAllowed          bool
		agentControlsWorkspace bool
		want                   bool
	}{
		{name: "admin presenter of a normal room", meta: meta(true), exportAllowed: true, want: true},
		{name: "whiteboard disabled", meta: meta(false), exportAllowed: true},
		{
			name: "whiteboard feature missing",
			meta: &plugnmeet.RoomMetadata{
				RoomFeatures: &plugnmeet.RoomCreateFeatures{
					SharedNotePadFeatures: &plugnmeet.SharedNotePadFeatures{IsAllow: true},
				},
			},
			exportAllowed: true,
		},
		{name: "room features missing", meta: &plugnmeet.RoomMetadata{}, exportAllowed: true},
		{name: "metadata missing", exportAllowed: true},
		{name: "admin only", meta: meta(true)},
		{name: "presenter only", meta: meta(true)},
		{name: "1-on-1 agent session room", meta: agentSessionRoom(), exportAllowed: true},
		{name: "normal room under agent control", meta: meta(true), exportAllowed: true, agentControlsWorkspace: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CanHandoffNotepadToWhiteboard(tt.meta, tt.exportAllowed, tt.agentControlsWorkspace)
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
	natsService, recorder := newNotepadRecorderNatsService(t)
	m := &FileModel{
		app:         &config.AppConfig{UploadFileSettings: config.UploadFileSettings{Path: uploadPath}},
		natsService: natsService,
		logger:      logrus.New().WithField("model", "file"),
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
	if subjects := recorder.publishedSubjects(); len(subjects) > 0 {
		t.Fatalf("the conversion published %v, want no chat message", subjects)
	}
	if keys := recorder.storedRoomFiles(); len(keys) > 0 {
		t.Fatalf("the conversion registered %v, want no room file", keys)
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
