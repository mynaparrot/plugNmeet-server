package mcp

import (
	"context"
	"strings"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
)

const (
	ToolEvaluateSpeech = "evaluate_speech"

	// speechEvalToolTimeout leaves room for one audio-model round trip.
	speechEvalToolTimeout = 30 * time.Second

	// The schema advertises the same caps; they are enforced here because a
	// model can send anything.
	speechEvalLanguageMaxRunes     = 64
	speechEvalExpectedTextMaxRunes = 500
)

// registerSpeechEvalTools declares the pronunciation examiner. It needs both
// the captured audio and the model that judges it, so it stays absent until the
// provider implements audio input.
func registerSpeechEvalTools(reg *Registry, deps ToolDependencies) {
	if deps.SpeechEvaluator == nil || deps.LatestUserSpeechWAV == nil {
		return
	}

	reg.Register(&Tool{
		Kind:    ToolKindServer,
		Timeout: speechEvalToolTimeout,
		Spec: &insights.MCPToolSpec{
			Name: ToolEvaluateSpeech,
			Description: "Listen to the participant's latest spoken utterance with a strict native examiner and get an objective report of what was actually pronounced. " +
				"Call it before you praise or correct how the participant pronounced or spoke a word or phrase in any language, instead of guessing from the transcript. " +
				"It judges the audio of the most recent participant turn, so it can only be called after they spoke.",
			InputSchema: objectSchema(map[string]any{
				"language":      stringProp("BCP-47 tag or language name to judge as a native speaker of, e.g. \"es\", \"es-MX\", \"en-US\", \"Japanese\".", speechEvalLanguageMaxRunes),
				"expected_text": stringProp("The word or phrase the participant is practising, when the exercise targets a specific utterance.", speechEvalExpectedTextMaxRunes),
			}, "language"),
		},
		Handler: func(ctx context.Context, call ToolCall) (ToolResult, error) {
			var args struct {
				Language     string `json:"language"`
				ExpectedText string `json:"expected_text"`
			}
			if err := decodeArgs(call, &args); err != nil {
				return errorResult(call, "%s", err.Error()), nil
			}
			language := truncateRunes(strings.Join(strings.Fields(args.Language), " "), speechEvalLanguageMaxRunes)
			if language == "" {
				return errorResult(call, "language is required: pass the language to judge as a native speaker of, e.g. \"es\" or \"en-US\"."), nil
			}

			audio, speakerUserID, err := deps.LatestUserSpeechWAV()
			if err != nil {
				return errorResult(call, "there is no participant speech to evaluate: %s", err.Error()), nil
			}

			answer, err := deps.SpeechEvaluator(ctx, insights.SpeechEvalRequest{
				WAVAudio:      audio,
				Language:      language,
				ExpectedText:  truncateRunes(strings.Join(strings.Fields(args.ExpectedText), " "), speechEvalExpectedTextMaxRunes),
				SpeakerUserID: speakerUserID,
			})
			if err != nil {
				return errorResult(call, "the speech evaluation failed: %s", err.Error()), nil
			}
			answer = strings.TrimSpace(answer)
			if answer == "" {
				return errorResult(call, "%q returned no result. Do not retry it.", ToolEvaluateSpeech), nil
			}

			return ToolResult{CallID: call.CallID, ToolName: call.ToolName, OutputJSON: answer}, nil
		},
	})
}
