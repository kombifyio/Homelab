package notifications

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

const (
	outboxPollInterval = 2 * time.Second
	outboxClaimLease   = 30 * time.Second
	outboxMaxAttempts  = 8
)

var ErrRecipientRequired = errors.New("notifications: auth0 recipient required")

const deliveryChannelPayloadKey = "_delivery_channel"

const activityEnvelopePayloadKey = "_activity_envelope"

// ProductEvent is one durable product notification. TenantID is the Homelab
// tenant it belongs to: the engine resolves tenant_id centrally. It is never
// an organizations.id UUID or sent as organization_id.
type ProductEvent struct {
	Topic          string
	Channel        string
	Auth0UserID    string
	TenantID       string
	Payload        map[string]any
	IdempotencyKey string
	// NotBefore sets the first delivery time locally. It is never forwarded
	// to the notification engine or used to reschedule a duplicate.
	NotBefore *time.Time
	// AfterDeliveryKey pairs a follow-up with an existing notice for this
	// tenant and recipient. It stays local to the outbox.
	AfterDeliveryKey string
	// ResolvesDelivery closes the Feed item of the AfterDeliveryKey notice
	// instead of dispatching a notice of its own.
	ResolvesDelivery bool
	// Actionable marks an item that stays open in the Feed until a later event
	// resolves it (ResolvesDelivery).
	Actionable bool
	// RequireFeedReceipt is for in-app activities with one group per episode.
	// General notification threads can collapse several dispatches into one
	// item, so replay of an older dispatch may no longer return its item ID.
	RequireFeedReceipt bool
	SourceApp          string
	EventKey           string
	SubjectRef         string
	DeepLink           string
	GroupKey           string
	Priority           string
	// Actor names who the item is from when it is not the producing service
	// itself. Homelab sets it only for a node: subject "node:<stack_id>".
	Actor *EventActor
	// ServiceTarget stays in the outbox to fence delivery after node replacement.
	ServiceTarget string
	// Message is the localized catalog reference, kept outside the public payload.
	Message map[string]any
	// Detail is the structured detail of the Feed item (FeedDetail). The
	// engine admits only the kinds a producer owns.
	Detail map[string]any
}

// EventActor is the Feed contract v1 actor of an item.
type EventActor struct {
	Subject     string
	DisplayName string
}

// ProductEventEnqueuer is the durable product-notification boundary used by
// route packages that need to record an event without owning delivery.
type ProductEventEnqueuer interface {
	Enqueue(context.Context, ProductEvent) error
}

// ProductEventTxEnqueuer records an event inside a caller-owned transaction.
// It is used when the product fact and its notification intent must commit as
// one durable transition.
type ProductEventTxEnqueuer interface {
	EnqueueTx(context.Context, *sql.Tx, ProductEvent) error
}

type dispatchClient interface {
	DispatchProduct(context.Context, ProductEvent) (*DispatchResult, error)
}

type resolveClient interface {
	ResolveFeedItem(ctx context.Context, sourceApp, feedItemID, idempotencyKey string) error
}

type DispatchResult struct {
	DispatchID string `json:"dispatch_id"`
	FeedItemID string `json:"feed_item_id"`
	Status     string `json:"status"`
}

func receiptID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// Cloud can accept an activity without creating a Feed item. A policy
// suppression is final. A missing or malformed receipt on a positive
// response must retry with the original idempotency key.
func (item *outboxItem) validateDispatch(result *DispatchResult) error {
	if result == nil {
		return errors.New("notifications: empty dispatch response")
	}
	if !item.RequireFeedReceipt {
		return nil
	}
	if receiptID(result.DispatchID) {
		switch result.Status {
		case "suppressed", "skipped":
			if result.FeedItemID == "" {
				return nil
			}
		case "queued", "rendering", "sent", "delivered":
			if receiptID(result.FeedItemID) {
				return nil
			}
		}
	}
	return errors.New("notifications: invalid in-app dispatch receipt")
}

type DispatchError struct {
	StatusCode int
	Code       string
	Retryable  bool
}

