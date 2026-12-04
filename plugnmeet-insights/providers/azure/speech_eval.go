package azure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/mynaparrot/plugnmeet-insights"
)

const (
	azureSpeechEvalPath        = "/speech/recognition/conversation/cognitiveservices/v1"
	azureSpeechEvalContentType = "audio/wav; codecs=audio/pcm; samplerate=16000"
	azureSpeechEvalMaxIssues   = 10
	azureSpeechEvalMaxBody     = 512
	// azureSpeechEvalMaxResponse bounds a successful body: a short-audio result
	// of at most 30 seconds stays far below this.
	azureSpeechEvalMaxResponse = 1 << 20
	azureSpeechEvalWeakScore   = 60.0
	azureSpeechEvalBreakScore  = 0.75
)

var _ insights.SpeechEvaluatorProvider = (*AzureProvider)(nil)

// EvaluateSpeech judges one participant utterance with Azure Pronunciation
// Assessment over the short-audio REST API.
func (p *AzureProvider) EvaluateSpeech(ctx context.Context, req insights.SpeechEvalRequest) (string, insights.SpeechEvalUsage, error) {
	if len(req.WAVAudio) == 0 {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("the audio is empty")
	}
	if p == nil || p.account == nil {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("azure speech evaluation account is not configured")
	}
	if insights.SpeechEvalDisabled(p.service) {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("speech evaluation is disabled by the speech_eval_model option")
	}
	if strings.TrimSpace(p.account.Credentials.APIKey) == "" {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("azure speech evaluation requires an api key")
	}

	// The tool accepts bare codes and names, while the short-audio endpoint only
	// accepts a locale, so the rest of the call uses the resolved language.
	req.Language = speechEvalLocale(req.Language)

	endpoint, err := p.speechEvalEndpoint(req.Language)
	if err != nil {
		return "", insights.SpeechEvalUsage{}, err
	}
	audioMillis, err := pcm16WAVMillis(req.WAVAudio)
	if err != nil {
		return "", insights.SpeechEvalUsage{}, err
	}

	params, err := azureSpeechEvalParams(req.Language, req.ExpectedText)
	if err != nil {
		return "", insights.SpeechEvalUsage{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(req.WAVAudio))
	if err != nil {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("failed to create azure speech evaluation request: %w", err)
	}
	httpReq.Header.Set("Ocp-Apim-Subscription-Key", p.account.Credentials.APIKey)
	httpReq.Header.Set("Content-Type", azureSpeechEvalContentType)
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Pronunciation-Assessment", base64.StdEncoding.EncodeToString(params))

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("failed to execute azure speech evaluation request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, azureSpeechEvalMaxBody+1))
		return "", insights.SpeechEvalUsage{}, fmt.Errorf("azure speech evaluation request failed with status %d: %s", resp.StatusCode, boundedAzureBody(body))
	}

	// Azure only bills the clip once it accepted it, so the duration is reported
	// from HTTP 200 onwards, whatever the recognized result turns out to be.
	usage := insights.SpeechEvalUsage{AudioMillis: audioMillis}

	body, err := io.ReadAll(io.LimitReader(resp.Body, azureSpeechEvalMaxResponse+1))
	if err != nil {
		return "", usage, fmt.Errorf("failed to read azure speech evaluation response: %w", err)
	}
	if len(body) > azureSpeechEvalMaxResponse {
		return "", usage, fmt.Errorf("the azure speech evaluation response exceeds %d bytes", azureSpeechEvalMaxResponse)
	}

	var result azureSpeechEvalResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return "", usage, fmt.Errorf("failed to decode azure speech evaluation response: %w", err)
	}
	if result.RecognitionStatus != "Success" {
		return "", usage, fmt.Errorf("azure speech evaluation did not succeed: RecognitionStatus %q", result.RecognitionStatus)
	}
	if len(result.NBest) == 0 {
		return "", usage, fmt.Errorf("azure speech evaluation returned no recognized text")
	}

	nbest := result.NBest[0]
	recognized := firstNonEmpty(nbest.Display, result.DisplayText, nbest.Lexical, nbest.ITN, nbest.MaskedITN)
	if strings.TrimSpace(recognized) == "" {
		return "", usage, fmt.Errorf("azure speech evaluation returned an empty recognized text")
	}

	answer, err := json.Marshal(buildAzureSpeechEvalAnswer(req, nbest, recognized))
	if err != nil {
		return "", usage, fmt.Errorf("failed to marshal azure speech evaluation answer: %w", err)
	}

	return string(answer), usage, nil
}

