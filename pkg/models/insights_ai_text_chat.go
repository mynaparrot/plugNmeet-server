package models

import (
	"context"
	"fmt"
	"strings"

	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"

	"github.com/google/uuid"
	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	defaultAIContextWindow = 5
)

func (s *InsightsModel) AITextChatRequest(roomId, userId, prompt, streamId string, requestFrom plugnmeet.InsightsAIRequestSource) error {
	ctx := s.ctx
	logger := s.logger.WithField("roomId", roomId).WithField("userId", userId)

	// 1. Get service configuration & provider (SYNC)
	providerAccount, service, err := s.appConfig.Insights.GetProviderAccountForService(insights.ServiceTypeAITextChat)
	if err != nil {
		logger.WithError(err).Error("failed to get provider account")
		return err
	}
	args := &insightsservice.ProviderArgs{
		Ctx:             ctx,
		ProviderType:    service.Provider,
		ProviderAccount: providerAccount,
		ServiceConfig:   service,
		RDS:             s.rds,
		Logger:          logger,
	}
	provider, err := insightsservice.NewProvider(args)
	if err != nil {
		logger.WithError(err).Error("failed to create provider")
		return err
	}

	// 2. Build history (SYNC) - now fetches only the necessary window.
	// Notepad/Whiteboard/Poll AI requests use a fresh, ephemeral history and
	// never touch the per-user chat conversation context.
	isEphemeral := requestFrom == plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_NOTEPAD ||
		requestFrom == plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_WHITEBOARD ||
		requestFrom == plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_POLL
	var history []*plugnmeet.InsightsAITextChatContent
	if isEphemeral {
		history = []*plugnmeet.InsightsAITextChatContent{
			{
				Role:     plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_USER,
				Text:     prompt,
				StreamId: &streamId,
			},
		}
	} else {
		history, err = s.buildHistoryWithUserPrompt(ctx, roomId, userId, prompt)
		if err != nil {
			logger.WithError(err).Error("failed to build history")
			return err
		}
	}

	// 3. Get stream from provider
	chatModel, ok := service.Options["chat_model"].(string)
	if !ok {
		logger.Error("chat_model not configured for ai_text_chat service")
		return fmt.Errorf("chat_model not configured for ai_text_chat service")
	}

	// 4. Only a room administrator may run the room-wide tool set.
	var toolRunner *insights.AITextChatToolRunner
	if !isEphemeral && requestFrom == plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT {
		userInfo, _ := s.natsService.GetUserInfo(roomId, userId)
		if s.shouldAttachAdminTools(requestFrom, isEphemeral, userInfo) {
			toolRunner = s.adminTextChatToolRunner(ctx, roomId, userId, provider, service, logger)
		}
	}

	// 5. Launch the background task ONLY after validation is successful (ASYNC)
	go func() {
		stream, err := textChatStream(ctx, provider, chatModel, history, toolRunner)
		if err != nil {
			logger.WithError(err).Error("failed to get chat stream")
			return
		}

		// Process stream
		var fullResponse strings.Builder
		var promptTokens, completionTokens, totalTokens uint32

		for res := range stream {
			if res.IsLastChunk {
				promptTokens = res.PromptTokens
				completionTokens = res.CompletionTokens
				totalTokens = res.TotalTokens
			}
			fullResponse.WriteString(res.Text)

			if streamId != "" {
				res.Id = streamId
			}
			res.RequestFrom = &requestFrom

			if marshal, err := protojson.Marshal(res); err == nil {
				err := s.natsService.BroadcastSystemEventToRoom(plugnmeet.NatsMsgServerToClientEvents_RESP_INSIGHTS_AI_TEXT_CHAT, roomId, string(marshal), &userId)
				if err != nil {
					s.logger.WithError(err).Error("failed to broadcast system event")
				}
			}
		}

		if !isEphemeral {
			// Append AI response to history
			aiMsg := &plugnmeet.InsightsAITextChatContent{
				Role: plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_MODEL,
				Text: fullResponse.String(),
			}
			if err := s.redisService.AppendToAITextChatContext(ctx, roomId, userId, aiMsg); err != nil {
				logger.WithError(err).Error("failed to append AI response to context")
			}
		}

		// An ephemeral request spends real tokens too, so its usage and cost are
		// always recorded; only the context and the summary are chat-only.
		s.recordAITextChatUsageAndCost(ctx, roomId, userId, insights.AITaskTypeChat, chatModel, promptTokens, completionTokens, totalTokens)

		if isEphemeral {
			return
		}

		// Trigger background summarization
		s.CheckAndSummarize(s.ctx, roomId, userId)
	}()

	return nil // Success, request accepted
}