func (e *DispatchError) Error() string {
	return fmt.Sprintf("notifications: engine returned %d (%s)", e.StatusCode, e.Code)
}

type Outbox struct {
	db        *sql.DB
	client    dispatchClient
	logger    *slog.Logger
	now       func() time.Time
	webOrigin string
	// applicationChange states what the verified release feed knows about an
	// update from one version to another (DescribeApplicationChanges).
	applicationChange func(image, from, to string) appreleases.Change
	// encryptor opens managed backup store passwords in memory so claim-time
	// copy-expiry eligibility verifies CopyGenerationBinding without persisting
	// secrets.
	encryptor *auth.SecretEncryptor
}

// WithBackupStoreEncryptor supplies the storage encryptor used by claim-time
// expiring managed-copy eligibility checks. Without it, copy-expiry warnings
// fail closed.
func (o *Outbox) WithBackupStoreEncryptor(encryptor *auth.SecretEncryptor) {
	if o != nil {
		o.encryptor = encryptor
	}
}

// DescribeApplicationChanges installs the source of the change facts a notice
// of a finished update may name. Without it a notice names the versions only.
func (o *Outbox) DescribeApplicationChanges(change func(image, from, to string) appreleases.Change) {
	if o != nil {
		o.applicationChange = change
	}
}

// ApplicationChange reads the change facts of one update.
func (o *Outbox) ApplicationChange(image, from, to string) appreleases.Change {
	if o == nil || o.applicationChange == nil {
		return appreleases.Change{}
	}
	return o.applicationChange(image, from, to)
}

func NewOutbox(db *sql.DB, client dispatchClient, logger *slog.Logger, webOrigin string) *Outbox {
	if logger == nil {
		logger = slog.Default()
	}
	return &Outbox{db: db, client: client, logger: logger, now: time.Now, webOrigin: webOrigin}
}

func (o *Outbox) Enqueue(ctx context.Context, event ProductEvent) error {
	if o == nil || o.db == nil {
		return fmt.Errorf("notifications: outbox database not configured")
	}
	return o.enqueueProductEvent(ctx, tenantcontext.Database(ctx, o.db), event)
}

// EnqueueTx persists through the same validation and idempotency boundary as
// Enqueue without committing or rolling back the caller-owned transaction.
func (o *Outbox) EnqueueTx(ctx context.Context, tx *sql.Tx, event ProductEvent) error {
	if o == nil || tx == nil {
		return fmt.Errorf("notifications: outbox transaction not configured")
	}
	return o.enqueueProductEvent(ctx, tx, event)
}

type productEventExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (o *Outbox) productLink(link string) string {
	if strings.HasPrefix(link, "/") && !strings.HasPrefix(link, "//") {
		return o.webOrigin + link
	}
	return link
}

