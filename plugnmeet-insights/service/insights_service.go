package insightsservice

import (
	"context"
	"fmt"

	"github.com/mynaparrot/plugnmeet-insights"
	"github.com/mynaparrot/plugnmeet-insights/providers/azure"
	"github.com/mynaparrot/plugnmeet-insights/providers/google"
	"github.com/mynaparrot/plugnmeet-insights/providers/openai"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

// RoomBroadcaster is the room-facing messaging an insights task needs. The host application's NATS service provides it.
type RoomBroadcaster interface {
	BroadcastSystemPubSubEventToRoom(event plugnmeet.NatsMsgServerToClientEvents, roomId string, data any) error
	BroadcastSystemNotificationToRoom(roomId, msg string, msgType plugnmeet.NatsSystemNotificationTypes, withSound bool, userId *string) error
	AddUserManuallyAndBroadcast(roomId, userId, name string, isAdmin, broadcast bool) (*plugnmeet.NatsKvUserInfo, error)
	BroadcastSystemEventToRoom(event plugnmeet.NatsMsgServerToClientEvents, roomId string, data any, toUserId *string) error
}

// LivekitConfig is the LiveKit server connection the insights agents join with.
type LivekitConfig struct {
	Host   string
	ApiKey string
	Secret string
}

// AppConfig is the subset of the host application config the insights service
// needs.
type AppConfig struct {
	Insights    *insights.InsightsConfig
	Hooks       *hooks.Config
	LivekitInfo LivekitConfig
	// ArtifactsStoragePath is the root directory for generated artifacts.
	ArtifactsStoragePath *string
}

type ProviderArgs struct {
	Ctx             context.Context
	ProviderType    insights.ProviderType
	ProviderAccount *insights.ProviderAccount
	ServiceConfig   *insights.ServiceConfig
	Logger          *logrus.Entry
	RDS             redis.UniversalClient
}

// NewProvider is a factory function that creates and returns the configured AI provider.
func NewProvider(args *ProviderArgs) (insights.Provider, error) {
	log := args.Logger.WithFields(logrus.Fields{
		"provider": args.ProviderType,
	})
	switch args.ProviderType {
	case insights.ProviderAzure:
		return azure.NewProvider(args.ProviderAccount, args.ServiceConfig, log)
	case insights.ProviderGoogle:
		return google.NewProvider(args.Ctx, args.ProviderAccount, args.ServiceConfig, log)
	case insights.ProviderOpenAI:
		return openai.NewProvider(args.Ctx, args.ProviderAccount, args.ServiceConfig, log, args.RDS)
	default:
		return nil, fmt.Errorf("unknown AI provider type: %s", args.ProviderType)
	}
}

type TaskArgs struct {
	Ctx             context.Context
	ServiceType     insights.ServiceType
	AppConf         *AppConfig
	NatsConn        *nats.Conn
	JS              jetstream.JetStream
	ServiceConfig   *insights.ServiceConfig
	ProviderAccount *insights.ProviderAccount
	Broadcaster     RoomBroadcaster
	Store           *insightsstore.Store
	Logger          *logrus.Entry
}

// NewTask is a factory that returns the correct Task implementation.
func NewTask(args *TaskArgs) (insights.Task, error) {
	switch args.ServiceType {
	case insights.ServiceTypeTranscription:
		return NewTranscriptionTask(args.AppConf, args.NatsConn, args.ServiceConfig, args.ProviderAccount, args.Broadcaster, args.Store, args.Logger)
	case insights.ServiceTypeTranslation:
		return NewTranslationTask(args.ServiceConfig, args.ProviderAccount, args.Store, args.Logger)
	case insights.ServiceTypeMeetingSummarizing:
		return NewMeetingSummarizingTask(args.Ctx, args.AppConf, args.JS, args.ServiceConfig, args.Logger)
	default:
		return nil, fmt.Errorf("unknown insights service task: %s", args.ServiceType)
	}
}
