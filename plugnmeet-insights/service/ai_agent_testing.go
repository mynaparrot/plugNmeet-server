package insightsservice

import (
	"context"
	"errors"
	"io"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/sirupsen/logrus"
)

// NewTestAIAgent builds the runtime of one room against a caller-provided
// realtime session, so a test in another package can drive the real agent
// instead of a hand-written stand-in.
//
// It needs no LiveKit connection, opens no provider session and starts no
// loops: it also does not register the agent in the process-wide registry, so
// several hosts can be modelled in one test process. Call Start only when a
// test really wants the goroutines and the registration.
func NewTestAIAgent(roomID string, session insights.RealtimeSession, onStopped func(reason string)) (*AIAgent, error) {
	if roomID == "" {
		return nil, errors.New("ai agent: room id is required")
	}
	if session == nil {
		return nil, errors.New("ai agent: a realtime session is required")
	}

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	return newAIAgent(&aiAgentCoreArgs{
		Ctx:       context.Background(),
		Payload:   &insights.InsightsTaskPayload{RoomId: roomID, ServiceType: insights.ServiceTypeAIAgent},
		Features:  &plugnmeet.InsightsAIAgentFeatures{},
		Session:   session,
		Logger:    logrus.NewEntry(logger),
		OnStopped: onStopped,
	})
}
