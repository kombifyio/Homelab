//go:build !kombify_full_local

package datasubject

import (
	"context"

	"github.com/getsentry/sentry-go"
)

// captureFailure sends one value-free event: the message names the reason,
// the tags carry the request id and the failure fields. The scope is cleared
// first, so nothing the request attached (request data, user, breadcrumbs)
// travels with it, and no exception object is attached, because an error's
// text can carry row values.
func captureFailure(ctx context.Context, level, message, requestID, kind, reason string, fields map[string]string) {
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil {
		hub = sentry.CurrentHub()
	}
	if hub == nil || hub.Client() == nil {
		return // self-hosted no-op path (empty SENTRY_DSN)
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.Clear()
		scope.SetLevel(sentry.Level(level))
		scope.SetTag("component", "datasubject")
		scope.SetTag("request_id", requestID)
		scope.SetTag("kind", kind)
		scope.SetTag("reason", reason)
		for key, value := range fields {
			if len(value) > 200 { // Sentry's tag value limit
				value = value[:200]
			}
			scope.SetTag(key, value)
		}
		scope.SetFingerprint([]string{"datasubject", kind, reason, fields["stage"], fields["error_class"], fields["tables"]})
		hub.CaptureMessage(message)
	})
}
