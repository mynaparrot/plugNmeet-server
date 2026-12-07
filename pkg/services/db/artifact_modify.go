package dbservice

import (
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/dbmodels"
)

// CreateRoomArtifact inserts a new artifact record into the database.
// It returns the number of rows affected.
func (s *DatabaseService) CreateRoomArtifact(artifact *dbmodels.RoomArtifact) (int64, error) {
	result := s.db.Create(artifact)
	if result.Error != nil {
		return 0, result.Error
	}

	return result.RowsAffected, nil
}

// DeleteArtifactByArtifactId deletes an artifact by its unique artifact_id, enforcing business logic.
// It returns the number of rows affected.
func (s *DatabaseService) DeleteArtifactByArtifactId(artifactId string) (int64, error) {
	artifact, err := s.GetRoomArtifactByArtifactID(artifactId)
	if err != nil {
		return 0, err
	}
	if artifact == nil {
		return 0, config.NotFoundErr
	}

	// double check to prevent deletion of certain artifact types.
	if !s.IsAllowToDeleteArtifact(plugnmeet.RoomArtifactType(artifact.Type)) {
		return 0, config.ErrArtifactDeleteNotAllowed
	}

	// If we get here, it's allowed.
	result := s.db.Delete(&artifact)
	if result.Error != nil {
		return 0, result.Error
	}

	return result.RowsAffected, nil
}
func (s *DatabaseService) IsAllowToDeleteArtifact(artifactType plugnmeet.RoomArtifactType) bool {
	switch artifactType {
	case plugnmeet.RoomArtifactType_MEETING_ANALYTICS,
		plugnmeet.RoomArtifactType_MEETING_SUMMARY,
		plugnmeet.RoomArtifactType_SPEECH_TRANSCRIPTION,
		plugnmeet.RoomArtifactType_AI_AGENT_SESSION_SUMMARY,
		plugnmeet.RoomArtifactType_AI_AGENT_TRANSCRIPT:
		return true
	}

	return false
}
