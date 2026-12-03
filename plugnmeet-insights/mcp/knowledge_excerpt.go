package mcp

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Lexical excerpt retrieval over the cached full text. Windows are cut on
// demand, so no second index and no copy of the document is stored.
const (
	knowledgeWindowRunes         = 1000
	knowledgeWindowOverlapRunes  = 200
	knowledgeMinWindowRunes      = knowledgeWindowRunes * 3 / 5
	knowledgeMaxExcerptWindows   = 3
	knowledgePhraseBonus         = 100
	knowledgePageMarkerPrefix    = "--- page "
	knowledgeExcerptSeparator    = "\n\n[...]\n\n"
	knowledgeOpeningExcerptRunes = knowledgeWindowRunes
)

// reKnowledgePageMarker matches one ingested page marker line.
var reKnowledgePageMarker = regexp.MustCompile(`(?m)^--- page ([0-9]+) ---$`)

// knowledgeWindow is one slice of the cached text, in rune offsets.
type knowledgeWindow struct {
	index int
	start int
	end   int
	score int
}

// selectKnowledgeExcerpts returns the best matching windows of text for query,
// in document order. It reports false when nothing matched.
func selectKnowledgeExcerpts(text, query string) (string, bool) {
	terms, phrase := knowledgeQueryTerms(query)
	if len(terms) == 0 {
		return "", false
	}

	runes := []rune(text)
	windows := knowledgeWindows(runes)
	scored := make([]knowledgeWindow, 0, len(windows))
	for _, window := range windows {
		window.score = knowledgeWindowScore(string(runes[window.start:window.end]), terms, phrase)
		if window.score > 0 {
			scored = append(scored, window)
		}
	}
	if len(scored) == 0 {
		return "", false
	}
	sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })

	chosen := make([]knowledgeWindow, 0, knowledgeMaxExcerptWindows)
	for _, window := range scored {
		if len(chosen) == knowledgeMaxExcerptWindows {
			break
		}
		// Overlapping windows would only repeat the same excerpt.
		if knowledgeWindowOverlaps(window, chosen) {
			continue
		}
		chosen = append(chosen, window)
	}
	// One window alone may cut the context around the match, so a neighbour
	// joins when there is no second distinct match.
	if len(chosen) == 1 {
		if neighbour := knowledgeNeighbour(windows, chosen[0]); neighbour != nil {
			chosen = append(chosen, *neighbour)
		}
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].start < chosen[j].start })

	return knowledgeJoinWindows(runes, chosen), true
}

// selectKnowledgePage returns one ingested page including its marker. A source
// without markers is a direct image, whose whole transcription is page 1.
func selectKnowledgePage(doc *cachedDocument, page int) (string, bool) {
	if doc == nil || page < 1 {
		return "", false
	}

	markers := reKnowledgePageMarker.FindAllStringSubmatchIndex(doc.Text, -1)
	if len(markers) == 0 {
		if doc.PagesIngested > 0 && page == 1 {
			return strings.TrimSpace(doc.Text), true
		}
		return "", false
	}

	for i, marker := range markers {
		number, err := strconv.Atoi(doc.Text[marker[2]:marker[3]])
		if err != nil || number != page {
			continue
		}
		end := len(doc.Text)
		if i+1 < len(markers) {
			end = markers[i+1][0]
		}
		return strings.TrimSpace(doc.Text[marker[0]:end]), true
	}
	return "", false
}

// extractMatchedPages returns the page numbers of the markers in excerpt, so
// the model can jump straight to the pages that matched its query.
func extractMatchedPages(excerpt string) []int {
	var pages []int
	for _, marker := range reKnowledgePageMarker.FindAllStringSubmatch(excerpt, -1) {
		number, err := strconv.Atoi(marker[1])
		if err != nil || number < 1 || slices.Contains(pages, number) {
			continue
		}
		pages = append(pages, number)
	}
	return pages
}

// knowledgePageUnavailable explains why a requested page cannot be served.
func knowledgePageUnavailable(doc *cachedDocument, page int) string {
	if doc == nil || doc.PagesIngested == 0 {
		return "this source has no pages; call it without page to read its text"
	}
	return fmt.Sprintf("page %d is not available; %d of %d pages were ingested", page, doc.PagesIngested, doc.PagesTotal)
}

// knowledgeOpeningExcerpt returns the beginning of a document, so a query that
// matched nothing still gives the model something to reformulate from.
func knowledgeOpeningExcerpt(text string) string {
	runes := []rune(text)
	if len(runes) > knowledgeOpeningExcerptRunes {
		runes = runes[:knowledgeOpeningExcerptRunes]
	}
	return strings.TrimSpace(string(runes))
}

// knowledgeQueryTerms normalises the query whitespace into a phrase and its
// unique terms. Empty terms are ignored.
func knowledgeQueryTerms(query string) ([]string, string) {
	phrase := strings.ToLower(strings.Join(strings.Fields(query), " "))
	if phrase == "" {
		return nil, ""
	}

	terms := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	for _, term := range strings.Fields(phrase) {
		if _, duplicate := seen[term]; duplicate {
			continue
		}
		seen[term] = struct{}{}
		terms = append(terms, term)
	}
	return terms, phrase
}