func (o *Outbox) enqueueProductEvent(ctx context.Context, executor productEventExecutor, event ProductEvent) error {
	event.Auth0UserID = strings.TrimSpace(event.Auth0UserID)
	event.TenantID = strings.TrimSpace(event.TenantID)
	event.IdempotencyKey = strings.TrimSpace(event.IdempotencyKey)
	if event.Auth0UserID == "" {
		return ErrRecipientRequired
	}
	if event.Topic == "" || event.IdempotencyKey == "" {
		return fmt.Errorf("notifications: topic and idempotency key required")
	}
	event.SourceApp = strings.TrimSpace(event.SourceApp)
	event.EventKey = strings.TrimSpace(event.EventKey)
	if event.SourceApp != "" && event.EventKey == "" {
		return fmt.Errorf("notifications: source app requires event key")
	}
	if event.AfterDeliveryKey != "" && (event.SourceApp == "" || event.TenantID == "" || event.AfterDeliveryKey == event.IdempotencyKey) {
		return fmt.Errorf("notifications: a follow-up requires a distinct previous activity and tenant")
	}
	if event.ResolvesDelivery && event.AfterDeliveryKey == "" {
		return fmt.Errorf("notifications: a resolution requires the activity it resolves")
	}
	channel := strings.TrimSpace(event.Channel)
	if event.RequireFeedReceipt && (event.SourceApp == "" || (channel != "" && channel != "in_app")) {
		return fmt.Errorf("notifications: a Feed receipt requires an in-app activity")
	}
	if isCopiesExpiringWarning(event) {
		now := time.Now().UTC()
		if o.now != nil {
			now = o.now().UTC()
		}
		if _, _, err := validateCopiesWarningEvent(event, now); err != nil {
			return err
		}
	}
	payload, err := o.outboxPayload(event)
	if err != nil {
		return fmt.Errorf("notifications: marshal outbox payload: %w", err)
	}
	// Keep the ordinary insert usable by producers with insert-only access.
	const insert = `
		INSERT INTO techstack_notification_outbox (
			idempotency_key, tenant_id, auth0_user_id, topic_slug, payload_json, next_attempt_at
		) SELECT $1, NULLIF($2, ''), $3, $4, $5::jsonb, GREATEST(now(), $6::timestamptz)
	`
	const paired = `
		WHERE EXISTS (
			SELECT 1 FROM techstack_notification_outbox
			WHERE idempotency_key = $7 AND tenant_id = $2 AND auth0_user_id = $3 AND status <> 'failed'
		)
	`
	query := insert
	args := []any{event.IdempotencyKey, event.TenantID, event.Auth0UserID, string(event.Topic), payload, event.NotBefore}
	if event.AfterDeliveryKey != "" {
		query += paired
		args = append(args, event.AfterDeliveryKey)
	}
	_, err = executor.ExecContext(ctx, query+" ON CONFLICT (idempotency_key) DO NOTHING", args...)
	return err
}

func (o *Outbox) outboxPayload(event ProductEvent) ([]byte, error) {
	channel := strings.TrimSpace(event.Channel)
	persistedPayload := make(map[string]any, len(event.Payload)+1)
	for key, value := range event.Payload {
		if key != activityEnvelopePayloadKey && key != deliveryChannelPayloadKey {
			persistedPayload[key] = value
		}
	}
	// Resolve both Feed links on the persisted copy. A retry must keep its
	// original destination even when another worker handles the dispatch.
	if event.SourceApp == "homelab" || (event.SourceApp == "" && persistedPayload["source_app"] == "homelab") {
		event.DeepLink = o.productLink(strings.TrimSpace(event.DeepLink))
		if link, ok := persistedPayload["link_url"].(string); ok {
			persistedPayload["link_url"] = o.productLink(link)
		}
	}
	if channel != "" && channel != "in_app" {
		persistedPayload[deliveryChannelPayloadKey] = channel
	}
	if event.SourceApp != "" {
		persistedPayload[activityEnvelopePayloadKey] = map[string]any{
			"source_app":  event.SourceApp,
			"event_key":   event.EventKey,
			"subject_ref": strings.TrimSpace(event.SubjectRef),
			"deep_link":   strings.TrimSpace(event.DeepLink),
			"group_key":   strings.TrimSpace(event.GroupKey),
			"priority":    strings.TrimSpace(event.Priority),
		}
		if envelope, ok := persistedPayload[activityEnvelopePayloadKey].(map[string]any); ok {
			if event.RequireFeedReceipt {
				envelope["require_feed_receipt"] = true
			}
			if event.AfterDeliveryKey != "" {
				envelope["after_delivery_key"] = event.AfterDeliveryKey
			}
			if event.ResolvesDelivery {
				envelope["resolves_delivery"] = true
			}
			if event.Actionable {
				envelope["actionable"] = true
			}
			if actor := event.Actor; actor != nil && strings.TrimSpace(actor.Subject) != "" {
				envelope["actor"] = map[string]any{
					"subject":      strings.TrimSpace(actor.Subject),
					"display_name": strings.TrimSpace(actor.DisplayName),
				}
			}
			if event.ServiceTarget != "" {
				envelope["service_target"] = event.ServiceTarget
			}
			if len(event.Message) > 0 {
				envelope["message"] = event.Message
			}
			if len(event.Detail) > 0 {
				envelope["detail"] = event.Detail
			}
		}
	}
	return json.Marshal(persistedPayload)
}

