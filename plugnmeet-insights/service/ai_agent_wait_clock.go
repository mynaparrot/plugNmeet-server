package insightsservice

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/mcp"
)

const (
	defaultVoiceWaitDuration    = 15 * time.Second
	defaultQuizWaitDuration     = 20 * time.Second
	defaultExerciseWaitDuration = 25 * time.Second
	secondIdleCheckInDuration   = 25 * time.Second
	postEditSettleDuration      = 8 * time.Second
	openingGreetingDelay        = 500 * time.Millisecond
	maxConsecutiveIdleCheckIns  = 2

	// countdownFallbackGrace is how long the server keeps waiting past a visible countdown's 00:00 before checking in itself,
	// in case the browser tab was backgrounded and never sent the expiry context.
	countdownFallbackGrace = 3 * time.Second

	// activeTaskTextRunes bounds the label of the item the lesson is on.
	activeTaskTextRunes = 140

	// waitClockContextSource marks the clock's own notes, so a context from any
	// other source counts as activity outside the lesson.
	waitClockContextSource = "wait_clock"

	// Snapshots the client sends when the participant changed the workspace.
	waitClockWhiteboardEditReason = "participant_edit"
	waitClockNotepadEditReason    = "notepad_participant_edit"
)

// aiAgentWaitClock paces the lesson: after the agent's turn it decides how long
// the participant gets before the agent checks in on its own. The duration comes
// from the model (manage_user_wait_clock or expected_user_wait_seconds on a tool
// call) and falls back to what the room is showing.
type aiAgentWaitClock struct {
	mu               sync.Mutex
	timer            *time.Timer
	greetingTimer    *time.Timer
	greeted          bool
	participantReady bool
	// openingPromptSent opens participant audio, so the model cannot answer the
	// buffered microphone frames and the injected greeting in the same turn.
	openingPromptSent bool
	// modelWait is the explicit wait duration set by the model via
	// manage_user_wait_clock or expected_user_wait_seconds on a tool call.
	modelWait         time.Duration
	reason            string
	workspaceUnlocked bool
	quizOpen          bool
	participantEdited bool
	countdownUntil    time.Time
	armedAt           time.Time
	armedDuration     time.Duration
	consecutiveIdle   int
	hasTurnCompleted  bool
	// The item currently in front of the participant: a check-in must stay on it
	// instead of writing a new question while it is still unanswered.
	activeTaskText string
	activeAnchorID string
	// participantSpokeSinceItem says the participant answered the active item by voice,
	// so moving on with the next turn may drop it.
	participantSpokeSinceItem bool
}

