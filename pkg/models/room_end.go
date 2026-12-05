package models

import (
	"context"
	"time"

	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	"github.com/sirupsen/logrus"
)

type onAfterRoomEndedParams struct {
	dbTableId  uint64
	roomId     string
	roomSid    string
	metadata   string
	roomStatus string
	createdAt  uint64
	started    time.Time
	lockVal    string
}

// EndRoom will mark a room as ended and trigger all the post-end processes.
func (m *RoomModel) EndRoom(ctx context.Context, r *plugnmeet.RoomEndReq) (bool, string, plugnmeet.StatusCode) {
	roomID := r.GetRoomId()
	log := m.logger.WithFields(logrus.Fields{
		"room_id": roomID,
		"method":  "EndRoom",
	})
	started := time.Now()

	// Wait until any ongoing room creation or ending in process to complete first to avoid race conditions.
	if errWait := waitUntilRoomCreationCompletes(ctx, m.rs, roomID, m.logger); errWait != nil {
		log.WithError(errWait).Error("Cannot end room as it's locked during creation")
		return false, config.ErrRoomEndFailed.Error(), plugnmeet.StatusCode_INTERNAL_SERVER_ERROR
	}

	// The lock spans the whole end + analytics pipeline, blocking re-creation until
	// this session's data is exported. The TTL is the crash-safety expiry.
	roomEndLockTTL := config.WaitBeforeTriggerOnAfterRoomEnded + config.WaitForAllUsersToDisconnect + config.WaitBeforeAnalyticsExport + (time.Second * 70)
	lockAcquired, lockVal, errLock := m.rs.LockRoomCreation(m.ctx, roomID, roomEndLockTTL)

	if errLock != nil {
		log.WithError(errLock).Error("Redis error acquiring room-end lock")
		return false, config.ErrRoomEndFailed.Error(), plugnmeet.StatusCode_INTERNAL_SERVER_ERROR
	}
	if !lockAcquired {
		log.Warn("Could not acquire room-end lock. Another end-room process is likely already running.")
		return true, config.MsgSuccess, plugnmeet.StatusCode_SUCCESS
	}

	log.WithField("lockVal", lockVal).Info("Room-end lock acquired")

	// Fetch the live room state from the NATS key-value store first.
	info, err := m.natsService.GetRoomInfo(roomID)
	if err != nil {
		log.WithError(err).Warn("NATS GetRoomInfo failed during EndRoom. Falling back to DB check.")
	}

	if info == nil {
		// If NATS fails or room not in NATS, check the database.
		roomDbInfo, dbErr := m.ds.GetRoomInfoByRoomId(roomID, 1) // Using 1 for active
		if dbErr != nil {
			// an error occurred, we must release the lock.
			log.WithError(dbErr).Error("DB error fetching room info during EndRoom")
			_ = m.rs.UnlockRoomCreation(ctx, roomID, lockVal)
			return false, config.ErrRoomEndFailed.Error(), plugnmeet.StatusCode_INTERNAL_SERVER_ERROR
		}
		if roomDbInfo == nil || roomDbInfo.ID == 0 {
			_ = m.rs.UnlockRoomCreation(ctx, roomID, lockVal)
			return false, config.ErrRoomNotFound.Error(), plugnmeet.StatusCode_ROOM_NOT_FOUND
		}
		if roomDbInfo.IsRunning == 1 {
			log.Warn("Room active in DB but not in NATS during EndRoom. Marking as ended and cleaning up.")
			go m.onAfterRoomEnded(&onAfterRoomEndedParams{
				dbTableId: roomDbInfo.ID,
				roomId:    roomDbInfo.RoomId,
				roomSid:   roomDbInfo.Sid,
				createdAt: uint64(roomDbInfo.CreationTime),
				started:   started,
				lockVal:   lockVal,
			})
		} else {
			// The room was found in DB but is not active, so no action is needed. Release the lock.
			log.Warn("Room found in DB but already marked as not running. Releasing lock.")
			_ = m.rs.UnlockRoomCreation(ctx, roomID, lockVal)
		}
		return true, config.MsgSuccess, plugnmeet.StatusCode_SUCCESS
	}

	// Temporarily cache the live room data in Redis.
	// This serves as a fallback in case the 'room_finished' webhook from LiveKit is delayed.
	m.rs.HoldTemporaryRoomData(info)

	// remove all the online users from the session asynchronously
	if participants, err := m.natsService.GetOnlineUsersId(roomID); err == nil {
		for _, uId := range participants {
			go func(userId string) {
				_, _ = m.userModel.RemoveParticipant(&plugnmeet.RemoveParticipantReq{
					UserId: userId,
					RoomId: roomID,
					Msg:    "notifications.room-disconnected-room-ended",
				})
			}(uId)
		}
	}

	// Trigger the main asynchronous room-end process.
	go m.onAfterRoomEnded(&onAfterRoomEndedParams{
		dbTableId:  info.DbTableId,
		roomId:     info.RoomId,
		roomSid:    info.RoomSid,
		metadata:   info.Metadata,
		roomStatus: info.Status,
		createdAt:  info.CreatedAt,
		started:    started,
		lockVal:    lockVal,
	})
	return true, config.MsgSuccess, plugnmeet.StatusCode_SUCCESS
}