// ResolveWorkerRecipient maps a tenant-bound monitoring agent to its owning
// Auth0 subject without bypassing the workers RLS policy.
func (o *Outbox) ResolveWorkerRecipient(ctx context.Context, tenantID, agentID string) (string, error) {
	if o == nil || o.db == nil {
		return "", fmt.Errorf("notifications: outbox database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	agentID = strings.TrimSpace(agentID)
	if tenantID == "" || agentID == "" {
		return "", ErrRecipientRequired
	}
	tx, err := tenantcontext.Database(ctx, o.db).BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return "", err
	}
	var recipient string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(owner_subject_id, '')
		FROM workers WHERE tenant_id=$1 AND id=$2
	`, tenantID, agentID).Scan(&recipient); err != nil {
		return "", err
	}
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return "", ErrRecipientRequired
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return recipient, nil
}

// ResolveServerName returns the name a person sees for a server in Homelab: the
// one they chose, otherwise the observed one. It is empty when the server is
// gone or has no name.
func (o *Outbox) ResolveServerName(ctx context.Context, tenantID, serverID string) (string, error) {
	if o == nil || o.db == nil {
		return "", fmt.Errorf("notifications: outbox database not configured")
	}
	tx, err := tenantcontext.Database(ctx, o.db).BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return "", err
	}
	name, err := o.ServerNameTx(ctx, tx, tenantID, serverID)
	if err != nil {
		return "", err
	}
	return name, tx.Commit()
}

// ServerNameTx is ResolveServerName inside a transaction of this tenant.
func (o *Outbox) ServerNameTx(ctx context.Context, tx *sql.Tx, tenantID, serverID string) (string, error) {
	var chosen, name, providerRef, targetRef, hostname string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(display_name, ''), COALESCE(name, ''), COALESCE(provider_ref, ''),
		       COALESCE(provider_target_ref, ''), COALESCE(metadata_json->'host'->>'hostname', '')
		FROM servers WHERE tenant_id=$1 AND id=$2
	`, tenantID, serverID).Scan(&chosen, &name, &providerRef, &targetRef, &hostname)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if chosen = strings.TrimSpace(chosen); chosen != "" {
		return chosen, nil
	}
	return serverregistry.DisplayName(name, providerRef, serverregistry.RuntimeTarget{ProviderTargetRef: targetRef}, hostname), nil
}

// ResolveManagedLeaseRecipient maps a provider-control lease back to the
// Auth0 subject that owns its durable capacity reservation. Provider failures
// arrive after HTTP admission, so the terminal provider receipt no longer
// carries request-scoped user identity; the reservation is the canonical
// persisted owner binding for that exact lease.
func (o *Outbox) ResolveManagedLeaseRecipient(ctx context.Context, tenantID, leaseID string) (string, error) {
	if o == nil || o.db == nil {
		return "", fmt.Errorf("notifications: outbox database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	leaseID = strings.TrimSpace(leaseID)
	if tenantID == "" || leaseID == "" {
		return "", ErrRecipientRequired
	}
	tx, err := tenantcontext.Database(ctx, o.db).BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return "", err
	}
	var recipient string
	if err := tx.QueryRowContext(ctx, `
		SELECT owner_subject_id
		FROM managed_runtime_capacity_reservations
		WHERE tenant_id=$1 AND lease_id=$2
		ORDER BY reserved_at DESC
		LIMIT 1
	`, tenantID, leaseID).Scan(&recipient); err != nil {
		return "", err
	}
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return "", ErrRecipientRequired
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return recipient, nil
}

type outboxItem struct {
	ProductEvent
	Attempts   int
	leaseUntil time.Time
}

func (o *Outbox) Run(ctx context.Context) {
	if o == nil || o.db == nil || o.client == nil {
		return
	}
	const maxIdlePoll = 15 * time.Second
	delay := outboxPollInterval
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		delivered, err := o.processOne(ctx)
		if err == nil && delivered {
			delay = outboxPollInterval
			timer.Reset(0)
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, context.Canceled) {
			o.logger.Warn("notification_outbox_process_failed", "error", err)
		}
		timer.Reset(delay)
		if delay < maxIdlePoll {
			delay = min(delay*2, maxIdlePoll)
		}
	}
}

