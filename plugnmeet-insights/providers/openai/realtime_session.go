package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/realtime"
	"github.com/sirupsen/logrus"
)

const (
	defaultRealtimeAgentModel = string(realtime.RealtimeSessionCreateRequestModelGPTRealtime2_1Mini)
	defaultRealtimeAgentVoice = "marin"
	// defaultRealtimeInputTranscriptionModel is gpt-transcribe because gpt-live-transcribe
	// rejects turn detection with server_vad/semantic_vad.
	defaultRealtimeInputTranscriptionModel = string(realtime.AudioTranscriptionModelGPTTranscribe)
	realtimeEventBuffer                    = 256

	minRealtimeSpeakingRate = 0.25
	maxRealtimeSpeakingRate = 1.5

	realtimeContentTypeText  = "input_text"
	realtimeContentTypeImage = "input_image"
	realtimeAudioFormatPCM   = "audio/pcm"
)

var errRealtimeAgentSessionClosed = errors.New("openai: realtime session is closed")

// realtimeAgentConn is the subset of *realtime.RealtimeConnection used here, so
// the session stays testable without a socket.
type realtimeAgentConn interface {
	Send(ctx context.Context, event realtime.RealtimeClientEventUnionParam) error
	Recv(ctx context.Context) (realtime.RealtimeServerEventUnion, error)
	Close() error
}

// createRealtimeAgentSession opens an OpenAI Realtime session. It works with
// OpenAI models and with OpenAI-compatible self-hosted servers.
func (p *OpenAIProvider) createRealtimeAgentSession(ctx context.Context, model string, opts *insights.RealtimeSessionOptions) (insights.RealtimeSession, error) {
	turnDetectionMode := p.realtimeOption(opts, "turn_detection", transcriptionTurnDetectionSemanticVAD)
	transcriptionModel := p.realtimeOption(opts, "input_transcription_model", defaultRealtimeInputTranscriptionModel)

	voice := opts.Voice
	if voice == "" {
		voice = p.serviceOption("default_voice", defaultRealtimeAgentVoice)
	}

	connectOpts := append(p.realtimeRequestOptions(), option.WithQuery("model", model))
	conn, err := p.openAiClient.Realtime.Connect(ctx, realtime.RealtimeConnectionOptions{}, connectOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to openai realtime session: %w", err)
	}

	sessionUpdate := realtime.RealtimeClientEventParamOfSessionUpdate(
		buildRealtimeSessionConfig(model, opts, turnDetectionMode, transcriptionModel, voice),
	)
	if err = conn.Send(ctx, sessionUpdate); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to configure openai realtime session: %w", err)
	}

	s := newRealtimeAgentSession(conn, p.logger)
	s.wg.Add(1)
	go s.readLoop()
	go s.supervise(ctx, opts.MaxSessionDuration)

	return s, nil
}

// buildRealtimeSessionConfig maps provider-agnostic options onto a session.update.
func buildRealtimeSessionConfig(model string, opts *insights.RealtimeSessionOptions, turnDetectionMode, transcriptionModel, voice string) realtime.RealtimeSessionCreateRequestParam {
	cfg := realtime.RealtimeSessionCreateRequestParam{
		Model:            realtime.RealtimeSessionCreateRequestModel(model),
		OutputModalities: []string{"audio"},
		Audio: realtime.RealtimeAudioConfigParam{
			Input: realtime.RealtimeAudioConfigInputParam{
				Format:        realtimePCMFormat(),
				TurnDetection: realtimeTurnDetection(turnDetectionMode),
				// Near-field suppression keeps keyboard clicks and room noise out
				// of the VAD, which reacts to them as speech.
				NoiseReduction: realtime.RealtimeAudioConfigInputNoiseReductionParam{
					Type: realtime.NoiseReductionTypeNearField,
				},
			},
			Output: realtime.RealtimeAudioConfigOutputParam{
				Format: realtimePCMFormat(),
				Speed:  realtimeSpeakingRate(opts.SpeakingRate),
			},
		},
	}

	if opts.SystemInstruction != "" {
		cfg.Instructions = param.NewOpt(opts.SystemInstruction)
	}

	if realtimeTranscriptionEnabled(transcriptionModel) {
		// No language is pinned: the participant may answer in the target
		// language, in the explanation language, or switch between them, so the
		// model has to auto-detect every turn instead of transcribing the whole
		// session as one language.
		cfg.Audio.Input.Transcription = realtime.AudioTranscriptionParam{
			Model: realtime.AudioTranscriptionModel(transcriptionModel),
		}
	}

	if voice != "" {
		cfg.Audio.Output.Voice = realtime.RealtimeAudioConfigOutputVoiceUnionParam{OfString: param.NewOpt(voice)}
	}

	if tools := buildRealtimeTools(opts.Tools); len(tools) > 0 {
		cfg.Tools = tools
	}

	return cfg
}

