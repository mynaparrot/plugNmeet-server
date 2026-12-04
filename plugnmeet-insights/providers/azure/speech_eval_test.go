package azure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
)

func speechEvalTestWAV(samples int) []byte {
	dataSize := samples * 2
	out := make([]byte, 44+dataSize)
	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+dataSize))
	copy(out[8:], "WAVE")
	copy(out[12:], "fmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1)
	binary.LittleEndian.PutUint16(out[22:], 1)
	binary.LittleEndian.PutUint32(out[24:], 16000)
	binary.LittleEndian.PutUint32(out[28:], 32000)
	binary.LittleEndian.PutUint16(out[32:], 2)
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(dataSize))
	return out
}

func speechEvalTestProvider(endpoint string) *AzureProvider {
	return &AzureProvider{
		account: &insights.ProviderAccount{
			Credentials: insights.CredentialsConfig{APIKey: "secret-key"},
			Options:     map[string]interface{}{"endpoint": endpoint},
		},
		service: &insights.ServiceConfig{Options: map[string]interface{}{"speech_eval_model": "azure"}},
	}
}

// speechEvalTestResponse mirrors the documented short-audio REST response: the
// full-text scores sit on NBest and the word/phoneme scores sit on the word and
// phoneme objects, never nested in a PronunciationAssessment object.
func speechEvalTestResponse(score float64, words string) string {
	return fmt.Sprintf(`{"RecognitionStatus":"Success","Offset":700000,"Duration":8400000,"DisplayText":"Hello.","SNR":38.76819,`+
		`"NBest":[{"Confidence":0.98503506,"Lexical":"hello","ITN":"hello","MaskedITN":"hello","Display":"Hello.",`+
		`"AccuracyScore":100.0,"FluencyScore":100.0,"ProsodyScore":87.8,"CompletenessScore":100.0,"PronScore":%v%s}]}`, score, words)
}

func decodePronunciationHeader(t *testing.T, value string) map[string]interface{} {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		t.Fatalf("decode pronunciation header: %v", err)
	}
	var params map[string]interface{}
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("unmarshal pronunciation header: %v", err)
	}
	return params
}

func TestAzureEvaluateSpeechRequest(t *testing.T) {
	wav := speechEvalTestWAV(8000) // 500 ms

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Equal(body, wav) {
			t.Error("the request body must be the raw WAV")
		}

		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != azureSpeechEvalPath {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.URL.Query().Get("language") != "en-US" || r.URL.Query().Get("format") != "detailed" {
			t.Errorf("query = %q, want en-US and detailed", r.URL.RawQuery)
		}
		if r.Header.Get("Ocp-Apim-Subscription-Key") != "secret-key" {
			t.Errorf("subscription key header = %q", r.Header.Get("Ocp-Apim-Subscription-Key"))
		}
		if r.Header.Get("Content-Type") != azureSpeechEvalContentType {
			t.Errorf("content type = %q", r.Header.Get("Content-Type"))
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("accept = %q", r.Header.Get("Accept"))
		}

		params := decodePronunciationHeader(t, r.Header.Get("Pronunciation-Assessment"))
		if params["ReferenceText"] != "Hello" || params["GradingSystem"] != "HundredMark" ||
			params["Granularity"] != "Phoneme" || params["Dimension"] != "Comprehensive" ||
			params["EnableMiscue"] != "True" || params["EnableProsodyAssessment"] != "True" ||
			params["NBestPhonemeCount"] != float64(3) {
			t.Errorf("pronunciation params = %+v", params)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, speechEvalTestResponse(91.4, ""))
	}))
	defer server.Close()

	answer, usage, err := speechEvalTestProvider(server.URL+azureSpeechEvalPath).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{
		WAVAudio:     wav,
		Language:     "en-US",
		ExpectedText: "Hello",
	})
	if err != nil {
		t.Fatalf("EvaluateSpeech() error = %v", err)
	}
	if usage.AudioMillis != 500 {
		t.Errorf("audio millis = %d, want the real WAV duration of 500", usage.AudioMillis)
	}
	if usage.Total() != 0 || usage.PromptTokens != 0 || usage.CompletionTokens != 0 || usage.AudioPromptTokens != 0 {
		t.Errorf("usage = %+v, want zero token fields", usage)
	}

	var verdict map[string]interface{}
	if err := json.Unmarshal([]byte(answer), &verdict); err != nil {
		t.Fatalf("answer is not JSON: %v", err)
	}
	if verdict["language"] != "en-US" || verdict["pronunciation_score"] != float64(91) {
		t.Errorf("answer = %s", answer)
	}
}

