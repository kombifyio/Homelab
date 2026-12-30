package notifications

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

const (
	// EventKeyCopiesExpiringWarning identifies a personal advance-warning
	// notification for an expiring kombify-managed Home Assistant copy store
	// (D-2026-12-29-03, ADR-041).
	EventKeyCopiesExpiringWarning = "backup.copies.expiring_warning"

	// CopiesExpiringWarningTopic is the dedicated non-forwardable owner-only
	// Cloud notification topic registered in kombify-Cloud migration 000748.
	CopiesExpiringWarningTopic = "homelab.copies_expiring"

	// MessageCopiesExpiringWarning is the 7-locale Cloud catalog message ID
	// registered in kombify-Cloud (no parameters).
	MessageCopiesExpiringWarning = "homelab.backup.copies.expiring_warning"

	// CopiesExpiringWarningDeepLink opens the Homelab page that shows the
	// person's retained Home Assistant copies and their download deadline.
	CopiesExpiringWarningDeepLink = "/services/existing"

	// English fallback text matching kombify-Cloud homelab.en.json.
	copiesExpiringWarningFallbackSubject = "Your backup copies will soon expire"
	copiesExpiringWarningFallbackBody    = "kombify only keeps your Home Assistant copies for a limited time. Open Homelab to see how long you can still download them."

	copiesWarningStackIDPayloadKey      = "stack_id"
	copiesWarningStoreBindingPayloadKey = "store_binding"
	copiesWarningUntilPayloadKey        = "copies_until"
)

// CopiesExpiringNotice builds personal outbox events for one eligible expiring
// managed-copy store matching the kombify-Cloud homelab.copies_expiring
// contract (Cloud patches 39 and 49).
type CopiesExpiringNotice struct {
	Target backupstore.CopiesWarningDeliveryEligibility
}

// Events returns the idempotent personal outbox events for one eligible
// expiring managed-copy target, or nil when the target is incomplete or
// ineligible.
func (n CopiesExpiringNotice) Events() []ProductEvent {
	target := n.Target
	if !target.Eligible || target.EndsAt.IsZero() {
		return nil
	}
	tenantID := strings.TrimSpace(target.TenantID)
	ownerID := strings.TrimSpace(target.OwnerID)
	stackID := strings.TrimSpace(target.StackID)
	storeBinding := strings.TrimSpace(target.StoreBinding)
	if !backupstore.PersonalCopiesWarningRecipient(tenantID, ownerID) ||
		!copiesWarningPinnedID(stackID) || !backupstore.ValidCopiesStoreBinding(storeBinding) {
		return nil
	}
	endsAt := target.EndsAt.UTC()
	payload := map[string]any{
		"subject":                           copiesExpiringWarningFallbackSubject,
		"body":                              copiesExpiringWarningFallbackBody,
		"severity":                          "warning",
		copiesWarningStackIDPayloadKey:      stackID,
		copiesWarningStoreBindingPayloadKey: storeBinding,
		copiesWarningUntilPayloadKey:        endsAt.Format(time.RFC3339Nano),
		"expiry_reason":                     string(target.ExpiryReason),
		"source_app":                        "homelab",
		"event_key":                         EventKeyCopiesExpiringWarning,
		"link_url":                          CopiesExpiringWarningDeepLink,
	}
	message := map[string]any{
		"id":               MessageCopiesExpiringWarning,
		"fallback_locale":  "en",
		"fallback_subject": copiesExpiringWarningFallbackSubject,
		"fallback_body":    copiesExpiringWarningFallbackBody,
	}
	events := make([]ProductEvent, 0, 2)
	for _, channel := range []string{"in_app", "push"} {
		events = append(events, ProductEvent{
			Topic:          CopiesExpiringWarningTopic,
			Channel:        channel,
			Auth0UserID:    ownerID,
			TenantID:       tenantID,
			IdempotencyKey: fmt.Sprintf("homelab:copies-warning:%s:%s:%d:%s", stackID, storeBinding, endsAt.UnixMicro(), channel),
			Payload:        payload,
			SourceApp:      "homelab",
			EventKey:       EventKeyCopiesExpiringWarning,
			SubjectRef:     "stack:" + stackID,
			DeepLink:       CopiesExpiringWarningDeepLink,
			GroupKey:       "homelab:copies-warning:" + stackID,
			Priority:       "high",
			Message:        message,
		})
	}
	return events
}