func realtimePCMFormat() realtime.RealtimeAudioFormatsUnionParam {
	return realtime.RealtimeAudioFormatsUnionParam{OfAudioPCM: &realtime.RealtimeAudioFormatsAudioPCMParam{
		Rate: defaultRealtimeSampleRate,
		Type: realtimeAudioFormatPCM,
	}}
}

// realtimeTurnDetection returns an empty union (eldided) when the model must be
// driven manually, which is what "none"/"manual"/"null" ask for.
func realtimeTurnDetection(mode string) realtime.RealtimeAudioInputTurnDetectionUnionParam {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case transcriptionTurnDetectionServerVAD:
		// The louder threshold keeps short clicks and taps from ending the user
		// turn before real speech arrives, and the 500ms silence window matches
		// the provider default so a short answer still ends the turn quickly.
		return realtime.RealtimeAudioInputTurnDetectionUnionParam{OfServerVad: &realtime.RealtimeAudioInputTurnDetectionServerVadParam{
			Threshold:         param.NewOpt(0.65),
			PrefixPaddingMs:   param.NewOpt[int64](300),
			SilenceDurationMs: param.NewOpt[int64](500),
			CreateResponse:    param.NewOpt(true),
			InterruptResponse: param.NewOpt(true),
		}}
	case "", transcriptionTurnDetectionSemanticVAD:
		// "auto" is the balanced default: it answers as soon as the participant
		// stops, while NearField noise reduction still keeps far-field background
		// noise out of the VAD. "low" waits up to 8s for the user to keep talking,
		// which stalls every short answer.
		return realtime.RealtimeAudioInputTurnDetectionUnionParam{OfSemanticVad: &realtime.RealtimeAudioInputTurnDetectionSemanticVadParam{
			Eagerness:         "auto",
			CreateResponse:    param.NewOpt(true),
			InterruptResponse: param.NewOpt(true),
		}}
	default:
		return realtime.RealtimeAudioInputTurnDetectionUnionParam{}
	}
}

func realtimeTranscriptionEnabled(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "", transcriptionTurnDetectionNone, transcriptionTurnDetectionDisabled, "off":
		return false
	default:
		return true
	}
}

func realtimeSpeakingRate(rate float32) param.Opt[float64] {
	if rate <= 0 {
		return param.Opt[float64]{}
	}

	speed := float64(rate)
	if speed < minRealtimeSpeakingRate {
		speed = minRealtimeSpeakingRate
	}
	if speed > maxRealtimeSpeakingRate {
		speed = maxRealtimeSpeakingRate
	}

	return param.NewOpt(speed)
}

func buildRealtimeTools(tools []*insights.MCPToolSpec) []realtime.RealtimeToolsConfigUnionParam {
	params := make([]realtime.RealtimeToolsConfigUnionParam, 0, len(tools))
	for _, tool := range tools {
		if tool == nil || tool.Name == "" {
			continue
		}
		function := realtime.RealtimeFunctionToolParam{
			Name:        param.NewOpt(tool.Name),
			Description: param.NewOpt(tool.Description),
			Parameters:  tool.InputSchema,
			Type:        realtime.RealtimeFunctionToolTypeFunction,
		}
		params = append(params, realtime.RealtimeToolsConfigUnionParam{OfFunction: &function})
	}
	return params
}

// formatToolOutputJSON normalizes a tool result into the JSON string providers
// expect on a function_call_output item.
func formatToolOutputJSON(resultJSON string, isError bool) string {
	const fallback = `{"error":"tool call failed"}`

	if !isError {
		if strings.TrimSpace(resultJSON) == "" {
			return "{}"
		}
		return resultJSON
	}

	if strings.TrimSpace(resultJSON) == "" {
		return fallback
	}

	payload, err := json.Marshal(map[string]string{"error": resultJSON})
	if err != nil {
		return fallback
	}
	return string(payload)
}

// formatRealtimeToolOutputJSON adds the write hint to a tool result, the way the Gemini provider does:
// the model must know that the action already reached the participant's screen. Read results and failures stay untouched,
// and so does a result that is not a JSON object or already carries a status.
func formatRealtimeToolOutputJSON(toolName, resultJSON string, isError bool) string {
	output := formatToolOutputJSON(resultJSON, isError)
	if isError || insights.IsReadOnlyTool(toolName) {
		return output
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(output), &payload); err != nil || payload == nil {
		return output
	}
	if _, ok := payload["status"]; ok {
		return output
	}
	payload["status"] = insights.WriteToolHint

	enriched, err := json.Marshal(payload)
	if err != nil {
		return output
	}
	return string(enriched)
}

