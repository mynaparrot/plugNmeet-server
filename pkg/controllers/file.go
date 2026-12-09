package controllers

import (
	"context"
	"errors"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	insightsservice "github.com/mynaparrot/plugnmeet-insights/service"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-protocol/utils"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	"github.com/mynaparrot/plugnmeet-server/pkg/models"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	"github.com/sirupsen/logrus"
	"go.uber.org/fx"
	"google.golang.org/protobuf/proto"
)

// whiteboardConvertWait bounds how long a convert endpoint waits for the conversion itself;
// past it the conversion continues in the background.
const whiteboardConvertWait = 50 * time.Second

// FileController holds dependencies for file-related handlers.
type FileController struct {
	AppConfig   *config.AppConfig
	FileModel   *models.FileModel
	RoomModel   *models.RoomModel
	NatsService *natsservice.NatsService
	logger      *logrus.Entry
}

type FileControllerArgs struct {
	fx.In
	AppConfig   *config.AppConfig
	FileModel   *models.FileModel
	RoomModel   *models.RoomModel
	NatsService *natsservice.NatsService
	Logger      *logrus.Logger
}

// NewFileController creates a new FileController.
func NewFileController(args FileControllerArgs) *FileController {
	return &FileController{
		AppConfig:   args.AppConfig,
		FileModel:   args.FileModel,
		RoomModel:   args.RoomModel,
		NatsService: args.NatsService,
		logger:      args.Logger.WithField("controller", "file"),
	}
}