// ErrCopiesWarningIneligible is returned when a personal advance-warning event
// for an expiring managed copy fails delivery eligibility checks.
var ErrCopiesWarningIneligible = errors.New("notifications: managed copy advance warning is not eligible for personal delivery")

func isCopiesExpiringWarning(event ProductEvent) bool {
	if strings.TrimSpace(event.Topic) == CopiesExpiringWarningTopic {
		return true
	}
	if strings.TrimSpace(event.EventKey) == EventKeyCopiesExpiringWarning {
		return true
	}
	if raw, ok := event.Payload["event_key"].(string); ok && strings.TrimSpace(raw) == EventKeyCopiesExpiringWarning {
		return true
	}
	if len(event.Message) > 0 {
		if id, ok := event.Message["id"].(string); ok && strings.TrimSpace(id) == MessageCopiesExpiringWarning {
			return true
		}
	}
	return false
}

// validateCopiesWarningEvent enforces fail-closed delivery eligibility matching
// Cloud's admitCopiesWarning contract (patches 39 and 49) on topic, catalog
// message, person auth0 subject (<provider>|<id>), channel (in_app/push only),
// subject_ref, and pinned store/deadline payload before an expiring
// managed-copy warning enters or leaves the outbox.
func validateCopiesWarningEvent(event ProductEvent, now time.Time) (backupstore.CopiesWarningDeliveryCheck, string, error) {
	if strings.TrimSpace(event.Topic) != CopiesExpiringWarningTopic {
		return backupstore.CopiesWarningDeliveryCheck{}, "invalid_warning_topic", fmt.Errorf("%w: topic %s required", ErrCopiesWarningIneligible, CopiesExpiringWarningTopic)
	}
	if strings.TrimSpace(event.SourceApp) != "homelab" || strings.TrimSpace(event.EventKey) != EventKeyCopiesExpiringWarning {
		return backupstore.CopiesWarningDeliveryCheck{}, "invalid_warning_envelope", fmt.Errorf("%w: homelab source app and event key required", ErrCopiesWarningIneligible)
	}
	if !validCopiesWarningMessage(event.Message) {
		return backupstore.CopiesWarningDeliveryCheck{}, "invalid_warning_message", fmt.Errorf("%w: catalog message %s without parameters required", ErrCopiesWarningIneligible, MessageCopiesExpiringWarning)
	}
	switch strings.TrimSpace(event.Channel) {
	case "", "in_app", "push":
	default:
		return backupstore.CopiesWarningDeliveryCheck{}, "invalid_warning_channel", fmt.Errorf("%w: in_app or push channel required", ErrCopiesWarningIneligible)
	}
	if !backupstore.PersonalCopiesWarningRecipient(event.TenantID, event.Auth0UserID) {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleRecipient, fmt.Errorf("%w: %s", ErrCopiesWarningIneligible, backupstore.CopiesWarningIneligibleRecipient)
	}
	stackID := strings.TrimSpace(payloadStringField(event.Payload, copiesWarningStackIDPayloadKey))
	if !copiesWarningPinnedID(stackID) || strings.TrimSpace(event.SubjectRef) != "stack:"+stackID {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleNotExpiring, fmt.Errorf("%w: stack_id and matching subject_ref required", ErrCopiesWarningIneligible)
	}
	storeBinding := strings.TrimSpace(payloadStringField(event.Payload, copiesWarningStoreBindingPayloadKey))
	if !backupstore.ValidCopiesStoreBinding(storeBinding) {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleBindingMismatch, fmt.Errorf("%w: %s", ErrCopiesWarningIneligible, backupstore.CopiesWarningIneligibleBindingMismatch)
	}
	rawUntil := strings.TrimSpace(payloadStringField(event.Payload, copiesWarningUntilPayloadKey))
	if !strings.HasSuffix(rawUntil, "Z") {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleDeadlineMismatch, fmt.Errorf("%w: %s", ErrCopiesWarningIneligible, backupstore.CopiesWarningIneligibleDeadlineMismatch)
	}
	endsAt, err := time.Parse(time.RFC3339Nano, rawUntil)
	if err != nil || endsAt.IsZero() || endsAt.UTC().Format(time.RFC3339Nano) != rawUntil {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleDeadlineMismatch, fmt.Errorf("%w: %s", ErrCopiesWarningIneligible, backupstore.CopiesWarningIneligibleDeadlineMismatch)
	}
	if event.ResolvesDelivery {
		return backupstore.CopiesWarningDeliveryCheck{}, "invalid_warning_envelope", fmt.Errorf("%w: advance warning cannot be a resolution event", ErrCopiesWarningIneligible)
	}
	if !now.IsZero() && !endsAt.UTC().Truncate(time.Second).After(now.UTC()) {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleExpired, fmt.Errorf("%w: %s", ErrCopiesWarningIneligible, backupstore.CopiesWarningIneligibleExpired)
	}
	if event.NotBefore != nil && !event.NotBefore.IsZero() && !endsAt.UTC().Truncate(time.Second).After(event.NotBefore.UTC()) {
		return backupstore.CopiesWarningDeliveryCheck{}, backupstore.CopiesWarningIneligibleExpired, fmt.Errorf("%w: %s", ErrCopiesWarningIneligible, backupstore.CopiesWarningIneligibleExpired)
	}
	return backupstore.CopiesWarningDeliveryCheck{
		TenantID:       strings.TrimSpace(event.TenantID),
		StackID:        stackID,
		OwnerID:        strings.TrimSpace(event.Auth0UserID),
		StoreBinding:   storeBinding,
		ExpectedEndsAt: endsAt.UTC(),
	}, "", nil
}

