package mcp

// Text extraction for the PDF and office documents the knowledge tool reads.
// The payload is written to a private temp dir, converted with headless soffice
// when needed, and rendered to text with mutool. Only the first pages are read.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gabriel-vasile/mimetype"
)

const (
	maxKnowledgeDocumentBytes = 10 << 20
	maxDocumentPages          = 25
	maxDocumentTextChars      = 300_000
	documentCommandTimeout    = 30 * time.Second

	// maxVisionPages caps how many pages of one document the vision model reads.
	maxVisionPages = 10
	// documentVisionConcurrency caps how many pages are transcribed at once.
	documentVisionConcurrency = 3
	// documentMinPageChars is the text below which a page is a transcription
	// candidate: a scanned or blank page keeps almost no text layer.
	documentMinPageChars = 40
	// documentPageResolution is the render resolution of a page sent to vision.
	documentPageResolution = 150

	documentPageMarker        = "--- page %d ---"
	documentNoExtractableText = "[no extractable text on this page]"
	documentBlankPage         = "[blank page]"
	documentVisionPageSkipped = "[scanned page skipped: vision page limit reached]"
	documentVisionUnavailable = "[image transcription is not available]"
	documentVisionPageFailed  = "[page transcription failed]"
	documentPageImageMimeType = "image/png"
)

var (
	// errKnowledgeDocumentUnreadable is the model-facing rejection of a payload
	// that is neither text nor a supported document.
	errKnowledgeDocumentUnreadable = errors.New("that file is not a text, image or document this tool can read")
	// errKnowledgeDocumentTooLarge rejects a binary payload that hit the download
	// cap: a truncated document cannot be parsed.
	errKnowledgeDocumentTooLarge = errors.New("the document exceeds the 10MB limit")
	// errDocumentExtraction marks a supported document whose text could not be
	// produced: a missing converter, a broken file, or a timeout.
	errDocumentExtraction = errors.New("the document text could not be extracted")
	// errKnowledgeImageNoVision refuses an image when no vision model is wired.
	errKnowledgeImageNoVision = errors.New("image transcription is not available")
	// errKnowledgeImageTranscription marks an image the vision model could not read.
	errKnowledgeImageTranscription = errors.New("the image text could not be transcribed")
)

// documentText is the extracted text of a document plus the page numbers later
// retrieval needs.
type documentText struct {
	Text          string
	PagesTotal    int
	PagesIngested int
	// OCRPages counts the pages the vision model transcribed.
	OCRPages  int
	Truncated bool
}

// officeExportFilters maps an office type to its soffice export filter.
var officeExportFilters = map[string]string{
	"application/msword": "pdf:writer_pdf_Export",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "pdf:writer_pdf_Export",
	"application/vnd.ms-excel": "pdf:calc_pdf_Export",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "pdf:calc_pdf_Export",
	"application/vnd.ms-powerpoint":                                             "pdf:impress_pdf_Export",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "pdf:impress_pdf_Export",
}

// officeFileExtensions gives soffice the extension it detects the format from.
var officeFileExtensions = map[string]string{
	"application/msword": ".doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
	"application/vnd.ms-excel": ".xls",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.ms-powerpoint":                                             ".ppt",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
}

// knowledgePayload is the sniffed identity of a downloaded body.
type knowledgePayload struct {
	Mime     string
	Document bool
	Image    bool
	Text     bool
}

// isKnowledgeDocumentMime reports whether mime is an extractable document.
func isKnowledgeDocumentMime(mime string) bool {
	if mime == "application/pdf" {
		return true
	}
	_, ok := officeExportFilters[mime]
	return ok
}

