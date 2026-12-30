package agentcontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/encoding/protojson"
)

// ErrHostChangedSinceObservation refuses a command that was bound to an
// observation (WithUnchangedSince) after another command changed the host.
var ErrHostChangedSinceObservation = errors.New("another change reached the node since its plan was checked")

// ErrObservationUnavailable refuses a reading since an observation that is not
// a completed command of this host, or that is older than settled commands are
// kept: a later change could be gone from the queue already.
var ErrObservationUnavailable = errors.New("the observation does not show every later command of the node")

// HostObservation is a completed command after which a host is read.
type HostObservation struct {
	CommandID string
	// Ignore names later commands that do not count as a change although they
	// can change the host. Nil ignores none.
	Ignore func(*agentpb.StackKitCommand) bool
}

type unchangedSinceKey struct{}

// WithUnchangedSince binds a durable send to a completed command: the command is
// queued only while nothing that can change the host was queued, ran or settled
// since that observation was handed out. The check and the insert are one
// decision under the worker's dispatch lock.
func WithUnchangedSince(ctx context.Context, observation HostObservation) context.Context {
	return context.WithValue(ctx, unchangedSinceKey{}, observation)
}

type authorityDeadlineKey struct{}

// WithAuthorityDeadline ends the authority of every command sent under ctx at
// ctx's deadline: neither its queue row nor the binding the Guard checks lasts
// longer, also after a restart of this process. A send without a deadline, or
// past it, is refused.
func WithAuthorityDeadline(ctx context.Context) context.Context {
	return context.WithValue(ctx, authorityDeadlineKey{}, true)
}

// authorityDeadline is the end WithAuthorityDeadline set, or nil without one.
func authorityDeadline(ctx context.Context) (*time.Time, error) {
	if bound, _ := ctx.Value(authorityDeadlineKey{}).(bool); !bound {
		return nil, nil
	}
	deadline, ok := ctx.Deadline()
	if !ok || !time.Now().Before(deadline) {
		return nil, fmt.Errorf("%w: the approval this command starts from has ended", ErrCommandCancelledBeforeDispatch)
	}
	return &deadline, nil
}

// HostActivity is what the command queue of one agent holds for its host.
type HostActivity struct {
	// Pending is true while a command waits for the host or runs on it.
	Pending bool
	// Changing is true when a command that can change the host waits, runs or
	// has settled since the observation.
	Changing bool
}

// HostActivitySinceForTenant reads the queue of the agent since the completed
// command of the observation; without one it reads only what is pending now. A
// change nobody sent through this queue is not visible here.
//
// A command that only reads and whose answer never came is over when its
// authority ends. A mutating one without a settled outcome holds the host, as
// the hand-out does.
func (h *Hub) HostActivitySinceForTenant(ctx context.Context, tenantID, agentID string, observation HostObservation) (HostActivity, error) {
	if h == nil || h.db == nil {
		return HostActivity{}, fmt.Errorf("host activity requires the durable tenant Hub")
	}
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return HostActivity{}, err
	}
	defer tx.Rollback()
	return hostActivitySinceTx(ctx, tx, tenantID, agentID, observation)
}

func hostActivitySinceTx(ctx context.Context, tx *sql.Tx, tenantID, agentID string, observation HostObservation) (HostActivity, error) {
	var activity HostActivity
	var observed sql.NullTime
	if observation.CommandID != "" {
		// A later command expires after this one was handed out, so the clean-up
		// of settled commands keeps it at least as long as this looks back.
		err := tx.QueryRowContext(ctx, `
			SELECT dispatched_at FROM typed_agent_commands
			WHERE tenant_id = $1 AND agent_id = $2 AND command_id = $3 AND state = 'completed'
			  AND dispatched_at > clock_timestamp() - make_interval(secs => $4)
		`, tenantID, agentID, observation.CommandID, guardcompat.SettledCommandRetention.Seconds()).Scan(&observed)
		if errors.Is(err, sql.ErrNoRows) {
			return activity, ErrObservationUnavailable
		}
		if err != nil {
			return activity, fmt.Errorf("read the observation: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT command_json, state IN ('queued', 'dispatched', 'outcome_unknown') FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_id <> $3 AND command_family = 'stackkit'
		  AND ((state = 'queued' AND expires_at > clock_timestamp())
		    OR (state IN ('dispatched', 'outcome_unknown') AND (mutating OR authority_expires_at > clock_timestamp()))
		    OR (state IN ('completed', 'failed') AND dispatched_at IS NOT NULL AND completed_at >= $4))
	`, tenantID, agentID, observation.CommandID, observed)
	if err != nil {
		return activity, err
	}
	defer rows.Close()
	for rows.Next() {
		var payload []byte
		var pending bool
		if err := rows.Scan(&payload, &pending); err != nil {
			return activity, err
		}
		command := &agentpb.StackKitCommand{}
		if err := protojson.Unmarshal(payload, command); err != nil {
			return activity, fmt.Errorf("decode a typed command of this host: %w", err)
		}
		activity.Pending = activity.Pending || pending
		ignored := observation.Ignore != nil && observation.Ignore(command)
		activity.Changing = activity.Changing || !ignored && stackkitcommand.IsMutatingCommand(command)
	}
	return activity, rows.Err()
}
