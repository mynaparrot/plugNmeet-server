package controllers

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/gofiber/fiber/v3"
	"github.com/mynaparrot/plugnmeet-protocol/plugnmeet"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// newCallerTestApp mounts handler behind the same trusted classification that the
// integrator route groups (/auth, /lti, /bbb) install in the router.
func newCallerTestApp(handler fiber.Handler, asIntegrator bool) *fiber.App {
	app := fiber.New()
	app.Post("/test", func(c fiber.Ctx) error {
		if asIntegrator {
			c.Locals(config.LocalsCallerKey, config.CallerIntegrator)
		}
		return c.Next()
	}, handler)
	return app
}

func postCallerTestApp(t *testing.T, handler fiber.Handler, asIntegrator bool, body string) string {
	t.Helper()
	app := newCallerTestApp(handler, asIntegrator)
	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(body)))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	return string(b)
}

func TestCallerMsgFormatting(t *testing.T) {
	handler := func(c fiber.Ctx) error {
		// a fixed raw operational text, as a model error would produce it
		return c.SendString(callerMsg(c, "redis: connection refused"))
	}
	keyHandler := func(c fiber.Ctx) error {
		return c.SendString(callerMsg(c, config.ErrRoomNotFound.Error()))
	}
	successHandler := func(c fiber.Ctx) error {
		return c.SendString(callerMsg(c, config.MsgSuccess))
	}

	t.Run("client keeps the i18n key", func(t *testing.T) {
		got := postCallerTestApp(t, keyHandler, false, "")
		if got != config.ErrRoomNotFound.Error() {
			t.Fatalf("body = %q, want the client i18n key %q", got, config.ErrRoomNotFound.Error())
		}
	})

	t.Run("client success stays a key", func(t *testing.T) {
		if got := postCallerTestApp(t, successHandler, false, ""); got != config.MsgSuccess {
			t.Fatalf("body = %q, want %q", got, config.MsgSuccess)
		}
	})

	t.Run("integrator gets curated English", func(t *testing.T) {
		got := postCallerTestApp(t, keyHandler, true, "")
		if got != config.MsgAuthRoomNotFound {
			t.Fatalf("body = %q, want %q", got, config.MsgAuthRoomNotFound)
		}
		if strings.Contains(got, "room.errors.") {
			t.Fatalf("integrator response %q exposes a client i18n key", got)
		}
	})

	t.Run("integrator success is plain text", func(t *testing.T) {
		if got := postCallerTestApp(t, successHandler, true, ""); got != config.MsgIntegratorSuccess {
			t.Fatalf("body = %q, want %q", got, config.MsgIntegratorSuccess)
		}
	})

	t.Run("raw operational text is never forwarded", func(t *testing.T) {
		got := postCallerTestApp(t, handler, true, "")
		if got != config.MsgIntegratorUnexpected {
			t.Fatalf("body = %q, want %q", got, config.MsgIntegratorUnexpected)
		}
		if strings.Contains(got, "redis") {
			t.Fatalf("integrator response %q leaks internal detail", got)
		}
	})
}

// TestCallerMsgWithKeyFormatting proves the msg/msg_key contract: a browser
// client keeps the i18n key as msg and gets no msg_key, an integrator gets the
// curated English text together with the key.
func TestCallerMsgWithKeyFormatting(t *testing.T) {
	handler := func(c fiber.Ctx) error {
		text, key := callerMsgWithKey(c, config.ErrRoomNotFound.Error())
		if key == nil {
			return c.SendString(text + "|")
		}
		return c.SendString(text + "|" + *key)
	}

	t.Run("client keeps the key", func(t *testing.T) {
		got := postCallerTestApp(t, handler, false, "")
		if want := config.ErrRoomNotFound.Error() + "|"; got != want {
			t.Fatalf("body = %q, want %q", got, want)
		}
	})

	t.Run("integrator gets text and key", func(t *testing.T) {
		got := postCallerTestApp(t, handler, true, "")
		if want := config.MsgAuthRoomNotFound + "|" + config.ErrRoomNotFound.Error(); got != want {
			t.Fatalf("body = %q, want %q", got, want)
		}
	})

	t.Run("raw operational text falls back to the generic key", func(t *testing.T) {
		text, key := config.IntegratorMsgAndKey("redis: connection refused")
		if text != config.MsgIntegratorUnexpected || key != config.ErrAuthUnexpected.Error() {
			t.Fatalf("got (%q, %q), want (%q, %q)", text, key, config.MsgIntegratorUnexpected, config.ErrAuthUnexpected.Error())
		}
	})
}