// onAfterRoomEnded performs all the necessary tasks after a room has ended.
// This includes updating statuses, stopping recorders, cleaning up data, and triggering webhooks.
func (m *RoomModel) onAfterRoomEnded(p *onAfterRoomEndedParams) {
	log := m.logger.WithFields(logrus.Fields{
		"room_id":     p.roomId,
		"room_sid":    p.roomSid,
		"room_status": p.roomStatus,
		"method":      "onAfterRoomEnded",
	})
	log.Info("Starting room cleanup process")

	// Defer the lock release to ensure it's always unlocked, even if a panic occurs.
	defer func() {
		unlockCtx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		if err := m.rs.UnlockRoomCreation(unlockCtx, p.roomId, p.lockVal); err != nil {
			log.WithField("lockVal", p.lockVal).WithError(err).Error("Error releasing room-end lock")
		} else {
			log.WithField("lockVal", p.lockVal).Infof("Room-end lock released after %s", time.Since(p.started))
		}
	}()

	if p.roomStatus != natsservice.RoomStatusEnded {
		// update status immediately to prevent user to join
		if err := m.natsService.UpdateRoomStatus(p.roomId, natsservice.RoomStatusTriggeredEnd); err != nil {
			log.WithError(err).Error("error updating room status")
		}
	}

	// The AI agent must leave before we wait for the participants to disconnect,
	// otherwise its own LiveKit participant keeps the room busy. Stopping also
	// flushes its telemetry to Redis for the session summary.
	m.aiAgentModel.StopForRoomEnd(m.ctx, p.roomId)

	// Wait for all users to disconnect before proceeding.
	m.waitForAllUsersToDisconnect(p.roomId, config.WaitBeforeTriggerOnAfterRoomEnded)

	// send session_ended webhook before ending room in livekit
	m.sendSessionEndedWebhook(p.roomId, p.roomSid, p.metadata, p.createdAt)

	if p.roomStatus != natsservice.RoomStatusEnded {
		if err := m.natsService.UpdateRoomStatus(p.roomId, natsservice.RoomStatusEnded); err != nil {
			log.WithError(err).Error("Error updating room status")
		}
		// ensure the session is terminated in LiveKit
		if _, err := m.lk.EndRoom(p.roomId); err != nil {
			log.WithError(err).Error("Error ending room in livekit")
		}
	}

	// Mark the room as not running in the database.
	if _, err := m.ds.UpdateRoomStatus(&dbmodels.RoomInfo{RoomId: p.roomId, IsRunning: 0}); err != nil {
		log.WithError(err).Error("DB error updating status")
	}

	// Send a stop signal to any active recorders for this room.
	_ = m.recordingModel.DispatchRecorderTask(&plugnmeet.RecordingReq{
		Task:        plugnmeet.RecordingTasks_STOP,
		Sid:         p.roomSid,
		RoomId:      p.roomId,
		RoomTableId: int64(p.dbTableId),
	})

	// Trigger room end hook for any external cleanup
	if m.app.Hooks.HasRoomEndHook() {
		log.Info("Running room end hook")
		req := &hooks.RoomEndHookData{
			RoomId:  p.roomId,
			RoomSid: p.roomSid,
		}
		if _, err := m.app.Hooks.RunRoomEndHook(req, log); err != nil {
			log.WithError(err).Error("room end hook execution failed")
		}
	}

	// If not configured to keep files, delete all uploaded files for this session.
	if !m.app.UploadFileSettings.KeepForever {
		if err := m.fileModel.DeleteRoomUploadedDir(p.roomSid); err != nil {
			log.WithError(err).Error("Error deleting uploads")
		}
	}

	// Remove the room from the duration checker if it was being monitored.
	if err := m.DeleteRoomWithDuration(p.roomId); err != nil {
		log.WithError(err).Error("Error deleting room duration")
	}

	// Build the AI agent session summary while its polls, quiz metadata,
	// telemetry and progress are still in Redis.
	m.aiAgentModel.FinalizeSession(m.ctx, p.dbTableId, p.roomId, p.roomSid)

	// Clean up any polls created during the session.
	if err := m.pollModel.CleanUpPolls(p.roomId); err != nil {
		log.WithError(err).Error("Error cleaning polls")
	}

	// Clean up session-scoped temporary data (whiteboard/notepad snapshots).
	if err := m.rs.DeleteSessionRoomData(p.roomId); err != nil {
		log.WithError(err).Error("Error deleting session data")
	}

	// Perform post-end tasks for breakout rooms, if any.
	if err := m.breakoutModel.PostTaskAfterRoomEndWebhook(m.ctx, p.roomId, p.metadata); err != nil {
		log.WithError(err).Error("Error in breakout room post-end task")
	}

	// End all the agent tasks for this room.
	m.insightsModel.OnAfterRoomEnded(p.dbTableId, p.roomId, p.roomSid)

	// clean any SIP DispatchRule
	m.lk.DeleteSIPDispatchRule(p.roomId, log)

	// make sure all users are disconnected before NATS cleanup deletes presence data
	m.waitForAllUsersToDisconnect(p.roomId, config.WaitForAllUsersToDisconnect)

	// CRITICAL: ==> THIS WILL BE THE LAST <==
	// Final NATS cleanup: deletes all consumers, messages, and the KV store for this room.
	m.natsService.OnAfterSessionEndCleanup(p.roomId)

	// buffer for late webhook analytics events
	time.Sleep(config.WaitBeforeAnalyticsExport)

	// export while still holding the lock
	m.analyticsModel.ExportAnalytics(p.roomId, p.roomSid, p.metadata, p.started)

	log.Infof("Room has been ended properly after %s", time.Since(p.started))
}