// manageUserWaitClockTool declares the model's own pacing control.
func manageUserWaitClockTool(agent *AIAgent) *mcp.Tool {
	return &mcp.Tool{
		Kind: mcp.ToolKindServer,
		// The clock only paces the lesson locally, so it stays callable while the
		// boundary guard has the session scope-locked.
		Essential: true,
		Spec: &insights.MCPToolSpec{
			Name: mcp.ToolManageUserWaitClock,
			Description: "Set, extend, or cancel the silence wait clock (expected_user_wait_seconds) that triggers your " +
				"automatic check-in when the participant stays quiet after you speak. IMPORTANT: 'set' and 'extend' end your " +
				"turn into silent listening without another model turn — always speak your complete question, example, or " +
				"explanation (and call any whiteboard/notepad tool) in the SAME turn before calling this tool; never promise " +
				"an example or action for after this call. Use 'cancel' when the current task is complete.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type": "string",
						"enum": []string{"set", "extend", "cancel"},
						"description": "Clock action: 'set' sets the wait duration for after this turn finishes speaking, " +
							"'extend' gives the participant more time on the current task, 'cancel' clears the explicit task wait.",
					},
					"expected_user_wait_seconds": map[string]any{
						"type":        "integer",
						"minimum":     mcp.MinExpectedUserWaitSeconds,
						"maximum":     mcp.MaxExpectedUserWaitSeconds,
						"description": "Seconds to wait in silence after finishing speaking before checking in (3-180s). Required for 'set' and 'extend'.",
					},
					"reason": map[string]any{
						"type":        "string",
						"maxLength":   120,
						"description": "Short note of what you are waiting for (e.g. 'greeting_reply', 'reading_diagram', 'writing_sentence').",
					},
				},
				"required": []string{"action"},
			},
		},
		Handler: func(_ context.Context, call mcp.ToolCall) (mcp.ToolResult, error) {
			var in struct {
				Action       string `json:"action"`
				ExpectedWait int    `json:"expected_user_wait_seconds"`
				Reason       string `json:"reason"`
			}
			if err := json.Unmarshal([]byte(orEmptyObject(call.ArgsJSON)), &in); err != nil {
				return mcp.ToolResult{}, fmt.Errorf("arguments must be a JSON object")
			}

			action := strings.ToLower(strings.TrimSpace(in.Action))
			seconds := 0
			switch action {
			case "set", "extend":
				seconds = clampWaitSeconds(in.ExpectedWait)
				agent.setModelWait(seconds, strings.TrimSpace(in.Reason), action == "extend")
			case "cancel":
				agent.cancelModelWait()
			default:
				return mcp.ToolResult{}, fmt.Errorf("action must be set, extend or cancel")
			}

			out, err := json.Marshal(map[string]any{
				"ok":                         true,
				"action":                     action,
				"expected_user_wait_seconds": seconds,
				"reason":                     strings.TrimSpace(in.Reason),
			})
			if err != nil {
				return mcp.ToolResult{}, err
			}
			return mcp.ToolResult{OutputJSON: string(out)}, nil
		},
	}
}

func orEmptyObject(argsJSON string) string {
	if strings.TrimSpace(argsJSON) == "" {
		return "{}"
	}
	return argsJSON
}

func clampWaitSeconds(seconds int) int {
	return min(max(seconds, mcp.MinExpectedUserWaitSeconds), mcp.MaxExpectedUserWaitSeconds)
}

// setModelWait stores an explicit wait and re-arms the clock when the agent is
// already idle in LISTENING. 'set' on a turn that answers the active item drops
// that item; 'extend' keeps the participant on it.
func (a *AIAgent) setModelWait(seconds int, reason string, extend bool) {
	wc := &a.waitClock
	wc.mu.Lock()
	if extend {
		wc.participantSpokeSinceItem = false
	} else if wc.participantSpokeSinceItem {
		a.clearActiveItemLocked()
	}
	wc.modelWait = time.Duration(clampWaitSeconds(seconds)) * time.Second
	wc.reason = reason
	wc.mu.Unlock()

	a.armWaitClock()
}

// cancelModelWait clears an explicit wait, e.g. once the task is done.
func (a *AIAgent) cancelModelWait() {
	wc := &a.waitClock
	wc.mu.Lock()
	a.clearActiveItemLocked()
	wc.modelWait = 0
	wc.reason = ""
	wc.participantEdited = false
	wc.mu.Unlock()
}

// clearActiveItemLocked forgets the item the lesson was on.
func (a *AIAgent) clearActiveItemLocked() {
	a.waitClock.activeTaskText = ""
	a.waitClock.activeAnchorID = ""
	a.waitClock.participantSpokeSinceItem = false
}

// waitClockToolMeta is the part of a tool call's arguments the clock reads: how
// long the participant gets, and what the call puts in front of them.
type waitClockToolMeta struct {
	ExpectedWait int    `json:"expected_user_wait_seconds"`
	Action       string `json:"action"`
	Duration     int    `json:"duration_seconds"`
	Mermaid      string `json:"mermaid"`
	Question     string `json:"question"`
	Heading      string `json:"heading"`
	Markdown     string `json:"markdown"`
	Blocks       []struct {
		Text    string   `json:"text"`
		Columns []string `json:"columns"`
	} `json:"blocks"`
	Shapes []struct {
		Label string `json:"label"`
	} `json:"shapes"`
}

