package mcp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestKnowledgeWindowsAdvanceWithOverlap(t *testing.T) {
	// A long single paragraph has no boundary to snap to.
	text := strings.Repeat("a", 5000)

	windows := knowledgeWindows([]rune(text))
	if len(windows) < 3 {
		t.Fatalf("windows = %d, want several", len(windows))
	}
	for i, window := range windows {
		if window.end <= window.start || window.end-window.start > knowledgeWindowRunes {
			t.Fatalf("window %d is %d..%d, want at most %d runes", i, window.start, window.end, knowledgeWindowRunes)
		}
		if i == 0 {
			if window.start != 0 {
				t.Errorf("the first window starts at %d", window.start)
			}
			continue
		}
		if overlap := windows[i-1].end - window.start; overlap != knowledgeWindowOverlapRunes {
			t.Errorf("window %d overlaps the previous one by %d runes, want %d", i, overlap, knowledgeWindowOverlapRunes)
		}
	}
	if last := windows[len(windows)-1]; last.end != len([]rune(text)) {
		t.Errorf("the last window ends at %d, want the end of the text %d", last.end, len([]rune(text)))
	}
}

func TestKnowledgeWindowsKeepLinesWhole(t *testing.T) {
	text := strings.Repeat("A paragraph line about fractions.\n\n", 300)
	runes := []rune(text)

	for i, window := range knowledgeWindows(runes) {
		if window.start > 0 && runes[window.start-1] != '\n' {
			t.Errorf("window %d starts mid-line at %d", i, window.start)
		}
		if window.end < len(runes) && runes[window.end] != '\n' {
			t.Errorf("window %d ends mid-line at %d", i, window.end)
		}
	}
}

func TestSelectKnowledgeExcerptsRanksPhraseAndTerms(t *testing.T) {
	text := strings.Repeat("Filler paragraph about nothing at all.\n\n", 40) +
		"Photosynthesis converts light energy into chemical energy.\n\n" +
		strings.Repeat("Unrelated paragraph about other topics.\n\n", 40) +
		"photosynthesis happens inside chloroplasts.\n\n" +
		strings.Repeat("Closing paragraph about something else.\n\n", 20)

	excerpt, matched := selectKnowledgeExcerpts(text, "  Photosynthesis   CHEMICAL energy  ")
	if !matched {
		t.Fatal("the query must match the document")
	}
	if !strings.Contains(excerpt, "Photosynthesis converts light energy") {
		t.Errorf("the phrase window is missing from the excerpt:\n%s", excerpt)
	}
	if !strings.Contains(excerpt, "chloroplasts") {
		t.Errorf("the term-only window is missing from the excerpt:\n%s", excerpt)
	}
	if got := strings.Count(excerpt, knowledgeExcerptSeparator); got != 1 {
		t.Errorf("excerpts = %d, want 2 distinct windows", got+1)
	}
	if strings.Index(excerpt, "chemical energy") > strings.Index(excerpt, "chloroplasts") {
		t.Error("the excerpts must keep the document order")
	}
}

func TestSelectKnowledgeExcerptsAddsNeighbourForContext(t *testing.T) {
	text := strings.Repeat("Filler paragraph about nothing at all.\n\n", 30) +
		"The uniqueterm paragraph explains the concept.\n\n" +
		strings.Repeat("More filler paragraph about other topics.\n\n", 30)

	excerpt, matched := selectKnowledgeExcerpts(text, "uniqueterm")
	if !matched {
		t.Fatal("the query must match")
	}
	if !strings.Contains(excerpt, "uniqueterm") {
		t.Fatalf("the match is missing:\n%s", excerpt)
	}
	if got := strings.Count(excerpt, knowledgeExcerptSeparator); got != 1 {
		t.Errorf("excerpts = %d, want the match plus one neighbour", got+1)
	}
}

func TestSelectKnowledgeExcerptsNoMatch(t *testing.T) {
	text := "Opening paragraph about fractions.\n\n" + strings.Repeat("Body text about halves.\n\n", 50)

	if _, matched := selectKnowledgeExcerpts(text, "quantum chromodynamics"); matched {
		t.Error("an absent query must not match")
	}
	if _, matched := selectKnowledgeExcerpts(text, "   "); matched {
		t.Error("a blank query must not match")
	}

	opening := knowledgeOpeningExcerpt(text)
	if !strings.HasPrefix(opening, "Opening paragraph about fractions.") {
		t.Errorf("opening excerpt = %q, want the beginning of the document", opening)
	}
	if utf8.RuneCountInString(opening) > knowledgeOpeningExcerptRunes {
		t.Errorf("opening excerpt is %d runes, want at most %d", utf8.RuneCountInString(opening), knowledgeOpeningExcerptRunes)
	}
}

func TestSelectKnowledgeExcerptsStaysWithinResponseBudget(t *testing.T) {
	text := strings.Repeat("needle haystack in every window.\n\n", 2000)

	excerpt, matched := selectKnowledgeExcerpts(text, "needle haystack")
	if !matched {
		t.Fatal("the query must match")
	}
	if runes := utf8.RuneCountInString(excerpt); runes >= maxKnowledgeTextChars {
		t.Errorf("excerpt is %d runes, want below the response budget of %d", runes, maxKnowledgeTextChars)
	}
	if !strings.Contains(excerpt, "needle haystack") {
		t.Error("the excerpt must contain the match")
	}
}

