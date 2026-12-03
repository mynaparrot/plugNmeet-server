package insightsservice

import (
	"context"
	"errors"
	"testing"

	"github.com/mynaparrot/plugnmeet-insights"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
)

// textOnlyProvider is a provider without a vision model or a text digester.
type textOnlyProvider struct{ insights.Provider }

// visionProvider adds the optional image transcription to a provider.
type visionProvider struct{ insights.Provider }

func (visionProvider) TranscribeImage(_ context.Context, image []byte, mimeType string) (string, uint32, uint32, error) {
	return "transcribed " + mimeType + " " + string(image), 7, 3, nil
}

// failingVisionProvider spends tokens and then fails, like a truncated answer.
type failingVisionProvider struct{ insights.Provider }

func (failingVisionProvider) TranscribeImage(_ context.Context, _ []byte, _ string) (string, uint32, uint32, error) {
	return "", 11, 5, errors.New("vision failed")
}

// digestProvider adds the optional text digest to a provider.
type digestProvider struct{ insights.Provider }

func (digestProvider) DigestText(_ context.Context, text string) (string, uint32, uint32, error) {
	return "digest of " + text, 13, 7, nil
}

func TestKnowledgeImageTranscriber(t *testing.T) {
	if transcriber := KnowledgeImageTranscriber(textOnlyProvider{}); transcriber != nil {
		t.Fatal("a provider without a vision model must not supply a transcriber")
	}

	var records [][2]uint32
	transcriber := KnowledgeImageTranscriber(visionProvider{}, func(p, c uint32) {
		records = append(records, [2]uint32{p, c})
	})
	if transcriber == nil {
		t.Fatal("a vision provider must supply a transcriber")
	}

	text, err := transcriber(context.Background(), []byte("png"), "image/png")
	if err != nil {
		t.Fatalf("transcriber returned %v", err)
	}
	if text != "transcribed image/png png" {
		t.Errorf("text = %q, want the provider answer", text)
	}
	if len(records) != 1 || records[0] != [2]uint32{7, 3} {
		t.Errorf("records = %v, want the vision tokens", records)
	}
}

func TestKnowledgeImageTranscriberRecordsTokensOnError(t *testing.T) {
	var records [][2]uint32
	transcriber := KnowledgeImageTranscriber(failingVisionProvider{}, func(p, c uint32) {
		records = append(records, [2]uint32{p, c})
	})

	if _, err := transcriber(context.Background(), []byte("png"), "image/png"); err == nil {
		t.Fatal("a failed vision call must return its error")
	}
	if len(records) != 1 || records[0] != [2]uint32{11, 5} {
		t.Errorf("records = %v, want the tokens of the failed call", records)
	}
}

func TestKnowledgeTextDigester(t *testing.T) {
	if digester := KnowledgeTextDigester(textOnlyProvider{}); digester != nil {
		t.Fatal("a provider without a text model must not supply a digester")
	}

	var records [][2]uint32
	digester := KnowledgeTextDigester(digestProvider{}, func(p, c uint32) {
		records = append(records, [2]uint32{p, c})
	})
	if digester == nil {
		t.Fatal("a text provider must supply a digester")
	}

	answer, err := digester(context.Background(), "notes")
	if err != nil || answer != "digest of notes" {
		t.Fatalf("digester = (%q, %v), want the provider answer", answer, err)
	}
	if len(records) != 1 || records[0] != [2]uint32{13, 7} {
		t.Errorf("records = %v, want the digest tokens", records)
	}
}

