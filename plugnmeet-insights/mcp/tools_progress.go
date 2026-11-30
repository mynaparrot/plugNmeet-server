package mcp

import (
	"context"

	"github.com/mynaparrot/plugnmeet-insights"
)

const (
	ToolRecordLearningProgress = "record_learning_progress"

	// Concept mastery states.
	ProgressStatusIntroduced  = "introduced"
	ProgressStatusPracticing  = "practicing"
	ProgressStatusMastered    = "mastered"
	ProgressStatusNeedsReview = "needs_review"

	// progressNextStep keeps the lesson moving: recording progress must never be
	// the last thing the agent does after reviewing participant work.
	progressNextStep = "Continue the lesson: if the participant's answer needed correction or explanation, stay on the current item until it is clear; if the current item is complete and you have not yet presented the next question or exercise in this turn, introduce it now and read any new whiteboard prompt aloud so your voice matches the board."
)

func registerProgressTools(reg *Registry, deps ToolDependencies) {
	if deps.Progress == nil {
		return
	}

	reg.Register(&Tool{
		Kind: ToolKindServer,
		Spec: &insights.MCPToolSpec{
			Name: ToolRecordLearningProgress,
			Description: "Record what the participant has learned for the next session summary. " +
				"Call it when a concept is introduced, practised, mastered or needs review. " +
				"Recording progress does not end the turn: when reviewing participant work, also present or draw the next exercise, correction, or question in the same turn.",
			InputSchema: objectSchema(map[string]any{
				"concept": stringProp("The concept, e.g. \"past tense of irregular verbs\".", 120),
				"status":  enumProp("How well the participant knows it now.", ProgressStatusIntroduced, ProgressStatusPracticing, ProgressStatusMastered, ProgressStatusNeedsReview),
				"notes":   stringProp("Optional short note about the observation.", 500),
			}, "concept", "status"),
		},
		Handler: func(ctx context.Context, call ToolCall) (ToolResult, error) {
			entry := ProgressEntry{}
			if err := decodeArgs(call, &entry); err != nil {
				return errorResult(call, "%s", err.Error()), nil
			}
			if err := deps.Progress.RecordAILearningProgress(ctx, call.RoomID, entry); err != nil {
				return errorResult(call, "the progress could not be recorded: %s", err.Error()), nil
			}
			out := map[string]any{
				"saved":   true,
				"concept": entry.Concept,
				"status":  entry.Status,
			}
			switch entry.Status {
			case ProgressStatusMastered, ProgressStatusPracticing, ProgressStatusNeedsReview:
				out["next_step"] = progressNextStep
			}
			return resultJSON(call, out), nil
		},
	})
}