// speechEvalEndpoint resolves the account endpoint, or derives the regional
// short-audio endpoint from the credentials, and adds the required query.
func (p *AzureProvider) speechEvalEndpoint(language string) (string, error) {
	endpoint := strings.TrimSpace(p.account.GetOptionsString("endpoint", ""))
	if endpoint == "" {
		region := strings.TrimSpace(p.account.Credentials.Region)
		if region == "" {
			return "", fmt.Errorf("azure speech evaluation requires a region or an endpoint")
		}
		endpoint = fmt.Sprintf("https://%s.stt.speech.microsoft.com%s", region, azureSpeechEvalPath)
	}

	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("the azure speech evaluation endpoint is invalid")
	}
	q := u.Query()
	q.Set("language", language)
	q.Set("format", "detailed")
	u.RawQuery = q.Encode()

	return u.String(), nil
}

type azurePronunciationAssessment struct {
	GradingSystem           string `json:"GradingSystem"`
	Granularity             string `json:"Granularity"`
	Dimension               string `json:"Dimension"`
	ReferenceText           string `json:"ReferenceText,omitempty"`
	EnableMiscue            string `json:"EnableMiscue,omitempty"`
	EnableProsodyAssessment string `json:"EnableProsodyAssessment,omitempty"`
	NBestPhonemeCount       int    `json:"NBestPhonemeCount,omitempty"`
}

// azureSpeechEvalParams builds the pronunciation assessment header: scripted
// assessment enables miscue, prosody is only requested where Azure serves it,
// and the phoneme candidates are what the issue mapping reports as heard.
func azureSpeechEvalParams(language, expectedText string) ([]byte, error) {
	params := azurePronunciationAssessment{
		GradingSystem:     "HundredMark",
		Granularity:       "Phoneme",
		Dimension:         "Comprehensive",
		NBestPhonemeCount: 3,
	}
	if expectedText = strings.TrimSpace(expectedText); expectedText != "" {
		params.ReferenceText = expectedText
		params.EnableMiscue = "True"
	}
	if strings.EqualFold(strings.TrimSpace(language), "en-US") {
		params.EnableProsodyAssessment = "True"
	}

	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the azure pronunciation assessment parameters: %w", err)
	}
	return encoded, nil
}

// pcm16WAVMillis returns the PCM duration of a WAV buffer from its data chunk,
// independent of the HTTP latency and of the duration Azure reports.
func pcm16WAVMillis(data []byte) (uint64, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, fmt.Errorf("the audio is not a RIFF/WAVE file")
	}

	var (
		audioFormat uint16 = 1
		channels    uint16 = 1
		sampleRate  uint32 = 16000
		bitsPer     uint16 = 16
		dataSize    uint64
	)
	for offset := 12; offset+8 <= len(data); {
		id := string(data[offset : offset+4])
		size := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		offset += 8

		available := size
		if remaining := uint64(len(data) - offset); available > remaining {
			available = remaining
		}
		switch id {
		case "fmt ":
			if available < 16 {
				return 0, fmt.Errorf("the WAV fmt chunk is truncated")
			}
			audioFormat = binary.LittleEndian.Uint16(data[offset:])
			channels = binary.LittleEndian.Uint16(data[offset+2:])
			sampleRate = binary.LittleEndian.Uint32(data[offset+4:])
			bitsPer = binary.LittleEndian.Uint16(data[offset+14:])
		case "data":
			dataSize = available
		}

		next := offset + int(available)
		if size%2 == 1 && next < len(data) {
			next++
		}
		if next <= offset {
			break
		}
		offset = next
	}

	if dataSize == 0 {
		return 0, fmt.Errorf("the WAV file has no audio data")
	}
	if audioFormat != 1 {
		return 0, fmt.Errorf("the WAV audio is not PCM")
	}
	frameBytes := uint32(channels) * uint32(bitsPer) / 8
	if sampleRate == 0 || frameBytes == 0 {
		return 0, fmt.Errorf("the WAV format is invalid")
	}

	return dataSize * 1000 / (uint64(sampleRate) * uint64(frameBytes)), nil
}

type azureSpeechEvalResponse struct {
	RecognitionStatus string                 `json:"RecognitionStatus"`
	DisplayText       string                 `json:"DisplayText"`
	NBest             []azureSpeechEvalNBest `json:"NBest"`
}