func payloadStringField(payload map[string]any, key string) string {
	if len(payload) == 0 {
		return ""
	}
	value, _ := payload[key].(string)
	return value
}

func copiesWarningPinnedID(value string) bool {
	if value == "" || len(value) > 255 {
		return false
	}
	return !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func validCopiesWarningMessage(message map[string]any) bool {
	if len(message) == 0 {
		return false
	}
	id, _ := message["id"].(string)
	if strings.TrimSpace(id) != MessageCopiesExpiringWarning {
		return false
	}
	if rawParams, exists := message["params"]; exists && rawParams != nil {
		switch params := rawParams.(type) {
		case map[string]any:
			if len(params) > 0 {
				return false
			}
		case map[string]string:
			if len(params) > 0 {
				return false
			}
		default:
			return false
		}
	}
	locale, _ := message["fallback_locale"].(string)
	subject, _ := message["fallback_subject"].(string)
	body, _ := message["fallback_body"].(string)
	return strings.TrimSpace(locale) == "en" && strings.TrimSpace(subject) != "" && strings.TrimSpace(body) != ""
}

// currentCopiesExpiringWarning re-verifies personal advance-warning delivery
// eligibility inside the outbox claim transaction against live managed backup
// store, schedule, owner, account-erasure, and downloadable hosted archive
// state so stale, superseded, erased, unarchived, or expired warnings are
// never dispatched after queue delays.
func (o *Outbox) currentCopiesExpiringWarning(ctx context.Context, tx *sql.Tx, event ProductEvent, now time.Time) (bool, string, error) {
	check, reason, err := validateCopiesWarningEvent(event, now)
	if err != nil {
		return false, reason, nil
	}
	check.Encryptor = o.encryptor
	if err := tenantcontext.ApplyTenant(ctx, tx, check.TenantID); err != nil {
		return false, "", err
	}
	verdict, err := backupstore.CheckPersonalCopiesWarningDeliveryTx(ctx, tx, check, now)
	if err != nil {
		return false, "", err
	}
	return verdict.Eligible, verdict.ReasonCode, nil
}