func TestSelectKnowledgeExcerptsKeepsPageMarkers(t *testing.T) {
	pages := make([]string, 0, 6)
	for page := 1; page <= 6; page++ {
		body := strings.Repeat("Filler text about the lesson.\n", 50)
		if page == 5 {
			body = "needle concept explained here.\n" + body
		}
		pages = append(pages, fmt.Sprintf(documentPageMarker, page)+"\n"+body)
	}

	excerpt, matched := selectKnowledgeExcerpts(strings.Join(pages, "\n"), "needle concept")
	if !matched {
		t.Fatal("the query must match")
	}
	if !strings.Contains(excerpt, fmt.Sprintf(documentPageMarker, 5)) {
		t.Errorf("the page marker of the matching page is missing:\n%s", excerpt)
	}
	if !strings.Contains(excerpt, "needle concept explained here.") {
		t.Errorf("the matching text is missing:\n%s", excerpt)
	}
	if pages := extractMatchedPages(excerpt); !slices.Contains(pages, 5) {
		t.Errorf("extractMatchedPages = %v, want the matching page 5", pages)
	}
}

func TestExtractMatchedPagesDeduplicatesInOrder(t *testing.T) {
	text := fmt.Sprintf(documentPageMarker, 3) + "\na\n" +
		fmt.Sprintf(documentPageMarker, 3) + "\nb\n" +
		fmt.Sprintf(documentPageMarker, 1) + "\nc\n"

	if pages := extractMatchedPages(text); len(pages) != 2 || pages[0] != 3 || pages[1] != 1 {
		t.Errorf("extractMatchedPages = %v, want [3 1]", pages)
	}
	if pages := extractMatchedPages("no markers here"); pages != nil {
		t.Errorf("extractMatchedPages = %v, want nil", pages)
	}
}

func TestFetchExternalKnowledgeReportsMatchedPages(t *testing.T) {
	pages := make([]string, 0, 4)
	for page := 1; page <= 4; page++ {
		body := strings.Repeat("Filler text about the lesson.\n", 50)
		if page == 3 {
			body = "needle concept explained here.\n" + body
		}
		pages = append(pages, fmt.Sprintf(documentPageMarker, page)+"\n"+body)
	}
	doc := &cachedDocument{URL: pagedKnowledgeURL, Text: strings.Join(pages, "\n"), PagesTotal: 4, PagesIngested: 4}
	exec, _ := cachedKnowledgeRegistry(t, doc)

	out := runKnowledgeCall(t, exec, "s1", fmt.Sprintf(`{"url":%q,"query":"needle concept"}`, doc.URL))
	if out.Matched == nil || !*out.Matched {
		t.Fatalf("matched = %v, want true", out.Matched)
	}
	if !slices.Contains(out.MatchedPages, 3) {
		t.Errorf("matched_pages = %v, want the matching page 3", out.MatchedPages)
	}
	if !strings.Contains(out.Content, fmt.Sprintf(documentPageMarker, 3)) {
		t.Errorf("the reported page is missing from the content:\n%s", out.Content)
	}
}

// knowledgeBenchDocument builds deterministic prose of about size runes with the
// benchmark's query only in the last paragraph.
func knowledgeBenchDocument(size int) string {
	paragraphs := []string{
		"Photosynthesis converts light energy into chemical energy inside the chloroplasts of plant cells. " +
			"The light reactions split water and release oxygen, while the Calvin cycle fixes carbon dioxide into sugar.",
		"Mitochondria produce most of a cell's ATP through oxidative phosphorylation, and the citric acid cycle " +
			"supplies the electron carriers that drive it.",
		"Enzymes lower activation energy by stabilising the transition state of a reaction, and each enzyme is " +
			"specific to the shape of its substrate.",
		"Ecosystems cycle nutrients between the living and non-living parts, and energy flows through them in one " +
			"direction, from producers to consumers and decomposers.",
	}

	var b strings.Builder
	b.Grow(size + 512)
	for i := 0; b.Len() < size; i++ {
		b.WriteString(paragraphs[i%len(paragraphs)])
		b.WriteString("\n\n")
	}
	b.WriteString("The closing summary compares renewable energy storage options such as pumped hydro, " +
		"grid batteries and green hydrogen.\n")
	return b.String()
}

func BenchmarkKnowledgeExcerptRetrieval300K(b *testing.B) {
	text := knowledgeBenchDocument(300_000)
	if utf8.RuneCountInString(text) < 300_000 {
		b.Fatalf("the benchmark text is only %d runes", utf8.RuneCountInString(text))
	}
	const query = "renewable energy storage"

	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		excerpt, matched := selectKnowledgeExcerpts(text, query)
		if !matched || !strings.Contains(excerpt, "renewable energy storage") {
			b.Fatal("the query must reach the closing paragraph")
		}
	}
}
