package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// testPDF builds a minimal multi-page PDF whose pages carry the given text.
func testPDF(pages ...string) []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
	}
	kids := make([]string, len(pages))
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 3+i)
	}
	objects = append(objects, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>",
		strings.Join(kids, " "), len(pages)))

	contentStart := 3 + len(pages)
	fontObject := contentStart + len(pages)
	for i := range pages {
		objects = append(objects, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>",
			fontObject, contentStart+i))
	}
	for _, text := range pages {
		stream := fmt.Sprintf("BT /F1 18 Tf 72 720 Td (%s) Tj ET", text)
		objects = append(objects, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	objects = append(objects, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	var b strings.Builder
	b.WriteString("%PDF-1.7\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return []byte(b.String())
}

// testDOCX builds a minimal Word package holding one paragraph.
func testDOCX(text string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := []struct{ name, body string }{
		{"[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`},
		{"word/", ""},
		{"word/document.xml", fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>%s</w:t></w:r></w:p></w:body></w:document>`, text)},
	}
	for _, file := range files {
		w, err := zw.Create(file.name)
		if err != nil {
			panic(err)
		}
		if _, err := w.Write([]byte(file.body)); err != nil {
			panic(err)
		}
	}
	if err := zw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func requireTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s is not installed", name)
	}
}

func TestSniffKnowledgePayload(t *testing.T) {
	tests := []struct {
		name     string
		body     []byte
		wantMime string
		document bool
		text     bool
	}{
		{"pdf", testPDF("Fractions"), "application/pdf", true, false},
		{"docx", testDOCX("Fractions"), "application/vnd.openxmlformats-officedocument.wordprocessingml.document", true, false},
		{"plain text", []byte("Fractions are parts of a whole.\n"), "text/plain", false, true},
		{"html", []byte("<h1>Fractions</h1>"), "text/html", false, true},
		{"json", []byte(`{"topic":"fractions"}`), "application/json", false, true},
		{"png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR"), "image/png", false, false},
		{"binary", []byte{0x00, 0x01, 0x02, 0x03, 0xff, 0xfe}, "application/octet-stream", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sniffKnowledgePayload(tc.body)
			if got.Document != tc.document || got.Text != tc.text {
				t.Errorf("sniffed document=%v text=%v, want document=%v text=%v (mime %q)",
					got.Document, got.Text, tc.document, tc.text, got.Mime)
			}
			if tc.wantMime != "" && got.Mime != tc.wantMime {
				t.Errorf("mime = %q, want %q", got.Mime, tc.wantMime)
			}
		})
	}
}

func TestBuildKnowledgeDocumentTrustsBytesOverHeader(t *testing.T) {
	ctx := context.Background()

	t.Run("a document served as octet-stream is extracted", func(t *testing.T) {
		requireTool(t, "mutool")
		doc, err := buildKnowledgeDocument(ctx, testPDF("Fractions page one explains how halves are written as two numbers."), "application/octet-stream", knowledgeContentSniff, false, nil)
		if err != nil {
			t.Fatalf("extraction failed: %v", err)
		}
		if !strings.Contains(doc.Text, "Fractions page") {
			t.Errorf("text = %q, want the page text", doc.Text)
		}
		if doc.PagesTotal != 1 || doc.PagesIngested != 1 {
			t.Errorf("pages = %d/%d, want 1/1", doc.PagesIngested, doc.PagesTotal)
		}
	})

	t.Run("a document header over text bytes stays text", func(t *testing.T) {
		body := []byte("Fractions are parts of a whole.")
		doc, err := buildKnowledgeDocument(ctx, body, "application/pdf", knowledgeContentDocument, false, nil)
		if err != nil {
			t.Fatalf("text payload must be served as text: %v", err)
		}
		if doc.Text != string(body) {
			t.Errorf("text = %q", doc.Text)
		}
		if doc.PagesTotal != 0 {
			t.Errorf("pages_total = %d, want none for a text payload", doc.PagesTotal)
		}
	})

	t.Run("an unreadable payload is refused", func(t *testing.T) {
		body := []byte{0x00, 0x01, 0x02, 0xff}
		if _, err := buildKnowledgeDocument(ctx, body, "application/octet-stream", knowledgeContentSniff, false, nil); !errors.Is(err, errKnowledgeDocumentUnreadable) {
			t.Fatalf("err = %v, want errKnowledgeDocumentUnreadable", err)
		}
	})
}

func TestSplitDocumentPages(t *testing.T) {
	raw := "Fractions page one\n\n\f\nFractions page two\n\n\f\n\f\nFractions page four\n\n\f\n"
	pages := splitDocumentPages(raw, 4)

	if len(pages) != 4 {
		t.Fatalf("split %d pages, want 4: %q", len(pages), pages)
	}
	if strings.TrimSpace(pages[0]) != "Fractions page one" {
		t.Errorf("page 1 = %q", pages[0])
	}
	if strings.TrimSpace(pages[2]) != "" {
		t.Errorf("page 3 = %q, want the empty page", pages[2])
	}

	if got := splitDocumentPages("only page", 3); len(got) != 3 {
		t.Errorf("a short stream must be padded to the page count, got %d", len(got))
	}
	if got := splitDocumentPages("only page", maxDocumentPages+10); len(got) != maxDocumentPages {
		t.Errorf("padding must stop at the page limit, got %d", len(got))
	}
}

func TestBuildDocumentTextKeepsPageBoundaries(t *testing.T) {
	doc := buildDocumentText([]string{"Fractions page one", "\n", "Fractions page three"}, 3)

	if !strings.Contains(doc.Text, "--- page 1 ---\nFractions page one") {
		t.Errorf("page 1 marker is missing: %q", doc.Text)
	}
	if !strings.Contains(doc.Text, "--- page 2 ---\n"+documentNoExtractableText) {
		t.Errorf("an empty page must be marked: %q", doc.Text)
	}
	if !strings.Contains(doc.Text, "--- page 3 ---\nFractions page three") {
		t.Errorf("page 3 marker is missing: %q", doc.Text)
	}
	if doc.PagesTotal != 3 || doc.PagesIngested != 3 || doc.Truncated {
		t.Errorf("pages = %d/%d truncated=%v", doc.PagesIngested, doc.PagesTotal, doc.Truncated)
	}
}

func TestBuildDocumentTextStopsAtPageLimit(t *testing.T) {
	pages := make([]string, maxDocumentPages+5)
	for i := range pages {
		pages[i] = fmt.Sprintf("content of page %d", i+1)
	}

	doc := buildDocumentText(pages, len(pages))

	if doc.PagesIngested != maxDocumentPages || doc.PagesTotal != len(pages) || !doc.Truncated {
		t.Errorf("pages = %d/%d truncated=%v, want %d/%d truncated",
			doc.PagesIngested, doc.PagesTotal, doc.Truncated, maxDocumentPages, len(pages))
	}
	if !strings.Contains(doc.Text, fmt.Sprintf(documentPageMarker, maxDocumentPages)) {
		t.Errorf("the last ingested page marker is missing")
	}
	if strings.Contains(doc.Text, fmt.Sprintf(documentPageMarker, maxDocumentPages+1)) {
		t.Error("a page beyond the limit leaked into the text")
	}
}

func TestBuildDocumentTextCapsChars(t *testing.T) {
	doc := buildDocumentText([]string{strings.Repeat("Q", maxDocumentTextChars+500)}, 1)

	if got := utf8.RuneCountInString(doc.Text); got != maxDocumentTextChars {
		t.Errorf("text kept %d runes, want the cap of %d", got, maxDocumentTextChars)
	}
	if !doc.Truncated {
		t.Error("a document above the text cap must be truncated")
	}
}

func TestNormalizeDocumentPage(t *testing.T) {
	got := normalizeDocumentPage("  a\t\t b  \r\n\r\n\r\n c\u00a0d  ")
	if got != "a b\n\nc d" {
		t.Errorf("normalized = %q", got)
	}
}

func TestReadKnowledgeBodyLimits(t *testing.T) {
	t.Run("text stays at the small cap", func(t *testing.T) {
		body, truncated, err := readKnowledgeBody(strings.NewReader(strings.Repeat("a", maxKnowledgeBytes+10)), knowledgeContentText)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if len(body) != maxKnowledgeBytes || !truncated {
			t.Errorf("kept %d bytes truncated=%v, want the text cap", len(body), truncated)
		}
	})

	t.Run("documents get the larger cap", func(t *testing.T) {
		body, truncated, err := readKnowledgeBody(strings.NewReader(strings.Repeat("a", maxKnowledgeBytes+10)), knowledgeContentDocument)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if len(body) != maxKnowledgeBytes+10 || truncated {
			t.Errorf("kept %d bytes truncated=%v, want the whole body", len(body), truncated)
		}
	})

	t.Run("a huge document is cut at the document cap", func(t *testing.T) {
		body, truncated, err := readKnowledgeBody(strings.NewReader(strings.Repeat("a", maxKnowledgeDocumentBytes+10)), knowledgeContentSniff)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if len(body) != maxKnowledgeDocumentBytes || !truncated {
			t.Errorf("kept %d bytes truncated=%v, want the document cap", len(body), truncated)
		}
	})
}

func TestCappedBufferKeepsBudget(t *testing.T) {
	buf := &cappedBuffer{limit: 4}
	if n, err := buf.Write([]byte("abcdef")); err != nil || n != 6 {
		t.Fatalf("write = %d, %v; want the whole length reported", n, err)
	}
	if n, err := buf.Write([]byte("gh")); err != nil || n != 2 {
		t.Fatalf("write = %d, %v", n, err)
	}
	if buf.String() != "abcd" {
		t.Errorf("buffer = %q, want the capped prefix", buf.String())
	}
}

func TestExtractDocumentTextWithoutTools(t *testing.T) {
	t.Setenv("PATH", "")

	if _, err := extractDocumentText(context.Background(), testPDF("Fractions"), "application/pdf", nil); !errors.Is(err, errDocumentExtraction) {
		t.Fatalf("err = %v, want errDocumentExtraction", err)
	}
	if _, err := extractDocumentText(context.Background(), testDOCX("Fractions"), "application/vnd.openxmlformats-officedocument.wordprocessingml.document", nil); !errors.Is(err, errDocumentExtraction) {
		t.Fatalf("err = %v, want errDocumentExtraction", err)
	}
}

func TestExtractPDFTextFixture(t *testing.T) {
	requireTool(t, "mutool")

	doc, err := extractDocumentText(context.Background(), testPDF(
		"Fractions page one explains how halves are written as two numbers.",
		"Fractions page two shows quarters and eighths of the same whole.",
		"",
		"Fractions page four closes with the exercises for the lesson."), "application/pdf", nil)
	if err != nil {
		t.Fatalf("extraction failed: %v", err)
	}
	if doc.PagesTotal != 4 || doc.PagesIngested != 4 {
		t.Fatalf("pages = %d/%d, want 4/4", doc.PagesIngested, doc.PagesTotal)
	}
	for _, want := range []string{"Fractions page one", "Fractions page two", "Fractions page four"} {
		if !strings.Contains(doc.Text, want) {
			t.Errorf("%q is missing from the text: %q", want, doc.Text)
		}
	}
	// The empty page has no text layer and no image, so it is blank even though
	// no vision model is wired.
	if !strings.Contains(doc.Text, documentBlankPage) {
		t.Errorf("the empty page must be marked blank: %q", doc.Text)
	}
	if doc.OCRPages != 0 {
		t.Errorf("ocr_pages = %d, want none without a vision model", doc.OCRPages)
	}
}

func TestExtractOfficeTextFixture(t *testing.T) {
	requireTool(t, "soffice")
	requireTool(t, "mutool")

	doc, err := extractDocumentText(context.Background(), testDOCX("Fractions worksheet: halves, quarters and eighths of one whole."),
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document", nil)
	if err != nil {
		t.Fatalf("extraction failed: %v", err)
	}
	if !strings.Contains(doc.Text, "Fractions worksheet") {
		t.Errorf("text = %q, want the converted document", doc.Text)
	}
	if doc.PagesTotal < 1 || doc.PagesIngested != doc.PagesTotal {
		t.Errorf("pages = %d/%d", doc.PagesIngested, doc.PagesTotal)
	}
}

func TestFetchKnowledgeDocumentServesPDF(t *testing.T) {
	requireTool(t, "mutool")
	stubResolvedHosts(t, []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil)

	const pageURL = "https://docs.example.com/kb/fractions.pdf"
	pdf := testPDF("Fractions page one explains how halves are written as two numbers.",
		"Fractions page two shows quarters and eighths of the same whole.")
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/pdf"}},
			Body:       io.NopCloser(bytes.NewReader(pdf)),
			Request:    req,
		}, nil
	})}

	doc, err := fetchKnowledgeDocument(context.Background(), urlGuard{}, client, []string{"https://docs.example.com/kb"}, &fakeCache{}, nil, "room-1", "room-1", pageURL, time.Hour, nil)
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if doc.PagesTotal != 2 || doc.PagesIngested != 2 {
		t.Errorf("pages = %d/%d, want 2/2", doc.PagesIngested, doc.PagesTotal)
	}
	if !strings.Contains(doc.Text, "Fractions page two") {
		t.Errorf("text = %q", doc.Text)
	}
}

// testScannedPDF builds a two page PDF: an image-only page followed by a page
// with a real text layer.
func testScannedPDF(text string) []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /XObject << /Im0 7 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 6 0 R >> >> /Contents 8 0 R >>",
	}

	image := "\xff\x00\x00\x00\xff\x00\x00\x00\xff"
	drawImage := "q 100 0 0 100 72 700 cm /Im0 Do Q"
	objects = append(objects,
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(drawImage), drawImage),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width 3 /Height 1 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream", len(image), image),
	)
	stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
	objects = append(objects, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))

	var b strings.Builder
	b.WriteString("%PDF-1.7\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return []byte(b.String())
}

// healthyPage is page text the heuristic trusts.
const healthyPage = "Fractions are parts of a whole written as two numbers."

// digitTablePage is a valid page whose content is numbers rather than letters.
const digitTablePage = "1,240 3,318 99,004\n2,711 5,553 71,209\n8,006 1,172 44,860"

// shortParagraphPage is a valid page shorter than documentMinPageChars: a one
// paragraph DOCX or PDF page can hold less than the thin text threshold.
const shortParagraphPage = "Solve exercise 3 and read chapter 4."

func TestRescueDocumentPagesDecisionTable(t *testing.T) {
	tests := []struct {
		name        string
		text        string
		hasImage    bool
		vision      bool
		wantPage    string
		wantOCR     int
		wantLookups int
	}{
		{
			name:     "healthy text is used verbatim",
			text:     healthyPage,
			hasImage: true,
			vision:   true,
			wantPage: healthyPage,
		},
		{
			name:     "a digit heavy page is used verbatim",
			text:     digitTablePage,
			hasImage: false,
			vision:   true,
			wantPage: digitTablePage,
		},
		{
			name:     "short text without an image is kept verbatim",
			text:     shortParagraphPage,
			hasImage: false,
			vision:   true,
			wantPage: shortParagraphPage,
			// The resource lookup still runs: only an image can be transcribed.
			wantLookups: 1,
		},
		{
			name:        "short text without an image is kept verbatim without vision too",
			text:        shortParagraphPage,
			hasImage:    false,
			vision:      false,
			wantPage:    shortParagraphPage,
			wantLookups: 1,
		},
		{
			name:        "an empty page without an image is blank",
			hasImage:    false,
			vision:      true,
			wantPage:    documentBlankPage,
			wantLookups: 1,
		},
		{
			name:        "an empty page without an image is blank without vision too",
			hasImage:    false,
			vision:      false,
			wantPage:    documentBlankPage,
			wantLookups: 1,
		},
		{
			name:        "an empty page with an image is transcribed",
			hasImage:    true,
			vision:      true,
			wantPage:    "transcribed page",
			wantOCR:     1,
			wantLookups: 1,
		},
		{
			name:     "garbled text without an image is transcribed",
			text:     strings.Repeat("\ufffd\x00", 30),
			hasImage: false,
			vision:   true,
			wantPage: "transcribed page",
			wantOCR:  1,
		},
		{
			name:     "garbled text with an image is transcribed",
			text:     strings.Repeat("\ufffd\x00", 30),
			hasImage: true,
			vision:   true,
			wantPage: "transcribed page",
			wantOCR:  1,
		},
		{
			name:     "garbled text without a vision model keeps the text and the marker",
			text:     strings.Repeat("\ufffd\x00", 30),
			hasImage: false,
			vision:   false,
			wantPage: strings.Repeat("\ufffd\x00", 30) + "\n" + documentVisionUnavailable,
		},
		{
			name:        "without a vision model the page is marked",
			hasImage:    true,
			vision:      false,
			wantPage:    documentVisionUnavailable,
			wantLookups: 1,
		},
		{
			name:        "text without a vision model is kept with the marker",
			text:        "1/2",
			hasImage:    true,
			vision:      false,
			wantPage:    "1/2\n" + documentVisionUnavailable,
			wantLookups: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var lookups int
			hasImage := func(int) bool {
				lookups++
				return tc.hasImage
			}
			render := func(_ context.Context, page int) ([]byte, error) {
				return []byte("png page " + strconv.Itoa(page)), nil
			}
			var transcribe ImageTranscriber
			if tc.vision {
				transcribe = func(_ context.Context, _ []byte, mimeType string) (string, error) {
					if mimeType != documentPageImageMimeType {
						t.Errorf("transcriber mime = %q, want %q", mimeType, documentPageImageMimeType)
					}
					return "transcribed page", nil
				}
			}

			pages, ocr := rescueDocumentPages(context.Background(), []string{tc.text}, transcribe, hasImage, render)
			if pages[0] != tc.wantPage {
				t.Errorf("page = %q, want %q", pages[0], tc.wantPage)
			}
			if ocr != tc.wantOCR {
				t.Errorf("ocr pages = %d, want %d", ocr, tc.wantOCR)
			}
			if lookups != tc.wantLookups {
				t.Errorf("resource lookups = %d, want %d", lookups, tc.wantLookups)
			}
		})
	}
}

// TestRescueDocumentPagesKeepsShortPageText guards the content loss edge: a
// short but readable page with no image must survive untouched instead of being
// reported as blank, while a truly empty page stays blank.
func TestRescueDocumentPagesKeepsShortPageText(t *testing.T) {
	if n := utf8.RuneCountInString(shortParagraphPage); n >= documentMinPageChars {
		t.Fatalf("the fixture is %d chars, want fewer than %d", n, documentMinPageChars)
	}

	tests := []struct {
		name     string
		text     string
		wantPage string
	}{
		{"a short DOCX style paragraph", shortParagraphPage, shortParagraphPage},
		{"a short PDF line", "Answer: 3/4", "Answer: 3/4"},
		{"only whitespace", "  \n\t\n", documentBlankPage},
		{"no text layer at all", "", documentBlankPage},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var transcribed int
			pages, ocr := rescueDocumentPages(context.Background(), []string{tc.text},
				func(_ context.Context, _ []byte, _ string) (string, error) {
					transcribed++
					return "transcribed page", nil
				},
				func(int) bool { return false },
				func(context.Context, int) ([]byte, error) { return []byte("png"), nil })

			if pages[0] != tc.wantPage {
				t.Errorf("page = %q, want %q", pages[0], tc.wantPage)
			}
			if transcribed != 0 || ocr != 0 {
				t.Errorf("transcribed = %d ocr = %d, want no vision call", transcribed, ocr)
			}
		})
	}
}

func TestRescueDocumentPagesStopsAtVisionLimit(t *testing.T) {
	pages := make([]string, maxVisionPages+2)
	var rendered atomic.Int32

	render := func(_ context.Context, _ int) ([]byte, error) {
		rendered.Add(1)
		return []byte("png"), nil
	}
	transcribe := func(_ context.Context, _ []byte, _ string) (string, error) {
		return "transcribed text", nil
	}

	rescued, ocr := rescueDocumentPages(context.Background(), pages, transcribe,
		func(int) bool { return true }, render)

	if got := int(rendered.Load()); ocr != maxVisionPages || got != maxVisionPages {
		t.Errorf("ocr pages = %d rendered = %d, want the limit of %d", ocr, got, maxVisionPages)
	}
	for i := 0; i < maxVisionPages; i++ {
		if rescued[i] != "transcribed text" {
			t.Errorf("page %d = %q, want the transcription", i+1, rescued[i])
		}
	}
	for i := maxVisionPages; i < len(rescued); i++ {
		if rescued[i] != documentVisionPageSkipped {
			t.Errorf("page %d = %q, want the limit marker", i+1, rescued[i])
		}
	}
}

// TestRescueDocumentPagesTranscribesConcurrently checks that scanned pages reach
// vision in parallel, up to documentVisionConcurrency, and that the page order of
// the result never depends on the completion order.
func TestRescueDocumentPagesTranscribesConcurrently(t *testing.T) {
	pages := make([]string, documentVisionConcurrency*2)
	var inFlight, peak atomic.Int32

	arrived := make(chan struct{}, len(pages))
	release := make(chan struct{})

	transcribe := func(_ context.Context, image []byte, _ string) (string, error) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			if p := peak.Load(); n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		arrived <- struct{}{}
		<-release
		return string(image), nil
	}
	render := func(_ context.Context, page int) ([]byte, error) {
		return []byte("page " + strconv.Itoa(page)), nil
	}

	// Open the gate once a full batch is in flight, or when nothing else comes.
	go func() {
		timeout := time.After(5 * time.Second)
		for i := 0; i < documentVisionConcurrency; i++ {
			select {
			case <-arrived:
			case <-timeout:
				close(release)
				return
			}
		}
		close(release)
	}()

	rescued, ocr := rescueDocumentPages(context.Background(), pages, transcribe,
		func(int) bool { return true }, render)

	if got := int(peak.Load()); got != documentVisionConcurrency {
		t.Errorf("peak concurrent transcriptions = %d, want %d", got, documentVisionConcurrency)
	}
	if ocr != len(pages) {
		t.Errorf("ocr pages = %d, want %d", ocr, len(pages))
	}
	for i := range rescued {
		if want := "page " + strconv.Itoa(i+1); rescued[i] != want {
			t.Errorf("page %d = %q, want %q", i+1, rescued[i], want)
		}
	}
}

func TestRescueDocumentPagesKeepsGoingAfterAFailure(t *testing.T) {
	render := func(_ context.Context, page int) ([]byte, error) {
		if page == 1 {
			return nil, errors.New("render failed")
		}
		return []byte("png"), nil
	}
	transcribe := func(_ context.Context, _ []byte, _ string) (string, error) {
		return "rescued page", nil
	}

	pages, ocr := rescueDocumentPages(context.Background(), []string{"", "", ""}, transcribe,
		func(int) bool { return true }, render)

	if pages[0] != documentVisionPageFailed {
		t.Errorf("page 1 = %q, want the failure marker", pages[0])
	}
	if pages[1] != "rescued page" || pages[2] != "rescued page" {
		t.Errorf("pages = %q, want the remaining pages transcribed", pages)
	}
	if ocr != 3 {
		t.Errorf("ocr pages = %d, want every attempted page counted", ocr)
	}
}

func TestPageGarbledHeuristic(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"readable prose", healthyPage, false},
		{"empty text", "", false},
		{"blank lines", "\n\n   \n", false},
		{"replacement characters", strings.Repeat("\ufffd", 20), true},
		{"control characters", strings.Repeat("\x01\x02", 10), true},
		{"numbers only", "1234567890 1234567890", false},
		{"a digit table", digitTablePage, false},
		{"unicode digits", "١٢٣٤٥٦٧٨٩٠ ١٢٣٤٥٦٧٨٩٠", false},
		{"a formula", "1/2 + 3/4 = 5/4, 2^3 = 8, 10% of 250 = 25", false},
		{"punctuation only", strings.Repeat("+-*/=<>", 5), true},
		{"a few digits in prose", "Chapter 2 has 12 exercises and 3 examples.", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := pageLooksGarbled(tc.text); got != tc.want {
				t.Errorf("pageLooksGarbled(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

func TestBuildDocumentTextMergesTranscribedPages(t *testing.T) {
	pages, ocr := rescueDocumentPages(context.Background(), []string{"", healthyPage},
		func(_ context.Context, _ []byte, _ string) (string, error) {
			return "Transcribed scan", nil
		},
		func(int) bool { return true },
		func(context.Context, int) ([]byte, error) { return []byte("png"), nil })

	doc := buildDocumentText(pages, 2)
	doc.OCRPages = ocr

	if doc.OCRPages != 1 {
		t.Errorf("ocr pages = %d, want 1", doc.OCRPages)
	}
	if !strings.Contains(doc.Text, "--- page 1 ---\nTranscribed scan") {
		t.Errorf("page 1 is not the transcription: %q", doc.Text)
	}
	if !strings.Contains(doc.Text, "--- page 2 ---\n"+healthyPage) {
		t.Errorf("page 2 is not the extracted text: %q", doc.Text)
	}
}

func TestBuildKnowledgeDocumentTranscribesDirectImage(t *testing.T) {
	body := pngBody
	var gotMime string
	transcribe := func(_ context.Context, image []byte, mimeType string) (string, error) {
		if !bytes.Equal(image, body) {
			t.Error("the transcriber did not receive the downloaded bytes")
		}
		gotMime = mimeType
		return "Fractions\n1/2 of a pie", nil
	}

	doc, err := buildKnowledgeDocument(context.Background(), body, "image/png", knowledgeContentImage, false, transcribe)
	if err != nil {
		t.Fatalf("image transcription failed: %v", err)
	}
	if gotMime != "image/png" {
		t.Errorf("mime = %q, want image/png", gotMime)
	}
	if doc.Text != "Fractions\n1/2 of a pie" {
		t.Errorf("text = %q", doc.Text)
	}
	if doc.PagesTotal != 1 || doc.PagesIngested != 1 || doc.OCRPages != 1 {
		t.Errorf("pages = %d/%d ocr = %d, want 1/1 ocr 1", doc.PagesIngested, doc.PagesTotal, doc.OCRPages)
	}
}

// The common alias spellings of the image types are dispatched to the magic-byte
// classifier, so vision always receives the canonical type and body bytes that
// are not a supported picture are still refused.
func TestBuildKnowledgeDocumentNormalizesImageAliases(t *testing.T) {
	aliases := map[string]struct {
		body []byte
		want string
	}{
		"image/jpg":    {[]byte{0xff, 0xd8, 0xff, 0xe0, 0x00}, "image/jpeg"},
		"image/pjpeg":  {[]byte{0xff, 0xd8, 0xff, 0xdb, 0x00}, "image/jpeg"},
		"image/x-png":  {pngBody, "image/png"},
		"image/x-webp": {[]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), "image/webp"},
	}

	for alias, tc := range aliases {
		if kind := knowledgeContentKindOf(alias); kind != knowledgeContentImage {
			t.Fatalf("%s dispatches as %v, want the image kind", alias, kind)
		}
		var gotMime string
		doc, err := buildKnowledgeDocument(context.Background(), tc.body, alias, knowledgeContentImage, false,
			func(_ context.Context, _ []byte, mimeType string) (string, error) {
				gotMime = mimeType
				return "Fractions", nil
			})
		if err != nil {
			t.Fatalf("%s: %v", alias, err)
		}
		if gotMime != tc.want {
			t.Errorf("%s reached vision as %q, want %q", alias, gotMime, tc.want)
		}
		if doc.Text != "Fractions" {
			t.Errorf("%s: text = %q", alias, doc.Text)
		}
	}

	// An alias header cannot carry an unsupported picture past the classifier.
	for _, alias := range []string{"image/jpg", "image/pjpeg", "image/x-png", "image/x-webp"} {
		if _, err := buildKnowledgeDocument(context.Background(), []byte("GIF89a\x01\x00"), alias, knowledgeContentImage, false, nil); !errors.Is(err, errKnowledgeDocumentUnreadable) {
			t.Errorf("%s with gif bytes: err = %v, want errKnowledgeDocumentUnreadable", alias, err)
		}
	}
}

func TestBuildKnowledgeDocumentRefusesImageWithoutVision(t *testing.T) {
	body := []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")
	if _, err := buildKnowledgeDocument(context.Background(), body, "image/webp", knowledgeContentImage, false, nil); !errors.Is(err, errKnowledgeImageNoVision) {
		t.Fatalf("err = %v, want errKnowledgeImageNoVision", err)
	}

	failing := func(context.Context, []byte, string) (string, error) { return "", errors.New("refused") }
	if _, err := buildKnowledgeDocument(context.Background(), body, "image/webp", knowledgeContentImage, false, failing); !errors.Is(err, errKnowledgeImageTranscription) {
		t.Fatalf("err = %v, want errKnowledgeImageTranscription", err)
	}
}

func TestBuildKnowledgeDocumentRefusesTruncatedBinary(t *testing.T) {
	transcribe := func(context.Context, []byte, string) (string, error) {
		t.Error("a truncated payload must never reach the vision transcriber")
		return "", nil
	}

	// The rejection happens before any converter runs, so this needs no binary.
	for _, body := range [][]byte{testPDF("Fractions"), pngBody} {
		if _, err := buildKnowledgeDocument(context.Background(), body, "application/octet-stream", knowledgeContentSniff, true, transcribe); !errors.Is(err, errKnowledgeDocumentTooLarge) {
			t.Fatalf("err = %v, want errKnowledgeDocumentTooLarge", err)
		}
	}

	if !strings.Contains(errKnowledgeDocumentTooLarge.Error(), "10MB") {
		t.Errorf("error %q must name the limit", errKnowledgeDocumentTooLarge)
	}
}

func TestKnowledgeImageMimeChecksMagicBytes(t *testing.T) {
	tests := []struct {
		name string
		body []byte
		want string
	}{
		{"png", pngBody, "image/png"},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0xe0, 0x00}, "image/jpeg"},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), "image/webp"},
		{"riff but not webp", []byte("RIFF\x00\x00\x00\x00WAVEfmt "), ""},
		{"text", []byte("Fractions"), ""},
		{"gif", []byte("GIF89a"), ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := knowledgeImageMime(tc.body); got != tc.want {
				t.Errorf("knowledgeImageMime = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractPDFTextRescuesScannedPage(t *testing.T) {
	requireTool(t, "mutool")

	var rendered []byte
	transcribe := func(_ context.Context, image []byte, mimeType string) (string, error) {
		rendered = image
		if mimeType != documentPageImageMimeType {
			t.Errorf("mime = %q, want %q", mimeType, documentPageImageMimeType)
		}
		return "Scanned fractions worksheet", nil
	}

	doc, err := extractDocumentText(context.Background(), testScannedPDF(healthyPage), "application/pdf", transcribe)
	if err != nil {
		t.Fatalf("extraction failed: %v", err)
	}
	if doc.PagesTotal != 2 || doc.PagesIngested != 2 {
		t.Fatalf("pages = %d/%d, want 2/2", doc.PagesIngested, doc.PagesTotal)
	}
	if doc.OCRPages != 1 {
		t.Errorf("ocr pages = %d, want the scanned page", doc.OCRPages)
	}
	if !strings.Contains(doc.Text, "--- page 1 ---\nScanned fractions worksheet") {
		t.Errorf("page 1 was not transcribed: %q", doc.Text)
	}
	if !strings.Contains(doc.Text, "--- page 2 ---\n"+healthyPage) {
		t.Errorf("page 2 is not the extracted text: %q", doc.Text)
	}
	if len(rendered) < 4 || string(rendered[:4]) != "\x89PNG" {
		t.Errorf("the transcriber did not receive a rendered PNG")
	}
}

func TestExtractPDFTextKeepsTextWithoutVision(t *testing.T) {
	requireTool(t, "mutool")

	doc, err := extractDocumentText(context.Background(), testScannedPDF(healthyPage), "application/pdf", nil)
	if err != nil {
		t.Fatalf("extraction failed: %v", err)
	}
	if doc.OCRPages != 0 {
		t.Errorf("ocr pages = %d, want none without a vision transcriber", doc.OCRPages)
	}
	if !strings.Contains(doc.Text, documentVisionUnavailable) {
		t.Errorf("the scanned page must be marked: %q", doc.Text)
	}
	if !strings.Contains(doc.Text, healthyPage) {
		t.Errorf("the text layer must be kept: %q", doc.Text)
	}
}
