package mcp

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestKnowledgeDigestInputKeepsPageMarkers(t *testing.T) {
	text := "--- page 1 ---\nFractions show parts of a whole.\n--- page 2 ---\nDecimals are another notation.\n" +
		"--- page 3 ---\nPercentages scale by one hundred."

	input := knowledgeDigestInput(text)
	for _, want := range []string{
		"--- page 1 ---", "Fractions show parts of a whole.",
		"--- page 2 ---", "Decimals are another notation.",
		"--- page 3 ---", "Percentages scale by one hundred.",
	} {
		if !strings.Contains(input, want) {
			t.Errorf("input is missing %q: %s", want, input)
		}
	}
	if strings.Count(input, knowledgePageMarkerPrefix) != 3 {
		t.Errorf("page markers = %d, want the three real markers", strings.Count(input, knowledgePageMarkerPrefix))
	}
}

func TestKnowledgeDigestInputCapsEveryPage(t *testing.T) {
	text := "--- page 1 ---\n" + strings.Repeat("z", 2000) + "\n--- page 2 ---\n" + strings.Repeat("w", 2000)

	input := knowledgeDigestInput(text)
	if got := strings.Count(input, "z"); got != knowledgeDigestPerPageRunes {
		t.Errorf("first page carried %d runes, want %d", got, knowledgeDigestPerPageRunes)
	}
	if got := strings.Count(input, "w"); got != knowledgeDigestPerPageRunes {
		t.Errorf("second page carried %d runes, want %d", got, knowledgeDigestPerPageRunes)
	}
}

func TestKnowledgeDigestInputCapsPagesAndTotalRunes(t *testing.T) {
	var b strings.Builder
	for page := 1; page <= 40; page++ {
		b.WriteString("--- page " + strconv.Itoa(page) + " ---\n")
		b.WriteString(strings.Repeat("x", 1200))
		b.WriteString("\n")
	}

	input := knowledgeDigestInput(b.String())
	if total := utf8.RuneCountInString(input); total > knowledgeDigestMaxRunes {
		t.Errorf("input = %d runes, want at most %d", total, knowledgeDigestMaxRunes)
	}
	// The cap is spent page by page, so the last ingested pages never arrive.
	if strings.Contains(input, "--- page 25 ---") {
		t.Error("the input must stop before the page budget is exhausted")
	}
	if !strings.Contains(input, "--- page 1 ---") {
		t.Error("the opening pages must reach the model")
	}
}

func TestKnowledgeDigestInputUsesTheOpeningOfANonPaginatedText(t *testing.T) {
	text := "  " + strings.Repeat("y", knowledgeDigestMaxRunes+500) + "  "

	input := knowledgeDigestInput(text)
	if got := utf8.RuneCountInString(input); got != knowledgeDigestMaxRunes {
		t.Errorf("input = %d runes, want the %d rune opening", got, knowledgeDigestMaxRunes)
	}
	if strings.HasPrefix(input, " ") || strings.HasPrefix(input, "--- page") {
		t.Errorf("input must be the trimmed opening: %q", input[:20])
	}

	short := knowledgeDigestInput("  A short note.  ")
	if short != "A short note." {
		t.Errorf("short input = %q, want the trimmed text", short)
	}
}

func TestKnowledgeDigestInputCutsOnRuneBoundaries(t *testing.T) {
	// Every page is cut inside a multi-byte rune when counted by bytes.
	text := "--- page 1 ---\n" + strings.Repeat("é", 1000)

	input := knowledgeDigestInput(text)
	if !utf8.ValidString(input) {
		t.Error("the input must stay valid utf-8")
	}
	if got := strings.Count(input, "é"); got != knowledgeDigestPerPageRunes {
		t.Errorf("page carried %d runes, want %d", got, knowledgeDigestPerPageRunes)
	}
}

