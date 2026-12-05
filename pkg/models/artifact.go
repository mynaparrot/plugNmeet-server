package models

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	dbservice "github.com/mynaparrot/plugnmeet-server/pkg/services/db"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
	"github.com/sirupsen/logrus"
	"go.uber.org/fx"
	"google.golang.org/protobuf/encoding/protojson"
)

type ArtifactEventName string

const (
	ArtifactCreated ArtifactEventName = "artifact_created"
)

type ArtifactModel struct {
	ctx             context.Context
	app             *config.AppConfig
	ds              *dbservice.DatabaseService
	rs              *redisservice.RedisService
	natsService     *natsservice.NatsService
	webhookNotifier *helpers.WebhookNotifier
	analyticsModel  *AnalyticsModel
	log             *logrus.Entry
}

type ArtifactModelArgs struct {
	fx.In
	Ctx             context.Context
	App             *config.AppConfig
	Ds              *dbservice.DatabaseService
	RedisService    *redisservice.RedisService
	NatsService     *natsservice.NatsService
	WebhookNotifier *helpers.WebhookNotifier
	AnalyticsModel  *AnalyticsModel
	Logger          *logrus.Logger
}

func NewArtifactModel(args ArtifactModelArgs) *ArtifactModel {
	return &ArtifactModel{
		ctx:             args.Ctx,
		app:             args.App,
		ds:              args.Ds,
		rs:              args.RedisService,
		natsService:     args.NatsService,
		webhookNotifier: args.WebhookNotifier,
		analyticsModel:  args.AnalyticsModel,
		log:             args.Logger.WithField("model", "artifact"),
	}
}

func (m *ArtifactModel) buildPath(fileName, roomId string, artifactType plugnmeet.RoomArtifactType) (relativePath string, absolutePath string, err error) {
	relativeDir := filepath.Join(strings.ToLower(artifactType.String()), roomId)
	absoluteDir := filepath.Join(*m.app.ArtifactsSettings.StoragePath, relativeDir)

	err = os.MkdirAll(absoluteDir, 0755)
	if err != nil {
		return "", "", fmt.Errorf("failed to create artifact directory: %w", err)
	}

	relativePath = filepath.Join(relativeDir, fileName)
	absolutePath = filepath.Join(absoluteDir, fileName)
	return
}

// runUploadHook is a helper that executes the upload hook pipeline if a file is present in the metadata.
// It modifies the FilePath in the metadata object in-place if the hook is successful.
// If the hook fails, it logs the error but does not return it, allowing fallback to local storage.
func (m *ArtifactModel) runUploadHook(roomId, roomSid string, roomTableId uint64, metadata *plugnmeet.RoomArtifactMetadata, log *logrus.Entry) {
	if !m.app.Hooks.HasUploadHook() {
		return
	}
	if metadata.FileInfo == nil || metadata.FileInfo.FilePath == "" {
		return
	}

	log.Info("Upload hook is configured, preparing to run pipeline...")

	absolutePath, err := filepath.Abs(filepath.Join(*m.app.ArtifactsSettings.StoragePath, metadata.FileInfo.FilePath))
	if err != nil {
		log.WithError(err).Error("could not build absolute path for hook, fallback to local storage")
		return
	}

	req := hooks.UploadHookData{
		InputPath:    absolutePath,
		HookFileType: hooks.HookFileTypeArtifact,
		RoomId:       roomId,
		RoomSid:      roomSid,
		RoomTableId:  roomTableId,
	}

	res, err := m.app.Hooks.RunUploadHook(&req, log)
	if err != nil {
		log.WithError(err).Error("upload hook pipeline failed, fallback to local storage")
		return
	}

	if res != nil && res.OutputPath != "" {
		log.Infof("Upload hook successful, updating file path from '%s' to '%s'", metadata.FileInfo.FilePath, res.OutputPath)
		metadata.FileInfo.FilePath = res.OutputPath
	}
}

