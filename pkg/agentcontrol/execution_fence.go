package agentcontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ExecutionFence binds every command sent with a context to one job
// execution: the command is enqueued only while that job is running under
// this owner with an unexpired execution lease (homelab/docs/
// APPLICATION-MOVE-UNWIND.md, section 6). Without a fence in the context the
// Hub and every sender run their existing statements unchanged.
type ExecutionFence struct {
	TenantID string
	JobID    string
	OwnerID  string
}

var (
	// ErrExecutionFenced reports that the job no longer holds its execution;
	// nothing was enqueued.
	ErrExecutionFenced = errors.New("job execution is fenced: the job no longer holds its execution")
	// ErrExecutionFenceUnavailable reports a fenced send through a path that
	// cannot enforce the fence; nothing was enqueued.
	ErrExecutionFenceUnavailable = errors.New("job execution fence cannot be enforced by this command sender")
)

type executionFenceContextKey struct{}

// WithExecutionFence returns a context whose sends are fenced to the job.
func WithExecutionFence(ctx context.Context, fence ExecutionFence) context.Context {
	fence.TenantID = strings.TrimSpace(fence.TenantID)
	fence.JobID = strings.TrimSpace(fence.JobID)
	fence.OwnerID = strings.TrimSpace(fence.OwnerID)
	return context.WithValue(ctx, executionFenceContextKey{}, fence)
}

// ExecutionFenceFromContext returns the fence bound to ctx, if any.
func ExecutionFenceFromContext(ctx context.Context) (ExecutionFence, bool) {
	if ctx == nil {
		return ExecutionFence{}, false
	}
	fence, ok := ctx.Value(executionFenceContextKey{}).(ExecutionFence)
	return fence, ok
}

// FenceChecker decides a fence for a Hub without a durable store. It returns
// nil while the job holds its execution.
type FenceChecker interface {
	CheckExecutionFence(ctx context.Context, fence ExecutionFence) error
}

// FencedSender is a command sender that enforces an ExecutionFence bound to
// the context. A fenced send through any other sender is refused.
type FencedSender interface {
	EnforcesExecutionFence() bool
}

// EnforcesExecutionFence reports that the Hub enforces a context fence: the
// durable path in its enqueue transaction, the memory path through its
// FenceChecker (refusing without one).
func (h *Hub) EnforcesExecutionFence() bool { return h != nil }

// SetExecutionFenceChecker installs the fence decision for the memory path.
func (h *Hub) SetExecutionFenceChecker(checker FenceChecker) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.fenceChecker = checker
	h.mu.Unlock()
}

func fencedError(cause error) error {
	return fmt.Errorf("%w: %w", ErrExecutionFenced, fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, cause))
}

// validateExecutionFence refuses a fence that is incomplete or names another
// tenant than the send. Both paths apply it before deciding the fence; a send
// without a tenant cannot carry a fence.
func validateExecutionFence(fence ExecutionFence, tenantID string) error {
	if fence.TenantID == "" || fence.JobID == "" || fence.OwnerID == "" || fence.TenantID != strings.TrimSpace(tenantID) {
		return fencedError(errors.New("incomplete or foreign execution fence"))
	}
	return nil
}

// checkExecutionFenceInMemory decides the context's fence, if any, on the
// memory path. It fails closed without a checker.
func (h *Hub) checkExecutionFenceInMemory(ctx context.Context, tenantID string) error {
	fence, fenced := ExecutionFenceFromContext(ctx)
	if !fenced {
		return nil
	}
	if err := validateExecutionFence(fence, tenantID); err != nil {
		return err
	}
	h.mu.Lock()
	checker := h.fenceChecker
	h.mu.Unlock()
	if checker == nil {
		return fmt.Errorf("%w: %w", ErrExecutionFenceUnavailable, ErrCommandCancelledBeforeDispatch)
	}
	if err := checker.CheckExecutionFence(ctx, fence); err != nil {
		return fencedError(err)
	}
	return nil
}

// lockExecutionFenceTx holds the job row FOR SHARE inside the enqueue
// transaction. FOR SHARE conflicts with the row lock of a reclaim or any
// other update of the job, so a reclaim that starts after this check waits for
// the enqueue to commit, and a reclaim that committed first leaves no
// matching row.
func lockExecutionFenceTx(ctx context.Context, tx *sql.Tx, tenantID string, fence ExecutionFence) error {
	if err := validateExecutionFence(fence, tenantID); err != nil {
		return err
	}
	var held int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM jobs
		WHERE tenant_id = $1 AND id = $2 AND state = 'running'
			AND execution_owner_id = $3
			AND execution_lease_expires_at > clock_timestamp()
		FOR SHARE
	`, fence.TenantID, fence.JobID, fence.OwnerID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return fencedError(fmt.Errorf("job %s is not running under this execution", fence.JobID))
	}
	return err
}