// knowledgeImageMime returns the type of a supported picture by its magic bytes,
// so a body only reaches vision when it really is an image.
func knowledgeImageMime(body []byte) string {
	switch {
	case bytes.HasPrefix(body, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(body, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case len(body) >= 12 && bytes.HasPrefix(body, []byte("RIFF")) && string(body[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// sniffKnowledgePayload classifies a body from its bytes, because the response
// header is only a hint.
func sniffKnowledgePayload(body []byte) knowledgePayload {
	if mime := knowledgeImageMime(body); mime != "" {
		return knowledgePayload{Mime: mime, Image: true}
	}
	mime := normalizeMediaType(mimetype.Detect(body).String())
	if isKnowledgeDocumentMime(mime) {
		return knowledgePayload{Mime: mime, Document: true}
	}
	_, knownText := allowedKnowledgeTextTypes[mime]
	if utf8.Valid(body) && (knownText || strings.HasPrefix(mime, "text/")) {
		return knowledgePayload{Mime: mime, Text: true}
	}
	return knowledgePayload{Mime: mime}
}

// buildKnowledgeDocument turns a downloaded body into the document text the
// model receives. A declared text type is taken as is; everything else is
// classified by its bytes.
func buildKnowledgeDocument(ctx context.Context, body []byte, contentType string, kind knowledgeContentKind, readTruncated bool, transcribe ImageTranscriber) (*cachedDocument, error) {
	if kind == knowledgeContentText {
		text, textTruncated := knowledgeText(string(body), contentType)
		return &cachedDocument{Text: text, Truncated: readTruncated || textTruncated}, nil
	}

	payload := sniffKnowledgePayload(body)
	switch {
	case payload.Document:
		if readTruncated {
			return nil, errKnowledgeDocumentTooLarge
		}
		extracted, err := extractDocumentText(ctx, body, payload.Mime, transcribe)
		if err != nil {
			return nil, err
		}
		return &cachedDocument{
			Text:          extracted.Text,
			Truncated:     extracted.Truncated,
			PagesTotal:    extracted.PagesTotal,
			PagesIngested: extracted.PagesIngested,
			OCRPages:      extracted.OCRPages,
		}, nil
	case payload.Image:
		if readTruncated {
			return nil, errKnowledgeDocumentTooLarge
		}
		text, err := transcribeKnowledgeImage(ctx, body, payload.Mime, transcribe)
		if err != nil {
			return nil, err
		}
		return &cachedDocument{Text: text, PagesTotal: 1, PagesIngested: 1, OCRPages: 1}, nil
	case payload.Text:
		if len(body) > maxKnowledgeBytes {
			body, readTruncated = body[:maxKnowledgeBytes], true
		}
		text, textTruncated := knowledgeText(string(body), payload.Mime)
		return &cachedDocument{Text: text, Truncated: readTruncated || textTruncated}, nil
	default:
		return nil, errKnowledgeDocumentUnreadable
	}
}

// transcribeKnowledgeImage reads one downloaded picture with the vision model.
func transcribeKnowledgeImage(ctx context.Context, image []byte, mime string, transcribe ImageTranscriber) (string, error) {
	if transcribe == nil {
		return "", errKnowledgeImageNoVision
	}
	text, err := transcribe(ctx, image, mime)
	if err != nil {
		return "", errKnowledgeImageTranscription
	}
	return normalizeDocumentPage(text), nil
}

// extractDocumentText writes the payload to a private temp dir and extracts the
// first pages of its text.
func extractDocumentText(ctx context.Context, data []byte, mime string, transcribe ImageTranscriber) (*documentText, error) {
	dir, err := os.MkdirTemp("", "plugnmeet-knowledge-")
	if err != nil {
		return nil, errDocumentExtraction
	}
	defer os.RemoveAll(dir)

	ext := officeFileExtensions[mime]
	if ext == "" {
		ext = ".pdf"
	}
	pdfPath := filepath.Join(dir, "document"+ext)
	if err := os.WriteFile(pdfPath, data, 0o600); err != nil {
		return nil, errDocumentExtraction
	}

	if mime != "application/pdf" {
		if pdfPath, err = officeToPDF(ctx, pdfPath, dir, officeExportFilters[mime]); err != nil {
			return nil, err
		}
	}
	return pdfDocumentText(ctx, pdfPath, transcribe)
}

// officeToPDF converts one office document with headless soffice. The private
// user profile keeps concurrent runs apart and sets the macro security to very
// high, so a macro inside the document never runs.
func officeToPDF(ctx context.Context, src, dir, filter string) (string, error) {
	profile := filepath.Join(dir, "profile")
	if err := os.MkdirAll(filepath.Join(profile, "user"), 0o700); err != nil {
		return "", errDocumentExtraction
	}
	settings := filepath.Join(profile, "user", "registrymodifications.xcu")
	if err := os.WriteFile(settings, []byte(officeProfileSettings), 0o600); err != nil {
		return "", errDocumentExtraction
	}

	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return "", errDocumentExtraction
	}

	_, err := runDocumentCommand(ctx, "soffice",
		"--headless", "--invisible", "--nologo", "--nolockcheck",
		"--nodefault", "--norestore", "--nofirststartwizard",
		"-env:UserInstallation="+(&url.URL{Scheme: "file", Path: profile}).String(),
		"--convert-to", filter, "--outdir", outDir, src)
	if err != nil {
		return "", err
	}

	pdf := strings.TrimSuffix(filepath.Base(src), filepath.Ext(src)) + ".pdf"
	return filepath.Join(outDir, pdf), nil
}

// officeProfileSettings disables macros and keeps soffice from opening windows
// or restoring sessions.
const officeProfileSettings = `<?xml version="1.0" encoding="UTF-8"?>
<oor:items xmlns:oor="http://openoffice.org/2001/registry" xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
<item oor:path="/org.openoffice.Office.Common/Security/Scripting"><prop oor:name="MacroSecurityLevel" oor:op="fuse"><value>3</value></prop></item>
</oor:items>
`

// pdfDocumentText reads the page count and the text of the first pages. Pages
// without a usable text layer are transcribed from their render.
func pdfDocumentText(ctx context.Context, pdfPath string, transcribe ImageTranscriber) (*documentText, error) {
	total, err := pdfPageCount(ctx, pdfPath)
	if err != nil {
		return nil, err
	}

	last := min(total, maxDocumentPages)
	raw, err := runDocumentCommand(ctx, "mutool", "draw", "-q", "-F", "text",
		pdfPath, "1-"+strconv.Itoa(last))
	if err != nil {
		return nil, err
	}

	pages, ocrPages := rescueDocumentPages(ctx, splitDocumentPages(raw, total), transcribe,
		func(page int) bool { return pdfPageHasImage(ctx, pdfPath, page) },
		func(renderCtx context.Context, page int) ([]byte, error) {
			return renderPDFPage(renderCtx, pdfPath, page)
		})

	doc := buildDocumentText(pages, total)
	doc.OCRPages = ocrPages
	return doc, nil
}

// rescueDocumentPages replaces every page whose text layer is missing or broken
// with the vision transcription of its render, inside the vision page budget. A
// page with no text at all and no image is blank, while readable short text
// without an image is kept verbatim; garbled text always goes to vision, and a
// page beyond the budget keeps a marker.
func rescueDocumentPages(ctx context.Context, pages []string, transcribe ImageTranscriber, hasImage func(page int) bool, render func(ctx context.Context, page int) ([]byte, error)) ([]string, int) {
	out := make([]string, len(pages))
	var toTranscribe []int

	for i, page := range pages {
		text := normalizeDocumentPage(page)
		switch {
		case !pageNeedsVision(text):
			out[i] = text
		case !pageLooksGarbled(text) && !hasImage(i+1):
			// Nothing to render and nothing broken: an empty text layer is a
			// blank page, but short text is still the page content.
			out[i] = text
			if text == "" {
				out[i] = documentBlankPage
			}
		case transcribe == nil:
			// The extracted text is kept: it is all the model can get.
			out[i] = strings.TrimSpace(text + "\n" + documentVisionUnavailable)
		case len(toTranscribe) >= maxVisionPages:
			out[i] = documentVisionPageSkipped
		default:
			toTranscribe = append(toTranscribe, i)
		}
	}

	ocrPages := len(toTranscribe)
	switch {
	case ocrPages == 0:
	case ocrPages == 1:
		out[toTranscribe[0]] = transcribeDocumentPage(ctx, toTranscribe[0]+1, render, transcribe)
	default:
		// Distinct indices are written, so the goroutines need no lock.
		sem := make(chan struct{}, min(documentVisionConcurrency, ocrPages))
		var wg sync.WaitGroup
		for _, i := range toTranscribe {
			sem <- struct{}{}
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				out[idx] = transcribeDocumentPage(ctx, idx+1, render, transcribe)
			}(i)
		}
		wg.Wait()
	}

	return out, ocrPages
}

// transcribeDocumentPage renders one page and reads it with the vision model.
func transcribeDocumentPage(ctx context.Context, page int, render func(ctx context.Context, page int) ([]byte, error), transcribe ImageTranscriber) string {
	if render == nil {
		return documentVisionPageFailed
	}
	image, err := render(ctx, page)
	if err != nil {
		return documentVisionPageFailed
	}
	text, err := transcribe(ctx, image, documentPageImageMimeType)
	if err != nil {
		return documentVisionPageFailed
	}
	return normalizeDocumentPage(text)
}

// pageNeedsVision reports whether extracted page text is too thin or too garbled
// to be trusted as the page content.
func pageNeedsVision(text string) bool {
	return utf8.RuneCountInString(text) < documentMinPageChars || pageLooksGarbled(text)
}

// pageLooksGarbled reports a high share of replacement and control characters or
// implausibly few letters and digits: the usual signature of a broken text layer.
// Empty text is not garbled: it is simply missing.
func pageLooksGarbled(text string) bool {
	var bad, content, runes int
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		runes++
		switch {
		case r == utf8.RuneError || unicode.IsControl(r):
			bad++
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			content++
		}
	}

	return runes > 0 && (bad*10 > runes || content*10 < runes)
}

// pdfPageHasImage reports whether one page's resources name an image XObject.
func pdfPageHasImage(ctx context.Context, pdfPath string, page int) bool {
	xobjects, err := runDocumentCommand(ctx, "mutool", "show", pdfPath, fmt.Sprintf("pages/%d/Resources/XObject", page))
	if err != nil || strings.TrimSpace(xobjects) == "null" {
		return false
	}
	if rePDFImageSubtype.MatchString(xobjects) {
		return true
	}

	// An indirect XObject is named by its reference only, so the entry itself is
	// read for its subtype.
	for _, name := range rePDFXObjectName.FindAllStringSubmatch(xobjects, -1) {
		entry, err := runDocumentCommand(ctx, "mutool", "show", pdfPath, fmt.Sprintf("pages/%d/Resources/XObject/%s", page, name[1]))
		if err == nil && rePDFImageSubtype.MatchString(entry) {
			return true
		}
	}

	return false
}

// renderPDFPage draws one page to a PNG the vision model reads.
func renderPDFPage(ctx context.Context, pdfPath string, page int) ([]byte, error) {
	out := filepath.Join(filepath.Dir(pdfPath), "page-"+strconv.Itoa(page)+".png")
	_, err := runDocumentCommand(ctx, "mutool", "draw", "-q", "-F", "png",
		"-r", strconv.Itoa(documentPageResolution), "-o", out, pdfPath, strconv.Itoa(page))
	if err != nil {
		return nil, err
	}

	return os.ReadFile(out)
}

var (
	rePDFImageSubtype = regexp.MustCompile(`/Subtype\s*/Image\b`)
	rePDFXObjectName  = regexp.MustCompile(`(?m)^\s*/([^\s/<>{}\[\]()%]+)\s`)
)

// pdfPageCount reads the page count from the PDF page tree.
func pdfPageCount(ctx context.Context, pdfPath string) (int, error) {
	out, err := runDocumentCommand(ctx, "mutool", "show", pdfPath, "trailer/Root/Pages/Count")
	if err != nil {
		return 0, err
	}
	total, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || total <= 0 {
		return 0, errDocumentExtraction
	}
	return total, nil
}

// splitDocumentPages splits mutool's form-feed separated output. The stream ends
// with a form feed, so a trailing empty chunk is dropped.
func splitDocumentPages(raw string, total int) []string {
	chunks := strings.Split(raw, "\f")
	if last := len(chunks) - 1; last >= 0 && strings.TrimSpace(chunks[last]) == "" {
		chunks = chunks[:last]
	}
	ingested := min(total, maxDocumentPages)
	if len(chunks) > ingested {
		chunks = chunks[:ingested]
	}
	for len(chunks) < ingested {
		chunks = append(chunks, "")
	}
	return chunks
}

// buildDocumentText renders the ingested pages with page markers and reports the
// pages that were left out.
func buildDocumentText(pages []string, total int) *documentText {
	ingested := min(len(pages), maxDocumentPages, total)

	var b strings.Builder
	for i, page := range pages[:ingested] {
		text := normalizeDocumentPage(page)
		if text == "" {
			text = documentNoExtractableText
		}
		fmt.Fprintf(&b, documentPageMarker+"\n", i+1)
		b.WriteString(text)
		b.WriteString("\n")
	}

	text := strings.TrimSpace(b.String())
	doc := &documentText{
		Text:          text,
		PagesTotal:    total,
		PagesIngested: ingested,
		Truncated:     ingested < total,
	}
	if utf8.RuneCountInString(text) > maxDocumentTextChars {
		doc.Text = truncateRunes(text, maxDocumentTextChars)
		doc.Truncated = true
	}
	return doc
}

var (
	reDocumentSpaces  = regexp.MustCompile(`[ \t\f\v]+`)
	reDocumentLineEnd = regexp.MustCompile(` +\n`)
	reDocumentBlanks  = regexp.MustCompile(`\n[ \t]*\n[ \t\n]*`)
)

// normalizeDocumentPage keeps the line structure and collapses runs of spaces
// and blank lines.
func normalizeDocumentPage(page string) string {
	page = strings.ReplaceAll(page, "\r\n", "\n")
	page = strings.ReplaceAll(page, "\u00a0", " ")
	page = reDocumentSpaces.ReplaceAllString(page, " ")
	page = reDocumentLineEnd.ReplaceAllString(page, "\n")
	page = reDocumentBlanks.ReplaceAllString(page, "\n\n")
	return strings.TrimSpace(page)
}

// runDocumentCommand runs one converter with a hard timeout and a capped output.
func runDocumentCommand(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, documentCommandTimeout)
	defer cancel()

	out := &cappedBuffer{limit: maxDocumentTextChars * 4}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return "", errDocumentExtraction
	}
	return out.String(), nil
}

// cappedBuffer keeps a converter's output inside a byte budget.
type cappedBuffer struct {
	limit int
	data  []byte
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	written := len(p)
	if room := b.limit - len(b.data); room > 0 {
		if written > room {
			p = p[:room]
		}
		b.data = append(b.data, p...)
	}
	return written, nil
}

func (b *cappedBuffer) String() string { return string(b.data) }