func defaultArgsJSON(args string) string {
	if strings.TrimSpace(args) == "" {
		return "{}"
	}
	return args
}

// translateRealtimeServerEvent maps one server event onto zero or more events.
func translateRealtimeServerEvent(msg realtime.RealtimeServerEventUnion) []insights.RealtimeEvent {
	var events []insights.RealtimeEvent

	switch msg.Type {
	case "input_audio_buffer.speech_started":
		events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventInterrupted})

	case "input_audio_buffer.speech_stopped":
		// VAD closed the user turn: the model composes the answer now, which is
		// known before response.created arrives.
		events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventThinking})

	case "conversation.item.input_audio_transcription.delta":
		if delta := msg.OfConversationItemInputAudioTranscriptionDeltaEvent.Delta; delta != "" {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: delta})
		}

	case "conversation.item.input_audio_transcription.completed":
		if transcript := msg.OfConversationItemInputAudioTranscriptionCompletedEvent.Transcript; transcript != "" {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptUser, Text: transcript, Final: true})
		}

	case "response.output_audio_transcript.delta":
		if delta := msg.OfResponseAudioTranscriptDeltaEvent.Delta; delta != "" {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: delta})
		}

	case "response.output_audio_transcript.done":
		if transcript := msg.OfResponseAudioTranscriptDoneEvent.Transcript; transcript != "" {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventTranscriptAgent, Text: transcript, Final: true})
		}

	case "response.output_audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(msg.OfResponseAudioDeltaEvent.Delta)
		if err == nil && len(pcm) > 0 {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventAudioDelta, AudioPCM24k: pcm})
		}

	case "response.function_call_arguments.done":
		ev := msg.OfResponseFunctionCallArgumentsDoneEvent
		events = append(events, insights.RealtimeEvent{
			Type:     insights.RealtimeEventToolCall,
			CallID:   ev.CallID,
			ToolName: ev.Name,
			ArgsJSON: defaultArgsJSON(ev.Arguments),
		})

	case "response.created":
		events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventThinking})

	case "response.done":
		events = append(events, translateRealtimeResponseDone(msg.OfResponseDoneEvent)...)

	case "error":
		ev := msg.OfRealtimeErrorEvent
		if isRecoverableRealtimeError(ev.Error.Code) {
			// A benign race: the session is still alive, so it must not be
			// reported as an error.
			return nil
		}
		events = append(events, insights.RealtimeEvent{
			Type: insights.RealtimeEventError,
			Err:  fmt.Errorf("openai realtime: %s (%s)", ev.Error.Message, ev.Error.Code),
		})
	}

	return events
}

// isRecoverableRealtimeError reports whether a server error only says that the
// session raced with itself. Cancelling a response that just finished, or
// creating one while another still runs, is harmless: the deferred queue and the
// server settle it, so turning it into a session error would kill a live call.
func isRecoverableRealtimeError(code string) bool {
	switch code {
	case "conversation_already_has_active_response", "response_cancel_not_active":
		return true
	default:
		return false
	}
}