// knowledgeWindowScore rewards the exact phrase and then every term occurrence,
// weighted by term length. Substring counting keeps it script-agnostic.
func knowledgeWindowScore(text string, terms []string, phrase string) int {
	lower := strings.ToLower(text)

	score := 0
	if len(terms) > 1 {
		score += knowledgePhraseBonus * strings.Count(lower, phrase)
	}
	for _, term := range terms {
		if count := strings.Count(lower, term); count > 0 {
			score += count * min(len([]rune(term)), 12)
		}
	}
	return score
}

// knowledgeWindows cuts text into overlapping windows, snapping to a paragraph
// or page break when one is close so excerpts rarely split them.
func knowledgeWindows(runes []rune) []knowledgeWindow {
	windows := make([]knowledgeWindow, 0, len(runes)/knowledgeWindowRunes+1)
	for start := 0; start < len(runes); {
		end := min(start+knowledgeWindowRunes, len(runes))
		if end < len(runes) {
			limit := min(start+knowledgeWindowRunes+knowledgeWindowOverlapRunes, len(runes))
			if boundary := knowledgeBoundaryEnd(runes, start+knowledgeMinWindowRunes, limit); boundary > start {
				end = boundary
			}
		}
		windows = append(windows, knowledgeWindow{index: len(windows), start: start, end: end})
		if end == len(runes) {
			break
		}

		next := end - knowledgeWindowOverlapRunes
		// Starting a window mid-line could cut a page marker in half. Only look
		// forward inside the current window, so a line-less text still advances.
		for next < end && runes[next-1] != '\n' {
			next++
		}
		if next >= end || next <= start {
			next = end - knowledgeWindowOverlapRunes
		}
		if next <= start {
			next = end
		}
		start = next
	}
	return windows
}

// knowledgeBoundaryEnd finds the end of the last paragraph or page break in
// [from, to), or 0 when there is none.
func knowledgeBoundaryEnd(runes []rune, from, to int) int {
	from = max(from, 1)
	for i := to - 1; i >= from; i-- {
		if runes[i] != '\n' {
			continue
		}
		if runes[i-1] == '\n' || knowledgePageMarkerAt(runes, i+1) {
			return i
		}
	}
	return 0
}

// knowledgePageMarkerAt reports whether a page marker line starts at index.
func knowledgePageMarkerAt(runes []rune, index int) bool {
	marker := []rune(knowledgePageMarkerPrefix)
	if index+len(marker) > len(runes) {
		return false
	}
	for i, r := range marker {
		if runes[index+i] != r {
			return false
		}
	}
	return true
}

// knowledgeWindowOverlaps reports whether window shares text with a chosen one.
func knowledgeWindowOverlaps(window knowledgeWindow, chosen []knowledgeWindow) bool {
	for _, other := range chosen {
		if window.start < other.end && other.start < window.end {
			return true
		}
	}
	return false
}

// knowledgeNeighbour returns the window after window, or the one before it at
// the end of the document.
func knowledgeNeighbour(windows []knowledgeWindow, window knowledgeWindow) *knowledgeWindow {
	if next := window.index + 1; next < len(windows) {
		return &windows[next]
	}
	if window.index > 0 {
		return &windows[window.index-1]
	}
	return nil
}

// knowledgeJoinWindows renders the chosen windows in order, without repeating
// the overlap, and keeps the page marker a mid-page window relies on.
func knowledgeJoinWindows(runes []rune, windows []knowledgeWindow) string {
	var b strings.Builder
	lastEnd := 0
	for _, window := range windows {
		start := max(window.start, lastEnd)
		if start >= window.end {
			continue
		}
		segment := knowledgeExcerptSegment(runes, start, window.end)
		if segment == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString(knowledgeExcerptSeparator)
		}
		b.WriteString(segment)
		lastEnd = window.end
	}
	return b.String()
}

// knowledgeExcerptSegment renders one window, prefixed with the page marker of
// the page it starts in so the model can cite it.
func knowledgeExcerptSegment(runes []rune, start, end int) string {
	segment := strings.TrimSpace(string(runes[start:end]))
	if marker := knowledgePageMarkerBefore(runes, start); marker != "" && !strings.HasPrefix(segment, marker) {
		segment = marker + "\n" + segment
	}
	return segment
}

// knowledgePageMarkerBefore returns the last page marker line that ends at or
// before index.
func knowledgePageMarkerBefore(runes []rune, index int) string {
	for i := index - 1; i >= 0; i-- {
		if runes[i] != '\n' || !knowledgePageMarkerAt(runes, i+1) {
			continue
		}
		lineEnd := i + 1
		for lineEnd < len(runes) && runes[lineEnd] != '\n' {
			lineEnd++
		}
		if lineEnd <= index {
			return string(runes[i+1 : lineEnd])
		}
	}
	return ""
}