func TestAzureEvaluateSpeechUnscriptedAndLocalePassThrough(t *testing.T) {
	wav := speechEvalTestWAV(1600) // 100 ms
	cases := []struct {
		requested string
		want      string
	}{
		{"en-US", "en-US"},
		{"es-ES", "es-ES"},
		{"de-DE", "de-DE"},
		{"fr-FR", "fr-FR"},
		{"en", "en-US"},
		{"English", "en-US"},
		{"Spanish", "es-ES"},
		{"xx-YY", "xx-YY"},
	}
	for _, tc := range cases {
		t.Run(tc.requested, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("language"); got != tc.want {
					t.Errorf("language = %q, want the resolved %q", got, tc.want)
				}
				params := decodePronunciationHeader(t, r.Header.Get("Pronunciation-Assessment"))
				if _, ok := params["ReferenceText"]; ok {
					t.Errorf("unscripted assessment must omit ReferenceText: %+v", params)
				}
				if _, ok := params["EnableMiscue"]; ok {
					t.Errorf("unscripted assessment must omit miscue: %+v", params)
				}
				if _, ok := params["EnableProsodyAssessment"]; ok != (tc.want == "en-US") {
					t.Errorf("prosody presence for %q = %v: %+v", tc.want, ok, params)
				}
				if params["NBestPhonemeCount"] != float64(3) {
					t.Errorf("NBestPhonemeCount for %q = %v, want 3: %+v", tc.want, params["NBestPhonemeCount"], params)
				}

				_, _ = io.WriteString(w, speechEvalTestResponse(90, ""))
			}))
			defer server.Close()

			answer, usage, err := speechEvalTestProvider(server.URL+azureSpeechEvalPath).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{
				WAVAudio: wav,
				Language: tc.requested,
			})
			if err != nil {
				t.Fatalf("EvaluateSpeech() error = %v", err)
			}
			if usage.AudioMillis != 100 {
				t.Errorf("audio millis = %d, want 100", usage.AudioMillis)
			}

			var verdict struct {
				Language string `json:"language"`
			}
			if err := json.Unmarshal([]byte(answer), &verdict); err != nil || verdict.Language != tc.want {
				t.Errorf("answer language = %q, err = %v, want %q", verdict.Language, err, tc.want)
			}
		})
	}
}

// The live failure sent the bare es code with an expected text, which Azure
// refused with "Invalid language query".
func TestAzureEvaluateSpeechResolvesBareLanguage(t *testing.T) {
	wav := speechEvalTestWAV(1600) // 100 ms

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("language"); got != "es-ES" {
			t.Errorf("language = %q, want es-ES for the bare es of the live failure", got)
		}
		params := decodePronunciationHeader(t, r.Header.Get("Pronunciation-Assessment"))
		if params["ReferenceText"] != "hola" || params["EnableMiscue"] != "True" {
			t.Errorf("params = %+v, want the scripted spanish assessment", params)
		}
		if _, ok := params["EnableProsodyAssessment"]; ok {
			t.Errorf("the spanish assessment must not request prosody: %+v", params)
		}

		_, _ = io.WriteString(w, speechEvalTestResponse(80, ""))
	}))
	defer server.Close()

	answer, usage, err := speechEvalTestProvider(server.URL+azureSpeechEvalPath).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{
		WAVAudio:     wav,
		Language:     "es",
		ExpectedText: "hola",
	})
	if err != nil {
		t.Fatalf("EvaluateSpeech() error = %v", err)
	}
	if usage.AudioMillis != 100 {
		t.Errorf("audio millis = %d, want 100", usage.AudioMillis)
	}

	var verdict struct {
		Language string `json:"language"`
	}
	if err := json.Unmarshal([]byte(answer), &verdict); err != nil || verdict.Language != "es-ES" {
		t.Errorf("answer language = %q, err = %v, want the resolved es-ES", verdict.Language, err)
	}
}