// summarizeActiveToolText reduces what a workspace tool just showed the
// participant to a short label, so a later check-in stays on that same item.
func summarizeActiveToolText(toolName string, meta waitClockToolMeta) string {
	var parts []string
	switch toolName {
	case mcp.ToolWhiteboardWriteContent:
		for _, block := range meta.Blocks {
			parts = append(parts, firstNonEmpty(block.Text, strings.Join(block.Columns, " | ")))
		}
	case mcp.ToolWhiteboardDrawShapes:
		for _, shape := range meta.Shapes {
			parts = append(parts, shape.Label)
		}
	case mcp.ToolWhiteboardDrawDiagram:
		parts = append(parts, meta.Mermaid)
	case mcp.ToolCreateQuiz, mcp.ToolCreatePoll:
		parts = append(parts, meta.Question)
	case mcp.ToolNotepadWrite:
		parts = append(parts, firstNonEmpty(meta.Heading, meta.Markdown))
	default:
		return ""
	}
	return SanitizeUntrustedToolText(strings.Join(cleanStringList(parts), " — "), activeTaskTextRunes)
}

// onToolResultWaitClock remembers the element a workspace tool just highlighted,
// so a check-in can point the participant back at it.
func (a *AIAgent) onToolResultWaitClock(toolName, outputJSON string, isError bool) {
	if isError {
		return
	}
	var out struct {
		AnchorElementID string `json:"anchorElementId"`
		GroupID         string `json:"groupId"`
	}
	if err := json.Unmarshal([]byte(orEmptyObject(outputJSON)), &out); err != nil {
		return
	}
	anchorID := firstNonEmpty(out.AnchorElementID, out.GroupID)
	if anchorID == "" {
		return
	}

	a.waitClock.mu.Lock()
	a.waitClock.activeAnchorID = anchorID
	a.waitClock.mu.Unlock()
	a.logger.WithFields(logrus.Fields{"tool": toolName, "anchorId": anchorID}).Debug("ai agent: tracked the active workspace item")
}

// onToolCallWaitClock folds what a tool call changes about the pending wait into
// the clock, before the tool runs.
func (a *AIAgent) onToolCallWaitClock(toolName, argsJSON string) {
	var meta waitClockToolMeta
	_ = json.Unmarshal([]byte(orEmptyObject(argsJSON)), &meta)
	action := strings.ToLower(strings.TrimSpace(meta.Action))

	wc := &a.waitClock
	wc.mu.Lock()
	switch toolName {
	case mcp.ToolManageCountdownTimer:
		switch action {
		case "start", "resume", "extend":
			if meta.Duration > 0 {
				// The visible countdown paces the turn, so the clock stays quiet.
				wc.countdownUntil = time.Now().Add(time.Duration(meta.Duration) * time.Second)
				a.stopWaitClockTimerLocked()
			}
		case "stop", "pause":
			wc.countdownUntil = time.Time{}
		}

	case mcp.ToolSetWorkspaceLock:
		switch action {
		case "unlock":
			wc.workspaceUnlocked = true
		case "lock", "close":
			// The participant's turn on the workspace is over.
			a.resetWorkspaceWaitLocked()
		}

	case mcp.ToolWhiteboardManageBoard:
		switch action {
		case "unlock_board":
			wc.workspaceUnlocked = true
		case "lock_board", "close_board":
			a.resetWorkspaceWaitLocked()
		case "clear_board":
			// The board no longer shows an item to stay on.
			a.clearActiveItemLocked()
		}

	case mcp.ToolWhiteboardLaserPoint:
		// Pointing back at the item keeps it active for this turn.
		wc.participantSpokeSinceItem = false

	case mcp.ToolCreateQuiz, mcp.ToolCreatePoll:
		wc.quizOpen = true
		wc.reason = toolName

	case mcp.ToolClosePoll:
		wc.quizOpen = false
		a.clearActiveItemLocked()

	case mcp.ToolRecordLearningProgress:
		wc.participantEdited = false
		wc.quizOpen = false
		a.clearActiveItemLocked()
	}

	// A new item on screen replaces the previous one, so the next check-in talks
	// about what the participant can actually see.
	if summary := summarizeActiveToolText(toolName, meta); summary != "" {
		wc.activeTaskText = summary
		wc.activeAnchorID = ""
		wc.participantSpokeSinceItem = false
	}

	if meta.ExpectedWait > 0 && toolName != mcp.ToolManageUserWaitClock {
		wc.modelWait = time.Duration(clampWaitSeconds(meta.ExpectedWait)) * time.Second
		wc.reason = toolName
	}
	wc.mu.Unlock()
}

