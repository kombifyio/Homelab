package httpx

import (
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/api"
)

// These helpers are the single envelope sink for httpx routes. They reuse the
// shared api response types so every route emits the same JSON contract.

// Success writes a standardized success envelope and injects request_id +
// timestamp into meta.
func Success(e *Event, status int, data any) error {
	meta := &api.ResponseMeta{
		RequestID: e.Request.Header.Get("X-Request-ID"),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	return e.JSON(status, api.SuccessResponse{Data: data, Meta: meta})
}

// SuccessWithMeta writes a standardized success envelope, merging request_id +
// timestamp into the provided meta.
func SuccessWithMeta(e *Event, status int, data any, meta *api.ResponseMeta) error {
	if meta == nil {
		meta = &api.ResponseMeta{}
	}
	meta.RequestID = e.Request.Header.Get("X-Request-ID")
	meta.Timestamp = time.Now().UTC().Format(time.RFC3339)
	return e.JSON(status, api.SuccessResponse{Data: data, Meta: meta})
}

// Error writes a standardized error envelope.
func Error(e *Event, status int, code api.ErrorCode, message string, details any) error {
	// A 401 for a session that needs renewal is never a sign-in error: it
	// becomes the renewal signal the client renews and replays on.
	if reason, ok := sessionRenewalFor(e, status, code, details); ok {
		return writeSessionRenewal(e, reason, code, details)
	}
	if status >= 500 {
		captureInternalServerError(e, message, map[string]any{
			"status":  status,
			"code":    code,
			"details": details,
		})
	}
	// Name the refusal cause in a header the Gateway counts (`gateway.origin.refused`):
	// it reads headers only, never the body, so an origin refusal without the
	// reason_code header is counted with no cause at all.
	if m, ok := details.(map[string]any); ok {
		if reason, ok := m["reason_code"].(string); ok && reason != "" && len(reason) <= 64 {
			valid := true
			for _, r := range reason {
				if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
					valid = false
					break
				}
			}
			if valid {
				e.Response.Header().Set("X-Kombify-Error-Reason", reason)
			}
		}
	}
	return e.JSON(status, api.ErrorResponse{
		Error: api.ErrorDetail{Code: code, Message: message, Details: details},
	})
}

// Reject writes a rejection envelope and returns a NON-NIL error.
//
// Use it in any helper shaped `func(...) (T, error)` that writes a refusal and
// hands the error to a caller. Error returns e.JSON's error, which is nil
// whenever the write succeeds, so such a helper reported success after already
// writing a 403 - and a caller written as `if err != nil { return err }` did
// not stop. That reached production on GET /metrics and GET /api/v1/metrics
// through the admin guard, which discards the boolean that was the real signal.
//
// Terminal handlers that simply `return httpx.Error(...)` are unaffected and
// keep using Error. renderError skips events whose response is already
// written, so a returned sentinel never produces a second envelope.
func Reject(e *Event, status int, code api.ErrorCode, message string, details any) error {
	if err := Error(e, status, code, message, details); err != nil {
		return err
	}
	return ErrResponseWritten
}

// ErrResponseWritten is returned by Error after a rejection envelope has been
// written. It exists so `if err != nil` stops the caller. Handlers may return
// it unchanged; the router recognises it and writes nothing further.
var ErrResponseWritten = errors.New("httpx: response already written")

// RejectUnauthorized writes a 401 envelope and returns a non-nil error.
// Use it instead of Unauthorized in any helper that hands its error to a
// caller; see Reject for why.
func RejectUnauthorized(e *Event, message string) error {
	if message == "" {
		message = "Authentication required"
	}
	return Reject(e, 401, api.ErrCodeUnauthorized, message, nil)
}

// RejectForbidden writes a 403 envelope and returns a non-nil error.
// Use it instead of Forbidden in any helper that hands its error to a caller.
func RejectForbidden(e *Event, message string) error {
	if message == "" {
		message = "Forbidden"
	}
	return Reject(e, 403, api.ErrCodeForbidden, message, nil)
}

// BadRequest writes a 400 envelope.
func BadRequest(e *Event, message string, details ...any) error {
	if len(details) > 0 {
		return Error(e, 400, api.ErrCodeBadRequest, message, details[0])
	}
	return Error(e, 400, api.ErrCodeBadRequest, message, nil)
}

// Unauthorized writes a 401 envelope.
func Unauthorized(e *Event, message string) error {
	if message == "" {
		message = "Authentication required"
	}
	return Error(e, 401, api.ErrCodeUnauthorized, message, nil)
}

// Forbidden writes a 403 envelope.
func Forbidden(e *Event, message string) error {
	if message == "" {
		message = "Forbidden"
	}
	return Error(e, 403, api.ErrCodeForbidden, message, nil)
}

// NotFound writes a 404 envelope.
func NotFound(e *Event, message string) error {
	if message == "" {
		message = "Not found"
	}
	return Error(e, 404, api.ErrCodeNotFound, message, nil)
}

// MethodNotAllowed writes a 405 envelope.
func MethodNotAllowed(e *Event, method string) error {
	return Error(e, 405, api.ErrCodeMethodNotAllowed, "Method "+method+" not allowed", nil)
}

// InternalError writes a 500 envelope. Convenience for the error renderer and
// handlers that need an explicit server-error envelope.
func InternalError(e *Event, message string) error {
	if message == "" {
		message = "Internal server error"
	}
	captureInternalServerError(e, message, nil)
	return Error(e, 500, api.ErrCodeInternal, message, nil)
}

// defaultNotFound is the Router's fallback no-route handler.
func defaultNotFound(e *Event) error {
	return NotFound(e, "Not found")
}

// defaultMethodNotAllowed is the Router's fallback wrong-method handler.
func defaultMethodNotAllowed(e *Event) error {
	return MethodNotAllowed(e, e.Request.Method)
}

// renderError converts a handler/middleware error into a response envelope when
// nothing has been written yet. It honors *APIError for status/code/message and
// falls back to a 500 INTERNAL_ERROR otherwise. Mirrors how PocketBase's router
// renders a returned ApiError.
func renderError(e *Event, err error) {
	if err == nil {
		return
	}
	// Honour the contract stated above. Error() now returns a non-nil sentinel
	// so that helpers which write a rejection and hand the error back cannot be
	// mistaken for success; without this guard that sentinel would append a
	// second envelope to every handler that ends in `return httpx.Error(...)`.
	if e.ResponseWritten() {
		return
	}
	if apiErr, ok := err.(*APIError); ok {
		_ = Error(e, apiErr.Status, apiErr.Code, apiErr.Message, apiErr.Details)
		return
	}
	_ = InternalError(e, err.Error())
}