func TestSpeechEvalLocale(t *testing.T) {
	cases := []struct {
		language string
		want     string
	}{
		{"es", "es-ES"},
		{"en", "en-US"},
		{"EN", "en-US"},
		{"de", "de-DE"},
		{"German", "de-DE"},
		{"german", "de-DE"},
		{"de-DE", "de-DE"},
		{"fr", "fr-FR"},
		{"French", "fr-FR"},
		{"Spanish (Spain)", "es-ES"},
		{"  Spanish   (Spain)  ", "es-ES"},
		{"Spanish", "es-ES"},
		{"English", "en-US"},
		{"pt_BR", "pt-BR"},
		{"PT-br", "pt-BR"},
		{"es-MX", "es-MX"},
		{"es-mx", "es-MX"},
		{"pt-PT", "pt-PT"},
		{"pt", "pt-PT"},
		{"nl", "nl-NL"},
		{"ja", "ja-JP"},
		{"ar", "ar-AE"},
		{"zh", "zh-CN"},
		{"zh-CN", "zh-CN"},
		{"zh_Hans", "zh-CN"},
		{"zh-hans", "zh-CN"},
		{"ZH-Hant", "zh-TW"},
		{"Chinese Simplified", "zh-CN"},
		{"Chinese Traditional", "zh-TW"},
		{"sr-Cyrl", "sr-RS"},
		{"sr-cyrl", "sr-RS"},
		{"Serbian", "sr-RS"},
		{"tlh-Latn", "tlh-Latn"},
		{"en-GB", "en-GB"},
		{"hu", "hu"},
		{"xx-YY", "xx-YY"},
		{"not-a-language", "not-a-language"},
		{"", ""},
		{"   ", ""},
	}
	for _, tc := range cases {
		if got := speechEvalLocale(tc.language); got != tc.want {
			t.Errorf("speechEvalLocale(%q) = %q, want %q", tc.language, got, tc.want)
		}
	}
}

func TestAzureEvaluateSpeechMapsTheDocumentedResponse(t *testing.T) {
	words := `,"Words":[{"Word":"hello","Offset":700000,"Duration":2600000,"Confidence":0.0,` +
		`"AccuracyScore":50.0,"ErrorType":"Mispronunciation","Phonemes":[` +
		`{"Phoneme":"h","AccuracyScore":98.0,"Offset":700000,"Duration":500000,` +
		`"NBestPhonemes":[{"Phoneme":"h","Score":100.0},{"Phoneme":"ə","Score":35.0}]},` +
		`{"Phoneme":"ɛ","AccuracyScore":47.0,"Offset":1200000,"Duration":500000,` +
		`"NBestPhonemes":[{"Phoneme":"ə","Score":100.0},{"Phoneme":"ɛ","Score":47.0}]}],` +
		`"Feedback":{"Prosody":{"Break":{"ErrorTypes":["None"],"UnexpectedBreak":{"Confidence":0.9},"MissingBreak":{"Confidence":0.0},"BreakLength":0},` +
		`"Intonation":{"ErrorTypes":["Monotone"],"Monotone":{"Confidence":0.8}}}}}]`
	// PronScore 84.6 rounds to 85, which is the native_like boundary.
	response := speechEvalTestResponse(84.6, words)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()

	answer, _, err := speechEvalTestProvider(server.URL).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{
		WAVAudio:     speechEvalTestWAV(8000),
		Language:     "en-US",
		ExpectedText: "hello",
	})
	if err != nil {
		t.Fatalf("EvaluateSpeech() error = %v", err)
	}

	var verdict struct {
		PhoneticHeard       string                 `json:"phonetic_heard"`
		IntendedText        string                 `json:"intended_text"`
		PronunciationScore  int                    `json:"pronunciation_score"`
		Verdict             string                 `json:"verdict"`
		PronunciationIssues []azureSpeechEvalIssue `json:"pronunciation_issues"`
		GrammarIssues       []string               `json:"grammar_issues"`
	}
	if err := json.Unmarshal([]byte(answer), &verdict); err != nil {
		t.Fatalf("answer is not JSON: %v", err)
	}
	if verdict.PhoneticHeard != "Hello." || verdict.IntendedText != "hello" {
		t.Errorf("heard/intended = %q/%q", verdict.PhoneticHeard, verdict.IntendedText)
	}
	if verdict.PronunciationScore != 85 || verdict.Verdict != "native_like" {
		t.Errorf("score/verdict = %d/%q", verdict.PronunciationScore, verdict.Verdict)
	}
	if verdict.GrammarIssues == nil || len(verdict.GrammarIssues) != 0 {
		t.Errorf("grammar issues = %#v, want a non-nil empty array", verdict.GrammarIssues)
	}
	if len(verdict.PronunciationIssues) != 4 {
		t.Fatalf("issues = %+v, want the word, phoneme and two prosody findings", verdict.PronunciationIssues)
	}
	if issue := verdict.PronunciationIssues[0]; issue.Segment != "hello" || issue.Expected != "hello" || issue.Heard != "ə" {
		t.Errorf("word issue = %+v", issue)
	}
	if issue := verdict.PronunciationIssues[1]; issue.Segment != "hello" || issue.Expected != "ɛ" || issue.Heard != "ə" {
		t.Errorf("phoneme issue = %+v", issue)
	}
	if !strings.Contains(answer, `"grammar_issues":[]`) {
		t.Errorf("the answer must carry an empty grammar array: %s", answer)
	}
}

