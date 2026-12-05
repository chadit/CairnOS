package openaicompat

import (
	"errors"
	"net/http"

	"github.com/chadit/CairnOS/internal/cairnerr"
)

// Wiring errors NewService returns when a required seam is missing, so a
// misconfigured node fails fast instead of serving an adapter it cannot back.
var (
	ErrNoAgent         = errors.New("openaicompat: agent is required")
	ErrNoStore         = errors.New("openaicompat: store is required")
	ErrNoPersonalities = errors.New("openaicompat: personalities are required")
)

// OpenAI error type values, the coarse class a client branches on alongside the
// HTTP status.
const (
	typeAuthentication = "authentication_error"
	typePermission     = "permission_error"
	typeInvalidRequest = "invalid_request_error"
	typeServer         = "server_error"
)

// Canonical code strings the adapter answers with. The auth codes match the
// gRPC interceptor and internal/mcp exactly, so a log line here traces to the
// same code the native surface would have answered with; the request codes are
// the adapter's own.
const (
	codeAuthUnauthenticated = "auth.unauthenticated"
	codeAuthForbidden       = "auth.forbidden"
	codeAuthTokenExpired    = "auth.token_expired" // #nosec G101 -- holds the error code a client gets when its token has expired, not a token

	codeModelNotFound   = "model_not_found"
	codeInvalidBody     = "invalid_body"
	codeMissingMessages = "missing_messages"
	codeTrailingNotUser = "trailing_message_not_user"
	codeUnsupportedPart = "unsupported_content_part"
	codeRequestTooLarge = "request_too_large"
	codeInternalError   = "internal_error"
)

// httpError is one adapter failure carrying the HTTP status plus the OpenAI
// error triple. writeError renders it, so a handler returns a typed value and
// the status, type and code a client branches on travel together.
type httpError struct {
	Type    string
	Code    string
	Message string
	Status  int
}

// Error renders "code: message" so a caller that only logs the error string
// still sees the canonical code.
func (e *httpError) Error() string {
	return e.Code + ": " + e.Message
}

// errorEnvelope is the OpenAI error wire shape: {"error": {...}}.
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

// errorBody is the inner error object clients read message, type, and code from.
type errorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

// envelope is e on the OpenAI error wire shape. An HTTP error answer and a
// mid-stream error frame both carry it, so a client reads the same canonical
// code either way.
func (e *httpError) envelope() errorEnvelope {
	return errorEnvelope{Error: errorBody{
		Message: e.Message,
		Type:    e.Type,
		Code:    e.Code,
	}}
}

// writeError renders any error onto the OpenAI shape: an *httpError as-is, a
// *cairnerr.Error (the chat.* turn failures) as 500 server_error carrying the
// canonical chat code, and anything else as 500 server_error / internal_error.
func (s *Service) writeError(w http.ResponseWriter, err error) {
	rendered := asHTTPError(err)

	s.writeJSON(w, rendered.Status, rendered.envelope())
}

// asHTTPError classifies an error into the HTTP-shaped triple writeError
// renders, so a chat.* turn failure keeps its canonical code on the wire.
func asHTTPError(err error) *httpError {
	if typed, ok := errors.AsType[*httpError](err); ok {
		return typed
	}

	if chatErr, ok := errors.AsType[*cairnerr.Error](err); ok {
		return &httpError{
			Status:  http.StatusInternalServerError,
			Type:    typeServer,
			Code:    chatErr.Code,
			Message: chatErr.Message,
		}
	}

	return &httpError{
		Status:  http.StatusInternalServerError,
		Type:    typeServer,
		Code:    codeInternalError,
		Message: "internal error",
	}
}