// TestAuthErrorJsonResponse pins the /auth transport policy: the expected domain
// outcomes answer HTTP 200 with status:false and keep the curated msg/msg_key
// envelope, every other code keeps the mapping of the common error sender.
func TestAuthErrorJsonResponse(t *testing.T) {
	tests := []struct {
		name       string
		msg        string
		code       plugnmeet.StatusCode
		wantStatus int
	}{
		{name: "not found", msg: config.ErrRecordingNotFound.Error(), code: plugnmeet.StatusCode_NOT_FOUND, wantStatus: http.StatusOK},
		{name: "room not found", msg: config.ErrRoomNotFound.Error(), code: plugnmeet.StatusCode_ROOM_NOT_FOUND, wantStatus: http.StatusOK},
		{name: "room not active", msg: config.ErrRoomNotActive.Error(), code: plugnmeet.StatusCode_ROOM_NOT_ACTIVE, wantStatus: http.StatusOK},
		{name: "user not found", msg: config.ErrRoomUserNotFound.Error(), code: plugnmeet.StatusCode_USER_NOT_FOUND, wantStatus: http.StatusOK},
		{name: "max participants", msg: config.ErrAuthMaxParticipants.Error(), code: plugnmeet.StatusCode_CONFLICT, wantStatus: http.StatusOK},
		{name: "upload in progress", msg: config.ErrFileUploadInProgress.Error(), code: plugnmeet.StatusCode_CONFLICT, wantStatus: http.StatusOK},
		{name: "invalid parameters", msg: config.ErrRoomInvalidRequest.Error(), code: plugnmeet.StatusCode_INVALID_PARAMETERS, wantStatus: http.StatusBadRequest},
		{name: "invalid api key", msg: config.ErrAuthS2SApiKeyInvalid.Error(), code: plugnmeet.StatusCode_INVALID_API_KEY, wantStatus: http.StatusUnauthorized},
		{name: "user blocked", msg: config.ErrAuthUserBlocked.Error(), code: plugnmeet.StatusCode_USER_BLOCKED, wantStatus: http.StatusForbidden},
		{name: "permission denied", msg: config.ErrRoomOnlyAdmin.Error(), code: plugnmeet.StatusCode_PERMISSION_DENIED, wantStatus: http.StatusForbidden},
		{name: "internal error", msg: config.ErrRoomUnexpectedError.Error(), code: plugnmeet.StatusCode_INTERNAL_SERVER_ERROR, wantStatus: http.StatusInternalServerError},
		{name: "unknown code", msg: "redis: connection refused", code: plugnmeet.StatusCode_UNKNOWN_STATUS, wantStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantText, wantKey := config.IntegratorMsgAndKey(tt.msg)
			if tt.wantStatus == http.StatusOK && wantText == config.MsgIntegratorUnexpected {
				t.Fatalf("%q has no curated integrator text", tt.msg)
			}
			// integrator: curated English plus the key in msg_key
			checkAuthErrorResponse(t, tt.msg, tt.code, true, tt.wantStatus, wantText, wantKey)
			// browser caller: the i18n key stays msg and no msg_key is set
			checkAuthErrorResponse(t, tt.msg, tt.code, false, tt.wantStatus, tt.msg, "")
		})
	}
}

func checkAuthErrorResponse(t *testing.T, msg string, code plugnmeet.StatusCode, asIntegrator bool, wantStatus int, wantMsg, wantMsgKey string) {
	t.Helper()

	handler := func(c fiber.Ctx) error {
		return sendAuthErrorJsonResponse(c, msg, code)
	}
	app := newCallerTestApp(handler, asIntegrator)
	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/test", nil))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != wantStatus {
		t.Fatalf("http status = %d, want %d", resp.StatusCode, wantStatus)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	res := new(plugnmeet.CommonResponse)
	if err = protojson.Unmarshal(body, res); err != nil {
		t.Fatalf("failed to decode CommonResponse: %v", err)
	}
	if res.GetStatus() {
		t.Fatalf("status = true, want false (body %q)", body)
	}
	if res.GetStatusCode() != code {
		t.Fatalf("status_code = %v, want %v", res.GetStatusCode(), code)
	}
	if res.GetMsg() != wantMsg {
		t.Errorf("msg = %q, want %q", res.GetMsg(), wantMsg)
	}
	if res.GetMsgKey() != wantMsgKey {
		t.Errorf("msg_key = %q, want %q", res.GetMsgKey(), wantMsgKey)
	}
}

