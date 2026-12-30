// Package jobs provides async job queue processing for kombifyHomelab.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/pkg/logger"
)

// JobType defines the type of job.
type JobType string

const (
	JobTypeProvision    JobType = "provision"
	JobTypeDeploy       JobType = "deploy"
	JobTypeDestroy      JobType = "destroy"
	JobTypeCommand      JobType = "command"
	JobTypeDriftCheck   JobType = "drift_check"   // F5: Drift detection job
	JobTypeDriftResolve JobType = "drift_resolve" // F5: Drift resolution (re-apply)
	// JobTypeStackKitLifecycle dispatches one closed, typed StackKits command
	// without entering a shell-command, Terramate, or direct OpenTofu path.
	JobTypeStackKitLifecycle JobType = "stackkit_lifecycle"
	// JobTypeReconcileLease decommissions a single managed runtime lease via the
	// provider control plane WITHOUT running the stack's OpenTofu destroy. It is
	// enqueued after a forced decommission of an unreachable runtime so the VM is
	// freed out-of-band and does not keep billing.
	JobTypeReconcileLease JobType = "reconcile_lease"
	// JobTypeBackup runs one managed backup for a stack. It is cost-bearing
	// and storage-bearing, so the entitlement and quota gates resolve before
	// the job is enqueued, never inside the handler after the fact.
	JobTypeBackup JobType = "backup"
	// JobTypeRemoteEnrollment drives the connect-remote SSH enrollment lane for
	// one durable enrollment row created by the pairing mint. The SSH work is
	// delegated to a configured executor; the queue owns durability and retries.
	JobTypeRemoteEnrollment JobType = "remote_enrollment"
)

// NewID returns the single collision-resistant identity shape for queued and
// durable jobs that do not have a deterministic idempotency identity.
func NewID() string {
	return "job-" + uuid.NewString()
}

var ErrExecutionTargetBusy = errors.New("job execution target is busy")

// ErrExecutionNodeMaintenance is a busy target whose node a claimed reboot or
// OS update holds; the job waits like any busy target, with its own reason.
var ErrExecutionNodeMaintenance = fmt.Errorf("%w: node under server maintenance", ErrExecutionTargetBusy)

var ErrExecutionSnapshotFenced = errors.New("job execution snapshot is fenced by durable state")

var ErrExecutionClaimFenced = errors.New("job execution claim is fenced by durable state")

const (
	WaitReasonStackExecution  = "waiting_stack_execution"
	WaitReasonNodeMaintenance = "waiting_node_maintenance"
	WaitReasonRetryBackoff    = "waiting_retry_backoff"
	WaitReasonExecutionClaim  = "waiting_execution_claim"
)

const durableExecutionClaimTimeout = 15 * time.Second

// JobState defines the state of a job.
type JobState string

const (
	JobStatePending   JobState = "pending"
	JobStateWaiting   JobState = "waiting"
	JobStateRunning   JobState = "running"
	JobStateCompleted JobState = "completed"
	JobStateFailed    JobState = "failed"
	JobStateCancelled JobState = "canceled"
)

// WaitingHandoverResult distinguishes a locally claimed wait from absence and
// a terminal source. Only the claimed/absent outcomes can lead to ensuring the
// deterministic replacement job.
type WaitingHandoverResult string

const (
	WaitingHandoverClaimed  WaitingHandoverResult = "claimed"
	WaitingHandoverAbsent   WaitingHandoverResult = "absent"
	WaitingHandoverTerminal WaitingHandoverResult = "terminal"
)

