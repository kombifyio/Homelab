package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

const (
	restoreCheckLock     = "backupjobs/restore-checks"
	restoreCheckInterval = 10 * time.Minute

	// A test is due 25 to 28 days after the last one, so homes set up on one day
	// drift apart, and a week is left for retries before a proof counts as
	// overdue (guardposture.Policy.RestoreDrillMaxAge, 35 days).
	restoreCheckMinDays    = 25
	restoreCheckSpreadDays = 4
	// A home that is already overdue when its schedule starts takes one of the
	// next seven nights.
	restoreCheckCatchUpNights = 7

	// Tests start between 03:00 and 05:59 UTC, after the copies (00:00) and the
	// home's own backup (02:00). A home's own slot is in the first two hours; the
	// third is for those that had to wait.
	restoreCheckFirstHour   = 3
	restoreCheckSlotMinutes = 120
	restoreCheckLastHour    = 6
	// restoreCheckNightsOff is how long a test waits for a server that is off in
	// every night before it may start by day.
	restoreCheckNightsOff = 7 * 24 * time.Hour

	// restoreChecksAtOnce bounds the tests of all homes together. Each one holds
	// a job worker for minutes, and people's own changes come first.
	restoreChecksAtOnce = 2
	// restoreCheckLost releases a claim whose job never came to be.
	restoreCheckLost = 30 * time.Minute
	// restoreCheckUnbegun is how long the job of a test may wait to begin. After
	// that nothing would ever start it, because no boot takes it up again, and it
	// would hold the server and one of the places above.
	restoreCheckUnbegun = time.Hour
	// restoreCheckLongest is longer than any test can run: the time limits of its
	// commands (plan with all its repeats, status, setup, the test itself) and the
	// two waits for a disk report add up to about 80 minutes.
	restoreCheckLongest = 3 * time.Hour
)

// restoreCheckPauses are the nights until the next try after the first, second
// and third failed test in a row; the fourth and every later one waits the last.
var restoreCheckPauses = [...]int{1, 2, 4, 7}

func restoreCheckHash(stackID, nodeRef string) uint32 {
	digest := fnv.New32a()
	_, _ = digest.Write([]byte("restore-check\x00" + stackID + "\x00" + nodeRef))
	return digest.Sum32()
}

// restoreCheckNight is the server's first test slot after the given time.
func restoreCheckNight(stackID, nodeRef string, after time.Time) time.Time {
	slot := int(restoreCheckHash(stackID, nodeRef) % restoreCheckSlotMinutes)
	return nightly(restoreCheckFirstHour+slot/60, slot%60).NextDue(after)
}

// nextRestoreCheck is the night of the next test after one that passed.
func nextRestoreCheck(stackID, nodeRef string, passed time.Time) time.Time {
	days := restoreCheckMinDays + int(restoreCheckHash(stackID, nodeRef)/restoreCheckSlotMinutes%restoreCheckSpreadDays)
	return restoreCheckNight(stackID, nodeRef, passed.UTC().Add(time.Duration(days)*24*time.Hour-12*time.Hour))
}

// firstRestoreCheck plans the first repeated test of a server. passed is its
// last proof, zero without one.
func firstRestoreCheck(stackID, nodeRef string, passed, now time.Time) time.Time {
	if !passed.IsZero() {
		if next := nextRestoreCheck(stackID, nodeRef, passed); next.After(now) {
			return next
		}
	}
	nights := int(restoreCheckHash(stackID, nodeRef) / (restoreCheckSlotMinutes * restoreCheckSpreadDays) % restoreCheckCatchUpNights)
	return restoreCheckNight(stackID, nodeRef, now.Add(time.Duration(nights)*24*time.Hour))
}

// restoreCheckRetry is the night of the next try after the failed-th failure in
// a row.
func restoreCheckRetry(stackID, nodeRef string, at time.Time, failed int) time.Time {
	pause := restoreCheckPauses[min(max(failed, 1), len(restoreCheckPauses))-1]
	// Half a day back, so that the night of the failed test itself never counts.
	return restoreCheckNight(stackID, nodeRef, at.Add(time.Duration(pause)*24*time.Hour-12*time.Hour))
}

// restoreCheckTime reports whether a test may start now.
func restoreCheckTime(now time.Time) bool {
	hour := now.UTC().Hour()
	return hour >= restoreCheckFirstHour && hour < restoreCheckLastHour
}

// RestoreCheckNotice is one line for the household about its restore test.
type RestoreCheckNotice struct {
	TenantID, OwnerID, StackID, ServerID, JobID string
	// Passed: the test passed. Otherwise Code is a failure code of
	// jobs.RestoreCheck.
	Passed bool
	Code   string
	// Quiet: the household reads no new line, only an open one is closed.
	Quiet bool
	// ClosesJob is the failed test whose line in the feed this one closes.
	ClosesJob string
}