// postCallerTestAppResponse is postCallerTestApp with the HTTP status kept.
func postCallerTestAppResponse(t *testing.T, handler fiber.Handler, asIntegrator bool, body string) (*http.Response, string) {
	t.Helper()
	app := newCallerTestApp(handler, asIntegrator)
	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(body)))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	return resp, string(b)
}

func decodeCommonResponse(t *testing.T, body string) *plugnmeet.CommonResponse {
	t.Helper()
	res := new(plugnmeet.CommonResponse)
	if err := protojson.Unmarshal([]byte(body), res); err != nil {
		t.Fatalf("failed to decode CommonResponse from %q: %v", body, err)
	}
	return res
}

// validationErr returns the real protovalidate violation, not a hand written one.
func validationErr(t *testing.T, msg proto.Message) error {
	t.Helper()
	err := validateRequest(msg)
	if err == nil {
		t.Fatalf("want a validation error for an empty %T", msg)
	}
	var validationErr *protovalidate.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("error %v is not a protovalidate.ValidationError", err)
	}
	return err
}

// TestValidationErrorJsonResponseCallers pins the caller split: field and rule
// detail for an integrator, the untouched i18n key in msg for a browser.
func TestValidationErrorJsonResponseCallers(t *testing.T) {
	err := validationErr(t, new(plugnmeet.IsRoomActiveReq))
	handler := func(c fiber.Ctx) error {
		return sendValidationErrorJsonResponse(c, config.ErrRoomInvalidRequest.Error(), err, plugnmeet.StatusCode_INVALID_PARAMETERS)
	}

	t.Run("integrator gets the violated field and rule", func(t *testing.T) {
		resp, body := postCallerTestAppResponse(t, handler, true, "")
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
		}

		res := decodeCommonResponse(t, body)
		if res.GetStatus() {
			t.Fatalf("status = true, want false (body %q)", body)
		}
		if res.GetStatusCode() != plugnmeet.StatusCode_INVALID_PARAMETERS {
			t.Errorf("status_code = %v, want %v", res.GetStatusCode(), plugnmeet.StatusCode_INVALID_PARAMETERS)
		}
		if want := config.MsgAuthInvalidRequest + " " + err.Error(); res.GetMsg() != want {
			t.Errorf("msg = %q, want %q", res.GetMsg(), want)
		}
		if !strings.Contains(res.GetMsg(), "room_id") {
			t.Errorf("msg = %q, want the violated field room_id", res.GetMsg())
		}
		if want := config.ErrRoomInvalidRequest.Error(); res.GetMsgKey() != want {
			t.Errorf("msg_key = %q, want %q", res.GetMsgKey(), want)
		}
	})

	t.Run("browser keeps the i18n key", func(t *testing.T) {
		resp, body := postCallerTestAppResponse(t, handler, false, "")
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
		}

		res := decodeCommonResponse(t, body)
		if want := config.ErrRoomInvalidRequest.Error(); res.GetMsg() != want {
			t.Errorf("msg = %q, want the untouched i18n key %q", res.GetMsg(), want)
		}
		if res.GetMsgKey() != "" {
			t.Errorf("msg_key = %q, want none for a browser caller", res.GetMsgKey())
		}
		if res.GetStatusCode() != plugnmeet.StatusCode_INVALID_PARAMETERS {
			t.Errorf("status_code = %v, want %v", res.GetStatusCode(), plugnmeet.StatusCode_INVALID_PARAMETERS)
		}
	})
}

// TestValidationErrorJsonResponseHidesNonValidationDetail: a malformed body or an
// internal error must not reach an integrator.
func TestValidationErrorJsonResponseHidesNonValidationDetail(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		leaked string
	}{
		{
			name:   "malformed request body",
			err:    parseAndValidateRequest([]byte("not-json"), new(plugnmeet.IsRoomActiveReq)),
			leaked: "not-json",
		},
		{
			name:   "internal error",
			err:    errors.New("redis: connection refused"),
			leaked: "redis",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.err == nil {
				t.Fatal("want an error to answer")
			}
			handler := func(c fiber.Ctx) error {
				return sendValidationErrorJsonResponse(c, config.ErrRoomInvalidRequest.Error(), tt.err, plugnmeet.StatusCode_INVALID_PARAMETERS)
			}

			resp, body := postCallerTestAppResponse(t, handler, true, "")
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}

			res := decodeCommonResponse(t, body)
			if want := config.MsgAuthInvalidRequest; res.GetMsg() != want {
				t.Errorf("msg = %q, want the curated text %q", res.GetMsg(), want)
			}
			if strings.Contains(res.GetMsg(), tt.leaked) {
				t.Errorf("msg = %q leaks %q", res.GetMsg(), tt.leaked)
			}
			if want := config.ErrRoomInvalidRequest.Error(); res.GetMsgKey() != want {
				t.Errorf("msg_key = %q, want %q", res.GetMsgKey(), want)
			}
		})
	}
}