// MoveToTrash moves a specified file to the configured backup/trash directory.
// It returns the new path of the file in the trash directory.
func (m *ArtifactModel) MoveToTrash(filePath string) (string, error) {
	if !m.app.ArtifactsSettings.EnableDelArtifactsBackup {
		// If backup is disabled, delete the file permanently.
		if err := os.Remove(filePath); err != nil {
			return "", err
		}
		return "", nil // Return empty string to indicate permanent deletion
	}

	// Construct the destination path in the trash directory
	fileName := filepath.Base(filePath)
	trashPath := filepath.Join(m.app.ArtifactsSettings.DelArtifactsBackupPath, fileName)

	// Use os.Rename to move the file.
	if err := os.Rename(filePath, trashPath); err != nil {
		return "", err
	}

	// Update the modification time otherwise janitor will delete it based on old value.
	currentTime := time.Now().UTC()
	if err := os.Chtimes(trashPath, currentTime, currentTime); err != nil {
		// Log a warning and continue.
		m.log.WithError(err).Warnf("failed to update modification time for moved artifact: %s", trashPath)
	}

	m.log.Infof("Moved artifact file %s to trash at %s", filePath, trashPath)
	return trashPath, nil
}

// CreateAllRoomUsageArtifacts is responsible for creating artifact records for all usage-based services
// when a room ends.
func (m *ArtifactModel) CreateAllRoomUsageArtifacts(roomId, roomSid string, roomTableId uint64, log *logrus.Entry) {
	log = log.WithFields(logrus.Fields{
		"method": "CreateAllRoomUsageArtifacts",
	})

	// Speech Transcription file (content artifact; always child-owned)
	transFileArtifactId, err := m.createSpeechTranscriptionFileArtifact(roomId, roomSid, roomTableId, log)
	if err != nil {
		log.WithError(err).Error("failed to create speech transcription artifact")
	}

	// Resolve the usage-artifact owner: cost usage artifacts originating in a
	// breakout room are owned by the parent room. Usage hashes are still
	// harvested from the source (roomId) keys. This resolution MUST happen
	// before any cleanup-enabled usage hash is consumed: on failure we leave the
	// source cost data untouched.
	roomInfo, err := m.ds.GetRoomInfoByTableId(roomTableId)
	if err != nil || roomInfo == nil {
		log.WithError(err).Error("failed to resolve room info for usage artifacts, skipping cost usage harvest")
		return
	}

	sourceTableId := roomInfo.ID
	ownerRoomId, ownerRoomSid, ownerTableId := roomInfo.RoomId, roomInfo.Sid, roomInfo.ID
	isBreakout := roomInfo.IsBreakoutRoom != 0

	if isBreakout {
		parentRoomId, parentTableId, perr := helpers.ParseBreakoutParentRoomRef(roomInfo.ParentRoomID)
		if perr != nil {
			log.WithError(perr).Error("failed to parse parent room reference for usage artifacts, skipping cost usage harvest")
			return
		}

		// Resolve by table id, never by roomId: the same roomId can have many
		// room_info sessions and only the encoded parent row is authoritative.
		parentInfo, perr := m.ds.GetRoomInfoByTableId(parentTableId)
		if perr != nil || parentInfo == nil {
			log.WithError(perr).WithField("parentTableId", parentTableId).Error("failed to resolve parent room info for usage artifacts, skipping cost usage harvest")
			return
		}
		if parentInfo.RoomId != parentRoomId {
			log.WithFields(logrus.Fields{
				"parentRoomId":    parentRoomId,
				"parentRowRoomId": parentInfo.RoomId,
				"parentTableId":   parentTableId,
			}).Error("parent room reference does not match the resolved parent row, skipping cost usage harvest")
			return
		}

		ownerRoomId, ownerRoomSid, ownerTableId = parentInfo.RoomId, parentInfo.Sid, parentInfo.ID
	}

	// Speech Transcription
	if err := m.createSpeechTranscriptionUsageArtifact(roomId, ownerRoomId, ownerRoomSid, sourceTableId, ownerTableId, isBreakout, transFileArtifactId, log); err != nil {
		log.WithError(err).Error("failed to create speech transcription usage artifact")
	}

	// Chat Translation
	if err := m.createChatTranslationUsageArtifact(roomId, ownerRoomId, ownerRoomSid, sourceTableId, ownerTableId, isBreakout, log); err != nil {
		log.WithError(err).Error("failed to create chat translation usage artifact")
	}

	// Synthesized Speech
	if err := m.createSynthesizedSpeechUsageArtifact(roomId, ownerRoomId, ownerRoomSid, sourceTableId, ownerTableId, isBreakout, log); err != nil {
		log.WithError(err).Error("failed to create synthesized speech usage artifact")
	}

	// AI Text Chat Usage (chat + summary)
	if err := m.createAITextChatUsageArtifacts(roomId, ownerRoomId, ownerRoomSid, sourceTableId, ownerTableId, isBreakout, log); err != nil {
		log.WithError(err).Error("failed to create AI text chat session usage artifact")
	}

	// The room's usage has been harvested into artifacts, so clear its live cost.
	if err := m.rs.CleanupInsightsLiveCost(m.ctx, roomId); err != nil {
		log.WithError(err).Warn("failed to clean up the insights live cost")
	}
}

