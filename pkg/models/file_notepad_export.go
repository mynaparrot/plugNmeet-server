package models

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/microcosm-cc/bluemonday"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	"github.com/sirupsen/logrus"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// NotepadExportTimeout bounds a single notepad export conversion.
	NotepadExportTimeout = 90 * time.Second

	// notepadExportMaxHTMLBytes bounds the fragment a client may send; pasted
	// images arrive as data URIs, so it is mostly base64 payload.
	notepadExportMaxHTMLBytes = 4 << 20
	// notepadExportMaxImageBytes bounds the decoded size of all embedded images.
	notepadExportMaxImageBytes = 8 << 20
	notepadExportMaxImageCount = 20
	// notepadExportMaxImagePixels and notepadExportMaxTotalImagePixels bound the
	// decoded pixel data before any image is fully decoded.
	notepadExportMaxImagePixels      uint64 = 25_000_000
	notepadExportMaxTotalImagePixels uint64 = 50_000_000
	// notepadExportMaxOutputBytes bounds the converted file that is stored.
	notepadExportMaxOutputBytes = 50 << 20
	// notepadExportMaxConcurrent bounds parallel notepad export pipelines per
	// instance.
	notepadExportMaxConcurrent = 2
	// notepadExportMaxBaseNameBytes bounds the base name of an export, so every
	// name derived from it stays inside the 255 byte file name limit:
	// 240 + '-' + 8 (unique suffix) + '.' + "docx" = 254 bytes.
	notepadExportMaxBaseNameBytes = 240
)

// notepadExportSlots is the process wide export budget: a request holds a slot
// for the whole expensive pipeline - the full image decode of the embedded
// images and the soffice process - so exports wait for a free slot instead of
// piling up.
var notepadExportSlots = make(chan struct{}, notepadExportMaxConcurrent)

// errNotepadPayloadTooLarge reports that the embedded images of a fragment
// exceed the conversion budget.
var errNotepadPayloadTooLarge = errors.New("notepad export payload too large")

// errNotepadImageInvalid reports that an embedded image is malformed or does not
// match its declared data URI subtype.
var errNotepadImageInvalid = errors.New("notepad export image is invalid")

var (
	notepadPolicyOnce sync.Once
	notepadPolicy     *bluemonday.Policy

	// notepadDataImageSrc is what may stay in an img src: a safely embedded data
	// image. Any other value is dropped, so the server never fetches a resource.
	notepadDataImageSrc = regexp.MustCompile(`^data:image/(?:png|jpeg|gif|webp);base64,[A-Za-z0-9+/=]+$`)
	// notepadHttpLink is what may stay in an a href.
	notepadHttpLink = regexp.MustCompile(`^https?://[^\s]+$`)
	// notepadDataImagePattern finds the declared subtype and payload of the
	// embedded images of a sanitized fragment.
	notepadDataImagePattern = regexp.MustCompile(`data:image/(png|jpeg|gif|webp);base64,([A-Za-z0-9+/=]+)`)
	// notepadSafeColor allows plain colors only, never url() or expressions.
	notepadSafeColor = regexp.MustCompile(`(?i)^(#([0-9a-f]{3}|[0-9a-f]{6})|rgba?\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}\s*(,\s*(0|1|0?\.\d+)\s*)?\))$`)
)

// CanExportNotepad reports whether userId may export the shared notepad of a
// room. A normal room needs an admin who is also the current presenter. A
// 1-on-1 AI agent session room has the agent as presenter, so only its human
// participant may export there.
func CanExportNotepad(meta *plugnmeet.RoomMetadata, userId string, isPresenter, isAdmin bool) bool {
	if userId == "" || meta == nil || config.IsUserIdInternal(userId) {
		return false
	}
	if !meta.GetRoomFeatures().GetSharedNotePadFeatures().GetIsAllow() {
		return false
	}
	if insightsservice.IsOneOnOneAIAgentRoom(meta) {
		return IsAgenticWorkspaceExportParticipant(meta, userId)
	}
	return isPresenter && isAdmin
}