// shouldAttachAdminTools reports whether an AI text chat request may run the
// room-wide admin tool set: only a regular chat request of a room administrator
// while the AI agent model is wired.
func (s *InsightsModel) shouldAttachAdminTools(requestFrom plugnmeet.InsightsAIRequestSource, isEphemeral bool, userInfo *plugnmeet.NatsKvUserInfo) bool {
	return !isEphemeral &&
		requestFrom == plugnmeet.InsightsAIRequestSource_INSIGHTS_AI_REQUEST_SOURCE_CHAT &&
		userInfo.GetIsAdmin() &&
		s.aiAgentModel != nil
}

// adminTextChatToolRunner builds the tool set of an administrator's AI text chat
// session: the room, whiteboard, notepad, poll, breakout, insights and external
// MCP tools, with the browser side reaching the administrator's own client.
func (s *InsightsModel) adminTextChatToolRunner(ctx context.Context, roomId, userId string, provider insights.Provider, serviceConfig *insights.ServiceConfig, logger *logrus.Entry) *insights.AITextChatToolRunner {
	if s.aiAgentModel == nil {
		return nil
	}
	deps := s.BuildToolDependencies(roomId, userId, logger)
	// The knowledge tools read scanned pages and images with the chat provider's
	// vision model, and build the source guides with its text model; nil leaves
	// them without transcription or guides. Their tokens belong to the summarize
	// role, which the chat service prices at the summarize model rate.
	recordKnowledgeTokens := func(promptTokens, completionTokens uint32) {
		summarizeModel := "default"
		if serviceConfig != nil {
			summarizeModel = strings.TrimSpace(serviceConfig.GetOptionsString("summarize_model", "default"))
		}
		// The sub-page ingestion runs detached from the chat stream: it may finish
		// after the HTTP request is gone, so the booking must not inherit its
		// cancellation.
		s.recordAITextChatUsageAndCost(context.WithoutCancel(ctx), roomId, userId, insights.AITaskTypeSummarize, summarizeModel, promptTokens, completionTokens, promptTokens+completionTokens)
	}
	deps.ImageTranscriber = insightsservice.KnowledgeImageTranscriber(provider, recordKnowledgeTokens)
	deps.TextDigester = insightsservice.KnowledgeTextDigester(provider, recordKnowledgeTokens)
	// The external servers are discovered when the chat is configured; this only
	// warms what is still missing, so a request never waits on a remote server.
	mcp.EnsureRoomExternalMCP(ctx, s.redisService.Store, roomId, nil, 0, logger, deps.ExternalURLHook)

	features := s.aiAgentModel.roomAgentFeatures(roomId)
	reg := mcp.BuildAdminTextChatToolRegistry(features, deps)
	exec := mcp.NewExecutor(mcp.ExecutorOptions{
		Registry: reg,
		Client:   deps.Client,
	})

	// Ground on the approved sources and the ext_* tools that were actually
	// registered, not on MCP servers that were only configured. The cached
	// source guides are advisory metadata and nothing is fetched for them.
	specs := reg.Specs()
	instruction := adminTextChatInstruction(features, reg.HasExternalTools(), reg.KnowledgeSourceGuide(ctx, roomId))
	if rules := adminTextChatWhiteboardRules(specs); rules != "" {
		instruction += "\n\n" + rules
	}

	return &insights.AITextChatToolRunner{
		Tools:       specs,
		Instruction: instruction,
		Execute: func(ctx context.Context, callID, name, argsJSON string) (string, bool) {
			result := exec.Execute(ctx, mcp.ToolCall{
				CallID:   callID,
				RoomID:   roomId,
				ToolName: name,
				ArgsJSON: argsJSON,
			})
			return result.OutputJSON, result.IsError
		},
	}
}