// resetWorkspaceWaitLocked forgets the participant's workspace turn.
func (a *AIAgent) resetWorkspaceWaitLocked() {
	a.waitClock.workspaceUnlocked = false
	a.waitClock.participantEdited = false
	a.waitClock.modelWait = 0
	a.waitClock.reason = ""
	a.clearActiveItemLocked()
}

// agentState returns the current runtime state.
func (a *AIAgent) agentState() aiAgentRuntimeState {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.state
}

// markWaitClockTurnCompleted records that the agent finished a turn, so the
// clock may start once the queued audio drained.
func (a *AIAgent) markWaitClockTurnCompleted() {
	a.waitClock.mu.Lock()
	a.waitClock.hasTurnCompleted = true
	a.waitClock.mu.Unlock()
}

// syncWaitClockFromState arms the clock when the agent listens and stops it
// whenever the agent owns the turn again.
func (a *AIAgent) syncWaitClockFromState(snapshot aiAgentRuntimeState) {
	if snapshot.state == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING && !snapshot.speaking {
		a.armWaitClock()
		return
	}
	a.disarmWaitClockTimer()
}

// armWaitClock starts the silence clock with the duration the lesson state calls
// for. It is a no-op while the agent speaks, thinks, draws, is paused, or when
// the participant already ignored the maximum number of check-ins.
func (a *AIAgent) armWaitClock() {
	if a.ctx.Err() != nil || a.paused.Load() || a.remainingPlayout() > 0 {
		return
	}
	if snapshot := a.agentState(); snapshot.state != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING || snapshot.speaking {
		return
	}

	wc := &a.waitClock
	wc.mu.Lock()
	defer wc.mu.Unlock()

	if !wc.hasTurnCompleted {
		return
	}
	// consecutiveIdle counts participant silence only, so re-arming the clock (from the model or a tool call)
	// must never clear it, or an AFK participant would loop on check-in #1 forever.
	if wc.consecutiveIdle >= maxConsecutiveIdleCheckIns {
		return
	}
	if wc.countdownUntil.IsZero() {
		a.scheduleWaitClockLocked(wc.waitDuration())
		return
	}
	// A visible countdown paces the turn: normally the browser reports 00:00 and
	// the agent's turn re-arms this clock. The timer is the backup for a tab that was throttled and never sent it.
	if rem := time.Until(wc.countdownUntil); rem > 0 {
		a.scheduleWaitClockLocked(rem + countdownFallbackGrace)
		return
	}
	wc.countdownUntil = time.Time{}
	a.scheduleWaitClockLocked(wc.waitDuration())
}

// waitDuration picks the silence to give the participant before checking in,
// most specific state first.
func (wc *aiAgentWaitClock) waitDuration() time.Duration {
	switch {
	case wc.participantEdited:
		// 8s after their last stroke, so the check-in is a review of finished work.
		return postEditSettleDuration
	case wc.consecutiveIdle == 1:
		return max(wc.modelWait, secondIdleCheckInDuration)
	case wc.modelWait > 0:
		return wc.modelWait
	case wc.workspaceUnlocked:
		return defaultExerciseWaitDuration
	case wc.quizOpen:
		return defaultQuizWaitDuration
	default:
		return defaultVoiceWaitDuration
	}
}

func (a *AIAgent) scheduleWaitClockLocked(wait time.Duration) {
	a.waitClock.armedAt = time.Now()
	a.waitClock.armedDuration = wait
	a.stopWaitClockTimerLocked()
	a.waitClock.timer = time.AfterFunc(wait, a.onWaitClockFired)
}