// HandleFileUpload method can only be use if you are using resumable.js as your frontend.
// Library link: https://github.com/23/resumable.js
func (fc *FileController) HandleFileUpload(c fiber.Ctx) error {
	// this will be used to verify regarding file origin only
	req := new(models.ResumableUploadReq)
	if err := c.Bind().Query(req); err != nil {
		fc.logger.WithError(err).Warnln("failed to bind resumable upload query")
		return sendCommonErrorJsonResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	req.RoomId = fiber.Locals[string](c, "roomId")
	req.RoomSid = fiber.Locals[string](c, "roomSid")
	req.UserId = fiber.Locals[string](c, "requestedUserId")

	if req.RoomSid == "" || req.RoomId == "" {
		return sendCommonErrorJsonResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	res, fErr := fc.FileModel.ResumableFileUpload(c, req)
	if fErr != nil {
		// 2xx codes are resumable.js protocol markers (chunk already uploaded or
		// ready to upload), so they must stay bare for the library to react.
		if fErr.Code < fiber.StatusBadRequest {
			return c.SendStatus(fErr.Code)
		}
		statusCode := plugnmeet.StatusCode_INVALID_PARAMETERS
		if fErr.Code >= fiber.StatusInternalServerError {
			statusCode = plugnmeet.StatusCode_INTERNAL_SERVER_ERROR
		}
		return sendCommonErrorJsonResponse(c, fErr.Message, statusCode)
	}

	if res.FilePath == "part_uploaded" {
		_ = c.SendStatus(fiber.StatusOK)
		return c.SendString(res.FilePath)
	}

	return c.SendString(res.Msg)
}

// HandleUploadedFileMerge handles merging chunks of a resumable upload.
func (fc *FileController) HandleUploadedFileMerge(c fiber.Ctx) error {
	req := new(plugnmeet.UploadedFileMergeReq)
	if err := proto.Unmarshal(c.Body(), req); err != nil {
		fc.logger.WithError(err).Warnln("failed to unmarshal uploaded file merge request")
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	req.RoomId = fiber.Locals[string](c, "roomId")
	req.RoomSid = fiber.Locals[string](c, "roomSid")
	res, statusCode, err := fc.FileModel.UploadedFileMerge(req)
	if err != nil {
		return utils.SendCommonErrorProtobufResponse(c, err.Error(), statusCode)
	}

	return utils.SendProtobufResponse(c, res)
}

// HandleUploadBase64EncodedData handles uploading base64 encoded data.
func (fc *FileController) HandleUploadBase64EncodedData(c fiber.Ctx) error {
	roomId := fiber.Locals[string](c, "roomId")
	roomSid := fiber.Locals[string](c, "roomSid")

	req := new(plugnmeet.UploadBase64EncodedDataReq)
	if err := proto.Unmarshal(c.Body(), req); err != nil {
		fc.logger.WithError(err).Warnln("failed to unmarshal base64 upload request")
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	req.RoomId = roomId
	res, statusCode, err := fc.FileModel.UploadBase64EncodedData(req, roomSid)
	if err != nil {
		return utils.SendCommonErrorProtobufResponse(c, err.Error(), statusCode)
	}

	return utils.SendProtobufResponse(c, res)
}

// HandleUploadWhiteboardFile will upload file from Auth API.
// Uploading from client we use resumable.js library not this endpoint.
func (fc *FileController) HandleUploadWhiteboardFile(c fiber.Ctx) error {
	roomId := c.Get(config.HeaderRoomId)
	if roomId == "" {
		return sendCommonErrorJsonResponse(c, config.ErrRoomIdRequired.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	res, rf, _ := fc.RoomModel.IsRoomActive(&plugnmeet.IsRoomActiveReq{RoomId: roomId})
	if !res.GetIsActive() {
		return sendAuthErrorJsonResponse(c, res.GetMsg(), res.GetStatusCode())
	}

	statusCode, fErr := fc.FileModel.UploadWhiteboardFileFromAuthApi(c, rf)
	if fErr != nil {
		// the model answers with the client i18n keys of the file block
		return sendAuthErrorJsonResponse(c, fErr.Message, statusCode)
	}

	return sendCommonProtoJsonResponse(c, true, config.MsgSuccess, plugnmeet.StatusCode_SUCCESS)
}

// HandleDownloadUploadedFile handles downloading an uploaded file.
func (fc *FileController) HandleDownloadUploadedFile(c fiber.Ctx) error {
	unescapedPath, err := url.QueryUnescape(c.Params("*"))
	if err != nil {
		return c.Status(fiber.StatusBadRequest).SendString(config.MsgFileDownloadInvalidPath)
	}

	relativePath, err := helpers.SanitizeRelativeFilePath(unescapedPath)
	if err != nil {
		for _, segment := range strings.Split(unescapedPath, "/") {
			if segment == config.UploadFileTempDir {
				return c.Status(fiber.StatusForbidden).SendString(config.MsgFileDownloadTempForbidden)
			}
		}
		return c.Status(fiber.StatusBadRequest).SendString(config.MsgFileDownloadInvalidPath)
	}

	if fc.AppConfig.Hooks.HasDownloadHook() {
		req := hooks.DownloadHookData{
			InputPath:    relativePath,
			HookFileType: hooks.HookFileTypeRoomFile,
		}
		res, err := fc.AppConfig.Hooks.RunDownloadHook(c.Context(), &req, nil, 0, fc.logger)
		if err != nil {
			fc.logger.WithError(err).Error("download hook pipeline failed")
			return c.Status(fiber.StatusInternalServerError).SendString(config.MsgFileDownloadFailed)
		}
		if res != nil && res.RedirectUrl != "" {
			return c.Redirect().Status(fiber.StatusTemporaryRedirect).To(res.RedirectUrl)
		}
	}

	absFile, mType, err := helpers.ValidateAndGetAbsFilePath(fc.AppConfig.UploadFileSettings.Path, relativePath)
	if err != nil {
		fc.logger.WithError(err).Warn("file path validation failed")
		if errors.Is(err, config.ErrFileNotFound) {
			return c.Status(fiber.StatusNotFound).SendString(config.MsgFileDownloadNotFound)
		}
		return c.Status(fiber.StatusBadRequest).SendString(config.MsgFileDownloadInvalidPath)
	}

	c.Set(fiber.HeaderContentType, mType.String())
	return c.SendFile(absFile, fiber.SendFile{
		Download: true,
	})
}

// HandleConvertWhiteboardFile handles converting a file for the whiteboard.
func (fc *FileController) HandleConvertWhiteboardFile(c fiber.Ctx) error {
	req := new(models.ConvertWhiteboardFileReq)
	if err := c.Bind().Body(req); err != nil {
		fc.logger.WithError(err).Warnln("failed to bind whiteboard file convert request")
		return sendCommonErrorJsonResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}
	req.RoomId = fiber.Locals[string](c, "roomId")
	req.RoomSid = fiber.Locals[string](c, "roomSid")
	requestedUserId := fiber.Locals[string](c, "requestedUserId")

	acState, _, _ := fc.RoomModel.IsRoomActive(&plugnmeet.IsRoomActiveReq{RoomId: req.RoomId})
	if !acState.GetIsActive() {
		return sendCommonErrorJsonResponse(c, acState.GetMsg(), acState.GetStatusCode())
	}

	// only the presenter can convert whiteboard files
	if requestedUserId == "" || !fc.NatsService.IsUserPresenter(req.RoomId, requestedUserId) {
		return sendCommonErrorJsonResponse(c, config.ErrFileOnlyPresenter.Error(), plugnmeet.StatusCode_PERMISSION_DENIED)
	}

	if req.FilePath == "" {
		return sendCommonErrorJsonResponse(c, config.ErrFilePathRequired.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}
	log := fc.logger.WithField("method", "HandleConvertWhiteboardFile")

	ctx, cancel := context.WithTimeout(c.Context(), whiteboardConvertWait)
	defer cancel()

	res, err := fc.FileModel.ConvertAndBroadcastWhiteboardFile(ctx, req.RoomId, req.RoomSid, req.FilePath, &requestedUserId, nil, log)
	if err != nil {
		return fc.whiteboardConversionErrorResponse(c, err, log)
	}

	return c.JSON(res)
}

// whiteboardConversionErrorResponse maps a whiteboard file conversion failure to the response of the convert endpoints.
func (fc *FileController) whiteboardConversionErrorResponse(c fiber.Ctx, err error, log *logrus.Entry) error {
	if errors.Is(err, config.ErrConversionTimeout) {
		// not a failure: the conversion keeps running in the background and the
		// converted file will be announced once it is ready
		return sendCommonProtoJsonResponse(c, true, config.MsgFileConversionStarted, plugnmeet.StatusCode_SUCCESS)
	}
	if errors.Is(err, config.ErrInvalidFilePath) {
		log.WithError(err).Warnln("invalid whiteboard file path")
		return sendCommonErrorJsonResponse(c, config.ErrFileInvalidPath.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}
	if errors.Is(err, config.ErrFileNotFound) {
		log.WithError(err).Warnln("whiteboard file not found")
		return sendCommonErrorJsonResponse(c, config.ErrFilePathNotFound.Error(), plugnmeet.StatusCode_NOT_FOUND)
	}
	if errors.Is(err, config.ErrFileTypeNotAllowed) {
		log.WithError(err).Warnln("whiteboard file type is not allowed")
		return sendCommonErrorJsonResponse(c, config.ErrFileTypeNotAllowed.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}
	if errors.Is(err, config.ErrFileTooLarge) {
		log.WithError(err).Warnln("whiteboard file exceeds the conversion limit")
		return sendCommonErrorJsonResponse(c, config.ErrFileTooLarge.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}
	log.WithError(err).Errorln("whiteboard file conversion failed")
	return sendCommonErrorJsonResponse(c, config.ErrFileUnexpected.Error(), plugnmeet.StatusCode_INTERNAL_SERVER_ERROR)
}

// canExportWhiteboardPdf reports whether userId may export the whiteboard PDF:
// the room presenter, or the human participant of a 1-on-1 AI agent session room,
// where the agent is the presenter and that participant stands in for it.
func (fc *FileController) canExportWhiteboardPdf(roomId, userId string) bool {
	if userId == "" {
		return false
	}
	if fc.NatsService.IsUserPresenter(roomId, userId) {
		return true
	}
	roomMeta, err := fc.NatsService.GetRoomMetadataStruct(roomId)
	if err != nil || roomMeta == nil {
		return false
	}
	return models.IsAgenticWorkspaceExportParticipant(roomMeta, userId)
}

func (fc *FileController) HandleWhiteboardPdfExportSliceUpload(c fiber.Ctx) error {
	req := new(models.WhiteboardPdfExportSliceUploadReq)
	if err := c.Bind().Form(req); err != nil {
		fc.logger.WithError(err).Warnln("failed to bind whiteboard pdf export slice upload form")
		return sendCommonErrorJsonResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	req.RoomId = fiber.Locals[string](c, "roomId")
	req.RoomSid = fiber.Locals[string](c, "roomSid")
	req.UserId = fiber.Locals[string](c, "requestedUserId")

	acState, _, _ := fc.RoomModel.IsRoomActive(&plugnmeet.IsRoomActiveReq{RoomId: req.RoomId})
	if !acState.GetIsActive() {
		return sendCommonErrorJsonResponse(c, acState.GetMsg(), acState.GetStatusCode())
	}

	// only the presenter or the eligible 1-on-1 session participant can upload whiteboard PDF export slices
	if !fc.canExportWhiteboardPdf(req.RoomId, req.UserId) {
		return sendCommonErrorJsonResponse(c, config.ErrFileOnlyPresenter.Error(), plugnmeet.StatusCode_PERMISSION_DENIED)
	}

	if fErr := fc.FileModel.WhiteboardPdfExportSliceUpload(c, req); fErr != nil {
		statusCode := plugnmeet.StatusCode_INVALID_PARAMETERS
		if fErr.Code >= fiber.StatusInternalServerError {
			statusCode = plugnmeet.StatusCode_INTERNAL_SERVER_ERROR
		}
		return sendCommonErrorJsonResponse(c, fErr.Message, statusCode)
	}

	return sendCommonProtoJsonResponse(c, true, config.MsgSuccess, plugnmeet.StatusCode_SUCCESS)
}

func (fc *FileController) HandleWhiteboardPdfExportMerge(c fiber.Ctx) error {
	req := new(plugnmeet.UploadedFileMergeReq)
	if err := proto.Unmarshal(c.Body(), req); err != nil {
		fc.logger.WithError(err).Warnln("failed to unmarshal whiteboard pdf export merge request")
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	req.RoomId = fiber.Locals[string](c, "roomId")
	req.RoomSid = fiber.Locals[string](c, "roomSid")
	requestedUserId := fiber.Locals[string](c, "requestedUserId")

	acState, _, _ := fc.RoomModel.IsRoomActive(&plugnmeet.IsRoomActiveReq{RoomId: req.RoomId})
	if !acState.GetIsActive() {
		return utils.SendCommonErrorProtobufResponse(c, acState.GetMsg(), acState.GetStatusCode())
	}

	// only the presenter or the eligible 1-on-1 session participant can merge whiteboard PDF export
	if !fc.canExportWhiteboardPdf(req.RoomId, requestedUserId) {
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileOnlyPresenter.Error(), plugnmeet.StatusCode_PERMISSION_DENIED)
	}

	res, statusCode, err := fc.FileModel.MergeWhiteboardPdfExport(req, requestedUserId)
	if err != nil {
		return utils.SendCommonErrorProtobufResponse(c, err.Error(), statusCode)
	}
	return utils.SendProtobufResponse(c, res)
}

// canExportNotepad reports whether userId may export the shared notepad: an admin who is also the current presenter of
// a normal room, or the human participant of a 1-on-1 AI agent session room, and whether the export belongs in the room
// wide public chat, which is only true for a normal room. The loaded metadata is returned so callers need not read NATS twice.
func (fc *FileController) canExportNotepad(roomId, userId string) (allowed, publicChat bool, roomMeta *plugnmeet.RoomMetadata) {
	if userId == "" {
		return false, false, nil
	}
	roomMeta, err := fc.NatsService.GetRoomMetadataStruct(roomId)
	if err != nil || roomMeta == nil {
		return false, false, nil
	}
	isAdmin := false
	if userInfo, err := fc.NatsService.GetUserInfo(roomId, userId); err == nil {
		isAdmin = userInfo.GetIsAdmin()
	}
	if !models.CanExportNotepad(roomMeta, userId, fc.NatsService.IsUserPresenter(roomId, userId), isAdmin) {
		return false, false, roomMeta
	}
	return true, !insightsservice.IsOneOnOneAIAgentRoom(roomMeta), roomMeta
}

// HandleNotepadExport converts the shared notepad HTML fragment of a client
// into a room file of the requested format.
func (fc *FileController) HandleNotepadExport(c fiber.Ctx) error {
	req := new(plugnmeet.NotepadExportReq)
	if err := proto.Unmarshal(c.Body(), req); err != nil {
		fc.logger.WithError(err).Warnln("failed to unmarshal notepad export request")
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	roomId := fiber.Locals[string](c, "roomId")
	roomSid := fiber.Locals[string](c, "roomSid")
	requestedUserId := fiber.Locals[string](c, "requestedUserId")

	acState, _, _ := fc.RoomModel.IsRoomActive(&plugnmeet.IsRoomActiveReq{RoomId: roomId})
	if !acState.GetIsActive() {
		return utils.SendCommonErrorProtobufResponse(c, acState.GetMsg(), acState.GetStatusCode())
	}

	allowed, publicChat, _ := fc.canExportNotepad(roomId, requestedUserId)
	if !allowed {
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileNotepadExportNotAllowed.Error(), plugnmeet.StatusCode_PERMISSION_DENIED)
	}

	ctx, cancel := context.WithTimeout(c.Context(), models.NotepadExportTimeout)
	defer cancel()

	// nil announces the file room wide; an agent session room targets its chat
	// message to the participant that requested the export.
	var chatRecipientUserId *string
	if !publicChat {
		chatRecipientUserId = &requestedUserId
	}

	res, statusCode, err := fc.FileModel.ExportNotepad(ctx, req, roomId, roomSid, requestedUserId, chatRecipientUserId)
	if err != nil {
		return utils.SendCommonErrorProtobufResponse(c, err.Error(), statusCode)
	}

	return utils.SendProtobufResponse(c, res)
}

// HandleNotepadExportToWhiteboard turns the shared notepad of a normal room into whiteboard pages.
// Only an admin who is also the current presenter may hand the notepad over, and only while no AI agent owns the workspace;
// the notepad of an agent session room never reaches the whiteboard this way. The notepad PDF stays an internal intermediate:
// it is neither registered as a room file nor announced in the public chat. The conversion registers the resulting pages
// as an ordinary whiteboard file and announces it, but never selects it on the board.
func (fc *FileController) HandleNotepadExportToWhiteboard(c fiber.Ctx) error {
	req := new(plugnmeet.NotepadExportReq)
	if err := proto.Unmarshal(c.Body(), req); err != nil {
		fc.logger.WithError(err).Warnln("failed to unmarshal notepad whiteboard export request")
		return sendCommonErrorJsonResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	roomId := fiber.Locals[string](c, "roomId")
	roomSid := fiber.Locals[string](c, "roomSid")
	requestedUserId := fiber.Locals[string](c, "requestedUserId")

	acState, _, _ := fc.RoomModel.IsRoomActive(&plugnmeet.IsRoomActiveReq{RoomId: roomId})
	if !acState.GetIsActive() {
		return sendCommonErrorJsonResponse(c, acState.GetMsg(), acState.GetStatusCode())
	}

	allowed, publicChat, roomMeta := fc.canExportNotepad(roomId, requestedUserId)
	if !models.CanHandoffNotepadToWhiteboard(roomMeta, allowed, publicChat, fc.RoomModel.IsAgentControllingWorkspaceWithMetadata(roomId, roomMeta)) {
		return sendCommonErrorJsonResponse(c, config.ErrFileNotepadExportNotAllowed.Error(), plugnmeet.StatusCode_PERMISSION_DENIED)
	}

	log := fc.logger.WithFields(logrus.Fields{
		"method": "HandleNotepadExportToWhiteboard",
		"roomId": roomId,
		"userId": requestedUserId,
	})

	exportCtx, cancelExport := context.WithTimeout(c.Context(), models.NotepadExportTimeout)
	defer cancelExport()

	exported, statusCode, err := fc.FileModel.ExportNotepadForConversion(exportCtx, req, roomId, roomSid, requestedUserId)
	if err != nil {
		log.WithError(err).Warnln("failed to render the notepad for the whiteboard")
		return sendCommonErrorJsonResponse(c, err.Error(), statusCode)
	}

	ctx, cancel := context.WithTimeout(c.Context(), whiteboardConvertWait)
	defer cancel()

	// the exported notepad pdf was never uploaded, so it must not go through the download hook
	res, err := fc.FileModel.ConvertLocalAndBroadcastWhiteboardFile(ctx, roomId, roomSid, exported.GetFilePath(), &requestedUserId, nil, log)
	if err != nil {
		return fc.whiteboardConversionErrorResponse(c, err, log)
	}

	return c.JSON(res)
}

func (fc *FileController) HandleGetRoomFilesByType(c fiber.Ctx) error {
	req := new(plugnmeet.GetRoomUploadedFilesReq)
	if err := proto.Unmarshal(c.Body(), req); err != nil {
		fc.logger.WithError(err).Warnln("failed to unmarshal get room uploaded files request")
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileInvalidRequest.Error(), plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	req.RoomId = fiber.Locals[string](c, "roomId")

	res, err := fc.FileModel.GetRoomFilesByType(req.RoomId, req.FileType)
	if err != nil {
		fc.logger.WithError(err).WithField("roomId", req.RoomId).Errorln("failed to get room uploaded files")
		return utils.SendCommonErrorProtobufResponse(c, config.ErrFileUnexpected.Error(), plugnmeet.StatusCode_INTERNAL_SERVER_ERROR)
	}

	return utils.SendProtobufResponse(c, res)
}

// HandleGetClientFiles gets the client CSS and JS files.
// this also depends on config's readClientFiles method
func (fc *FileController) HandleGetClientFiles(c fiber.Ctx) error {
	var cssFiles, jsFiles []string

	if fc.AppConfig.Client.Debug {
		var err error
		cssFiles, err = utils.GetFilesFromDir(path.Join(fc.AppConfig.Client.Path, "assets", "css"), ".css", "des")
		if err != nil {
			fc.logger.WithError(err).Errorln("error getting css files")
		}

		jsFiles, err = utils.GetFilesFromDir(path.Join(fc.AppConfig.Client.Path, "assets", "js"), ".js", "asc")
		if err != nil {
			fc.logger.WithError(err).Errorln("error getting js files")
		}
	} else {
		cssFiles = fc.AppConfig.ClientFiles["css"]
		jsFiles = fc.AppConfig.ClientFiles["js"]
	}

	msg, msgKey := callerMsgWithKey(c, config.MsgSuccess)
	return utils.SendProtoJsonResponse(c, &plugnmeet.GetClientFilesRes{
		Status:           true,
		Msg:              msg,
		MsgKey:           msgKey,
		Css:              cssFiles,
		Js:               jsFiles,
		JsFiles:          jsFiles,
		CssFiles:         cssFiles,
		StaticAssetsPath: fc.AppConfig.Client.AssetHost,
		ServerUrl:        fc.AppConfig.Client.ServerUrl,
	})
}