// adminTextChatWhiteboardRules renders the shared whiteboard and wait-time prose
// the tool arguments of this registry only point at. It is empty when the
// registry has neither.
func adminTextChatWhiteboardRules(tools []*insights.MCPToolSpec) string {
	hasWhiteboard, hasWait := false, false
	for _, t := range tools {
		if t == nil {
			continue
		}
		if strings.HasPrefix(t.Name, "whiteboard_") {
			hasWhiteboard = true
		}
		props, _ := t.InputSchema["properties"].(map[string]any)
		if _, ok := props["expected_user_wait_seconds"]; ok {
			hasWait = true
		}
	}
	if !hasWhiteboard && !hasWait {
		return ""
	}

	var b strings.Builder
	if hasWhiteboard {
		b.WriteString("Whiteboard tool-argument rules (the layout, anchor_element_id, x/y and width/height arguments of the whiteboard tools point here):\n")
		for _, block := range mcp.WhiteboardPromptBlocks() {
			b.WriteString("  - " + block + "\n")
		}
	}
	if hasWait {
		b.WriteString("expected_user_wait_seconds: " + mcp.ExpectedUserWaitRule + "\n")
	}

	return strings.TrimRight(b.String(), "\n")
}

// adminTextChatInstruction renders the room-specific prompt additions: the
// conditional grounding rule, the approved knowledge sources when the
// knowledge tool is available, and their cached navigation guides.
func adminTextChatInstruction(features *plugnmeet.InsightsAIAgentFeatures, hasExternalTools bool, guide string) string {
	sources := ""
	if features.GetAllowWebFetch() {
		sources = insightsservice.BuildKnowledgeSourcesInstruction(features.GetAllowedKnowledgeUrls())
	}

	instruction := insightsservice.BuildGroundingInstruction(sources != "" || hasExternalTools)
	if sources != "" {
		instruction += "\n\n" + sources
	}
	if guide = strings.TrimSpace(guide); guide != "" {
		instruction += "\n\n" + guide
	}
	return instruction
}

// adminTextChatToolsPrompt is added to the provider call of an administrator's
// AI text chat. The quiz rule keeps a test from reaching the participants before
// the administrator has seen and approved it.
const adminTextChatToolsPrompt = "You are the assistant of the room administrator and you can act on the live room " +
	"through your tools: room settings and lock state, whiteboard, notepad, polls, breakout rooms, insights " +
	"and any attached external MCP server. Use them instead of telling the administrator to do the work " +
	"manually, and only for what was asked. Whenever a quiz is requested: ground the questions in " +
	"the room's active context — check connected ext_* question-bank or lesson/documentation tools first when " +
	"available, and when the request relates to the room's ongoing activity or gives no explicit topic, also " +
	"consider the active whiteboard (whiteboard_capture_snapshot), existing polls (get_poll_results), the " +
	"meeting title and welcome message (get_room_info), or the shared notepad (call notepad_read only if the user " +
	"refers to the notepad or no topic/MCP/whiteboard source is available); if the requested quiz topic differs from the " +
	"session's main subject (for example HTML in a PHP session), connect the questions to both (e.g. PHP + " +
	"HTML) so they stay anchored to the session, then call draft_quiz so the " +
	"questions, the options and the correct answers are previewed in this chat, and wait for the " +
	"administrator's explicit approval before calling publish_quiz. For a multi-question quiz, pass all " +
	"questions in one draft_quiz call using the `questions` array; if you draft them one at a time, every " +
	"single-question draft is added to the room's pending draft. To publish all pending drafted questions, " +
	"call publish_quiz with draft_id \"latest\" or omit draft_id. Never publish a quiz whose draft has not " +
	"been approved. For Speech-to-Text, first establish whom it is for: specific participant names or user " +
	"ids, or everyone. After you configure it for the requested user(s) or for everyone, always remind the " +
	"user to click the \"T\" icon in the bottom menu bar, select their spoken language, and click Start, " +
	"because transcription does not start automatically. When asked to use the whiteboard (or the shared " +
	"notepad), never switch to the other surface just because a tool call failed once while opening; retry " +
	"the requested surface's tool once instead. On the whiteboard, every tool call creates one visual group and " +
	"returns groupId and anchorElementId: group related explanatory cards/notes into a single " +
	"whiteboard_write_content call, and choose cards_per_row from the content in every sticky_note/vocabulary_card " +
	"call (1 for sequential detail, 2/3/4 for short related items, features or vocabulary) rather than from the " +
	"style; heading and body prose always stack vertically. Place items that belong side-by-side (such as explanation notes beside a " +
	"diagram) with layout=\"right_of_element\" plus anchor_element_id set to the other group's anchorElementId or " +
	"groupId (for a follow-up you may also omit anchor_element_id or pass \"last\", which anchors to the group " +
	"drawn most recently). Use layout=\"free_space\" for a new or unrelated topic/section so it starts below existing content " +
	"with clean spacing instead of beside an unrelated group. In the shared notepad, never use # (H1) headings — use " +
	"### (H3) or ## (H2) for section titles and **bold** for sub-labels."

