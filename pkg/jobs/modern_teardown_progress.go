package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// modernTeardownServerIDs are the servers a Modern destroy may confirm gone
// beside those holding port claims.
func modernTeardownServerIDs(job *Job) map[string]struct{} {
	authority, ok, err := boundModernTeardownAuthority(job)
	if err != nil || !ok {
		return nil
	}
	ids := map[string]struct{}{}
	for _, node := range []ModernTeardownNode{authority.Home, authority.Cloud} {
		if node.Bound() {
			ids[node.ServerID] = struct{}{}
		}
	}
	return ids
}

// ModernTeardownServer is what happened on one server. Access is Home's
// revocation of the Cloud member; Link is the server's half of the link;
// Workloads are the stack's applications on it.
type ModernTeardownServer struct {
	Role      string `json:"role"`
	ServerID  string `json:"server_id,omitempty"`
	Access    string `json:"access,omitempty"`
	Link      string `json:"link"`
	Workloads string `json:"workloads"`
	Reason    string `json:"reason,omitempty"`
}

// ModernTeardownProgress is the destroy job's per-server record. Authority
// is the digest of the admission it was built for; Removed remembers every
// step ("home.access", "cloud.link", ...) an attempt of this job removed, so a
// later attempt that finds nothing there still reports it removed.
type ModernTeardownProgress struct {
	Version   string                 `json:"version"`
	Authority string                 `json:"authority,omitempty"`
	Removed   []string               `json:"removed,omitempty"`
	Servers   []ModernTeardownServer `json:"servers"`
}

// modernAuthorityDigest identifies an admission's authority.
func modernAuthorityDigest(authority ModernTeardownAuthority) string {
	data, err := json.Marshal(authority)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// settleRemembered reports a step an earlier attempt removed as removed when
// this attempt has nothing left to remove there.
func (progress *ModernTeardownProgress) settleRemembered() {
	for index := range progress.Servers {
		row := &progress.Servers[index]
		for name, field := range map[string]*string{"access": &row.Access, "link": &row.Link, "workloads": &row.Workloads} {
			if *field == ModernTeardownNone && slices.Contains(progress.Removed, row.Role+"."+name) {
				*field = ModernTeardownRemoved
			}
		}
	}
}

// modernRecordReached reports a rollout record that began or completed the
// phase or a later one.
func modernRecordReached(record *ModernRolloutCheckpoint, phase string) bool {
	order := []string{modernPhaseHome, modernPhaseMember, modernPhaseRenewal, modernPhaseLink,
		modernPhaseCloudPlan, modernPhaseHomeApply, modernPhaseCloudApply, modernPhaseVerify}
	target := slices.Index(order, phase)
	reached := func(name string) bool {
		index := slices.Index(order, name)
		return index >= 0 && index >= target
	}
	if reached(record.Current) {
		return true
	}
	for _, name := range record.Completed {
		if reached(name) {
			return true
		}
	}
	return false
}

// ModernRolloutServers are the servers the newest Modern rollout record of
// the history names for Home and the Cloud.
func ModernRolloutServers(history []controlplane.Job) (home, cloud string) {
	var newest *controlplane.Job
	var record *ModernRolloutCheckpoint
	for index := range history {
		job := &history[index]
		if job.Type != string(JobTypeDeploy) {
			continue
		}
		candidate := modernCheckpointFromValue(job.Result[ModernRolloutField])
		if candidate == nil {
			continue
		}
		if newest == nil || historyJobTime(job).After(historyJobTime(newest)) ||
			(historyJobTime(job).Equal(historyJobTime(newest)) && job.ID > newest.ID) {
			newest, record = job, candidate
		}
	}
	if record == nil {
		return "", ""
	}
	return strings.TrimSpace(record.HomeServerID), strings.TrimSpace(record.CloudServerID)
}

// modernTeardown runs one destroy job's Modern phase.
type modernTeardown struct {
	ctx       context.Context
	cfg       *ProvisionConfig
	job       *Job
	q         *Queue
	authority ModernTeardownAuthority
	release   stackkitrelease.Release
	progress  ModernTeardownProgress
}

func (t *modernTeardown) home() *ModernTeardownServer  { return &t.progress.Servers[0] }
func (t *modernTeardown) cloud() *ModernTeardownServer { return &t.progress.Servers[1] }

// save writes the record into the job result and to the job store, so the
// deletion screen shows it and a crash keeps what was done.
func (t *modernTeardown) save() error {
	t.progress.settleRemembered()
	progress := t.progress
	progress.Servers = append([]ModernTeardownServer(nil), t.progress.Servers...)
	t.job.mutateResult(func(result map[string]interface{}) { result[ModernTeardownResultField] = progress })
	if t.q == nil {
		return nil
	}
	syncer := t.q.executionSnapshotSyncer()
	if syncer == nil {
		return nil
	}
	return syncer(t.ctx, t.job.Snapshot())
}

// modernTeardownError ends a Modern deletion with the reason of one server.
type modernTeardownError struct {
	Role, Reason string
	Retryable    bool
	Err          error
}

func (e *modernTeardownError) Error() string {
	if e.Role == "both" {
		return fmt.Sprintf("%s: %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("%s: the %s server: %v", e.Reason, e.Role, e.Err)
}
func (e *modernTeardownError) Unwrap() error { return e.Err }

// modernTeardownRowPending reports a server with a step still to run.
func modernTeardownRowPending(row ModernTeardownServer) bool {
	return row.Access == ModernTeardownPending || row.Link == ModernTeardownPending || row.Workloads == ModernTeardownPending
}

// fail records the failed row and returns the error.
func (t *modernTeardown) fail(row *ModernTeardownServer, err error) error {
	reason := stackkitcommand.LinkReasonStepFailed
	var teardownErr *modernTeardownError
	if errors.As(err, &teardownErr) {
		reason = teardownErr.Reason
	}
	for _, field := range []*string{&row.Access, &row.Link, &row.Workloads} {
		if *field == ModernTeardownPending {
			*field = ModernTeardownFailed
			break
		}
	}
	row.Reason = reason
	if saveErr := t.save(); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	return err
}

// recordModernHomeWorkloads records how the local teardown ended for Home's
// workloads, when the destroy job is a Modern one.
func recordModernHomeWorkloads(ctx context.Context, job *Job, q *Queue, state, reason string) error {
	authority, ok, err := boundModernTeardownAuthority(job)
	if err != nil || !ok {
		return err
	}
	t := &modernTeardown{ctx: ctx, job: job, q: q, authority: authority, progress: currentModernTeardownProgress(job, authority)}
	home := t.home()
	if home.Workloads != ModernTeardownPending && home.Workloads != ModernTeardownFailed {
		return nil
	}
	home.Workloads, home.Reason = state, reason
	return t.save()
}