// Job represents an async job.
type Job struct {
	mu           sync.RWMutex           `json:"-"` // H8: Protects all mutable fields
	consentMu    sync.Mutex             `json:"-"` // Serializes consent spend persistence with withdrawal
	ID           string                 `json:"id"`
	Type         JobType                `json:"type"`
	TargetType   string                 `json:"target_type"` // stack, node, service
	TargetID     string                 `json:"target_id"`
	TargetName   string                 `json:"target_name"`
	State        JobState               `json:"state"`
	Priority     int                    `json:"priority"`
	Payload      map[string]interface{} `json:"payload"`
	Result       map[string]interface{} `json:"result,omitempty"`
	Error        string                 `json:"error,omitempty"`
	ErrorDetails string                 `json:"error_details,omitempty"` // Detailed error info for troubleshooting
	Step         string                 `json:"step,omitempty"`          // Current step ID for progress tracking
	Message      string                 `json:"message,omitempty"`       // Human-readable status message
	Progress     int                    `json:"progress"`                // 0-100
	Logs         []LogEntry             `json:"logs,omitempty"`
	Attempts     int                    `json:"attempts"`
	MaxAttempts  int                    `json:"max_attempts"`
	CreatedAt    time.Time              `json:"created_at"`
	StartedAt    *time.Time             `json:"started_at,omitempty"`
	CompletedAt  *time.Time             `json:"completed_at,omitempty"`
	WaitReason   string                 `json:"wait_reason,omitempty"`
	NextResumeAt *time.Time             `json:"next_resume_at,omitempty"`
	// In-process only. Job payload/result stay redacted; managed runtime
	// credentials are resolved again after restart or across process boundaries.
	managedRuntimeTarget  *ManagedRuntimeTarget `json:"-"`
	suppressPersistence   bool                  `json:"-"`
	executionClaimPending bool                  `json:"-"`
	// Interrupted: an earlier process ran a part of this job. Restart is what
	// the job came through until now.
	Interrupted bool        `json:"-"`
	Restart     *JobRestart `json:"-"`
	// Recorded is when the durable row of an interrupted job was created.
	Recorded time.Time `json:"-"`
	// handOver is the state the next process goes on from, once this one stops.
	handOver *JobSnapshot `json:"-"`
	// H5: Per-job cancellation support
	cancelFunc            context.CancelFunc `json:"-"` // Not serialized
	cancellationRequested bool               `json:"-"`
	cancellationReason    string             `json:"-"`
}

// LogEntry represents a job log entry.
type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
}

// JobHandler processes a specific job type.
type JobHandler func(ctx context.Context, job *Job, q *Queue) error

// ExecutionClaim is the immutable durable identity that must be claimed before
// a queue worker may enter a side-effecting handler.
type ExecutionClaim struct {
	JobID      string
	TenantID   string
	JobType    JobType
	TargetType string
	TargetID   string
	StartedAt  time.Time
	// PreviousStartedAt is the last start this copy of the job knows of.
	PreviousStartedAt *time.Time
}

type ExecutionClaimFunc func(context.Context, ExecutionClaim) error

type ExecutionSnapshotSyncFunc func(context.Context, JobSnapshot) error

// Queue manages async job processing.
type Queue struct {
	jobs           map[string]*Job
	jobsMu         sync.RWMutex
	pending        chan *Job
	handlers       map[JobType]JobHandler
	handlersMu     sync.RWMutex // H8: Protects handlers map
	log            *logger.Logger
	running        atomic.Bool // H8: Use atomic for thread-safe access
	workers        int
	wg             sync.WaitGroup
	ctx            context.Context
	cancel         context.CancelFunc
	resumeMu       sync.Mutex
	resumes        map[string]*jobResumeSchedule
	resumesClosed  bool
	claimMu        sync.RWMutex
	claimExecution ExecutionClaimFunc
	admitExecution func(context.Context, JobSnapshot) error
	syncExecution  ExecutionSnapshotSyncFunc
	targetMu       sync.Mutex
	targets        map[string]*jobTargetExecution
	deferMu        sync.Mutex
	defers         map[string]*executionDeferState
	deferObserver  ExecutionDeferObserver
	// maxCompletedJobs limits how many completed/failed jobs are kept in memory
	maxCompletedJobs int
	// completedJobTTL is how long completed jobs are kept before cleanup
	completedJobTTL time.Duration
}

type jobResumeSchedule struct {
	cancel context.CancelFunc
}

type jobTargetExecution struct {
	token chan struct{}
	refs  int
}

// NewQueue creates a new job queue.
func NewQueue(workers int, log *logger.Logger) *Queue {
	return NewQueueContext(context.Background(), workers, log)
}