// CanHandoffNotepadToWhiteboard reports whether the shared notepad of a room may
// be turned into whiteboard pages instead of a chat file: the ordinary notepad
// export gate of a normal room, where publicChat is true and the exporter is an
// admin who is also the current presenter, while no AI agent owns the workspace.
// The room must also allow the whiteboard.
func CanHandoffNotepadToWhiteboard(meta *plugnmeet.RoomMetadata, exportAllowed, publicChat, agentControlsWorkspace bool) bool {
	if !meta.GetRoomFeatures().GetWhiteboardFeatures().GetIsAllow() {
		return false
	}
	return exportAllowed && publicChat && !agentControlsWorkspace
}

// ExportNotepad sanitizes the notepad HTML fragment of a client and converts it
// into a PDF or DOCX room file. With publicChat the file is registered as a room
// file and announced in the public chat, which is what a normal room does; a
// 1-on-1 AI agent session room passes false and only answers the requester, who
// then downloads the file directly from the response.
func (m *FileModel) ExportNotepad(ctx context.Context, req *plugnmeet.NotepadExportReq, roomId, roomSid, requestedUserId string, publicChat bool) (*plugnmeet.UploadedFileRes, plugnmeet.StatusCode, error) {
	return m.exportNotepad(ctx, req, roomId, roomSid, requestedUserId, publicChat, true)
}

// ExportNotepadForConversion renders the notepad of a client into a PDF that
// stays on the local upload path: nothing is registered as a room file, put into
// the public chat or uploaded by a storage hook, so the caller can convert the
// very same file further while this request runs. A whiteboard page is always
// rendered from a PDF, so the requested format is ignored.
func (m *FileModel) ExportNotepadForConversion(ctx context.Context, req *plugnmeet.NotepadExportReq, roomId, roomSid, requestedUserId string) (*plugnmeet.UploadedFileRes, plugnmeet.StatusCode, error) {
	if req != nil {
		req.Format = plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_PDF
	}
	return m.exportNotepad(ctx, req, roomId, roomSid, requestedUserId, false, false)
}

