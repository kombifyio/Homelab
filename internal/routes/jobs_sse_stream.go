package routes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// jobStreamWriteBudget bounds the write deadline extension for one SSE
// progress stream; the handler closes the stream after jobStreamMaxDuration
// regardless.
const jobStreamWriteBudget = 2 * time.Minute

// jobStreamMaxDuration is the longest one SSE progress stream lives. A managed
// single-node rollout runs about 22 minutes in the worst case (bootstrap plus
// the typed sequence: a shared pre-apply deadline, the origin certificate and
// the 12-minute apply), so the stream outlives it and the page is not pushed
// onto its polling fallback mid-rollout. A longer job (a Modern rollout) still
// ends with the documented "timeout" event, which the client answers by
// polling.
const jobStreamMaxDuration = 25 * time.Minute

// jobStreamKeepaliveInterval is the idle-cadence for SSE keepalive comments.
const jobStreamKeepaliveInterval = 25 * time.Second

func streamJobFromStore(e *httpx.Event, stores JobRouteStores, tenantID, jobID, ownerID string) error {
	// The event stream lives up to its own jobStreamMaxDuration budget, well
	// past the server-wide write timeout, so every write extends the deadline
	// first.
	_ = httpx.ExtendWriteDeadline(e.Response, jobStreamWriteBudget)
	job, err := findJobAndAuthorizeFromStore(e, stores, tenantID, jobID, ownerID)
	if err != nil {
		return err
	}

	flusher, ok := e.Response.(http.Flusher)
	if !ok {
		return httpx.NewInternalServerError("SSE not supported", nil)
	}

	e.Response.Header().Set("Content-Type", "text/event-stream")
	e.Response.Header().Set("Cache-Control", "no-cache")
	e.Response.Header().Set("Connection", "keep-alive")
	e.Response.WriteHeader(http.StatusOK)

	stream := &jobProgressStream{
		e: e, stores: stores, tenantID: tenantID, jobID: jobID, ownerID: ownerID,
		flusher: flusher, sent: jobProgressFromStore(*job),
	}
	if !stream.send("progress", stream.sent) {
		return nil
	}
	if isTerminalState(stream.sent.State) {
		stream.sendLast("done", stream.sent)
		return nil
	}
	stream.follow()
	return nil
}

// jobProgressStream is one open SSE progress stream of an authorized job.
type jobProgressStream struct {
	e        *httpx.Event
	stores   JobRouteStores
	tenantID string
	jobID    string
	ownerID  string
	flusher  http.Flusher
	// sent is the progress the client has last been told.
	sent          JobProgress
	lastKeepalive time.Time
}

// send writes and flushes one event. It reports false when the write failed,
// which ends the stream.
func (s *jobProgressStream) send(event string, data any) bool {
	if err := sendSSEEvent(s.e.Response, event, data); err != nil {
		return false
	}
	s.flusher.Flush()
	return true
}

// sendLast writes the event that closes the stream; nothing can act on a failed
// write any more.
func (s *jobProgressStream) sendLast(event string, data any) {
	_ = sendSSEEvent(s.e.Response, event, data)
	s.flusher.Flush()
}

// follow reports changes until the job ends, access is lost, the client or the
// server leaves or the stream reaches its maximum duration.
func (s *jobProgressStream) follow() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	timeout := time.After(jobStreamMaxDuration)
	s.lastKeepalive = time.Now()

	for {
		select {
		case <-s.e.Request.Context().Done():
			return
		case <-httpx.Draining(s.e.Request.Context()):
			return
		case <-timeout:
			s.sendLast("timeout", map[string]string{
				routeMessageField: fmt.Sprintf("Connection timeout after %d minutes", int(jobStreamMaxDuration/time.Minute)),
			})
			return
		case <-ticker.C:
			// The server-wide write timeout is far shorter than this stream's
			// budget; keep the deadline ahead of every write so a slow-
			// changing job does not silently lose its stream.
			_ = httpx.ExtendWriteDeadline(s.e.Response, jobStreamWriteBudget)
			if !s.keepalive() || !s.refresh() {
				return
			}
		}
	}
}

// keepalive writes a periodic comment that keeps intermediaries from closing an
// idle stream between real progress events.
func (s *jobProgressStream) keepalive() bool {
	if time.Since(s.lastKeepalive) < jobStreamKeepaliveInterval {
		return true
	}
	if _, err := s.e.Response.Write([]byte(": keepalive\n\n")); err != nil {
		return false
	}
	s.flusher.Flush()
	s.lastKeepalive = time.Now()
	return true
}

// refresh reads and authorizes the job again and sends what changed. It reports
// false when the stream is over.
func (s *jobProgressStream) refresh() bool {
	job, err := findJobAndAuthorizeFromStore(s.e, s.stores, s.tenantID, s.jobID, s.ownerID)
	if err != nil {
		s.sendLast("error", map[string]string{
			routeMessageField: "Unauthorized or job not found",
		})
		return false
	}
	current := jobProgressFromStore(*job)
	if jobProgressChanged(s.sent, current) {
		s.sent = current
		if !s.send("progress", current) {
			return false
		}
	}
	if isTerminalState(current.State) {
		s.sendLast("done", current)
		return false
	}
	return true
}

func jobProgressFromStore(job controlplane.Job) JobProgress {
	state, waitReason, nextResumeAt := apiJobWaitProjection(job.State, job.Result)
	resumeAvailableAt, resumeAvailable := apiJobResumeAvailability(waitReason, nextResumeAt, time.Now().UTC())
	return JobProgress{
		ID:                job.ID,
		State:             state,
		WaitReason:        waitReason,
		NextResumeAt:      nextResumeAt,
		ResumeAvailableAt: resumeAvailableAt,
		ResumeAvailable:   resumeAvailable,
		Progress:          job.Progress,
		Step:              job.Step,
		CurrentStep:       job.Step,
		Message:           secrets.Redact(job.Message),
		Error:             secrets.Redact(job.Error),
		ErrorDetails:      secrets.Redact(job.ErrorDetails),
		SupersededByJobID: jobs.SupersededByJobID(job.ID, job.Result),
	}
}

func jobProgressChanged(previous, current JobProgress) bool {
	return current.Progress != previous.Progress ||
		current.State != previous.State ||
		current.WaitReason != previous.WaitReason ||
		current.NextResumeAt != previous.NextResumeAt ||
		current.ResumeAvailableAt != previous.ResumeAvailableAt ||
		current.ResumeAvailable != previous.ResumeAvailable ||
		current.Step != previous.Step ||
		current.CurrentStep != previous.CurrentStep ||
		current.Message != previous.Message ||
		current.Error != previous.Error ||
		current.ErrorDetails != previous.ErrorDetails ||
		current.SupersededByJobID != previous.SupersededByJobID
}

// sendSSEEvent sends a single SSE event.
func sendSSEEvent(w http.ResponseWriter, event string, data interface{}) error {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, jsonData)
	return err
}

// isTerminalState checks if a job state is terminal (completed, failed, canceled).
func isTerminalState(state string) bool {
	return state == string(jobs.JobStateCompleted) || state == string(jobs.JobStateFailed) || state == string(jobs.JobStateCancelled)
}