func translateRealtimeResponseDone(ev realtime.ResponseDoneEvent) []insights.RealtimeEvent {
	var events []insights.RealtimeEvent

	if usage := ev.Response.Usage; usage.InputTokens > 0 || usage.OutputTokens > 0 {
		in, out := usage.InputTokenDetails, usage.OutputTokenDetails
		events = append(events, insights.RealtimeEvent{
			Type:                   insights.RealtimeEventUsage,
			InputTokens:            realtimeTokenCount(usage.InputTokens),
			OutputTokens:           realtimeTokenCount(usage.OutputTokens),
			CachedInputTokens:      realtimeTokenCount(in.CachedTokens),
			CacheWriteInputTokens:  realtimeCacheWriteTokens(in),
			TextInputTokens:        realtimeTokenCount(in.TextTokens),
			AudioInputTokens:       realtimeTokenCount(in.AudioTokens),
			ImageInputTokens:       realtimeTokenCount(in.ImageTokens),
			CachedTextInputTokens:  realtimeTokenCount(in.CachedTokensDetails.TextTokens),
			CachedAudioInputTokens: realtimeTokenCount(in.CachedTokensDetails.AudioTokens),
			CachedImageInputTokens: realtimeTokenCount(in.CachedTokensDetails.ImageTokens),
			TextOutputTokens:       realtimeTokenCount(out.TextTokens),
			AudioOutputTokens:      realtimeTokenCount(out.AudioTokens),
		})
	}

	// A function call turn is answered by the caller via SendToolResult, so the
	// turn must not be reported as complete yet.
	functionCall := false
	for _, item := range ev.Response.Output {
		if item.Type == "function_call" {
			functionCall = true
			break
		}
	}

	switch ev.Response.Status {
	case realtime.RealtimeResponseStatusCompleted:
		if !functionCall {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
		}
	case realtime.RealtimeResponseStatusIncomplete, realtime.RealtimeResponseStatusCancelled:
		// The response ended early, so no later event will close the turn: a
		// function call turn still ends through its tool result, every other
		// turn is closed here.
		if !functionCall {
			events = append(events, insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
		}
	case realtime.RealtimeResponseStatusFailed:
		events = append(events, insights.RealtimeEvent{
			Type: insights.RealtimeEventError,
			Err:  errors.New(realtimeResponseFailureMessage(ev.Response)),
		})
	}

	return events
}

// realtimeResponseFailureMessage reads the error message from status_details,
// which the SDK exposes as typed JSON only.
func realtimeResponseFailureMessage(resp realtime.RealtimeResponse) string {
	if raw := resp.JSON.StatusDetails; raw.Valid() {
		var details struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw.Raw()), &details); err == nil && details.Error.Message != "" {
			return details.Error.Message
		}
	}

	if status := string(resp.StatusDetails); status != "" {
		return status
	}

	return "response failed"
}

// realtimeResponseStatusDetails returns the raw status_details payload, which
// carries the reason of an incomplete or cancelled response.
func realtimeResponseStatusDetails(resp realtime.RealtimeResponse) string {
	if raw := resp.JSON.StatusDetails; raw.Valid() {
		return raw.Raw()
	}
	if status := string(resp.StatusDetails); status != "" {
		return status
	}
	return "unknown"
}

func realtimeTokenCount(v int64) uint32 {
	if v <= 0 {
		return 0
	}
	return uint32(v)
}

// realtimeCacheWriteTokens reads the cache write count of the input details,
// which the SDK does not model as a field yet.
func realtimeCacheWriteTokens(in realtime.RealtimeResponseUsageInputTokenDetails) uint32 {
	for _, name := range []string{"cache_write_tokens", "cache_creation_input_tokens"} {
		field, ok := in.JSON.ExtraFields[name]
		if !ok || !field.Valid() {
			continue
		}
		var value int64
		if err := json.Unmarshal([]byte(field.Raw()), &value); err == nil && value > 0 {
			return realtimeTokenCount(value)
		}
	}
	return 0
}

var _ insights.RealtimeSession = (*realtimeAgentSession)(nil)