type azureSpeechEvalNBest struct {
	Confidence        float64               `json:"Confidence"`
	Lexical           string                `json:"Lexical"`
	ITN               string                `json:"ITN"`
	MaskedITN         string                `json:"MaskedITN"`
	Display           string                `json:"Display"`
	AccuracyScore     float64               `json:"AccuracyScore"`
	FluencyScore      float64               `json:"FluencyScore"`
	ProsodyScore      float64               `json:"ProsodyScore"`
	CompletenessScore float64               `json:"CompletenessScore"`
	PronScore         float64               `json:"PronScore"`
	Words             []azureSpeechEvalWord `json:"Words"`
}

type azureSpeechEvalWord struct {
	Word          string                   `json:"Word"`
	AccuracyScore float64                  `json:"AccuracyScore"`
	ErrorType     string                   `json:"ErrorType"`
	Phonemes      []azureSpeechEvalPhoneme `json:"Phonemes"`
	Feedback      azureSpeechEvalFeedback  `json:"Feedback"`
}

type azureSpeechEvalFeedback struct {
	Prosody azureSpeechEvalProsody `json:"Prosody"`
}

type azureSpeechEvalProsody struct {
	Break      azureSpeechEvalBreak      `json:"Break"`
	Intonation azureSpeechEvalIntonation `json:"Intonation"`
}

type azureSpeechEvalBreak struct {
	ErrorTypes      []string `json:"ErrorTypes"`
	UnexpectedBreak struct {
		Confidence float64 `json:"Confidence"`
	} `json:"UnexpectedBreak"`
	MissingBreak struct {
		Confidence float64 `json:"Confidence"`
	} `json:"MissingBreak"`
}

type azureSpeechEvalIntonation struct {
	ErrorTypes []string `json:"ErrorTypes"`
}

type azureSpeechEvalPhoneme struct {
	Phoneme       string                        `json:"Phoneme"`
	AccuracyScore float64                       `json:"AccuracyScore"`
	NBestPhonemes []azureSpeechEvalNBestPhoneme `json:"NBestPhonemes"`
}

type azureSpeechEvalNBestPhoneme struct {
	Phoneme string  `json:"Phoneme"`
	Score   float64 `json:"Score"`
}

type azureSpeechEvalAnswer struct {
	Language            string                 `json:"language"`
	PhoneticHeard       string                 `json:"phonetic_heard"`
	IntendedText        string                 `json:"intended_text"`
	PronunciationScore  int                    `json:"pronunciation_score"`
	Verdict             string                 `json:"verdict"`
	PronunciationIssues []azureSpeechEvalIssue `json:"pronunciation_issues"`
	GrammarIssues       []string               `json:"grammar_issues"`
}

type azureSpeechEvalIssue struct {
	Segment  string `json:"segment,omitempty"`
	Heard    string `json:"heard,omitempty"`
	Expected string `json:"expected,omitempty"`
	Tip      string `json:"tip,omitempty"`
}

func buildAzureSpeechEvalAnswer(req insights.SpeechEvalRequest, nbest azureSpeechEvalNBest, recognized string) azureSpeechEvalAnswer {
	score := int(math.Round(min(max(nbest.PronScore, 0), 100)))
	intended := strings.TrimSpace(req.ExpectedText)
	if intended == "" {
		intended = recognized
	}

	return azureSpeechEvalAnswer{
		Language:            strings.TrimSpace(req.Language),
		PhoneticHeard:       recognized,
		IntendedText:        intended,
		PronunciationScore:  score,
		Verdict:             azureSpeechVerdict(score),
		PronunciationIssues: azureSpeechEvalIssues(nbest),
		GrammarIssues:       []string{},
	}
}

func azureSpeechVerdict(score int) string {
	switch {
	case score >= 85:
		return "native_like"
	case score >= 60:
		return "acceptable"
	}
	return "needs_practice"
}