// textChatStream starts the provider stream, using the tool calling variant when
// an admin runner is present and the provider supports tools.
func textChatStream(ctx context.Context, provider insights.Provider, chatModel string, history []*plugnmeet.InsightsAITextChatContent, runner *insights.AITextChatToolRunner) (<-chan *plugnmeet.InsightsAITextChatStreamResult, error) {
	if runner != nil {
		if toolProvider, ok := provider.(insights.ToolTextChatProvider); ok {
			return toolProvider.AITextChatStreamWithTools(ctx, chatModel, withAdminTextChatToolsPrompt(history, runner.Instruction), runner)
		}
	}
	return provider.AITextChatStream(ctx, chatModel, history)
}

// withAdminTextChatToolsPrompt returns a copy of history with the tool
// instructions prepended. instruction carries the room-specific additions, such
// as the approved knowledge sources. The stored chat history is never mutated.
func withAdminTextChatToolsPrompt(history []*plugnmeet.InsightsAITextChatContent, instruction string) []*plugnmeet.InsightsAITextChatContent {
	prompt := adminTextChatToolsPrompt
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		prompt += "\n\n" + instruction
	}

	out := make([]*plugnmeet.InsightsAITextChatContent, 0, len(history)+1)
	out = append(out, &plugnmeet.InsightsAITextChatContent{
		Role: plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_SYSTEM,
		Text: prompt,
	})

	return append(out, history...)
}

func (s *InsightsModel) buildHistoryWithUserPrompt(ctx context.Context, roomId, userId, prompt string) ([]*plugnmeet.InsightsAITextChatContent, error) {
	var history []*plugnmeet.InsightsAITextChatContent

	// 1. Get summary
	summary, err := s.redisService.GetAITextChatSummary(ctx, roomId, userId)
	if err == nil && summary != "" {
		history = append(history, &plugnmeet.InsightsAITextChatContent{
			Role: plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_SYSTEM,
			Text: "This is a summary of the previous conversation: " + summary,
		})
	}

	// 2. Get recent context (ONLY the last N messages)
	_, service, err := s.appConfig.Insights.GetProviderAccountForService(insights.ServiceTypeAITextChat)
	if err != nil {
		return nil, err
	}

	contextWindow := float64(defaultAIContextWindow)
	if cw, ok := service.Options["context_window"]; ok {
		contextWindow = cast.ToFloat64(cw)
	}

	// Fetch only the last `context_window` messages from Redis.
	contextMessages, err := s.redisService.GetAITextChatContext(ctx, roomId, userId, -int64(contextWindow), -1)
	if err == nil {
		history = append(history, contextMessages...)
	}

	// 3. Append new user prompt
	userMsg := &plugnmeet.InsightsAITextChatContent{
		Role:     plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_USER,
		Text:     prompt,
		StreamId: new(uuid.NewString()),
	}
	history = append(history, userMsg)

	// 4. Append user prompt to the end of the full list in Redis.
	err = s.redisService.AppendToAITextChatContext(ctx, roomId, userId, userMsg)
	if err != nil {
		return nil, err
	}

	return history, nil
}