// realtimeAgentSession implements insights.RealtimeSession on top of a Realtime socket.
type realtimeAgentSession struct {
	conn   realtimeAgentConn
	logger *logrus.Entry

	events chan insights.RealtimeEvent
	done   chan struct{}

	// toolMu guards the tool call bookkeeping, which the read loop and the tool
	// goroutines both touch.
	toolMu sync.Mutex
	// queuedToolCalls holds the tool calls of a response that has not reported
	// its done event yet. Only the read loop touches it.
	queuedToolCalls []insights.RealtimeEvent
	// pendingToolCalls holds the call ids that still miss a function_call_output.
	pendingToolCalls map[string]struct{}
	// deferredEvents holds context that arrived during a tool turn; it goes out
	// right before the response.create that resumes the conversation.
	deferredEvents []realtime.RealtimeClientEventUnionParam
	// deferredPassiveEvents holds context that must not force a turn: it waits
	// while the model answers or waits on a tool, and goes out silently after.
	deferredPassiveEvents []realtime.RealtimeClientEventUnionParam
	// responseActive reports whether the server is still working on a response:
	// response.create is rejected until it reports response.done.
	responseActive bool
	// currentResponseNarrated reports whether the running response spoke yet, so
	// a write tool it called reads as already explained.
	currentResponseNarrated bool
	// batchNarrated is the narration of the response whose tool calls are pending.
	batchNarrated bool
	// batchHadError reports whether one of the pending calls failed.
	batchHadError bool
	// batchHasReadOnly, batchHasBookkeeping and batchHasVisibleAction classify the
	// calls of the pending batch, which decide whether their results resume.
	batchHasReadOnly      bool
	batchHasBookkeeping   bool
	batchHasVisibleAction bool

	// emitMu guards eventsClosed, so a send can never race with the close.
	emitMu       sync.Mutex
	eventsClosed bool

	// sendMu serialises writes: the websocket accepts one writer at a time.
	sendMu    sync.Mutex
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func newRealtimeAgentSession(conn realtimeAgentConn, logger *logrus.Entry) *realtimeAgentSession {
	return &realtimeAgentSession{
		conn:             conn,
		logger:           logger,
		events:           make(chan insights.RealtimeEvent, realtimeEventBuffer),
		done:             make(chan struct{}),
		pendingToolCalls: make(map[string]struct{}),
	}
}

func (s *realtimeAgentSession) Events() <-chan insights.RealtimeEvent {
	return s.events
}

func (s *realtimeAgentSession) SendAudio(pcm16kMono []byte) error {
	if len(pcm16kMono) == 0 {
		return nil
	}

	pcm := resamplePCM16Bytes16kTo24k(pcm16kMono)
	if len(pcm) == 0 {
		return nil
	}

	return s.send(realtime.RealtimeClientEventParamOfInputAudioBufferAppend(base64.StdEncoding.EncodeToString(pcm)))
}

func (s *realtimeAgentSession) SendContextText(role, text string, triggerResponse bool) error {
	if text == "" {
		return nil
	}

	var create realtime.RealtimeClientEventUnionParam
	if !triggerResponse || role == "system" || role == "developer" {
		// Context the model must not mistake for participant speech.
		create = realtime.RealtimeClientEventParamOfConversationItemCreate(realtime.RealtimeConversationItemSystemMessageParam{
			Content: []realtime.RealtimeConversationItemSystemMessageContentParam{{
				Type: realtimeContentTypeText,
				Text: param.NewOpt(text),
			}},
		})
	} else {
		create = realtime.RealtimeClientEventParamOfConversationItemCreate(realtime.RealtimeConversationItemUserMessageParam{
			Content: []realtime.RealtimeConversationItemUserMessageContentParam{{
				Type: realtimeContentTypeText,
				Text: param.NewOpt(text),
			}},
		})
	}

	if !triggerResponse {
		// A passive context, such as a knowledge guide that finished warming up,
		// must never cut into the turn the model is composing.
		return s.dispatchPassive(create)
	}

	return s.dispatch(
		create,
		realtime.RealtimeClientEventUnionParam{OfResponseCreate: &realtime.ResponseCreateEventParam{}},
	)
}

func (s *realtimeAgentSession) SendImage(mimeType string, data []byte, caption string) error {
	if len(data) == 0 {
		return nil
	}
	if mimeType == "" {
		mimeType = "image/webp"
	}

	content := make([]realtime.RealtimeConversationItemUserMessageContentParam, 0, 2)
	content = append(content, realtime.RealtimeConversationItemUserMessageContentParam{
		Type:     realtimeContentTypeImage,
		ImageURL: param.NewOpt(fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(data))),
		Detail:   "auto",
	})
	if caption != "" {
		content = append(content, realtime.RealtimeConversationItemUserMessageContentParam{
			Type: realtimeContentTypeText,
			Text: param.NewOpt(caption),
		})
	}

	return s.dispatch(realtime.RealtimeClientEventParamOfConversationItemCreate(
		realtime.RealtimeConversationItemUserMessageParam{Content: content},
	))
}