// setUsageArtifactProvenance records where a usage artifact originated. The
// boolean lets clients filter breakout activity, while the source table id pins
// the exact source room session (which a roomId cannot do on its own).
// occurred_in_breakout_room is an optional proto3 field so that both true and
// false are present in the marshaled JSON; protojson omits unpopulated plain
// scalar bools, which would hide main-room usage.
func (m *ArtifactModel) setUsageArtifactProvenance(metadata *plugnmeet.RoomArtifactMetadata, sourceRoomTableId uint64, isBreakout bool) {
	metadata.OccurredInBreakoutRoom = new(isBreakout)
	metadata.SourceRoomTableId = sourceRoomTableId
}

func (m *ArtifactModel) sendWebhookNotification(eventName ArtifactEventName, roomSid string, artifact *dbmodels.RoomArtifact, metadata *plugnmeet.RoomArtifactMetadata, forceSend bool) {
	if m.webhookNotifier != nil {
		msg := &plugnmeet.CommonNotifyEvent{
			Event: new(string(eventName)),
			Room: &plugnmeet.NotifyEventRoom{
				Sid:    &roomSid,
				RoomId: &artifact.RoomId,
			},
			RoomArtifact: &plugnmeet.RoomArtifactWebhookEvent{
				Type:       plugnmeet.RoomArtifactType(artifact.Type),
				ArtifactId: artifact.ArtifactId,
				Metadata:   metadata,
			},
		}
		var err error
		if forceSend {
			m.webhookNotifier.ForceToPutInQueue(msg)
		} else {
			err = m.webhookNotifier.SendWebhookEvent(msg)
		}
		if err != nil {
			m.log.WithError(err).Errorln("error sending room created webhook")
		}
	}
}

func (m *ArtifactModel) HandleAnalyticsEvent(roomId string, eventName plugnmeet.AnalyticsEvents, hSetValue *string, eventValueInteger *int64) {
	d := &plugnmeet.AnalyticsDataMsg{
		EventType:         plugnmeet.AnalyticsEventType_ANALYTICS_EVENT_TYPE_ROOM,
		EventName:         eventName,
		RoomId:            roomId,
		HsetValue:         hSetValue,
		EventValueInteger: eventValueInteger,
	}

	m.analyticsModel.HandleEvent(d)
}

// createAndSaveArtifact is a helper to save data to DB.
func (m *ArtifactModel) createAndSaveArtifact(roomId, roomSid string, roomTableId uint64, artifactType plugnmeet.RoomArtifactType, metadata *plugnmeet.RoomArtifactMetadata, forceSend bool, log *logrus.Entry) (*dbmodels.RoomArtifact, error) {
	// If a file is associated, run the upload hook to potentially move it and update the metadata path.
	m.runUploadHook(roomId, roomSid, roomTableId, metadata, log)

	metadataBytes, err := protojson.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata: %w", err)
	}

	artifact := &dbmodels.RoomArtifact{
		ArtifactId:  uuid.NewString(),
		RoomTableID: roomTableId,
		RoomId:      roomId,
		Type:        dbmodels.RoomArtifactType(artifactType),
		Metadata:    string(metadataBytes),
	}

	_, err = m.ds.CreateRoomArtifact(artifact)
	if err != nil {
		return nil, fmt.Errorf("failed to create room artifact record: %w", err)
	}

	m.sendWebhookNotification(ArtifactCreated, roomSid, artifact, metadata, forceSend)
	log.Infof("successfully created %s artifact (id: %s) for room %s", artifactType.String(), artifact.ArtifactId, roomId)
	return artifact, nil
}

func roundAndPointer(val float64, precision int) *float64 {
	multiplier := math.Pow10(precision)
	return new(math.Round(val*multiplier) / multiplier)
}

// optionalString converts an empty string into a nil pointer so that optional
// proto fields are omitted instead of serialized as an empty value.
func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