// RestoreCheckNotifier records a notice in the transaction that settled the test.
type RestoreCheckNotifier func(ctx context.Context, tx *sql.Tx, notice RestoreCheckNotice) error

// RestoreCheckStarter starts the test of exactly the server with this agent, as
// the job with this id. requestedBy is who asked for it, empty for a test of the
// schedule.
type RestoreCheckStarter func(ctx context.Context, tenantID, ownerID, stackID, nodeRef, agentID, jobID, requestedBy string) error

// RestoreCheckerConfig wires the RestoreChecker.
type RestoreCheckerConfig struct {
	Store *Store
	Start RestoreCheckStarter
	// Notify is optional: without it the tests run and the household reads
	// nothing.
	Notify  RestoreCheckNotifier
	Lock    *backgroundlock.Locker
	OnError func(tenantID, stackID string, err error)
}

// RestoreChecker has every home prove again about every four weeks that its
// newest backup can be restored. It runs at night, never beside other work on
// the server, and settles what each test came to.
type RestoreChecker struct {
	cfg RestoreCheckerConfig
	now func() time.Time
}

func NewRestoreChecker(cfg RestoreCheckerConfig) (*RestoreChecker, error) {
	if cfg.Store == nil || cfg.Start == nil {
		return nil, errors.New("backupjobs: the restore test needs the schedule store and a job starter")
	}
	return &RestoreChecker{cfg: cfg, now: func() time.Time { return time.Now().UTC() }}, nil
}

// Run checks on an interval until the context ends.
func (r *RestoreChecker) Run(ctx context.Context) {
	if r == nil {
		return
	}
	ticker := time.NewTicker(restoreCheckInterval)
	defer ticker.Stop()
	for {
		if _, err := r.cfg.Lock.Run(ctx, restoreCheckLock, r.pass); err != nil && ctx.Err() == nil {
			r.report("", "", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pass settles and plans every home first and only then starts what is due (by
// day only for a server that is off every night, see offEveryNight), the
// longest waiting first: the number of tests that still run is known by then.
func (r *RestoreChecker) pass(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, reconcilePassLimit)
	defer cancel()
	now := r.now()
	running := 0
	var due []restoreCheck
	for after := ""; ; {
		tenants, err := r.cfg.Store.tenantsWithHomes(ctx, after, reconcilePage)
		if err != nil {
			// Without the whole picture nothing starts.
			r.report("", "", err)
			return
		}
		for _, tenant := range tenants {
			after = tenant
			if ctx.Err() != nil {
				return
			}
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if !releasechannel.OwnsTenant(tenant) {
				continue
			}
			active, ready, err := r.cfg.Store.planRestoreChecks(ctx, tenant, now, r.cfg.Notify)
			if err != nil {
				r.report(tenant, "", err)
				continue
			}
			running += active
			due = oldestRestoreChecks(append(due, ready...), restoreChecksAtOnce*4)
		}
		if len(tenants) < reconcilePage {
			break
		}
	}
	for _, check := range due {
		if running >= restoreChecksAtOnce || ctx.Err() != nil {
			return
		}
		started, err := r.start(ctx, check, r.now())
		if err != nil {
			r.report(check.tenantID, check.stackID, err)
		}
		if started {
			running++
		}
	}
}

func (r *RestoreChecker) start(ctx context.Context, due restoreCheck, now time.Time) (bool, error) {
	// The claim judges again and names the server; the plan may be minutes old.
	check, claimed, err := r.cfg.Store.claimRestoreCheck(ctx, due, now)
	if err != nil || !claimed {
		return false, err
	}
	if err := r.startClaimed(ctx, check, "", now); err != nil {
		return false, err
	}
	return true, nil
}

// startClaimed starts the job of a test that was claimed.
func (r *RestoreChecker) startClaimed(ctx context.Context, check restoreCheck, requestedBy string, now time.Time) error {
	if err := r.cfg.Start(ctx, check.tenantID, check.ownerID, check.stackID, check.nodeRef, check.agentID, check.jobID, requestedBy); err != nil {
		err = fmt.Errorf("start the restore test: %w", err)
		// Nothing ran. The home keeps its place and waits for the next night.
		return errors.Join(err, r.cfg.Store.releaseRestoreCheck(context.WithoutCancel(ctx), check, now))
	}
	return nil
}

func (r *RestoreChecker) report(tenantID, stackID string, err error) {
	if r.cfg.OnError != nil && !errors.Is(err, context.Canceled) {
		r.cfg.OnError(tenantID, stackID, err)
	}
}