// exportNotepad renders the requested notepad format. runUploadHook keeps the
// local copy only when the caller converts the file further itself, because the
// upload hook moves the file to remote storage and drops the local one.
func (m *FileModel) exportNotepad(ctx context.Context, req *plugnmeet.NotepadExportReq, roomId, roomSid, requestedUserId string, publicChat, runUploadHook bool) (*plugnmeet.UploadedFileRes, plugnmeet.StatusCode, error) {
	log := m.logger.WithFields(logrus.Fields{
		"roomId":  roomId,
		"roomSid": roomSid,
		"userId":  requestedUserId,
		"method":  "ExportNotepad",
	})

	if roomId == "" || roomSid == "" || requestedUserId == "" {
		return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileInvalidRequest
	}

	extension, sofficeVariant, ok := notepadExportTarget(req.GetFormat())
	if !ok {
		log.WithField("format", req.GetFormat().String()).Warnln("unsupported notepad export format")
		return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileInvalidRequest
	}

	getHtml := req.GetHtml()
	if getHtml == "" || strings.TrimSpace(getHtml) == "" {
		return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileInvalidRequest
	}
	if len(getHtml) > notepadExportMaxHTMLBytes {
		log.WithField("htmlBytes", len(getHtml)).Warnln("notepad export payload is too large")
		return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileTooLarge
	}

	// The slot is taken before the fragment is sanitized, because validating the
	// embedded images decodes them completely. Holding it until the deferred
	// release covers sanitization, validation, conversion, storage and hooks.
	select {
	case notepadExportSlots <- struct{}{}:
		defer func() { <-notepadExportSlots }()
	case <-ctx.Done():
		log.Warnln("notepad export gave up waiting for a conversion slot")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}

	fragment, err := sanitizeNotepadHTML(getHtml)
	if err != nil {
		if errors.Is(err, errNotepadPayloadTooLarge) {
			log.Warnln("notepad export embedded images exceed the budget")
			return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileTooLarge
		}
		if errors.Is(err, errNotepadImageInvalid) {
			log.Warnln("notepad export contains an invalid embedded image")
			return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileInvalidRequest
		}
		log.WithError(err).Errorln("failed to sanitize notepad html")
		return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileInvalidRequest
	}
	if fragment == "" {
		log.Warnln("notepad export fragment is empty after sanitization")
		return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileInvalidRequest
	}

	// Every conversion gets its own workspace and LibreOffice user profile, so
	// parallel exports cannot collide and all artifacts can be dropped.
	workDir, err := os.MkdirTemp("", "pnm-notepad-export-")
	if err != nil {
		log.WithError(err).Errorln("failed to create notepad export workspace")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}
	defer func() {
		if rErr := os.RemoveAll(workDir); rErr != nil {
			log.WithError(rErr).Warnln("failed to remove notepad export workspace")
		}
	}()

	baseName := notepadExportBaseName(req.GetFileName())

	convertCtx, cancel := context.WithTimeout(ctx, NotepadExportTimeout)
	defer cancel()

	convertedPath, err := m.convertNotepadDocument(convertCtx, workDir, baseName, extension, sofficeVariant, buildNotepadDocument(fragment), log)
	if err != nil {
		log.WithError(err).Errorln("notepad export conversion failed")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}

	if err := checkNotepadExportOutputSize(convertedPath); err != nil {
		if errors.Is(err, config.ErrFileTooLarge) {
			log.WithField("maxBytes", notepadExportMaxOutputBytes).Warnln("notepad export output is too large")
			return nil, plugnmeet.StatusCode_INVALID_PARAMETERS, config.ErrFileTooLarge
		}
		log.WithError(err).Errorln("failed to inspect the converted notepad file")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}

	// The stored name is unique per export, so exporting the same notepad twice
	// never invalidates the download link an older chat message points at. The
	// friendly name stays in the metadata.
	fileName := baseName + "." + extension
	relativePath, err := helpers.SanitizeRelativeFilePath(filepath.Join(roomSid, notepadExportStoredName(baseName, extension)))
	if err != nil {
		log.WithError(err).Errorln("notepad export reached an invalid destination path")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}
	finalPath := filepath.Join(m.app.UploadFileSettings.Path, relativePath)
	if err := os.MkdirAll(filepath.Dir(finalPath), 0755); err != nil {
		log.WithError(err).Errorln("failed to create the notepad export destination")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}
	if err := copyFile(convertedPath, finalPath); err != nil {
		log.WithError(err).Errorln("failed to store the exported notepad file")
		return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUnexpected
	}

	// The upload hook conventions keep remote storage deployments working: the
	// local copy is what a hook uploads, exactly like other room files.
	if runUploadHook && m.app.Hooks.HasUploadHook() {
		uploadHookData := &hooks.UploadHookData{
			HookFileType: hooks.HookFileTypeRoomFile,
			RoomSid:      roomSid,
			RoomId:       roomId,
			InputPath:    finalPath,
		}
		res, err := m.app.Hooks.RunUploadHook(uploadHookData, log)
		if err != nil {
			log.WithError(err).Errorln("notepad export upload hook pipeline failed")
			return nil, plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, config.ErrFileUploadFailed
		}
		if res != nil && res.OutputPath != "" {
			relativePath = res.OutputPath
		}
	}

	fileId := uuid.NewString()
	mimeType := notepadExportMimeType(extension)

	meta := &plugnmeet.RoomUploadedFileMetadata{
		FileType:         plugnmeet.RoomUploadedFileType_CHAT_FILE,
		FileId:           fileId,
		FileName:         fileName,
		FilePath:         relativePath,
		MimeType:         mimeType,
		UploadedByUserId: requestedUserId,
	}
	if publicChat {
		if err := m.natsService.AddRoomFile(roomId, meta); err != nil {
			log.WithError(err).Errorln("failed to store notepad export metadata in NATS")
			// Don't return the error, as the file creation was successful.
		}
		if err := m.natsService.BroadcastSystemEventToRoom(plugnmeet.NatsMsgServerToClientEvents_SYSTEM_CHAT_MSG, roomId, meta, nil); err != nil {
			log.WithError(err).Errorln("failed to broadcast the notepad export chat message")
		}
	}

	log.WithFields(logrus.Fields{
		"fileName": fileName,
		"fileId":   fileId,
	}).Infoln("Successfully exported the shared notepad")

	return &plugnmeet.UploadedFileRes{
		Status:        true,
		Msg:           config.MsgSuccess,
		FileId:        fileId,
		FilePath:      relativePath,
		FileName:      fileName,
		FileExtension: extension,
		FileMimeType:  mimeType,
		FileType:      plugnmeet.RoomUploadedFileType_CHAT_FILE,
	}, plugnmeet.StatusCode_SUCCESS, nil
}