func TestAuthHandlerValidationDetailByCaller(t *testing.T) {
	rc := &RoomController{}
	ac := &ArtifactController{}

	tests := []struct {
		name    string
		handler fiber.Handler
		empty   proto.Message
		msgKey  string
	}{
		{name: "room", handler: rc.HandleIsRoomActive, empty: new(plugnmeet.IsRoomActiveReq), msgKey: config.ErrRoomInvalidRequest.Error()},
		{name: "artifact", handler: ac.HandleGetArtifactInfo, empty: new(plugnmeet.ArtifactInfoReq), msgKey: config.ErrArtifactInvalidRequest.Error()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := postCallerTestAppResponse(t, tt.handler, true, "{}")
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}
			res := decodeCommonResponse(t, body)
			if want := config.MsgAuthInvalidRequest + " " + validationErr(t, tt.empty).Error(); res.GetMsg() != want {
				t.Errorf("msg = %q, want %q", res.GetMsg(), want)
			}
			if res.GetMsgKey() != tt.msgKey {
				t.Errorf("msg_key = %q, want %q", res.GetMsgKey(), tt.msgKey)
			}

			resp, body = postCallerTestAppResponse(t, tt.handler, false, "{}")
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}
			res = decodeCommonResponse(t, body)
			if res.GetMsg() != tt.msgKey {
				t.Errorf("msg = %q, want the untouched i18n key %q", res.GetMsg(), tt.msgKey)
			}
		})
	}
}

// TestRoomCreateInvalidRequestClassification proves the same handler answers a
// client caller with an i18n key and an integrator with curated English. The
// Auth API handlers answer with a protojson body, hence the JSON decoding.
func TestRoomCreateInvalidRequestClassification(t *testing.T) {
	rc := &RoomController{}

	tests := []struct {
		name         string
		asIntegrator bool
		wantMsg      string
		wantKey      string
	}{
		{name: "client", asIntegrator: false, wantMsg: config.ErrRoomInvalidRequest.Error()},
		{
			name:         "integrator",
			asIntegrator: true,
			wantMsg:      config.MsgAuthInvalidRequest,
			wantKey:      config.ErrRoomInvalidRequest.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newCallerTestApp(rc.HandleRoomCreate, tt.asIntegrator)
			resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/test", strings.NewReader("not-json")))
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("http status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("failed to read body: %v", err)
			}
			res := new(plugnmeet.CommonResponse)
			if err = protojson.Unmarshal(body, res); err != nil {
				t.Fatalf("failed to decode CommonResponse: %v", err)
			}
			if res.GetMsg() != tt.wantMsg {
				t.Fatalf("msg = %q, want %q", res.GetMsg(), tt.wantMsg)
			}
			if res.GetMsgKey() != tt.wantKey {
				t.Fatalf("msg_key = %q, want %q", res.GetMsgKey(), tt.wantKey)
			}
			if strings.Contains(res.GetMsg(), "room.errors.") != !tt.asIntegrator {
				t.Fatalf("msg = %q does not match the caller class", res.GetMsg())
			}
		})
	}
}

// TestLtiMessagesAreCurated proves the LTI endpoints answer the LMS consumer with
// plain English and never with a client i18n key.
func TestLtiMessagesAreCurated(t *testing.T) {
	lc := &LtiV1Controller{}
	app := newCallerTestApp(lc.HandleLTIV1GETREQUEST, true)

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/test", nil))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	if resp.StatusCode != fiber.StatusMethodNotAllowed {
		t.Fatalf("http status = %d, want %d", resp.StatusCode, fiber.StatusMethodNotAllowed)
	}
	if !strings.Contains(string(body), config.MsgLTIPostRequired) {
		t.Fatalf("body %q does not contain %q", string(body), config.MsgLTIPostRequired)
	}
}