func (a *AIAgent) disarmWaitClockTimer() {
	a.waitClock.mu.Lock()
	defer a.waitClock.mu.Unlock()
	a.stopWaitClockTimerLocked()
}

func (a *AIAgent) stopWaitClockTimerLocked() {
	if a.waitClock.timer != nil {
		a.waitClock.timer.Stop()
		a.waitClock.timer = nil
	}
}

// postponeWaitClock pushes a pending check-in out to at least the settle window,
// so it never lands on top of the participant's own speech.
func (a *AIAgent) postponeWaitClock() {
	wc := &a.waitClock
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if wc.timer == nil {
		return
	}
	a.scheduleWaitClockLocked(max(wc.armedDuration, postEditSettleDuration))
}

// onWaitClockFired checks in on a participant who stayed quiet, escalating from
// a gentle nudge to waiting quietly for them.
func (a *AIAgent) onWaitClockFired() {
	if a.ctx.Err() != nil || a.paused.Load() || a.remainingPlayout() > 0 {
		return
	}
	if snapshot := a.agentState(); snapshot.state != plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING || snapshot.speaking {
		return
	}

	wc := &a.waitClock
	wc.mu.Lock()
	a.stopWaitClockTimerLocked()
	waited, reason := wc.armedDuration, wc.reason
	activeText, anchorID := wc.activeTaskText, wc.activeAnchorID
	// The clock has fired, so no countdown is pacing the turn any more — also true
	// when this was the fallback of a countdown the browser never closed.
	wc.countdownUntil = time.Time{}

	var prompt string
	switch {
	case wc.participantEdited:
		wc.participantEdited = false
		wc.consecutiveIdle++
		prompt = "The participant has finished or paused after writing/drawing on the workspace and has been quiet for 8 " +
			"seconds. Check their latest workspace content now: if it looks complete, review it, give encouraging " +
			"feedback, and advance to the next exercise or question; if it looks unfinished, warmly ask if they are " +
			"ready for you to check or want a hint. Remember to set expected_user_wait_seconds (or call " +
			"manage_user_wait_clock) for the next step."
	case wc.consecutiveIdle == 0:
		wc.consecutiveIdle = 1
		if activeText != "" {
			anchorHint := ""
			if anchorID != "" {
				anchorHint = fmt.Sprintf(" (if helpful, you may call whiteboard_laser_point with motion={kind:\"circle_element\", target_element_id:%q} to point back at it)", anchorID)
			}
			prompt = fmt.Sprintf("The expected wait time (%ds, reason=%q) has elapsed and the participant has been quiet on the current active item: %q. "+
				"STRICT RULE: Stay 100%% in this current context — do NOT write or draw a new topic, new section, or new question on the whiteboard/notepad yet! "+
				"In 1-2 short, warm sentences: if this current item is a question, quiz, or exercise, offer a simple hint or re-explain it%s without giving away the answer and ask if they want to try; "+
				"if this current item is a demo walkthrough, diagram, or explanation, briefly highlight one key takeaway on THIS item%s and ask if they have any questions about it or are ready to move to the next section. "+
				"Also call manage_user_wait_clock to set the next wait duration.",
				int(waited.Seconds()), SanitizeUntrustedToolText(reason, 60), activeText, anchorHint, anchorHint)
		} else if strings.EqualFold(strings.TrimSpace(reason), "greeting_reply") {
			prompt = fmt.Sprintf("The expected wait time (%ds, reason=%q) has elapsed and the participant has been quiet. "+
				"In 1-2 short, warm sentences, check if they are ready or gently introduce the first step, and call manage_user_wait_clock to set the next wait duration.",
				int(waited.Seconds()), SanitizeUntrustedToolText(reason, 60))
		} else {
			prompt = fmt.Sprintf("The expected wait time (%ds, reason=%q) has elapsed and the participant has been quiet. "+
				"In 1-2 short, warm sentences, gently follow up or offer a brief hint on what you just asked — do NOT restart the lesson from the beginning — and call manage_user_wait_clock to set the next wait duration.",
				int(waited.Seconds()), SanitizeUntrustedToolText(reason, 60))
		}
	case wc.consecutiveIdle == 1:
		wc.consecutiveIdle = 2
		wc.modelWait = 0
		prompt = "The participant is still quiet after your check-in. In one short, friendly sentence, let them know you " +
			"are right here whenever they are ready to continue — they can simply speak or write on the board when " +
			"ready — and then wait quietly without calling manage_user_wait_clock."
	default:
		wc.mu.Unlock()
		return
	}
	wc.mu.Unlock()

	if err := a.SendProactiveContext(prompt, waitClockContextSource); err != nil {
		a.logger.WithError(err).Debug("ai agent: failed to send the wait clock check-in")
	}
}