// convertNotepadDocument writes the document into workDir and converts it with the soffice filter of the requested format.
func (m *FileModel) convertNotepadDocument(ctx context.Context, workDir, baseName, extension, variant, document string, log *logrus.Entry) (string, error) {
	inputPath := filepath.Join(workDir, baseName+".html")
	if err := os.WriteFile(inputPath, []byte(document), 0600); err != nil {
		return "", err
	}

	// A dedicated user profile is what makes concurrent conversions possible;
	// LibreOffice refuses to share one between processes.
	profileDir := filepath.Join(workDir, "profile")
	err := executeCommand(ctx, log, "soffice",
		"-env:UserInstallation=file://"+filepath.ToSlash(profileDir),
		"--headless",
		"--invisible",
		"--nologo",
		"--nolockcheck",
		"--norestore",
		"--convert-to", variant,
		"--outdir", workDir,
		inputPath,
	)
	if err != nil {
		return "", err
	}

	outputPath := filepath.Join(workDir, baseName+"."+extension)
	if _, err := os.Stat(outputPath); err != nil {
		return "", fmt.Errorf("soffice did not produce %s: %w", extension, err)
	}
	return outputPath, nil
}

// notepadExportTarget maps the requested format to the output extension and the
// soffice conversion filter.
func notepadExportTarget(format plugnmeet.NotepadExportFormat) (extension, variant string, ok bool) {
	switch format {
	case plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_PDF:
		// An HTML document is imported as a Writer/Web document, which is what
		// the web filter expects.
		return "pdf", "pdf:writer_web_pdf_Export", true
	case plugnmeet.NotepadExportFormat_NOTEPAD_EXPORT_FORMAT_DOCX:
		return "docx", "docx:MS Word 2007 XML", true
	}
	return "", "", false
}

func notepadExportMimeType(extension string) string {
	if extension == "docx" {
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	}
	return "application/pdf"
}

// notepadExportBaseName turns the client supplied name into a safe file name
// without an extension; it never keeps a directory or a path segment. The name is
// also bounded here, before any LibreOffice input or output name is formed, so the
// unique stored name of an export stays inside the file name limit.
func notepadExportBaseName(fileName string) string {
	name := strings.TrimSpace(fileName)
	if name != "" {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	return truncateNotepadBaseName(helpers.MakeSafeFilename(name, true))
}

// truncateNotepadBaseName cuts a safe base name to notepadExportMaxBaseNameBytes on a UTF-8 rune
// boundary. A cut that lands inside a rune drops the partial rune, trailing separators are trimmed
// and an empty result falls back to a uuid, exactly like MakeSafeFilename does.
func truncateNotepadBaseName(name string) string {
	if len(name) <= notepadExportMaxBaseNameBytes {
		return name
	}

	truncated := name[:notepadExportMaxBaseNameBytes]
	for len(truncated) > 0 {
		r, size := utf8.DecodeLastRuneInString(truncated)
		if r != utf8.RuneError || size != 1 {
			break
		}
		truncated = truncated[:len(truncated)-1]
	}

	if truncated = strings.TrimRight(truncated, " .-"); truncated == "" {
		return uuid.NewString()
	}
	return truncated
}

// notepadExportStoredName appends a short unique suffix to the on disk name of
// an export, so repeated exports of the same notepad never replace the file an
// older public chat link points at.
func notepadExportStoredName(baseName, extension string) string {
	return baseName + "-" + uuid.NewString()[:8] + "." + extension
}

// notepadChecklistMarkers replaces the checklist inputs of BlockNote's
// blocksToFullHTML() with printable markers, because the sanitizer drops every
// form control. Only an input of type checkbox inside a list item is converted;
// any other form markup is still removed by the sanitizer.
func notepadChecklistMarkers(fragment string) string {
	c := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(fragment), c)
	if err != nil {
		return fragment
	}

	for _, node := range nodes {
		markNotepadChecklists(node)
	}

	var rendered bytes.Buffer
	for _, node := range nodes {
		if err := html.Render(&rendered, node); err != nil {
			return fragment
		}
	}
	return rendered.String()
}