func (o *Outbox) processOne(ctx context.Context) (bool, error) {
	now := o.now()
	item, err := o.claim(ctx, now)
	if err != nil {
		return false, err
	}
	if item == nil {
		// A waiting follow-up was rescheduled. Continue draining other work.
		return true, nil
	}
	result, dispatchErr := o.deliver(ctx, item)
	if dispatchErr == nil {
		dispatchErr = item.validateDispatch(result)
	}
	// Delivered records Cloud's acknowledgement. Only the Feed item ID
	// proves creation. Keep the policy outcome inside the local envelope.
	// Both outcome writes compare the deadline returned by claim, so an
	// older worker cannot overwrite the result of a replacement claim.
	if dispatchErr == nil {
		_, err = tenantcontext.Database(ctx, o.db).ExecContext(ctx, `
			UPDATE techstack_notification_outbox
			SET status='delivered', dispatch_id=$2, feed_item_id=NULLIF($3,''),
				payload_json=CASE WHEN payload_json #> '{_activity_envelope,require_feed_receipt}' = 'true'::jsonb
					THEN jsonb_set(payload_json, '{_activity_envelope,dispatch_status}', to_jsonb($6::text))
					ELSE payload_json END,
				delivered_at=$4, last_error=NULL, updated_at=$4
			WHERE idempotency_key=$1 AND status IN ('pending','retrying') AND next_attempt_at=$5
		`, item.IdempotencyKey, result.DispatchID, result.FeedItemID, now, item.leaseUntil, result.Status)
		return err == nil, err
	}

	item.Attempts++
	var engineError *DispatchError
	terminal := item.Attempts >= outboxMaxAttempts ||
		(errors.As(dispatchErr, &engineError) && !engineError.Retryable)
	status := "retrying"
	next := now.Add(retryDelay(item.Attempts))
	if terminal {
		status = "failed"
		next = now
	}
	_, err = tenantcontext.Database(ctx, o.db).ExecContext(ctx, `
		UPDATE techstack_notification_outbox
		SET status=$2, attempts=$3, next_attempt_at=$4, last_error=$5, updated_at=$6
		WHERE idempotency_key=$1 AND status IN ('pending','retrying') AND next_attempt_at=$7
	`, item.IdempotencyKey, status, item.Attempts, next, truncateError(dispatchErr), now, item.leaseUntil)
	return false, err
}

// deliver dispatches the notice, or closes the Feed item of the notice it
// resolves. followUpReady has already required that item's receipt.
func (o *Outbox) deliver(ctx context.Context, item *outboxItem) (*DispatchResult, error) {
	if !item.ResolvesDelivery {
		return o.client.DispatchProduct(ctx, item.ProductEvent)
	}
	client, ok := o.client.(resolveClient)
	if !ok {
		return nil, ErrNotConfigured
	}
	resolved := &DispatchResult{}
	err := tenantcontext.Database(ctx, o.db).QueryRowContext(ctx, `
		SELECT COALESCE(dispatch_id,''), COALESCE(feed_item_id,''), status FROM techstack_notification_outbox
		WHERE idempotency_key=$1
	`, item.AfterDeliveryKey).Scan(&resolved.DispatchID, &resolved.FeedItemID, &resolved.Status)
	if err != nil {
		return nil, err
	}
	return resolved, client.ResolveFeedItem(ctx, item.SourceApp, resolved.FeedItemID, item.IdempotencyKey)
}