func TestRecordAIAgentKnowledgeTokens(t *testing.T) {
	store := newLiveCostStore(t)
	ctx := context.Background()
	cfg := newPricedInsightsConfig()
	log := testLogger()

	roomId := "room-knowledge"
	RecordAIAgentKnowledgeTokens(ctx, cfg, store, roomId, "", "summarize_model", 1000, 500, log)

	telemetry, err := store.GetAIAgentSessionTelemetry(ctx, roomId)
	if err != nil || telemetry == nil {
		t.Fatalf("telemetry = %+v (err %v), want the recorded tokens", telemetry, err)
	}
	if telemetry.SummaryInputTokens != 1000 || telemetry.SummaryOutputTokens != 500 {
		t.Errorf("summary tokens = (%d, %d), want (1000, 500)", telemetry.SummaryInputTokens, telemetry.SummaryOutputTokens)
	}
	costs, err := store.GetInsightsLiveCost(ctx, roomId)
	if err != nil {
		t.Fatal(err)
	}
	// summarize_model prices 1 per million input and 3 per million output tokens.
	if !floatEquals(costs[insightsstore.LiveCostFieldAIAgent], 0.0025) {
		t.Errorf("live ai_agent cost = %v, want 0.0025", costs[insightsstore.LiveCostFieldAIAgent])
	}

	// A room that brought its own provider records the tokens but no platform cost.
	customRoom := "room-knowledge-custom"
	RecordAIAgentKnowledgeTokens(ctx, cfg, store, customRoom, "openai", "summarize_model", 1000, 500, log)
	customTelemetry, err := store.GetAIAgentSessionTelemetry(ctx, customRoom)
	if err != nil || customTelemetry == nil {
		t.Fatalf("custom telemetry = %+v (err %v)", customTelemetry, err)
	}
	if customTelemetry.SummaryInputTokens != 1000 || customTelemetry.SummaryOutputTokens != 500 {
		t.Errorf("custom summary tokens = (%d, %d), want the tokens recorded", customTelemetry.SummaryInputTokens, customTelemetry.SummaryOutputTokens)
	}
	costs, err = store.GetInsightsLiveCost(ctx, customRoom)
	if err != nil {
		t.Fatal(err)
	}
	if costs[insightsstore.LiveCostFieldAIAgent] != 0 {
		t.Errorf("custom provider live cost = %v, want 0", costs[insightsstore.LiveCostFieldAIAgent])
	}

	// Nothing is booked without tokens.
	RecordAIAgentKnowledgeTokens(ctx, cfg, store, "room-empty", "", "summarize_model", 0, 0, log)
	if telemetry, _ := store.GetAIAgentSessionTelemetry(ctx, "room-empty"); telemetry != nil {
		t.Errorf("telemetry = %+v, want none without tokens", telemetry)
	}
}

// The image reading of a prefetch is priced apart from its text digest, at the
// summarize rate until a vision_model price is configured.
func TestRecordAIAgentVisionTokens(t *testing.T) {
	store := newLiveCostStore(t)
	ctx := context.Background()
	cfg := newPricedInsightsConfig()
	log := testLogger()

	roomId := "room-vision"
	RecordAIAgentVisionTokens(ctx, cfg, store, roomId, "", "summarize_model", 1000, 500, log)

	telemetry, err := store.GetAIAgentSessionTelemetry(ctx, roomId)
	if err != nil || telemetry == nil {
		t.Fatalf("telemetry = %+v (err %v), want the recorded tokens", telemetry, err)
	}
	if telemetry.VisionInputTokens != 1000 || telemetry.VisionOutputTokens != 500 {
		t.Errorf("vision tokens = (%d, %d), want (1000, 500)", telemetry.VisionInputTokens, telemetry.VisionOutputTokens)
	}
	if telemetry.SummaryInputTokens != 0 || telemetry.SummaryOutputTokens != 0 {
		t.Errorf("summary tokens = (%d, %d), want the digest role to stay untouched",
			telemetry.SummaryInputTokens, telemetry.SummaryOutputTokens)
	}
	// summarize_model prices 1 per million input and 3 per million output tokens.
	if costs, err := store.GetInsightsLiveCost(ctx, roomId); err != nil {
		t.Fatal(err)
	} else if !floatEquals(costs[insightsstore.LiveCostFieldAIAgent], 0.0025) {
		t.Errorf("live ai_agent cost = %v, want 0.0025", costs[insightsstore.LiveCostFieldAIAgent])
	}
}