// markNotepadChecklists walks the fragment and moves the marker of every
// checklist input to the start of its label, so the item keeps one line and
// its list indentation.
func markNotepadChecklists(parent *html.Node) {
	for child := parent.FirstChild; child != nil; {
		next := child.NextSibling

		if checked, ok := notepadChecklistState(child); ok {
			marker := &html.Node{Type: html.TextNode, Data: "☐ "}
			if checked {
				marker.Data = "☑ "
			}
			parent.RemoveChild(child)
			switch {
			case next == nil:
				parent.AppendChild(marker)
			case next.Type == html.ElementNode:
				next.InsertBefore(marker, next.FirstChild)
			default:
				parent.InsertBefore(marker, next)
			}
		} else {
			markNotepadChecklists(child)
		}

		child = next
	}
}

// notepadChecklistState reports whether node is the checkbox of a list item and
// whether it is checked.
func notepadChecklistState(node *html.Node) (checked, ok bool) {
	if node.Type != html.ElementNode || node.Data != "input" || node.Parent == nil || node.Parent.Data != "li" {
		return false, false
	}
	for _, attr := range node.Attr {
		switch attr.Key {
		case "type":
			if !strings.EqualFold(attr.Val, "checkbox") {
				return false, false
			}
			ok = true
		case "checked":
			checked = true
		}
	}
	return checked, ok
}

// sanitizeNotepadHTML reduces a client fragment to default notepad markup and validates the embedded images.
func sanitizeNotepadHTML(fragment string) (string, error) {
	sanitized := strings.TrimSpace(notepadSanitizePolicy().Sanitize(notepadChecklistMarkers(fragment)))
	if sanitized == "" {
		return "", nil
	}
	if err := checkNotepadImageBudget(sanitized); err != nil {
		return "", err
	}
	return sanitized, nil
}

type notepadEmbeddedImage struct {
	subtype string
	data    []byte
}