func (s *realtimeAgentSession) SendToolResult(callID, toolName, resultJSON string, isError bool) error {
	item := realtime.RealtimeClientEventParamOfConversationItemCreate(realtime.RealtimeConversationItemFunctionCallOutputParam{
		CallID: callID,
		Output: formatRealtimeToolOutputJSON(toolName, resultJSON, isError),
	})

	s.toolMu.Lock()
	_, pending := s.pendingToolCalls[callID]
	delete(s.pendingToolCalls, callID)
	// A response that asked for several tools still waits for the others: a
	// response.create sent now is rejected with function_call_outputs_required.
	settled := len(s.pendingToolCalls) == 0
	pendingRemaining := len(s.pendingToolCalls)
	if isError {
		s.batchHadError = true
	}
	s.trackBatchCall(toolName)
	needsFollowUp := s.needsFollowUp()
	if settled {
		// The batch is over: a later result for an unknown call must not
		// inherit its narration or its classifications.
		s.resetBatch()
	}

	if s.responseActive {
		// The server still works on a response, so it rejects the item and the
		// response.create until response.done: the batch waits for that flush.
		// That response closes the turn itself when it does not call a tool.
		s.deferredEvents = append(s.deferredEvents, item)
		if settled && needsFollowUp && !deferredTriggersResponse(s.deferredEvents) {
			s.deferredEvents = append(s.deferredEvents, realtime.RealtimeClientEventUnionParam{OfResponseCreate: &realtime.ResponseCreateEventParam{}})
		}
		s.toolMu.Unlock()

		s.logger.WithFields(logrus.Fields{
			"callId":           callID,
			"tool":             toolName,
			"isError":          isError,
			"settled":          settled,
			"pendingRemaining": pendingRemaining,
			"followUpNeeded":   needsFollowUp,
		}).Debug("openai realtime: tool result deferred until the running response is done")
		return nil
	}

	var deferred, passive []realtime.RealtimeClientEventUnionParam
	triggered := false
	if settled {
		deferred = s.deferredEvents
		s.deferredEvents = nil
		triggered = deferredTriggersResponse(deferred)
		if !needsFollowUp && !triggered {
			// Nothing resumes the conversation, so the context held back during
			// the tool call goes out silently and the turn closes here.
			passive = s.deferredPassiveEvents
			s.deferredPassiveEvents = nil
		}
	}
	s.toolMu.Unlock()

	if !pending {
		s.logger.WithFields(logrus.Fields{
			"callId": callID,
			"tool":   toolName,
		}).Warn("openai realtime: tool result for a call that was not pending")
	}

	followUp := settled && needsFollowUp && !triggered
	// Only a call this session was waiting on closes the turn; a stale result
	// must not report the turn as complete a second time.
	settledSilently := pending && settled && !needsFollowUp && !triggered
	s.logger.WithFields(logrus.Fields{
		"callId":           callID,
		"tool":             toolName,
		"isError":          isError,
		"settled":          settled,
		"pendingRemaining": pendingRemaining,
		"deferredFlushed":  len(deferred),
		"passiveFlushed":   len(passive),
		"followUpResponse": followUp,
	}).Debug("openai realtime: sending tool result")

	events := make([]realtime.RealtimeClientEventUnionParam, 0, 2+len(deferred)+len(passive))
	events = append(events, item)
	events = append(events, deferred...)
	events = append(events, passive...)
	if followUp {
		events = append(events, realtime.RealtimeClientEventUnionParam{OfResponseCreate: &realtime.ResponseCreateEventParam{}})
	}

	if err := s.send(events...); err != nil {
		return err
	}
	if settledSilently {
		// A response that called a function is never reported as a finished
		// turn, so the silent settle closes it for the wait clock.
		s.emit(insights.RealtimeEvent{Type: insights.RealtimeEventTurnComplete})
	}
	return nil
}

// resetBatch clears the classification of the finished batch, so a late result or an unknown call cannot inherit it.
// toolMu must be held.
func (s *realtimeAgentSession) resetBatch() {
	s.batchNarrated = false
	s.batchHadError = false
	s.batchHasReadOnly = false
	s.batchHasBookkeeping = false
	s.batchHasVisibleAction = false
}

// trackBatchCall records how one answered call affects the follow-up decision.
// The categories are exclusive: a result that only reads state, only stores
// progress, changes nothing, or is the visible action of its turn.
func (s *realtimeAgentSession) trackBatchCall(toolName string) {
	switch {
	case insights.IsReadOnlyTool(toolName):
		s.batchHasReadOnly = true
	case insights.IsBookkeepingTool(toolName):
		s.batchHasBookkeeping = true
	case insights.IsVisibleActionTool(toolName):
		s.batchHasVisibleAction = true
	}
}

// isWaitClockCancel reports whether the call cleared the wait clock for a finished task.
func isWaitClockCancel(toolName, argsJSON string) bool {
	if toolName != "manage_user_wait_clock" {
		return false
	}
	var args struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(args.Action), "cancel")
}

// needsFollowUp reports whether the settled batch still needs the model to speak.
// It does after a failure, a silent turn, a read result, or a turn that only
// saved progress; a visible action that was already narrated needs no answer.
// toolMu must be held.
func (s *realtimeAgentSession) needsFollowUp() bool {
	soloProgress := s.batchHasBookkeeping && !s.batchHasVisibleAction
	return s.batchHadError || !s.batchNarrated || s.batchHasReadOnly || soloProgress
}

// deferredTriggersResponse reports whether the batch already asks the model to
// answer: a second response.create would collide with the response it starts.
func deferredTriggersResponse(events []realtime.RealtimeClientEventUnionParam) bool {
	for _, ev := range events {
		if ev.OfResponseCreate != nil {
			return true
		}
	}
	return false
}