// A leased or retrying first notice can be overtaken by a second worker.
// Wait without spending delivery attempts, and suppress orphaned recoveries.
//
// The receipt gate is opt-in per follow-up: it applies only when the
// follow-up itself or the paired previous envelope carries
// followUpReady gates a follow-up outbox row on its predecessor. Receipt
// validation applies when either side carries require_feed_receipt OR when
// the follow-up is a managed-service recovery (event_key == "service.recovered",
// covering pairs already queued before require_feed_receipt existed). Those
// rows are in-app Feed activities, so the previous row must be a non-push row
// with both a dispatch ID and a Feed item ID; a suppressed or skipped opening
// therefore never releases a recovery. Other follow-ups without the flag (for
// example application-update checks, whose push rows carry _delivery_channel)
// keep the plain delivered gate and must still find their previous row, push
// or not.
func followUpReady(ctx context.Context, tx *sql.Tx, event ProductEvent, previous string, now time.Time) (bool, error) {
	var state, dispatchID, feedID string
	var next time.Time
	var previousRequiresReceipt, previousIsPush bool
	err := tx.QueryRowContext(ctx, `
		SELECT status, next_attempt_at, COALESCE(dispatch_id,''), COALESCE(feed_item_id,''),
			COALESCE(payload_json #>> '{_activity_envelope,require_feed_receipt}','') = 'true',
			COALESCE(payload_json ? '_delivery_channel', false)
		FROM techstack_notification_outbox
		WHERE idempotency_key=$1 AND tenant_id=$2 AND auth0_user_id=$3
	`, previous, event.TenantID, event.Auth0UserID).Scan(&state, &next, &dispatchID, &feedID, &previousRequiresReceipt, &previousIsPush)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	switch state {
	case "delivered":
		requiresReceipt := event.RequireFeedReceipt || previousRequiresReceipt || event.EventKey == "service.recovered"
		if !requiresReceipt {
			return true, nil
		}
		if !previousIsPush && receiptID(dispatchID) && receiptID(feedID) {
			return true, nil
		}
		// Also covers rows accepted before dispatch_status was recorded.
		_, err = tx.ExecContext(ctx, `
			UPDATE techstack_notification_outbox SET status='failed', last_error='previous activity has no Feed receipt', updated_at=$2
			WHERE idempotency_key=$1
		`, event.IdempotencyKey, now)
	case "pending", "retrying":
		_, err = tx.ExecContext(ctx, `
			UPDATE techstack_notification_outbox SET next_attempt_at=GREATEST($2, $3::timestamptz), updated_at=$4
			WHERE idempotency_key=$1
		`, event.IdempotencyKey, next, now.Add(outboxPollInterval), now)
	default:
		_, err = tx.ExecContext(ctx, `
			UPDATE techstack_notification_outbox SET status='failed', last_error='previous activity not delivered', updated_at=$2
			WHERE idempotency_key=$1
		`, event.IdempotencyKey, now)
	}
	return false, err
}