// checkNotepadImageBudget bounds the number, decoded size and pixel dimensions
// of embedded images. Every image is checked from its header before any image is
// fully decoded, so a cheap total budget violation fails before the expensive
// decode work starts.
func checkNotepadImageBudget(sanitized string) error {
	matches := notepadDataImagePattern.FindAllStringSubmatch(sanitized, notepadExportMaxImageCount+1)
	if len(matches) > notepadExportMaxImageCount {
		return errNotepadPayloadTooLarge
	}

	images := make([]notepadEmbeddedImage, 0, len(matches))
	totalBytes := 0
	for _, match := range matches {
		data, err := base64.StdEncoding.DecodeString(match[2])
		if err != nil {
			return fmt.Errorf("%w: invalid base64 payload", errNotepadImageInvalid)
		}
		if len(data) > notepadExportMaxImageBytes-totalBytes {
			return errNotepadPayloadTooLarge
		}
		totalBytes += len(data)
		images = append(images, notepadEmbeddedImage{subtype: match[1], data: data})
	}

	var totalPixels uint64
	for i, img := range images {
		cfg, format, err := image.DecodeConfig(bytes.NewReader(img.data))
		if err != nil {
			return fmt.Errorf("%w: image %d cannot be read", errNotepadImageInvalid, i)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 {
			return fmt.Errorf("%w: image %d has invalid dimensions", errNotepadImageInvalid, i)
		}
		if format != img.subtype {
			return fmt.Errorf("%w: image %d declares %s but is %s", errNotepadImageInvalid, i, img.subtype, format)
		}

		width, height := uint64(cfg.Width), uint64(cfg.Height)
		if width > notepadExportMaxImagePixels/height {
			return errNotepadPayloadTooLarge
		}
		pixels := width * height
		if totalPixels > notepadExportMaxTotalImagePixels-pixels {
			return errNotepadPayloadTooLarge
		}
		totalPixels += pixels
	}

	for i, img := range images {
		_, format, err := image.Decode(bytes.NewReader(img.data))
		if err != nil {
			return fmt.Errorf("%w: image %d is malformed", errNotepadImageInvalid, i)
		}
		if format != img.subtype {
			return fmt.Errorf("%w: image %d declares %s but is %s", errNotepadImageInvalid, i, img.subtype, format)
		}
	}

	return nil
}

// checkNotepadExportOutputSize rejects a converted file above the storage cap.
func checkNotepadExportOutputSize(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > notepadExportMaxOutputBytes {
		return config.ErrFileTooLarge
	}
	return nil
}

// buildNotepadDocument wraps a sanitized fragment in a document owned by the
// server, so the page layout and the notepad styles come from here only. The
// A4 page setup survives the LibreOffice HTML import into both PDF and DOCX.
func buildNotepadDocument(fragment string) string {
	return notepadExportDocumentHead + fragment + notepadExportDocumentTail
}

const notepadExportDocumentHead = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>Notepad</title>
<style>
@page { size: A4 portrait; margin: 18mm 16mm; }
body { font-family: "DejaVu Sans", Arial, Helvetica, sans-serif; font-size: 11pt; color: #1a1a1a; line-height: 1.45; }
h1 { font-size: 20pt; margin: 0 0 8pt 0; }
h2 { font-size: 15pt; margin: 14pt 0 6pt 0; }
h3 { font-size: 13pt; margin: 12pt 0 5pt 0; }
h4, h5, h6 { font-size: 11.5pt; margin: 10pt 0 4pt 0; }
p { margin: 0 0 8pt 0; }
ul, ol { margin: 0 0 8pt 0; padding-left: 18pt; }
li { margin: 0 0 3pt 0; }
table { border-collapse: collapse; width: 100%; margin: 10pt 0; }
th, td { border: 1px solid #bbbbbb; padding: 4pt 6pt; text-align: left; vertical-align: top; }
th { background-color: #f0f0f0; font-weight: bold; }
pre { background-color: #f5f5f5; border: 1px solid #dddddd; padding: 6pt; font-family: "DejaVu Sans Mono", monospace; font-size: 9pt; white-space: pre-wrap; }
code { font-family: "DejaVu Sans Mono", monospace; font-size: 9.5pt; }
img { max-width: 100%; height: auto; }
blockquote { margin: 8pt 0; padding-left: 8pt; border-left: 3px solid #cccccc; color: #555555; }
a { color: #0b6bb5; text-decoration: underline; }
hr { border: 0; border-top: 1px solid #cccccc; margin: 10pt 0; }
</style>
</head>
<body>
`

const notepadExportDocumentTail = `
</body>
</html>
`

// notepadSanitizePolicy is the default notepad markup of BlockNote's
// blocksToFullHTML(): block text, lists, tables, code, quotes, http(s) links and
// pasted images. Everything else - scripts, iframes, forms, event handlers,
// remote resources and arbitrary CSS - is dropped.
func notepadSanitizePolicy() *bluemonday.Policy {
	notepadPolicyOnce.Do(func() {
		p := bluemonday.NewPolicy()
		p.RequireParseableURLs(true)
		p.AllowRelativeURLs(false)
		p.AllowURLSchemes("http", "https")

		p.AllowElements(
			"p", "div", "br", "hr", "span",
			"h1", "h2", "h3", "h4", "h5", "h6",
			"strong", "b", "em", "i", "u", "s", "del", "mark", "sub", "sup",
			"code", "pre", "blockquote",
			"ul", "ol", "li",
			"table", "thead", "tbody", "tfoot", "tr", "th", "td", "caption", "colgroup", "col",
			"a", "img",
		)

		// Pasted images are the only data URIs that may stay.
		p.AllowDataURIImages()

		p.AllowAttrs("href").Matching(notepadHttpLink).OnElements("a")
		p.AllowAttrs("src").Matching(notepadDataImageSrc).OnElements("img")
		p.AllowAttrs("alt").Matching(bluemonday.Paragraph).OnElements("img")
		p.AllowAttrs("colspan", "rowspan").Matching(bluemonday.Integer).OnElements("td", "th")

		p.AllowStyles("text-align").MatchingEnum("left", "right", "center", "justify").
			OnElements("p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "li", "th", "td")
		p.AllowStyles("color", "background-color").Matching(notepadSafeColor).
			OnElements("span", "p", "li", "th", "td", "h1", "h2", "h3", "h4", "h5", "h6")

		notepadPolicy = p
	})
	return notepadPolicy
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
