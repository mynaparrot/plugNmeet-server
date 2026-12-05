package natsservice

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/sirupsen/logrus"
	"go.uber.org/fx"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	Prefix = "pnm-"

	// ConsolidatedRoomBucketPrefix is the prefix for the new single bucket for all room-related data.
	ConsolidatedRoomBucketPrefix = Prefix + "room-"

	// RoomInfoKeyPrefix format: info_<field>
	RoomInfoKeyPrefix = "info_"

	// UserKeyPrefix format: user_<userId>-FIELD_<field>
	UserKeyPrefix = "user_"
	// UserKeyFieldPrefix is the separator between the userId and the field.
	UserKeyFieldPrefix = "-FIELD_"
	// FileKeyPrefix format: file_<fileId>
	FileKeyPrefix = "file_"
)

var protoJsonOpts = protojson.MarshalOptions{
	EmitUnpopulated: true,
	UseProtoNames:   true,
}

type NatsService struct {
	ctx        context.Context
	cancel     context.CancelFunc
	app        *config.AppConfig
	defaultTTL time.Duration
	nc         *nats.Conn
	js         jetstream.JetStream
	cs         *NatsCacheService
	logger     *logrus.Entry

	// roomAdmissionLocks serializes participant admission per room (striped by roomId hash) so the max_participants check
	// and the reservation are atomic within this process. Zero-value ready, nothing to release.
	roomAdmissionLocks [64]sync.Mutex
}

var (
	_ insightsservice.RoomBroadcaster  = (*NatsService)(nil)
	_ insightsservice.AIAgentTransport = (*NatsService)(nil)
)

type Args struct {
	fx.In
	Ctx    context.Context
	App    *config.AppConfig
	Nc     *nats.Conn
	Js     jetstream.JetStream
	Logger *logrus.Logger
}

func New(args Args) *NatsService {
	log := args.Logger.WithField("service", "nats")
	ctx, cancel := context.WithCancel(args.Ctx)

	return &NatsService{
		ctx:        ctx,
		cancel:     cancel,
		app:        args.App,
		defaultTTL: *args.App.NatsInfo.DefaultTTL,
		nc:         args.Nc,
		js:         args.Js,
		cs:         newNatsCacheService(ctx, log),
		logger:     log,
	}
}

func (s *NatsService) Initialized(lc fx.Lifecycle) error {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if err := s.createRoomNatsStream(); err != nil {
				s.logger.WithError(err).Error("failed to initialize nats stream")
				return err
			}
			if err := s.createRecorderKVAndWatch(); err != nil {
				s.logger.WithError(err).Error("failed to initialize recorder KV and watch")
				return err
			}
			return nil
		},
		OnStop: func(_ context.Context) error {
			s.logger.Info("NatsService closing..")
			s.cs.Shutdown()
			s.cancel()
			return nil
		},
	})
	return nil
}

// formatConsolidatedRoomBucket generates the bucket name for a consolidated room.
// The format will be `pnm-room-<roomId>`.
func (s *NatsService) formatConsolidatedRoomBucket(roomId string) string {
	return ConsolidatedRoomBucketPrefix + roomId
}

// formatRoomKey generates a key for a room-level info field.
// The format will be `info_<field>`.
func (s *NatsService) formatRoomKey(field string) string {
	return RoomInfoKeyPrefix + field
}

// formatUserKey generates a key for a specific user's field.
// The format will be `user_<userId>-FIELD_<field>`.
func (s *NatsService) formatUserKey(userId, field string) string {
	return UserKeyPrefix + userId + UserKeyFieldPrefix + field
}

// formatFileKey generates the key for a specific file's metadata.
// The format will be `file_<fileId>`.
func (s *NatsService) formatFileKey(fileId string) string {
	return FileKeyPrefix + fileId
}

// MarshalToProtoJson will convert data into proper format
func (s *NatsService) MarshalToProtoJson(m proto.Message) (string, error) {
	marshal, err := protoJsonOpts.Marshal(m)
	if err != nil {
		return "", err
	}

	return string(marshal), nil
}

// MarshalRoomMetadata will convert metadata struct to proper json format
func (s *NatsService) MarshalRoomMetadata(meta *plugnmeet.RoomMetadata) (string, error) {
	meta.MetadataId = new(uuid.NewString())

	marshal, err := s.MarshalToProtoJson(meta)
	if err != nil {
		return "", err
	}

	return marshal, nil
}

// UnmarshalRoomMetadata will convert metadata string to proper format
func (s *NatsService) UnmarshalRoomMetadata(metadata string) (*plugnmeet.RoomMetadata, error) {
	meta := new(plugnmeet.RoomMetadata)
	err := protojson.Unmarshal([]byte(metadata), meta)
	if err != nil {
		return nil, err
	}

	return meta, nil
}

// MarshalUserMetadata will create proper json string of user's metadata
func (s *NatsService) MarshalUserMetadata(meta *plugnmeet.UserMetadata) (string, error) {
	meta.MetadataId = new(uuid.NewString())

	marshal, err := s.MarshalToProtoJson(meta)
	if err != nil {
		return "", err
	}

	return marshal, nil
}

// UnmarshalUserMetadata will create proper formatted medata from json string
func (s *NatsService) UnmarshalUserMetadata(metadata string) (*plugnmeet.UserMetadata, error) {
	m := new(plugnmeet.UserMetadata)
	if err := protojson.Unmarshal([]byte(metadata), m); err != nil {
		return nil, err
	}

	return m, nil
}