func TestKnowledgeGuideFromAnswerParsesFencedJSON(t *testing.T) {
	answer := "```json\n" +
		`{"summary":"A guide to fractions.","topics":["fractions","decimals"],` +
		`"page_hints":[{"page":1,"hint":"What a fraction is"},{"page":"2","hint":"Decimals"}]}` +
		"\n```"

	guide := knowledgeGuideFromAnswer(answer, 2)
	if guide == nil {
		t.Fatal("a fenced answer must still be parsed")
	}
	if guide.Summary != "A guide to fractions." || len(guide.Topics) != 2 {
		t.Fatalf("guide = %+v", guide)
	}
	if len(guide.PageHints) != 2 || guide.PageHints[0].Page != 1 || guide.PageHints[1].Page != 2 {
		t.Fatalf("page hints = %+v, want both pages", guide.PageHints)
	}
}

func TestKnowledgeGuideFromAnswerCapsAndSanitizesFields(t *testing.T) {
	topics := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		topics = append(topics, strings.Repeat("t", 200))
	}
	hints := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		hints = append(hints, `{"page":1,"hint":"`+strings.Repeat("h", 300)+`"}`)
	}
	answer := `{"summary":"` + strings.Repeat("s", 1000) + `","topics":["` +
		strings.Join(topics, `","`) + `"],"page_hints":[` + strings.Join(hints, ",") + `]}`

	guide := knowledgeGuideFromAnswer(answer, 5)
	if guide == nil {
		t.Fatal("a well-formed answer must produce a guide")
	}
	if got := utf8.RuneCountInString(guide.Summary); got != knowledgeDigestMaxSummaryRunes {
		t.Errorf("summary = %d runes, want %d", got, knowledgeDigestMaxSummaryRunes)
	}
	if len(guide.Topics) != knowledgeDigestMaxTopics {
		t.Errorf("topics = %d, want %d", len(guide.Topics), knowledgeDigestMaxTopics)
	}
	if len(guide.PageHints) != knowledgeDigestMaxHints {
		t.Errorf("page hints = %d, want %d", len(guide.PageHints), knowledgeDigestMaxHints)
	}
	for _, topic := range guide.Topics {
		if got := utf8.RuneCountInString(topic); got != knowledgeDigestMaxTopicRunes {
			t.Errorf("topic = %d runes, want %d", got, knowledgeDigestMaxTopicRunes)
		}
	}
	for _, hint := range guide.PageHints {
		if got := utf8.RuneCountInString(hint.Hint); got != knowledgeDigestMaxHintRunes {
			t.Errorf("hint = %d runes, want %d", got, knowledgeDigestMaxHintRunes)
		}
	}
}

func TestKnowledgeGuideFromAnswerDropsInvalidPageHints(t *testing.T) {
	answer := `{"summary":"Fractions.","page_hints":[` +
		`{"page":0,"hint":"before the document"},` +
		`{"page":4,"hint":"past the last page"},` +
		`{"page":1.5,"hint":"not a page"},` +
		`{"page":"two","hint":"not a number"},` +
		`{"page":1,"hint":"   "},` +
		`{"page":2,"hint":"  Decimals  "}` +
		`]}`

	guide := knowledgeGuideFromAnswer(answer, 3)
	if guide == nil {
		t.Fatal("the summary alone must still be usable")
	}
	if len(guide.PageHints) != 1 || guide.PageHints[0].Page != 2 || guide.PageHints[0].Hint != "Decimals" {
		t.Fatalf("page hints = %+v, want only the valid one", guide.PageHints)
	}
}

func TestKnowledgeGuideFromAnswerRejectsUnusableAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		pages  int
	}{
		{"empty", "", 1},
		{"prose only", "I cannot read that document.", 1},
		{"no usable field", `{"foo":"bar","summary":"  ","topics":[],"page_hints":[]}`, 1},
		{"hints of a non-paginated document", `{"page_hints":[{"page":1,"hint":"x"}]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if guide := knowledgeGuideFromAnswer(tc.answer, tc.pages); guide != nil {
				t.Errorf("guide = %+v, want nothing stored", guide)
			}
		})
	}
}

func TestKnowledgeGuideFromAnswerAcceptsJSONInsideProse(t *testing.T) {
	answer := `Here is the guide: {"summary":"Fractions.","topics":["fractions"]} Enjoy.`

	guide := knowledgeGuideFromAnswer(answer, 0)
	if guide == nil || guide.Summary != "Fractions." || len(guide.Topics) != 1 {
		t.Fatalf("guide = %+v, want the object inside the prose", guide)
	}
}