// waitForAllUsersToDisconnect waits for all users to disconnect, polling every second up to totalWait.
func (m *RoomModel) waitForAllUsersToDisconnect(roomID string, totalWait time.Duration) {
	log := m.logger.WithFields(logrus.Fields{
		"room_id": roomID,
	})
	interval := 1 * time.Second // Check every second

	timeout := time.After(totalWait)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	log.Infof("Waiting up to %s for all users to disconnect.", totalWait)

	for {
		select {
		case <-timeout:
			log.Warnf("Timed out waiting for all users to disconnect. Proceeding with room-end process.")
			return
		case <-ticker.C:
			onlineUsers, err := m.natsService.GetOnlineUsersId(roomID)
			if err != nil {
				log.WithError(err).Warn("Failed to get online user list while waiting for disconnect. Proceeding with room-end process.")
				return // Exit if we can't check users
			}

			if onlineUsers == nil || len(onlineUsers) == 0 {
				log.Infof("All users have disconnected. Proceeding with room-end process.")
				return // All users are gone, exit loop
			}
			log.Infof("Waiting for %d user(s) to disconnect...", len(onlineUsers))
		}
	}
}

// EndRoomInsightsServices stops the insights and AI agent services of a running room, disables the insights features
// and harvests the usage produced so far, without touching the meeting itself. Rooms that exist only to run automatic
// per-user AI sessions are ended as a whole instead, because their insights services are their only purpose.
func (m *RoomModel) EndRoomInsightsServices(ctx context.Context, r *plugnmeet.RoomEndReq) (bool, string, plugnmeet.StatusCode) {
	roomID := r.GetRoomId()
	log := m.logger.WithFields(logrus.Fields{
		"room_id": roomID,
		"method":  "EndRoomInsightsServices",
	})

	info, meta, err := m.natsService.GetRoomInfoWithMetadata(roomID)
	if err != nil {
		log.WithError(err).Error("failed to get room info with metadata")
		return false, config.ErrRoomEndFailed.Error(), plugnmeet.StatusCode_INTERNAL_SERVER_ERROR
	}
	if info == nil {
		// The room is gone already, so only a stale live cost may be left behind.
		_ = m.rs.CleanupInsightsLiveCost(ctx, roomID)
		return false, config.ErrRoomNotFound.Error(), plugnmeet.StatusCode_ROOM_NOT_FOUND
	}

	// The lobby of an automatic per-user AI session exists only for the sessions it spawns,
	// so stopping its insights services ends the room.
	if insightsservice.IsPerUserAISessionParent(meta) {
		return m.EndRoom(ctx, r)
	}

	if meta.GetIsBreakoutRoom() {
		parentRoomId, _, err := helpers.ParseBreakoutParentRoomRef(meta.GetParentRoomId())
		if err != nil {
			log.WithError(err).Warn("failed to parse the parent room reference")
		} else {
			parentMeta, _ := m.natsService.GetRoomMetadataStruct(parentRoomId)
			if insightsservice.IsPerUserAISessionParent(parentMeta) {
				// Ending the lobby closes each of its 1-on-1 session rooms as well.
				return m.EndRoom(ctx, &plugnmeet.RoomEndReq{RoomId: parentRoomId})
			}
		}
	}

	// A normal meeting room, or a breakout room of a normal meeting, keeps
	// running: only its insights services stop. Stopping them finalizes the AI
	// agent session with the room-ended reason, which also unlocks the workspace.
	m.insightsModel.StopRoomInsightsServices(ctx, roomID, info.GetRoomSid(), info.GetDbTableId())

	return true, config.MsgSuccess, plugnmeet.StatusCode_SUCCESS
}

// sendSessionEndedWebhook to send webhook
func (m *RoomModel) sendSessionEndedWebhook(roomId, roomSid, metadata string, createdAt uint64) {
	if m.webhookNotifier != nil {
		msg := &plugnmeet.CommonNotifyEvent{
			Event: new("session_ended"),
			Room: &plugnmeet.NotifyEventRoom{
				RoomId:       &roomId,
				Sid:          &roomSid,
				Metadata:     &metadata,
				CreationTime: &createdAt,
			},
		}

		if err := m.webhookNotifier.SendWebhookEvent(msg); err != nil {
			m.logger.WithError(err).Errorln("error sending session ended webhook")
		}
	}
}