// NewQueueContext is NewQueue whose job contexts carry base's values, such as
// the hosted system database route. Only Stop cancels the queue.
func NewQueueContext(base context.Context, workers int, log *logger.Logger) *Queue {
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(base))
	q := &Queue{
		jobs:             make(map[string]*Job),
		pending:          make(chan *Job, 1000),
		handlers:         make(map[JobType]JobHandler),
		workers:          workers,
		ctx:              ctx,
		cancel:           cancel,
		resumes:          make(map[string]*jobResumeSchedule),
		targets:          make(map[string]*jobTargetExecution),
		maxCompletedJobs: 1000,           // Keep max 1000 completed jobs
		completedJobTTL:  24 * time.Hour, // Clean up jobs older than 24 hours
	}
	if log != nil {
		q.log = log.WithComponent("jobs")
	} else {
		q.log = logger.Default().WithComponent("jobs")
	}
	return q
}

// SetExecutionClaimer installs the durable compare-and-set required before a
// worker starts a side-effecting handler. It must be configured before Start.
func (q *Queue) SetExecutionClaimer(claimer ExecutionClaimFunc) {
	q.claimMu.Lock()
	q.claimExecution = claimer
	q.claimMu.Unlock()
}

// SetExecutionAdmission installs the check that a job which won its durable
// claim asks before its handler runs. A refusal ends the job like a handler
// error.
func (q *Queue) SetExecutionAdmission(admit func(context.Context, JobSnapshot) error) {
	q.claimMu.Lock()
	q.admitExecution = admit
	q.claimMu.Unlock()
}

// SetExecutionSnapshotSyncer installs the durable acknowledgement required
// before a waiting/retry timer may submit the same job for another execution.
func (q *Queue) SetExecutionSnapshotSyncer(syncer ExecutionSnapshotSyncFunc) {
	q.claimMu.Lock()
	q.syncExecution = syncer
	q.claimMu.Unlock()
}

func (q *Queue) executionClaimer() ExecutionClaimFunc {
	q.claimMu.RLock()
	defer q.claimMu.RUnlock()
	return q.claimExecution
}

func (q *Queue) executionAdmission() func(context.Context, JobSnapshot) error {
	q.claimMu.RLock()
	defer q.claimMu.RUnlock()
	return q.admitExecution
}

func (q *Queue) executionSnapshotSyncer() ExecutionSnapshotSyncFunc {
	q.claimMu.RLock()
	defer q.claimMu.RUnlock()
	return q.syncExecution
}

// RegisterHandler registers a handler for a job type.
// Note: All handlers should be registered before calling Start().
func (q *Queue) RegisterHandler(jobType JobType, handler JobHandler) {
	q.handlersMu.Lock()
	defer q.handlersMu.Unlock()
	q.handlers[jobType] = handler
}

// getHandler safely retrieves a handler for a job type.
func (q *Queue) getHandler(jobType JobType) (JobHandler, bool) {
	q.handlersMu.RLock()
	defer q.handlersMu.RUnlock()
	handler, ok := q.handlers[jobType]
	return handler, ok
}

// HasHandler reports whether a handler is registered for the job type. A boot
// re-enqueue must never submit a durable row the process cannot execute: the
// worker would terminalize it as an unknown job type.
func (q *Queue) HasHandler(jobType JobType) bool {
	if q == nil {
		return false
	}
	_, ok := q.getHandler(jobType)
	return ok
}

// Start starts the job queue workers.
func (q *Queue) Start(ctx context.Context) {
	q.running.Store(true)
	q.log.Info("starting_job_queue", "workers", q.workers)

	for i := 0; i < q.workers; i++ {
		q.wg.Add(1)
		go q.worker(ctx, i)
	}

	// Start cleanup goroutine
	q.wg.Add(1)
	go q.cleanupWorker()
}

// Stop stops the job queue gracefully.
func (q *Queue) Stop() {
	q.log.Info("stopping_job_queue")
	q.running.Store(false)
	q.prepareHandOver()
	q.cancel() // Signal workers and scheduled resumptions to stop.
	q.cancelAllResumes()
	q.cancelJobsForShutdown()
	q.wg.Wait()
	q.log.Info("job_queue_stopped")
}

// ShuttingDown reports whether Stop has begun. Stop cancels the queue context
// before it cancels any job context, so a handler whose context ended can tell
// a shutdown from a user cancellation without racing. It only reads.
func (q *Queue) ShuttingDown() bool {
	return q != nil && q.ctx != nil && q.ctx.Err() != nil
}