// azureSpeechEvalIssues maps the word, phoneme and prosody findings into the
// shared issue shape, capped like the telemetry keeps them.
func azureSpeechEvalIssues(nbest azureSpeechEvalNBest) []azureSpeechEvalIssue {
	issues := make([]azureSpeechEvalIssue, 0, azureSpeechEvalMaxIssues)
	add := func(issue azureSpeechEvalIssue) {
		if len(issues) < azureSpeechEvalMaxIssues {
			issues = append(issues, issue)
		}
	}

	monotone := false
	for _, word := range nbest.Words {
		if len(issues) >= azureSpeechEvalMaxIssues {
			break
		}

		segment := strings.TrimSpace(word.Word)
		errorType := strings.TrimSpace(word.ErrorType)
		hasError := errorType != "" && !strings.EqualFold(errorType, "None")

		if hasError {
			issue := azureSpeechEvalIssue{Segment: segment, Expected: segment, Tip: azureSpeechEvalErrorTip(errorType)}
			switch {
			case strings.EqualFold(errorType, "Insertion"):
				issue.Heard = segment
				issue.Expected = ""
			case strings.EqualFold(errorType, "Omission"):
				issue.Expected = segment
			default:
				issue.Heard = azureHeardWord(word)
			}
			if strings.EqualFold(errorType, "Monotone") {
				monotone = true
			}
			add(issue)
		}

		if phoneme, ok := azureWeakestPhoneme(word); ok {
			if score := phoneme.AccuracyScore; score > 0 && score < azureSpeechEvalWeakScore {
				add(azureSpeechEvalIssue{
					Segment:  segment,
					Heard:    azureHeardPhoneme(phoneme),
					Expected: phoneme.Phoneme,
					Tip:      fmt.Sprintf("The sound %q scored %.0f/100.", phoneme.Phoneme, score),
				})
			}
		}
		if !hasError && word.AccuracyScore > 0 && word.AccuracyScore < azureSpeechEvalWeakScore {
			add(azureSpeechEvalIssue{
				Segment:  segment,
				Heard:    azureHeardWord(word),
				Expected: segment,
				Tip:      fmt.Sprintf("The word scored %.0f/100.", word.AccuracyScore),
			})
		}

		prosody := word.Feedback.Prosody
		if !strings.EqualFold(errorType, "UnexpectedBreak") && prosody.Break.UnexpectedBreak.Confidence >= azureSpeechEvalBreakScore {
			add(azureSpeechEvalIssue{Segment: segment, Tip: "There is an unexpected pause before this word."})
		}
		if !strings.EqualFold(errorType, "MissingBreak") && prosody.Break.MissingBreak.Confidence >= azureSpeechEvalBreakScore {
			add(azureSpeechEvalIssue{Segment: segment, Tip: "A pause is missing before this word."})
		}
		if !monotone && azureMonotone(prosody.Intonation) {
			monotone = true
			add(azureSpeechEvalIssue{Segment: segment, Tip: "The intonation was flat."})
		}
	}

	return issues
}

func azureSpeechEvalErrorTip(errorType string) string {
	switch {
	case strings.EqualFold(errorType, "Mispronunciation"):
		return "The word was not pronounced clearly."
	case strings.EqualFold(errorType, "Omission"):
		return "The word was omitted."
	case strings.EqualFold(errorType, "Insertion"):
		return "The word was not in the expected text."
	case strings.EqualFold(errorType, "UnexpectedBreak"):
		return "There is an unexpected pause before this word."
	case strings.EqualFold(errorType, "MissingBreak"):
		return "A pause is missing before this word."
	case strings.EqualFold(errorType, "Monotone"):
		return "The intonation was flat."
	}
	return fmt.Sprintf("Azure flagged %q.", errorType)
}

// azureWeakestPhoneme returns the lowest scoring phoneme of a word, which is
// the most useful one to report.
func azureWeakestPhoneme(word azureSpeechEvalWord) (azureSpeechEvalPhoneme, bool) {
	var weakest azureSpeechEvalPhoneme
	found := false
	for _, phoneme := range word.Phonemes {
		if !found || phoneme.AccuracyScore < weakest.AccuracyScore {
			weakest = phoneme
			found = true
		}
	}
	return weakest, found
}

func azureHeardWord(word azureSpeechEvalWord) string {
	if phoneme, ok := azureWeakestPhoneme(word); ok {
		if heard := azureHeardPhoneme(phoneme); heard != "" {
			return heard
		}
	}
	return strings.TrimSpace(word.Word)
}

// azureHeardPhoneme returns the most likely phoneme Azure heard. Without
// candidates there is nothing heard to report, so it stays empty instead of
// repeating the expected phoneme.
func azureHeardPhoneme(phoneme azureSpeechEvalPhoneme) string {
	if len(phoneme.NBestPhonemes) > 0 {
		return strings.TrimSpace(phoneme.NBestPhonemes[0].Phoneme)
	}
	return ""
}

func azureMonotone(intonation azureSpeechEvalIntonation) bool {
	for _, errorType := range intonation.ErrorTypes {
		if strings.EqualFold(strings.TrimSpace(errorType), "Monotone") {
			return true
		}
	}
	return false
}

func boundedAzureBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > azureSpeechEvalMaxBody {
		text = text[:azureSpeechEvalMaxBody]
	}
	return text
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
