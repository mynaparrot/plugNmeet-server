package controllers

import (
	"errors"

	"buf.build/go/protovalidate"
	"github.com/gofiber/fiber/v3"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-protocol/utils"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var unmarshalOpts = protojson.UnmarshalOptions{
	DiscardUnknown: true,
}

func parseAndValidateRequest(data []byte, msg proto.Message) error {
	err := unmarshalOpts.Unmarshal(data, msg)
	if err != nil {
		return err
	}
	return validateRequest(msg)
}

func validateRequest(msg proto.Message) error {
	v, err := protovalidate.New()
	if err != nil {
		return err
	}

	if err = v.Validate(msg); err != nil {
		return err
	}
	return nil
}

// callerMsg returns the message of a handler which can be reached by more than one
// kind of caller. Browser clients keep the client-facing i18n key (the client
// resolves it via t()); the Auth API, LTI and BBB integrations get curated plain
// English, with raw operational text replaced by a generic message. The
// classification comes from the trusted route middleware (config.LocalsCallerKey)
// and never from a client-supplied value.
//
// Pass only model/route produced messages (i18n keys, config sentinels) in here:
// the curated Msg*/MsgAuth*/MsgLTI*/MsgBBB* constants are already final text.
func callerMsg(c fiber.Ctx, msg string) string {
	if !isIntegrator(c) {
		return msg
	}
	return config.IntegratorMsg(msg)
}

// isIntegrator reads the classification the trusted route middleware set, never a
// client-supplied value.
func isIntegrator(c fiber.Ctx) bool {
	return fiber.Locals[string](c, config.LocalsCallerKey) == config.CallerIntegrator
}

// callerMsgWithKey is callerMsg for the response envelopes which carry an
// optional msg_key: browser clients keep the client-facing i18n key as msg and
// get no msg_key, integrators get the curated English text and the key itself.
func callerMsgWithKey(c fiber.Ctx, msg string) (string, *string) {
	if !isIntegrator(c) {
		return msg, nil
	}
	text, key := config.IntegratorMsgAndKey(msg)
	return text, &key
}

// sendCommonErrorJsonResponse sends a failed CommonResponse as protojson. msg is a
// client i18n key or a config sentinel; an integrator caller gets the curated
// English text plus the key in msg_key.
func sendCommonErrorJsonResponse(c fiber.Ctx, msg string, code plugnmeet.StatusCode) error {
	text, key := callerMsgWithKey(c, msg)
	return utils.SendCommonErrorJsonResponse(c, text, code, derefMsgKey(key))
}

// authDomainOutcomeCodes are the expected domain answers of the /auth endpoints:
// the requested room or user does not exist, the room is not running, or the
// requested state conflicts with an operation that is already in progress.
var authDomainOutcomeCodes = map[plugnmeet.StatusCode]struct{}{
	plugnmeet.StatusCode_NOT_FOUND:       {},
	plugnmeet.StatusCode_ROOM_NOT_FOUND:  {},
	plugnmeet.StatusCode_ROOM_NOT_ACTIVE: {},
	plugnmeet.StatusCode_USER_NOT_FOUND:  {},
	plugnmeet.StatusCode_CONFLICT:        {},
}

// sendAuthErrorJsonResponse sends a failed CommonResponse for the /auth endpoints.
// An integrator acts on the domain outcomes above, so they answer HTTP 200 and the failure is carried by status/status_code only;
// every other code keeps the HTTP mapping of sendCommonErrorJsonResponse.
func sendAuthErrorJsonResponse(c fiber.Ctx, msg string, code plugnmeet.StatusCode) error {
	text, key := callerMsgWithKey(c, msg)
	return sendFailedCallerJsonResponse(c, text, key, code)
}

// sendFailedCallerJsonResponse keeps /auth domain outcomes at HTTP 200 and uses the common error mapping for every other code.
func sendFailedCallerJsonResponse(c fiber.Ctx, text string, key *string, code plugnmeet.StatusCode) error {
	if _, ok := authDomainOutcomeCodes[code]; ok {
		return utils.SendCommonProtoJsonResponse(c, false, text, code, derefMsgKey(key))
	}
	return utils.SendCommonErrorJsonResponse(c, text, code, derefMsgKey(key))
}

// validationErrorMsgAndKey appends the protovalidate violation detail for an integrator only:
// it names the offending field and rule. A browser msg must stay the exact i18n key,
// and any other error (malformed protojson, validator init) keeps the curated text so its detail never leaks.
func validationErrorMsgAndKey(c fiber.Ctx, msg string, err error) (string, *string) {
	text, key := callerMsgWithKey(c, msg)

	var validationErr *protovalidate.ValidationError
	if isIntegrator(c) && errors.As(err, &validationErr) {
		text += " " + validationErr.Error()
	}
	return text, key
}

func sendValidationErrorJsonResponse(c fiber.Ctx, msg string, err error, code plugnmeet.StatusCode) error {
	text, key := validationErrorMsgAndKey(c, msg, err)
	return sendFailedCallerJsonResponse(c, text, key, code)
}

// sendCommonProtoJsonResponse sends a CommonResponse as protojson.
func sendCommonProtoJsonResponse(c fiber.Ctx, status bool, msg string, code plugnmeet.StatusCode) error {
	text, key := callerMsgWithKey(c, msg)
	return utils.SendCommonProtoJsonResponse(c, status, text, code, derefMsgKey(key))
}

// sendCommonErrorProtobufResponse sends a failed CommonResponse as protobuf.
func sendCommonErrorProtobufResponse(c fiber.Ctx, msg string, code plugnmeet.StatusCode) error {
	text, key := callerMsgWithKey(c, msg)
	res := &plugnmeet.CommonResponse{
		Status:     false,
		Msg:        text,
		StatusCode: code,
		MsgKey:     key,
	}
	marshal, err := proto.Marshal(res)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, "application/protobuf")
	return c.Status(utils.CommonErrorHTTPStatus(code)).Send(marshal)
}

func derefMsgKey(key *string) string {
	if key == nil {
		return ""
	}
	return *key
}