func (s *realtimeAgentSession) Interrupt() error {
	return s.send(
		realtime.RealtimeClientEventUnionParam{OfResponseCancel: &realtime.ResponseCancelEventParam{}},
		realtime.RealtimeClientEventUnionParam{OfOutputAudioBufferClear: &realtime.OutputAudioBufferClearEventParam{}},
	)
}

func (s *realtimeAgentSession) Close() error {
	err := s.shutdown()
	s.wg.Wait()
	return err
}

// dispatch sends context now, or holds it back while a tool call still misses
// its function_call_output, or while a response is still running. A
// response.create in between would be rejected with function_call_outputs_required
// or with "conversation already has an active response".
func (s *realtimeAgentSession) dispatch(events ...realtime.RealtimeClientEventUnionParam) error {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	if len(s.pendingToolCalls) > 0 || s.responseActive {
		s.deferredEvents = append(s.deferredEvents, events...)
		return nil
	}
	return s.send(events...)
}

// dispatchPassive sends context that must not force a turn, or holds it back
// while the model answers or waits on a tool: sending now would make it cut into
// its own reply. It is never released together with a response.create.
func (s *realtimeAgentSession) dispatchPassive(create realtime.RealtimeClientEventUnionParam) error {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	if len(s.pendingToolCalls) > 0 || s.responseActive {
		s.deferredPassiveEvents = append(s.deferredPassiveEvents, create)
		return nil
	}
	return s.send(create)
}

// completeResponse registers every tool call of the finished response and hands
// them to the caller. The whole set is registered before the first call is
// emitted, so a fast tool can never resume the conversation while a sibling call
// of the same response is still unanswered. Context queued while the response ran
// is released only when no tool output is missing anymore.
func (s *realtimeAgentSession) completeResponse(status realtime.RealtimeResponseStatus) ([]insights.RealtimeEvent, []realtime.RealtimeClientEventUnionParam) {
	calls := s.queuedToolCalls
	s.queuedToolCalls = nil

	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	s.responseActive = false
	// This response is the batch its tool results belong to.
	narrated := s.currentResponseNarrated
	s.currentResponseNarrated = false
	s.resetBatch()

	if status == realtime.RealtimeResponseStatusFailed {
		// A failed response abandons its tool turn: its calls can no longer be
		// answered, so waiting for them would block every later turn.
		s.pendingToolCalls = make(map[string]struct{})
		s.deferredEvents = nil
		s.deferredPassiveEvents = nil
		return nil, nil
	}

	s.pendingToolCalls = make(map[string]struct{}, len(calls))
	for _, call := range calls {
		if call.CallID != "" {
			s.pendingToolCalls[call.CallID] = struct{}{}
		}
	}
	if len(s.pendingToolCalls) > 0 {
		// Only a response whose calls are pending owns a batch: the narration and
		// the call categories are read when its results settle.
		s.batchNarrated = narrated
		for _, call := range calls {
			s.trackBatchCall(call.ToolName)
			// Cancelling the old wait after praising a finished task is bookkeeping:
			// the result may still lead into the next step.
			if isWaitClockCancel(call.ToolName, call.ArgsJSON) {
				s.batchHasBookkeeping = true
			}
		}
		// The queue keeps waiting for the last function_call_output.
		return calls, nil
	}

	deferred := s.deferredEvents
	s.deferredEvents = nil
	if !deferredTriggersResponse(deferred) {
		// No new response is starting, so nothing is left to talk over: the
		// passive context can go out silently.
		deferred = append(deferred, s.deferredPassiveEvents...)
		s.deferredPassiveEvents = nil
	}
	return calls, deferred
}

func (s *realtimeAgentSession) send(events ...realtime.RealtimeClientEventUnionParam) error {
	if s.isClosed() {
		return errRealtimeAgentSessionClosed
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	for _, ev := range events {
		if err := s.conn.Send(context.Background(), ev); err != nil {
			return fmt.Errorf("openai: failed to send realtime event: %w", err)
		}
	}
	return nil
}

func (s *realtimeAgentSession) isClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// shutdown closes the socket exactly once. The read loop owns the events
// channel and closes it when it returns, so Close() waits for it.
func (s *realtimeAgentSession) shutdown() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		err = s.conn.Close()
	})
	return err
}

// emit publishes one event. The close and the send share emitMu, so a goroutine
// that fires during shutdown can never write to a closed channel.
func (s *realtimeAgentSession) emit(ev insights.RealtimeEvent) bool {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()

	if s.eventsClosed {
		return false
	}

	select {
	case s.events <- ev:
		return true
	case <-s.done:
		return false
	}
}

// closeEvents ends the event stream. It shares emitMu with emit, so it cannot run
// concurrently with a send.
func (s *realtimeAgentSession) closeEvents() {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()

	if s.eventsClosed {
		return
	}
	s.eventsClosed = true
	close(s.events)
}