func (o *Outbox) claim(ctx context.Context, now time.Time) (*outboxItem, error) {
	tx, err := tenantcontext.Database(ctx, o.db).BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var item outboxItem
	var payload []byte
	err = tx.QueryRowContext(ctx, `
		SELECT idempotency_key, COALESCE(tenant_id,''), auth0_user_id, topic_slug,
			payload_json::text, attempts
		FROM techstack_notification_outbox
		WHERE status IN ('pending','retrying') AND next_attempt_at <= $1
		ORDER BY next_attempt_at, created_at
		LIMIT 1 FOR UPDATE SKIP LOCKED
	`, now).Scan(&item.IdempotencyKey, &item.TenantID, &item.Auth0UserID, &item.Topic, &payload, &item.Attempts)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payload, &item.Payload); err != nil {
		return nil, err
	}
	if isRollbackNotice(item.ProductEvent) {
		ok, err := o.currentRollback(ctx, tx, item.ProductEvent)
		if err != nil {
			return nil, err
		}
		if !ok {
			if _, err := tx.ExecContext(ctx, `UPDATE techstack_notification_outbox
 SET status='failed',last_error='rollback no longer matches the verified update',updated_at=$2
 WHERE idempotency_key=$1 AND COALESCE(tenant_id,'')=$3 AND auth0_user_id=$4`, item.IdempotencyKey, now, item.TenantID, item.Auth0UserID); err != nil {
				return nil, err
			}
			return nil, tx.Commit()
		}
	}
	if channel, ok := item.Payload[deliveryChannelPayloadKey].(string); ok {
		item.Channel = strings.TrimSpace(channel)
		delete(item.Payload, deliveryChannelPayloadKey)
	}
	if envelope, ok := item.Payload[activityEnvelopePayloadKey].(map[string]any); ok {
		item.EventKey = activityEnvelopeString(envelope, "event_key")
		item.RequireFeedReceipt, _ = envelope["require_feed_receipt"].(bool)
		item.ResolvesDelivery, _ = envelope["resolves_delivery"].(bool)
		item.Actionable, _ = envelope["actionable"].(bool)
		if previous := activityEnvelopeString(envelope, "after_delivery_key"); previous != "" {
			item.AfterDeliveryKey = previous
			ready, err := followUpReady(ctx, tx, item.ProductEvent, previous, now)
			if err != nil {
				return nil, err
			}
			if !ready {
				return nil, tx.Commit()
			}
		}
		item.SourceApp = activityEnvelopeString(envelope, "source_app")
		item.SubjectRef = activityEnvelopeString(envelope, "subject_ref")
		item.DeepLink = activityEnvelopeString(envelope, "deep_link")
		item.GroupKey = activityEnvelopeString(envelope, "group_key")
		item.Priority = activityEnvelopeString(envelope, "priority")
		if actor, ok := envelope["actor"].(map[string]any); ok {
			item.Actor = &EventActor{Subject: activityEnvelopeString(actor, "subject"), DisplayName: activityEnvelopeString(actor, "display_name")}
		}
		item.Message, _ = envelope["message"].(map[string]any)
		if detail, ok := envelope["detail"].(map[string]any); ok {
			item.Detail = detail
		}
		delete(item.Payload, activityEnvelopePayloadKey)
		if item.SourceApp == "homelab" && (item.EventKey == "service.recovered" || item.EventKey == "service.unhealthy") {
			ok, err := currentServiceNotice(ctx, tx, item.ProductEvent, activityEnvelopeString(envelope, "service_target"))
			if err != nil {
				return nil, err
			}
			if !ok {
				_, err = tx.ExecContext(ctx, `UPDATE techstack_notification_outbox SET status='failed',last_error='service observation superseded or access withdrawn',updated_at=$2 WHERE idempotency_key=$1`, item.IdempotencyKey, now)
				if err != nil {
					return nil, err
				}
				return nil, tx.Commit()
			}
		}
	}
	if isObservationNotice(item.ProductEvent) {
		ok, err := o.currentObservation(ctx, tx, item.ProductEvent)
		if err != nil {
			return nil, err
		}
		if !ok {
			_, err = tx.ExecContext(ctx, `UPDATE techstack_notification_outbox
     SET status='failed',last_error='application observation no longer matches the held update',updated_at=$2
     WHERE idempotency_key=$1 AND COALESCE(tenant_id,'')=$3 AND auth0_user_id=$4`, item.IdempotencyKey, now, item.TenantID, item.Auth0UserID)
			if err != nil {
				return nil, err
			}
			return nil, tx.Commit()
		}
	}
	if isCopiesExpiringWarning(item.ProductEvent) {
		ok, reason, err := o.currentCopiesExpiringWarning(ctx, tx, item.ProductEvent, now)
		if err != nil {
			return nil, err
		}
		if !ok {
			lastError := "managed copy advance warning no longer eligible"
			if reason != "" {
				lastError += ": " + reason
			}
			_, err = tx.ExecContext(ctx, `UPDATE techstack_notification_outbox
     SET status='failed',last_error=$2,updated_at=$3
     WHERE idempotency_key=$1 AND COALESCE(tenant_id,'')=$4 AND auth0_user_id=$5`, item.IdempotencyKey, lastError, now, item.TenantID, item.Auth0UserID)
			if err != nil {
				return nil, err
			}
			return nil, tx.Commit()
		}
	}
	if err := tx.QueryRowContext(ctx, `
		UPDATE techstack_notification_outbox SET next_attempt_at=$2, updated_at=$1
		WHERE idempotency_key=$3 RETURNING next_attempt_at
	`, now, now.Add(outboxClaimLease), item.IdempotencyKey).Scan(&item.leaseUntil); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &item, nil
}