// onWaitClockParticipantEdit treats a workspace edit as activity: it re-arms the
// clock to the settle window so the review happens once they stop.
func (a *AIAgent) onWaitClockParticipantEdit(reason string) {
	if reason != waitClockWhiteboardEditReason && reason != waitClockNotepadEditReason {
		return
	}

	wc := &a.waitClock
	wc.mu.Lock()
	wc.consecutiveIdle = 0
	wc.participantEdited = true
	wc.mu.Unlock()

	a.armWaitClock()
}

// onWaitClockUserSpeech resets the clock and tells the model what it is pacing,
// so it can adjust or cancel the wait alongside the participant's words.
func (a *AIAgent) onWaitClockUserSpeech() {
	// A note is only useful before a reply starts: VAD often moves the agent to
	// THINKING before STT finalizes, and a passive note sent then lands at the end
	// of a later turn instead.
	state := a.agentState()
	isListening := state.state == plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_LISTENING && !state.speaking

	wc := &a.waitClock
	wc.mu.Lock()
	wc.consecutiveIdle = 0
	if wc.activeTaskText != "" {
		wc.participantSpokeSinceItem = true
	}
	active := wc.modelWait > 0 || wc.workspaceUnlocked || wc.quizOpen || wc.participantEdited
	var note string
	if active && isListening {
		remaining := int(time.Until(wc.armedAt.Add(wc.armedDuration)).Seconds())
		if remaining < 0 {
			remaining = 0
		}
		note = fmt.Sprintf("Active wait clock: reason=%q, expected_user_wait_seconds=%d (%ds remaining, "+
			"workspace_unlocked=%t, participant_edited=%t). Respond to the participant immediately as normal, "+
			"and in your reply call manage_user_wait_clock to set/extend the next wait time or "+
			"manage_user_wait_clock(action=\"cancel\") if the task is complete.",
			SanitizeUntrustedToolText(wc.reason, 60), int(wc.armedDuration.Seconds()), remaining,
			wc.workspaceUnlocked, wc.participantEdited)
		if wc.activeTaskText != "" {
			note += fmt.Sprintf(" Current workspace item on screen: %q (stay on it only if still unfinished; "+
				"if the participant answered it or asked to move on, advance normally).", wc.activeTaskText)
		}
	}
	wc.mu.Unlock()

	if note != "" {
		if err := a.SendContext(note, waitClockContextSource); err != nil {
			a.logger.WithError(err).Debug("ai agent: failed to inject the wait clock context")
		}
	}
	a.postponeWaitClock()
}

// resetWaitClockIdle marks participant activity that answered the agent's turn.
func (a *AIAgent) resetWaitClockIdle() {
	a.waitClock.mu.Lock()
	defer a.waitClock.mu.Unlock()
	a.waitClock.consecutiveIdle = 0
}

// onWaitClockExternalActivity records a note from outside the session, such as a poll answer or
// the browser's countdown expiry, which also closes the quiz the clock was waiting on and ends the countdown's backup timer.
func (a *AIAgent) onWaitClockExternalActivity() {
	a.waitClock.mu.Lock()
	defer a.waitClock.mu.Unlock()
	a.waitClock.consecutiveIdle = 0
	a.waitClock.quizOpen = false
	a.waitClock.countdownUntil = time.Time{}
	// A poll answer or a countdown expiry closes the item the clock waited on.
	a.clearActiveItemLocked()
}

