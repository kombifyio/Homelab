package jobs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

func (q *Queue) scheduleResume(parent context.Context, job *Job, delay time.Duration) *jobResumeSchedule {
	resumeCtx, cancel := context.WithCancel(q.ctx)
	schedule := &jobResumeSchedule{cancel: cancel}

	q.resumeMu.Lock()
	if q.resumes == nil {
		q.resumes = make(map[string]*jobResumeSchedule)
	}
	if q.resumesClosed {
		q.resumeMu.Unlock()
		cancel()
		return nil
	}
	if existing := q.resumes[job.ID]; existing != nil {
		existing.cancel()
	}
	q.resumes[job.ID] = schedule
	q.wg.Add(1)
	q.resumeMu.Unlock()

	go func() {
		defer q.wg.Done()
		defer q.clearResume(job.ID, schedule)

		if !q.persistWaitingBeforeResume(resumeCtx, parent, job) {
			return
		}
		remaining := delay
		if snapshot := job.Snapshot(); snapshot.NextResumeAt != nil {
			remaining = time.Until(*snapshot.NextResumeAt)
			if remaining < 0 {
				remaining = 0
			}
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()

		select {
		case <-resumeCtx.Done():
			return
		case <-parent.Done():
			return
		case <-timer.C:
		}

		job.mu.RLock()
		waiting := job.State == JobStateWaiting
		reason := job.WaitReason
		job.mu.RUnlock()
		if !waiting {
			return
		}

		select {
		case q.pending <- job:
			q.log.Info("job_resume_scheduled", "id", job.ID, "reason", reason)
		case <-resumeCtx.Done():
		case <-parent.Done():
		}
	}()
	return schedule
}

func (q *Queue) persistWaitingBeforeResume(resumeCtx, parent context.Context, job *Job) bool {
	syncer := q.executionSnapshotSyncer()
	initial := job.Snapshot()
	if syncer == nil || firstJobString(initial.Payload, initial.Result, "tenant_id") == "" {
		return true
	}
	for attempt := 1; ; attempt++ {
		snapshot := job.Snapshot()
		if snapshot.State != JobStateWaiting || snapshot.PersistenceSuppressed {
			return false
		}
		err := syncer(resumeCtx, snapshot)
		if err == nil {
			return true
		}
		if errors.Is(err, ErrExecutionSnapshotFenced) {
			current := job.Snapshot()
			if executionSnapshotFenceChanged(snapshot, current) {
				continue
			}
			job.mu.Lock()
			if executionSnapshotMatchesJobLocked(snapshot, job) {
				job.suppressPersistence = true
			}
			job.mu.Unlock()
			q.log.Warn("job_resume_fenced_by_durable_state", "id", snapshot.ID, "reason", snapshot.WaitReason)
			return false
		}
		if attempt == 1 || attempt%10 == 0 {
			q.log.Warn("job_resume_waiting_for_durable_ack", "id", snapshot.ID, "reason", snapshot.WaitReason, "attempt", attempt, "error", err)
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-resumeCtx.Done():
			timer.Stop()
			return false
		case <-parent.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func executionSnapshotMatchesJobLocked(snapshot JobSnapshot, job *Job) bool {
	if snapshot.Type != job.Type || snapshot.State != job.State {
		return false
	}
	if snapshot.StartedAt == nil || job.StartedAt == nil {
		return snapshot.StartedAt == nil && job.StartedAt == nil
	}
	return snapshot.StartedAt.Equal(*job.StartedAt)
}

func executionSnapshotFenceChanged(left, right JobSnapshot) bool {
	if left.Type != right.Type || left.State != right.State {
		return true
	}
	if left.StartedAt == nil || right.StartedAt == nil {
		return left.StartedAt != nil || right.StartedAt != nil
	}
	return !left.StartedAt.Equal(*right.StartedAt)
}

func (q *Queue) clearResume(jobID string, schedule *jobResumeSchedule) {
	q.resumeMu.Lock()
	defer q.resumeMu.Unlock()
	if q.resumes[jobID] == schedule {
		delete(q.resumes, jobID)
	}
}

func (q *Queue) cancelResume(jobID string) {
	q.resumeMu.Lock()
	defer q.resumeMu.Unlock()
	if schedule := q.resumes[jobID]; schedule != nil {
		schedule.cancel()
		delete(q.resumes, jobID)
	}
}

func (q *Queue) cancelResumeSchedule(jobID string, schedule *jobResumeSchedule) {
	q.resumeMu.Lock()
	defer q.resumeMu.Unlock()
	if q.resumes[jobID] == schedule {
		schedule.cancel()
		delete(q.resumes, jobID)
	}
}

func (q *Queue) cancelAllResumes() {
	q.resumeMu.Lock()
	defer q.resumeMu.Unlock()
	q.resumesClosed = true
	for jobID, schedule := range q.resumes {
		schedule.cancel()
		delete(q.resumes, jobID)
	}
}

func (q *Queue) acquireTargetExecution(ctx context.Context, job *Job) (func(), bool) {
	key := strings.TrimSpace(job.TargetType) + "\x00" + strings.TrimSpace(job.TargetID)
	if strings.Trim(key, "\x00") == "" {
		return func() {}, true
	}

	q.targetMu.Lock()
	entry := q.targets[key]
	if entry == nil {
		entry = &jobTargetExecution{token: make(chan struct{}, 1)}
		entry.token <- struct{}{}
		q.targets[key] = entry
	}
	entry.refs++
	q.targetMu.Unlock()

	select {
	case <-entry.token:
		var once sync.Once
		return func() {
			once.Do(func() {
				entry.token <- struct{}{}
				q.releaseTargetExecutionRef(key, entry)
			})
		}, true
	case <-ctx.Done():
		q.releaseTargetExecutionRef(key, entry)
		return nil, false
	case <-q.ctx.Done():
		q.releaseTargetExecutionRef(key, entry)
		return nil, false
	}
}

func (q *Queue) releaseTargetExecutionRef(key string, entry *jobTargetExecution) {
	q.targetMu.Lock()
	defer q.targetMu.Unlock()
	entry.refs--
	if entry.refs == 0 && q.targets[key] == entry {
		delete(q.targets, key)
	}
}

func firstJobString(primary, secondary map[string]interface{}, key string) string {
	for _, values := range []map[string]interface{}{primary, secondary} {
		if values == nil {
			continue
		}
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