func activityEnvelopeString(envelope map[string]any, key string) string {
	value, _ := envelope[key].(string)
	return strings.TrimSpace(value)
}

func retryDelay(attempt int) time.Duration {
	delay := time.Second * time.Duration(1<<min(attempt, 8))
	if delay > 5*time.Minute {
		return 5 * time.Minute
	}
	return delay
}

func truncateError(err error) string {
	message := err.Error()
	if len(message) > 1000 {
		return message[:1000]
	}
	return message
}

// MessageRepairFailed says that automatic repair gave up and the service still
// does not run properly. It is sent only while that is true.
// MessageAutoRepaired says that kombify restarted the service automatically and
// Guard confirmed it is running again. It shares the failure's event key so the
// Feed updates the one entry in place instead of adding a second line.
const (
	MessageRepairFailed = "homelab.service.repair_failed"
	MessageAutoRepaired = "homelab.service.auto_repaired"
)

// Check the recipient again after queue delays. The initial failure is
// historical context for the ordered follow-up. A delayed recovery must
// never overtake a later regression, even after another healthy sample.
func currentServiceNotice(ctx context.Context, tx *sql.Tx, event ProductEvent, target string) (bool, error) {
	if err := tenantcontext.ApplyTenant(ctx, tx, event.TenantID); err != nil {
		return false, err
	}
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
   SELECT 1 FROM services s JOIN servers v ON v.id=s.server_id AND v.tenant_id=s.tenant_id AND v.stack_id=s.stack_id
   JOIN stacks k ON k.id=v.stack_id AND k.tenant_id=v.tenant_id AND k.owner_subject_id=v.owner_subject_id
   JOIN service_state_transitions t ON t.tenant_id=s.tenant_id AND t.service_id=s.id AND t.id=$5
   WHERE s.tenant_id=$1 AND s.id=$2 AND v.id=$3 AND v.owner_subject_id=$4 AND k.deleted_at IS NULL
    AND v.lifecycle_state='active' AND s.management_state='managed'
    AND v.generation::text||':'||v.worker_id=$7
    AND t.dimension='health' AND t.evidence_json->>'source_authority'='guard'
    AND (NOT $8 OR (s.health_state<>'healthy' AND s.desired_state='running'
     AND NOT EXISTS (SELECT 1 FROM service_state_transitions ended
       WHERE ended.tenant_id=s.tenant_id AND ended.service_id=s.id AND ended.id>t.id
         AND ((ended.dimension='health' AND ended.to_state='healthy') OR (ended.dimension='desired' AND ended.to_state='stopped')))))
    AND (($6='service.unhealthy' AND NOT $9 AND t.to_state='unhealthy') OR (($6='service.recovered' OR $9) AND t.to_state='healthy' AND s.health_state='healthy' AND s.observed_state='running' AND s.desired_state='running'
     AND NOT EXISTS (SELECT 1 FROM service_state_transitions later
       WHERE later.tenant_id=s.tenant_id AND later.service_id=s.id AND later.id>t.id
         AND later.dimension IN ('health','management','desired')))))`,
		event.TenantID, event.Payload["service_id"], event.Payload["server_id"], event.Auth0UserID, event.Payload["transition_id"], event.EventKey, target,
		event.Message["id"] == MessageRepairFailed, event.Message["id"] == MessageAutoRepaired).Scan(&current)
	return current, err
}