// canAcceptParticipantAudio reports whether participant audio may reach the provider yet. Microphone frames that
// arrive before the opening greeting prompt is sent would make the model answer them and the greeting in one turn,
// and an agent without a room (as the low-level tests build) never greets, so it always accepts audio.
func (a *AIAgent) canAcceptParticipantAudio() bool {
	if a.roomAgent == nil {
		return true
	}
	a.waitClock.mu.Lock()
	defer a.waitClock.mu.Unlock()
	return a.waitClock.openingPromptSent
}

// NotifyParticipantReady lets the agent open the conversation once the client reports that the participant is in the room.
func (a *AIAgent) NotifyParticipantReady() {
	a.waitClock.mu.Lock()
	a.waitClock.participantReady = true
	a.waitClock.mu.Unlock()

	a.maybeScheduleOpeningGreeting()
}

// maybeScheduleOpeningGreeting makes the agent speak first once the session is really in the room with a known,
// ready participant. An agent built without a room (as the low-level tests do) never greets on its own.
func (a *AIAgent) maybeScheduleOpeningGreeting() {
	// A participant_ready that arrives during the knowledge warmup only records itself;
	// Start schedules the greeting once the agent is listening.
	if !a.started.Load() || a.roomAgent == nil || a.Learner().UserID == "" {
		return
	}

	wc := &a.waitClock
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if !wc.participantReady || wc.greeted {
		return
	}
	wc.greeted = true
	a.stopGreetingTimerLocked()
	wc.greetingTimer = time.AfterFunc(openingGreetingDelay, a.fireOpeningGreeting)
}

func (a *AIAgent) stopGreetingTimerLocked() {
	if a.waitClock.greetingTimer != nil {
		a.waitClock.greetingTimer.Stop()
		a.waitClock.greetingTimer = nil
	}
}

// stopWaitClockTimers releases both timers when the session ends.
func (a *AIAgent) stopWaitClockTimers() {
	a.waitClock.mu.Lock()
	defer a.waitClock.mu.Unlock()
	a.stopWaitClockTimerLocked()
	a.stopGreetingTimerLocked()
}

// fireOpeningGreeting speaks the first turn, unless the participant already took
// the conversation.
func (a *AIAgent) fireOpeningGreeting() {
	// The greeting is the agent's first turn, so participant audio may only reach the provider from here on,
	// including when the prompt is skipped because the participant already took the conversation.
	defer func() {
		a.waitClock.mu.Lock()
		a.waitClock.openingPromptSent = true
		a.waitClock.mu.Unlock()
	}()

	if a.ctx.Err() != nil || a.paused.Load() {
		return
	}
	switch state := a.agentState(); state.state {
	case plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_SPEAKING,
		plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_THINKING,
		plugnmeet.AIAgentRuntimeState_AI_AGENT_RUNTIME_STATE_DRAWING:
		return
	default:
		if state.speaking {
			return
		}
	}
	if a.guard != nil && a.guard.TurnCount() > 0 {
		return
	}

	learner := a.Learner().UserName
	if strings.TrimSpace(learner) == "" {
		learner = "the participant"
	}

	var prompt string
	if a.resuming {
		prompt = fmt.Sprintf("The session is connected with %s. Warmly welcome them back in 1 short sentence, briefly "+
			"remind them where you left off on %q, and call manage_user_wait_clock (e.g. expected_user_wait_seconds=5) "+
			"so the lesson continues smoothly.", learner, topicLabel(a.boundary.Topic))
	} else {
		prompt = fmt.Sprintf("The session just started and %s is in the room. Speak first now: greet them warmly in "+
			"1-2 short sentences, introduce yourself as %s and today's topic (%q), and call manage_user_wait_clock "+
			"(e.g. expected_user_wait_seconds=5) so you continue automatically into the first step even if they stay quiet.",
			learner, a.agentName, topicLabel(a.boundary.Topic))
	}

	if err := a.SendProactiveContext(prompt, waitClockContextSource); err != nil {
		a.logger.WithError(err).Debug("ai agent: failed to send the opening greeting")
	}
}
