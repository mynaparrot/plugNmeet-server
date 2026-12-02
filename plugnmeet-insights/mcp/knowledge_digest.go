package mcp

// Compact navigation guides of the ingested knowledge sources. One text-model
// call per source per cache TTL produces the summary, the topics and the page
// hints, which live in their own small cache entry.

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// knowledgeDigestPerPageRunes is the opening of every page sent to the model.
	knowledgeDigestPerPageRunes = 700
	// knowledgeDigestMaxRunes hard-caps the whole request.
	knowledgeDigestMaxRunes = 14_000

	knowledgeDigestMaxSummaryRunes = 500
	knowledgeDigestMaxTopics       = 8
	knowledgeDigestMaxTopicRunes   = 80
	knowledgeDigestMaxHints        = 25
	knowledgeDigestMaxHintRunes    = 120
)

// knowledgePageHint points the reader to where one topic lives.
type knowledgePageHint struct {
	Page int    `json:"page"`
	Hint string `json:"hint"`
}

// knowledgeGuide is the navigation guide of one knowledge source: what the
// document is about and where to look, never a copy of its text.
type knowledgeGuide struct {
	Summary   string              `json:"summary,omitempty"`
	Topics    []string            `json:"topics,omitempty"`
	PageHints []knowledgePageHint `json:"page_hints,omitempty"`
}

// digestAnswer is the raw model answer before sanitizing.
type digestAnswer struct {
	Summary   string   `json:"summary"`
	Topics    []string `json:"topics"`
	PageHints []struct {
		Page any    `json:"page"`
		Hint string `json:"hint"`
	} `json:"page_hints"`
}

// knowledgeDigestInput renders the part of a document the guide is built from:
// the opening of every ingested page under its real marker, or the opening of a
// non-paginated text. The budget is spent in runes, never bytes.
func knowledgeDigestInput(text string) string {
	markers := reKnowledgePageMarker.FindAllStringSubmatchIndex(text, -1)
	if len(markers) == 0 {
		return knowledgeOpeningRunes(text, knowledgeDigestMaxRunes)
	}

	var b strings.Builder
	budget := knowledgeDigestMaxRunes
	for i, marker := range markers {
		if i >= maxDocumentPages {
			break
		}
		pageMarker := text[marker[0]:marker[1]]
		limit := min(knowledgeDigestPerPageRunes, budget-utf8.RuneCountInString(pageMarker)-1)
		if limit <= 0 {
			break
		}

		end := len(text)
		if i+1 < len(markers) {
			end = markers[i+1][0]
		}
		body := knowledgeOpeningRunes(text[marker[1]:end], limit)

		b.WriteString(pageMarker)
		b.WriteString("\n")
		budget -= utf8.RuneCountInString(pageMarker) + 1
		if body != "" {
			b.WriteString(body)
			b.WriteString("\n")
			budget -= utf8.RuneCountInString(body) + 1
		}
	}
	return strings.TrimSpace(b.String())
}

// knowledgeOpeningRunes returns the first maxRunes of text, cut on a rune
// boundary.
func knowledgeOpeningRunes(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	return strings.TrimSpace(string([]rune(text)[:maxRunes]))
}

// knowledgeGuideFromAnswer turns the model's answer into a sanitized guide, or
// nil when nothing usable is left. Page hints outside the ingested pages are
// dropped, so a guide can never point past the document.
func knowledgeGuideFromAnswer(raw string, pagesIngested int) *knowledgeGuide {
	answer := digestAnswer{}
	if !decodeDigestAnswer(raw, &answer) {
		return nil
	}

	guide := &knowledgeGuide{Summary: digestField(answer.Summary, knowledgeDigestMaxSummaryRunes)}
	for _, topic := range answer.Topics {
		if len(guide.Topics) == knowledgeDigestMaxTopics {
			break
		}
		if topic = digestField(topic, knowledgeDigestMaxTopicRunes); topic != "" {
			guide.Topics = append(guide.Topics, topic)
		}
	}
	for _, hint := range answer.PageHints {
		if len(guide.PageHints) == knowledgeDigestMaxHints {
			break
		}
		page, ok := digestPageNumber(hint.Page)
		if !ok || page < 1 || page > pagesIngested {
			continue
		}
		if text := digestField(hint.Hint, knowledgeDigestMaxHintRunes); text != "" {
			guide.PageHints = append(guide.PageHints, knowledgePageHint{Page: page, Hint: text})
		}
	}
	if guide.Summary == "" && len(guide.Topics) == 0 && len(guide.PageHints) == 0 {
		return nil
	}
	return guide
}

// decodeDigestAnswer parses the answer tolerantly: the model may wrap the JSON
// in a code fence or in prose despite the instruction.
func decodeDigestAnswer(raw string, answer *digestAnswer) bool {
	content := stripDigestFence(raw)
	if err := json.Unmarshal([]byte(content), answer); err == nil {
		return true
	}

	start, end := strings.Index(content, "{"), strings.LastIndex(content, "}")
	return start >= 0 && end > start && json.Unmarshal([]byte(content[start:end+1]), answer) == nil
}

// stripDigestFence removes the markdown fence a model may add around its JSON.
func stripDigestFence(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "```") {
		return raw
	}
	raw = strings.TrimPrefix(raw, "```")
	if len(raw) >= 4 && strings.EqualFold(raw[:4], "json") {
		raw = raw[4:]
	}
	if end := strings.LastIndex(raw, "```"); end >= 0 {
		raw = raw[:end]
	}
	return strings.TrimSpace(raw)
}

// digestField renders one guide field as a single capped line.
func digestField(value string, maxRunes int) string {
	return truncateRunes(strings.Join(strings.Fields(value), " "), maxRunes)
}

// digestPageNumber accepts the page of a hint as a number or as a string.
func digestPageNumber(value any) (int, bool) {
	switch page := value.(type) {
	case float64:
		if page != math.Trunc(page) {
			return 0, false
		}
		return int(page), true
	case string:
		number, err := strconv.Atoi(strings.TrimSpace(page))
		return number, err == nil
	}
	return 0, false
}

// cachedKnowledgeGuide returns the cached guide of a source, or nil when it is
// missing, expired or unreadable.
func cachedKnowledgeGuide(ctx context.Context, cache CacheStore, roomID, rawURL string) *knowledgeGuide {
	if cache == nil {
		return nil
	}
	encoded, found, err := cache.GetAIKnowledgeMetadata(ctx, roomID, rawURL)
	if err != nil || !found {
		return nil
	}
	guide := &knowledgeGuide{}
	if json.Unmarshal([]byte(encoded), guide) != nil {
		return nil
	}
	return guide
}

// cacheKnowledgeGuide stores the guide of a source outside its document text,
// so reading the hints never unmarshals the whole document.
func cacheKnowledgeGuide(ctx context.Context, cache CacheStore, roomID, rawURL string, guide *knowledgeGuide, ttl time.Duration) {
	if cache == nil {
		return
	}
	if encoded, err := json.Marshal(guide); err == nil {
		_ = cache.SetAIKnowledgeMetadata(ctx, roomID, rawURL, string(encoded), ttl)
	}
}