func (s *InsightsModel) CheckAndSummarize(ctx context.Context, roomId, userId string) {
	logger := s.logger.WithField("roomId", roomId).WithField("userId", userId)

	// 1. Get service config & provider
	providerAccount, service, err := s.appConfig.Insights.GetProviderAccountForService(insights.ServiceTypeAITextChat)
	if err != nil {
		logger.WithError(err).Error("failed to get provider account for summarization")
		return
	}
	args := &insightsservice.ProviderArgs{
		Ctx:             ctx,
		ProviderType:    service.Provider,
		ProviderAccount: providerAccount,
		ServiceConfig:   service,
		RDS:             s.rds,
		Logger:          logger,
	}
	provider, err := insightsservice.NewProvider(args)
	if err != nil {
		logger.WithError(err).Error("failed to create provider for summarization")
		return
	}

	contextWindow := float64(defaultAIContextWindow)
	if cw, ok := service.Options["context_window"]; ok {
		contextWindow = cast.ToFloat64(cw)
	}

	// 2. Check context length
	length, err := s.redisService.GetAITextChatContextLength(ctx, roomId, userId)
	if err != nil {
		logger.WithError(err).Error("failed to get context length")
		return
	}

	if length < int64(contextWindow) {
		return // Not enough messages to summarize
	}

	logger.Info("context window reached, starting summarization")

	// 3. Get history for summarization: last summary + last N context messages
	var historyToSummarize []*plugnmeet.InsightsAITextChatContent
	summary, _ := s.redisService.GetAITextChatSummary(ctx, roomId, userId)
	if summary != "" {
		historyToSummarize = append(historyToSummarize, &plugnmeet.InsightsAITextChatContent{
			Role: plugnmeet.InsightsAITextChatRole_INSIGHTS_AI_TEXT_CHAT_ROLE_SYSTEM,
			Text: "This is a summary of the previous conversation: " + summary,
		})
	}
	// Fetch only the last `context_window` messages.
	contextMessages, err := s.redisService.GetAITextChatContext(ctx, roomId, userId, -int64(contextWindow), -1)
	if err != nil {
		logger.WithError(err).Error("failed to get context for summarization")
		return
	}
	historyToSummarize = append(historyToSummarize, contextMessages...)

	// 4. Call provider to summarize
	summarizeModel, _ := service.Options["summarize_model"].(string)
	newSummary, promptTokens, completionTokens, err := provider.AIChatTextSummarize(ctx, summarizeModel, historyToSummarize)
	if err != nil {
		logger.WithError(err).Error("failed to summarize chat history")
		return
	}

	// 5. Update Redis with the new summary. DO NOT DELETE CONTEXT.
	err = s.redisService.SetAITextChatSummary(ctx, roomId, userId, newSummary)
	if err != nil {
		logger.WithError(err).Error("failed to set new summary")
		return
	}

	// 6. Update token usage for the summarization task
	s.recordAITextChatUsageAndCost(ctx, roomId, userId, insights.AITaskTypeSummarize, summarizeModel, promptTokens, completionTokens, promptTokens+completionTokens)

	logger.Info("successfully created new summary")
}

// recordAITextChatUsageAndCost books the tokens of one AI text chat call and adds
// their price to the room's live cost.
func (s *InsightsModel) recordAITextChatUsageAndCost(ctx context.Context, roomId, userId string, taskType insights.AITaskType, modelName string, promptTokens, completionTokens, totalTokens uint32) {
	if err := s.redisService.UpdateAITextChatUsage(ctx, roomId, userId, taskType, promptTokens, completionTokens, totalTokens); err != nil {
		s.logger.WithError(err).Error("failed to update ai text chat usage")
	}

	// Pricing uses the task role, then the requested model and the model that
	// actually runs, with default as the resolver fallback. A blank or "default"
	// requested model is skipped, so it never shadows the built-in one.
	roleKey := string(taskType) + "_model"
	requestedModel := insights.ResolveOptionDefault(modelName, "")
	effectiveModel := insightsservice.EffectiveModel(s.appConfig.Insights, insights.ServiceTypeAITextChat, roleKey)
	pricing, err := s.appConfig.Insights.GetServiceModelPricing(insights.ServiceTypeAITextChat, roleKey, requestedModel, effectiveModel)
	if err != nil {
		return
	}
	delta := (float64(promptTokens)/1000000.0)*pricing.InputPricePerMillionTokens +
		(float64(completionTokens)/1000000.0)*pricing.OutputPricePerMillionTokens
	if delta <= 0 {
		return
	}
	if err := s.redisService.IncrInsightsLiveCost(ctx, roomId, insightsstore.LiveCostFieldAITextChat, delta); err != nil {
		s.logger.WithError(err).Error("failed to update ai text chat live cost")
	}
}
