package notifications

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"log/slog"
	"strings"
	"time"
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
	// AfterDeliveryKey pairs a follow-up with an existing notice for this
	// tenant and recipient. It stays local to the outbox.
	AfterDeliveryKey string
	SourceApp        string
	EventKey         string
	SubjectRef       string
	DeepLink         string
	GroupKey         string
	Priority         string
	// Actor names who the item is from when it is not the producing service
	// itself. Homelab sets it only for a node: subject "node:<stack_id>".
	Actor *EventActor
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

type DispatchResult struct {
	DispatchID string `json:"dispatch_id"`
	FeedItemID string `json:"feed_item_id"`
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
	db     *sql.DB
	client dispatchClient
	logger *slog.Logger
	now    func() time.Time
}

func NewOutbox(db *sql.DB, client dispatchClient, logger *slog.Logger) *Outbox {
	if logger == nil {
		logger = slog.Default()
	}
	return &Outbox{db: db, client: client, logger: logger, now: time.Now}
}

func (o *Outbox) Enqueue(ctx context.Context, event ProductEvent) error {
	if o == nil || o.db == nil {
		return fmt.Errorf("notifications: outbox database not configured")
	}
	return enqueueProductEvent(ctx, o.db, event)
}

// EnqueueTx persists through the same validation and idempotency boundary as
// Enqueue without committing or rolling back the caller-owned transaction.
func (o *Outbox) EnqueueTx(ctx context.Context, tx *sql.Tx, event ProductEvent) error {
	if o == nil || tx == nil {
		return fmt.Errorf("notifications: outbox transaction not configured")
	}
	return enqueueProductEvent(ctx, tx, event)
}

type productEventExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func enqueueProductEvent(ctx context.Context, executor productEventExecutor, event ProductEvent) error {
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
	persistedPayload := make(map[string]any, len(event.Payload)+1)
	for key, value := range event.Payload {
		if key != activityEnvelopePayloadKey {
			persistedPayload[key] = value
		}
	}
	if channel := strings.TrimSpace(event.Channel); channel != "" && channel != "in_app" {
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
			if event.AfterDeliveryKey != "" {
				envelope["after_delivery_key"] = event.AfterDeliveryKey
			}
			if actor := event.Actor; actor != nil && strings.TrimSpace(actor.Subject) != "" {
				envelope["actor"] = map[string]any{
					"subject":      strings.TrimSpace(actor.Subject),
					"display_name": strings.TrimSpace(actor.DisplayName),
				}
			}
			if len(event.Detail) > 0 {
				envelope["detail"] = event.Detail
			}
		}
	}
	payload, err := json.Marshal(persistedPayload)
	if err != nil {
		return fmt.Errorf("notifications: marshal outbox payload: %w", err)
	}
	// Keep the ordinary insert usable by producers with insert-only access.
	const insert = `
		INSERT INTO techstack_notification_outbox (
			idempotency_key, tenant_id, auth0_user_id, topic_slug, payload_json
		) SELECT $1, NULLIF($2, ''), $3, $4, $5::jsonb
	`
	const paired = `
		WHERE EXISTS (
			SELECT 1 FROM techstack_notification_outbox
			WHERE idempotency_key = $6 AND tenant_id = $2 AND auth0_user_id = $3 AND status <> 'failed'
		)
	`
	query := insert
	args := []any{event.IdempotencyKey, event.TenantID, event.Auth0UserID, string(event.Topic), payload}
	if event.AfterDeliveryKey != "" {
		query += paired
		args = append(args, event.AfterDeliveryKey)
	}
	_, err = executor.ExecContext(ctx, query+" ON CONFLICT (idempotency_key) DO NOTHING", args...)
	return err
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
	Attempts int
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
	result, dispatchErr := o.client.DispatchProduct(ctx, item.ProductEvent)
	if dispatchErr == nil {
		_, err = o.db.ExecContext(ctx, `
			UPDATE techstack_notification_outbox
			SET status='delivered', dispatch_id=$2, feed_item_id=$3,
				delivered_at=$4, last_error=NULL, updated_at=$4
			WHERE idempotency_key=$1
		`, item.IdempotencyKey, result.DispatchID, result.FeedItemID, now)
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
	_, err = o.db.ExecContext(ctx, `
		UPDATE techstack_notification_outbox
		SET status=$2, attempts=$3, next_attempt_at=$4, last_error=$5, updated_at=$6
		WHERE idempotency_key=$1
	`, item.IdempotencyKey, status, item.Attempts, next, truncateError(dispatchErr), now)
	return false, err
}

// A leased or retrying first notice can be overtaken by a second worker.
// Wait without spending delivery attempts, and suppress orphaned recoveries.
func followUpReady(ctx context.Context, tx *sql.Tx, event ProductEvent, previous string, now time.Time) (bool, error) {
	var state string
	var next time.Time
	err := tx.QueryRowContext(ctx, `
		SELECT status, next_attempt_at FROM techstack_notification_outbox
		WHERE idempotency_key=$1 AND tenant_id=$2 AND auth0_user_id=$3
	`, previous, event.TenantID, event.Auth0UserID).Scan(&state, &next)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	switch state {
	case "delivered":
		return true, nil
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
	tx, err := o.db.BeginTx(ctx, nil)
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
	if channel, ok := item.Payload[deliveryChannelPayloadKey].(string); ok {
		item.Channel = strings.TrimSpace(channel)
		delete(item.Payload, deliveryChannelPayloadKey)
	}
	if envelope, ok := item.Payload[activityEnvelopePayloadKey].(map[string]any); ok {
		if previous := activityEnvelopeString(envelope, "after_delivery_key"); previous != "" {
			ready, err := followUpReady(ctx, tx, item.ProductEvent, previous, now)
			if err != nil {
				return nil, err
			}
			if !ready {
				return nil, tx.Commit()
			}
		}
		item.SourceApp = activityEnvelopeString(envelope, "source_app")
		item.EventKey = activityEnvelopeString(envelope, "event_key")
		item.SubjectRef = activityEnvelopeString(envelope, "subject_ref")
		item.DeepLink = activityEnvelopeString(envelope, "deep_link")
		item.GroupKey = activityEnvelopeString(envelope, "group_key")
		item.Priority = activityEnvelopeString(envelope, "priority")
		if actor, ok := envelope["actor"].(map[string]any); ok {
			item.Actor = &EventActor{Subject: activityEnvelopeString(actor, "subject"), DisplayName: activityEnvelopeString(actor, "display_name")}
		}
		if detail, ok := envelope["detail"].(map[string]any); ok {
			item.Detail = detail
		}
		delete(item.Payload, activityEnvelopePayloadKey)
		if item.Topic == "application.update" && strings.HasPrefix(item.EventKey, "application.update.observed_") {
			ok, err := currentObservation(ctx, tx, item.ProductEvent, activityEnvelopeString(envelope, "after_delivery_key"))
			if err != nil {
				return nil, err
			}
			if !ok {
				_, err = tx.ExecContext(ctx, `UPDATE techstack_notification_outbox
     SET status='failed',last_error='application observation no longer matches the held update',updated_at=$2
     WHERE idempotency_key=$1`, item.IdempotencyKey, now)
				if err != nil {
					return nil, err
				}
				return nil, tx.Commit()
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE techstack_notification_outbox SET next_attempt_at=$2, updated_at=$1
		WHERE idempotency_key=$3
	`, now, now.Add(outboxClaimLease), item.IdempotencyKey); err != nil {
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