func (s *realtimeAgentSession) readLoop() {
	defer s.wg.Done()
	defer s.closeEvents()
	defer func() {
		if err := s.shutdown(); err != nil {
			s.logger.WithError(err).Debug("openai realtime session close returned an error")
		}
	}()

	for {
		msg, err := s.conn.Recv(context.Background())
		if err != nil {
			if !s.isClosed() {
				s.emit(insights.RealtimeEvent{Type: insights.RealtimeEventError, Err: err})
			}
			return
		}
		if !s.handleServerMessage(msg) {
			return
		}
	}
}

// handleServerMessage translates one server event, holds tool calls back until
// the response is done and reports whether the loop may continue.
func (s *realtimeAgentSession) handleServerMessage(msg realtime.RealtimeServerEventUnion) bool {
	if msg.Type == "error" {
		ev := msg.OfRealtimeErrorEvent.Error
		if isRecoverableRealtimeError(ev.Code) {
			s.logger.WithFields(logrus.Fields{
				"code":    ev.Code,
				"message": ev.Message,
			}).Warn("openai realtime: ignoring recoverable error")
		}
	}

	narrated := false
	for _, ev := range translateRealtimeServerEvent(msg) {
		switch ev.Type {
		case insights.RealtimeEventToolCall:
			s.queuedToolCalls = append(s.queuedToolCalls, ev)
			s.logger.WithFields(logrus.Fields{
				"callId":  ev.CallID,
				"tool":    ev.ToolName,
				"argsLen": len(ev.ArgsJSON),
			}).Debug("openai realtime: tool call queued")
			continue
		case insights.RealtimeEventAudioDelta:
			narrated = true
		case insights.RealtimeEventTranscriptAgent:
			if strings.TrimSpace(ev.Text) != "" {
				narrated = true
			}
		}
		if !s.emit(ev) {
			return false
		}
	}
	if narrated {
		// The response explained itself, so the tools it calls need no answer.
		s.toolMu.Lock()
		s.currentResponseNarrated = true
		s.toolMu.Unlock()
	}

	switch msg.Type {
	case "response.created":
		s.toolMu.Lock()
		s.responseActive = true
		s.currentResponseNarrated = false
		s.toolMu.Unlock()
		s.logger.WithField("responseId", msg.OfResponseCreatedEvent.Response.ID).Debug("openai realtime: response started")

	case "response.done":
		response := msg.OfResponseDoneEvent.Response
		calls, deferred := s.completeResponse(response.Status)
		s.logResponseDone(response, len(calls))
		for _, call := range calls {
			if !s.emit(call) {
				return false
			}
		}
		if len(deferred) > 0 {
			// The batch carries its own response.create when it asked for an
			// answer, so none is added here.
			if err := s.send(deferred...); err != nil {
				s.logger.WithError(err).Warn("openai realtime: could not flush the context queued during the response")
			}
		}
	}
	return true
}

// logResponseDone records how a response ended. An early end is the reason a
// turn can look stuck, so it is reported together with its details.
func (s *realtimeAgentSession) logResponseDone(response realtime.RealtimeResponse, toolCalls int) {
	fields := logrus.Fields{
		"status":    string(response.Status),
		"toolCalls": toolCalls,
	}

	switch response.Status {
	case realtime.RealtimeResponseStatusIncomplete, realtime.RealtimeResponseStatusCancelled:
		fields["details"] = realtimeResponseStatusDetails(response)
		s.logger.WithFields(fields).Warn("openai realtime: response ended early")
	case realtime.RealtimeResponseStatusFailed:
		fields["error"] = realtimeResponseFailureMessage(response)
		s.logger.WithFields(fields).Warn("openai realtime: response failed")
	default:
		s.logger.WithFields(fields).Debug("openai realtime: response done")
	}
}

// supervise closes the session on context cancellation or when the configured
// maximum socket lifetime is reached. The caller is expected to re-dial.
func (s *realtimeAgentSession) supervise(ctx context.Context, maxDuration time.Duration) {
	var maxLifetime <-chan time.Time
	if maxDuration > 0 {
		timer := time.NewTimer(maxDuration)
		defer timer.Stop()
		maxLifetime = timer.C
	}

	select {
	case <-s.done:
	case <-ctx.Done():
		_ = s.shutdown()
	case <-maxLifetime:
		s.emit(insights.RealtimeEvent{
			Type: insights.RealtimeEventGoAway,
			Text: "max session duration reached",
		})
		_ = s.shutdown()
	}
}