// A phoneme scored without candidates says nothing about what was heard, so the
// issue must leave heard unset instead of repeating the expected phoneme, while
// the word fallback keeps working.
func TestAzureSpeechEvalIssuesWithoutNBestPhonemes(t *testing.T) {
	word := azureSpeechEvalWord{
		Word:     "hello",
		Phonemes: []azureSpeechEvalPhoneme{{Phoneme: "ɛ", AccuracyScore: 47.0}},
	}

	if heard := azureHeardWord(word); heard != "hello" {
		t.Errorf("azureHeardWord() = %q, want the word fallback", heard)
	}

	issues := azureSpeechEvalIssues(azureSpeechEvalNBest{Words: []azureSpeechEvalWord{word}})
	if len(issues) != 1 {
		t.Fatalf("issues = %+v, want only the phoneme finding", issues)
	}
	if issue := issues[0]; issue.Expected != "ɛ" || issue.Heard != "" {
		t.Errorf("phoneme issue = %+v, want an unset heard", issue)
	}

	encoded, err := json.Marshal(issues)
	if err != nil {
		t.Fatalf("marshal issues: %v", err)
	}
	if strings.Contains(string(encoded), `"heard"`) {
		t.Errorf("an issue without candidates must not claim heard: %s", encoded)
	}
}

func TestAzureSpeechEvalScoreAndVerdict(t *testing.T) {
	cases := []struct {
		score float64
		want  int
		label string
	}{
		{-5, 0, "needs_practice"},
		{59.4, 59, "needs_practice"},
		{59.5, 60, "acceptable"},
		{84.4, 84, "acceptable"},
		{84.5, 85, "native_like"},
		{100.4, 100, "native_like"},
	}
	for _, tc := range cases {
		answer := buildAzureSpeechEvalAnswer(insights.SpeechEvalRequest{Language: "en-US"}, azureSpeechEvalNBest{PronScore: tc.score}, "hello")
		if answer.PronunciationScore != tc.want || answer.Verdict != tc.label {
			t.Errorf("PronScore %v = %d/%q, want %d/%q", tc.score, answer.PronunciationScore, answer.Verdict, tc.want, tc.label)
		}
	}
}

func TestAzureEvaluateSpeechFailures(t *testing.T) {
	wav := speechEvalTestWAV(8000)

	t.Run("no match", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"RecognitionStatus":"NoMatch","NBest":[]}`)
		}))
		defer server.Close()

		_, usage, err := speechEvalTestProvider(server.URL).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "en-US"})
		if err == nil || !strings.Contains(err.Error(), "NoMatch") {
			t.Fatalf("error = %v, want the recognition status", err)
		}
		if usage.AudioMillis != 500 {
			t.Errorf("audio millis = %d, want the billable duration preserved", usage.AudioMillis)
		}
	})

	t.Run("http error is bounded and carries no credentials", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, strings.Repeat("upstream failed ", 200))
		}))
		defer server.Close()

		_, usage, err := speechEvalTestProvider(server.URL).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "en-US"})
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("error = %v, want the status", err)
		}
		if strings.Contains(err.Error(), "secret-key") {
			t.Error("the error must never carry the credential")
		}
		if len(err.Error()) > 1000 {
			t.Errorf("error text is not bounded: %d bytes", len(err.Error()))
		}
		if usage.AudioMillis != 0 {
			t.Errorf("audio millis = %d, want zero because Azure never accepted the clip", usage.AudioMillis)
		}
	})

	// The live failure: a bad language query is refused before Azure processes
	// the clip, so the refusal must not be billed as evaluated audio.
	t.Run("invalid language 400 is not billed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"InvalidLanguage","message":"Invalid language query. Expected: en-US"}}`)
		}))
		defer server.Close()

		_, usage, err := speechEvalTestProvider(server.URL).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "xx-YY"})
		if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "InvalidLanguage") {
			t.Fatalf("error = %v, want the bounded status and body", err)
		}
		if usage.AudioMillis != 0 {
			t.Errorf("audio millis = %d, want zero for the refused clip", usage.AudioMillis)
		}
	})

	t.Run("unusable success body keeps the duration", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"malformed json", `{"RecognitionStatus":`},
			{"empty nbest", `{"RecognitionStatus":"Success","NBest":[]}`},
			{"empty text", `{"RecognitionStatus":"Success","NBest":[{"Display":"   "}]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, tc.body)
				}))
				defer server.Close()

				_, usage, err := speechEvalTestProvider(server.URL).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "en-US"})
				if err == nil {
					t.Fatal("an unusable success body must fail")
				}
				if usage.AudioMillis != 500 {
					t.Errorf("audio millis = %d, want the billable duration preserved", usage.AudioMillis)
				}
			})
		}
	})

	t.Run("oversized response is refused", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"RecognitionStatus":"Success","Padding":"`)
			_, _ = io.WriteString(w, strings.Repeat("x", azureSpeechEvalMaxResponse))
			_, _ = io.WriteString(w, `"}`)
		}))
		defer server.Close()

		_, usage, err := speechEvalTestProvider(server.URL).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "en-US"})
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("error = %v, want the bounded body refusal", err)
		}
		if usage.AudioMillis != 500 {
			t.Errorf("audio millis = %d, want the billable duration preserved", usage.AudioMillis)
		}
	})

	t.Run("transport error spends no duration", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		endpoint := server.URL
		server.Close()

		_, usage, err := speechEvalTestProvider(endpoint).EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "en-US"})
		if err == nil {
			t.Fatal("a closed server must fail")
		}
		if usage.AudioMillis != 0 {
			t.Errorf("audio millis = %d, want zero because the clip never reached Azure", usage.AudioMillis)
		}
	})

	t.Run("empty audio", func(t *testing.T) {
		answer, usage, err := speechEvalTestProvider("https://example.invalid").EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{Language: "en-US"})
		if err == nil || answer != "" {
			t.Fatalf("answer/error = %q/%v, want a refusal", answer, err)
		}
		if usage.AudioMillis != 0 {
			t.Errorf("usage = %+v, want no billable duration", usage)
		}
	})

	t.Run("invalid audio", func(t *testing.T) {
		if _, _, err := speechEvalTestProvider("https://example.invalid").EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: []byte("not a wav"), Language: "en-US"}); err == nil {
			t.Fatal("invalid audio must be refused")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		p := speechEvalTestProvider("https://example.invalid")
		p.service.Options["speech_eval_model"] = "none"
		if _, _, err := p.EvaluateSpeech(context.Background(), insights.SpeechEvalRequest{WAVAudio: wav, Language: "en-US"}); err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("error = %v, want a disabled refusal", err)
		}
	})
}

func TestAzureSpeechEvalEndpoint(t *testing.T) {
	p := &AzureProvider{
		account: &insights.ProviderAccount{Credentials: insights.CredentialsConfig{APIKey: "key", Region: "westus"}},
	}
	endpoint, err := p.speechEvalEndpoint("fr-FR")
	if err != nil {
		t.Fatalf("speechEvalEndpoint() error = %v", err)
	}
	if !strings.HasPrefix(endpoint, "https://westus.stt.speech.microsoft.com/speech/recognition/conversation/cognitiveservices/v1?") ||
		!strings.Contains(endpoint, "format=detailed") || !strings.Contains(endpoint, "language=fr-FR") {
		t.Errorf("endpoint = %q", endpoint)
	}
}
