package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/logger"
)

// The household worker (cmd/householdworker) projects Cloud household members
// onto the owner's node with two system database logins that this service must
// not hold. It therefore stays its own process with its own, unrelaxed startup
// assertions, but it runs from the same image as the service: a release ships
// it together with the database privileges and the Guard policy it checks
// (platform-jsnuml.17). Before, it was a separately deployed container and
// stopped working unnoticed once a Cloud migration moved past its image.
const (
	householdWorkerRuntimeEnv    = "HOMELAB_PRODUCTION_HOUSEHOLD_RUNTIME_JSON"
	householdWorkerRuntimeSchema = "homelab.production-household-runtime/v1"
	householdWorkerLock          = "homelab/household-worker"
	householdWorkerRetryMin      = time.Minute
	householdWorkerRetryMax      = 15 * time.Minute
	householdWorkerStopWait      = 15 * time.Second
)

// householdWorkerCustody is the only custody the worker process receives.
var householdWorkerCustody = []string{
	"HOMELAB_HOUSEHOLD_CLOUD_DATABASE_URL",
	"HOMELAB_HOUSEHOLD_CLOUD_EXPECTED_DATABASE_IDENTITY",
	"HOMELAB_HOUSEHOLD_WORKER_DATABASE_URL",
	"HOMELAB_EXPECTED_DATABASE_IDENTITY",
	"HOMELAB_HOUSEHOLD_RELAY_ORIGIN",
	"HOMELAB_HOUSEHOLD_RELAY_SIGNING_KEY",
	"HOMELAB_HOUSEHOLD_NOTIFICATIONS_ORIGIN",
	"HOMELAB_HOUSEHOLD_NOTIFICATIONS_SIGNING_KEY",
}

// householdWorkerInherited names what the worker shares with this service: the
// image's signed StackKits and Guard release files, how the published Guard
// policy is refreshed, and the process locale. None of it is service custody.
var householdWorkerInherited = []string{
	"PATH", "HOME", "TMPDIR", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"DEPLOYMENT_MODE", "KOMBIFY_EDITION", "HOMELAB_RELEASE_CHANNEL",
	"HOMELAB_STACKKIT_RELEASE_CACHE", "HOMELAB_STACKKIT_RELEASE_PIN", "HOMELAB_STACKKIT_TARGET_METADATA_DIR",
	"HOMELAB_STACKKIT_COMPATIBILITY_MANIFEST", "HOMELAB_STACKKIT_USE_CASE_CATALOG", "HOMELAB_STACKKIT_SPEC_TEMPLATES",
	"HOMELAB_ARTIFACT_INDEX_PATH", "HOMELAB_ARTIFACT_INDEX_SHA256_FILE",
	"HOMELAB_GUARD_RELEASE_DIR", "HOMELAB_GUARD_RELEASE_TRUSTED_ROOT",
	"HOMELAB_GUARD_RELEASE_SIGNER_ISSUER", "HOMELAB_GUARD_RELEASE_SIGNER_SAN_REGEXP",
	"HOMELAB_GUARD_RELEASE_REFRESH", "HOMELAB_GUARD_RELEASE_REFRESH_INTERVAL", "HOMELAB_GUARD_RELEASE_SOURCE",
}

type householdWorkerProcess struct {
	binary string
	env    []string
	lock   *backgroundlock.Locker
	log    *logger.Logger
}

// bootHouseholdWorkerProcess takes the worker's custody out of this process's
// environment, so no other child process inherits it. It returns nil when the
// deployment carries none, and never runs the worker outside the hosted edition.
func bootHouseholdWorkerProcess(boot *v2Boot, edition config.Edition, log *logger.Logger) *householdWorkerProcess {
	raw := strings.TrimSpace(os.Getenv(householdWorkerRuntimeEnv))
	_ = os.Unsetenv(householdWorkerRuntimeEnv)
	if raw == "" || !edition.IsSaaS() || boot == nil {
		return nil
	}
	env, err := householdWorkerEnvironment(raw, os.Getenv)
	if err != nil {
		log.Error("household_worker_not_started", "error", err)
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		log.Error("household_worker_not_started", "error", err)
		return nil
	}
	return &householdWorkerProcess{
		binary: filepath.Join(filepath.Dir(executable), "householdworker"),
		env:    env, lock: boot.backgroundLock, log: log,
	}
}

// householdWorkerEnvironment builds the worker's complete environment. Errors
// name keys only, never a value.
func householdWorkerEnvironment(raw string, getenv func(string) string) ([]string, error) {
	var custody map[string]string
	if json.Unmarshal([]byte(raw), &custody) != nil || custody["schema"] != householdWorkerRuntimeSchema {
		return nil, errors.New("household worker custody is not " + householdWorkerRuntimeSchema)
	}
	env := []string{
		"HOMELAB_HOUSEHOLD_WORKER_MODE=standalone",
		"HOMELAB_DATABASE_MIGRATION_MODE=verify",
		"HOMELAB_ALLOW_DB_GENESIS=false",
		"GOMEMLIMIT=96MiB",
	}
	for _, name := range householdWorkerCustody {
		value := strings.TrimSpace(custody[name])
		if value == "" {
			return nil, fmt.Errorf("household worker custody lacks %s", name)
		}
		env = append(env, name+"="+value)
	}
	for _, name := range householdWorkerInherited {
		if value := getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	return env, nil
}

// Run keeps one worker alive across the replicas of this service. A refused
// start is reported each time and tried again with a growing pause, because
// what it waits for (a migration, a refreshed policy) arrives by itself.
func (p *householdWorkerProcess) Run(ctx context.Context) {
	pause := householdWorkerRetryMin
	for ctx.Err() == nil {
		started := time.Now()
		ran, err := p.lock.Run(ctx, householdWorkerLock, p.runOnce)
		if err != nil && ctx.Err() == nil {
			p.log.Warn("household_worker_lock_unavailable", "error", err)
		}
		if !ran || time.Since(started) > householdWorkerRetryMax {
			pause = householdWorkerRetryMin
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ran {
			pause = min(pause*2, householdWorkerRetryMax)
		}
	}
}

func (p *householdWorkerProcess) runOnce(ctx context.Context) {
	last := &lastLine{to: os.Stderr}
	cmd := exec.CommandContext(ctx, p.binary) // #nosec G204 -- the worker binary beside this executable in the same image; no argument and a fixed environment
	cmd.Env = p.env
	cmd.Stdout, cmd.Stderr = os.Stdout, last
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = householdWorkerStopWait
	p.log.Info("household_worker_starting")
	err := cmd.Run()
	if ctx.Err() != nil {
		p.log.Info("household_worker_stopped")
		return
	}
	// The worker's own last line names the refused stage, roles and tables.
	p.log.Error("household_worker_exited", "error", err, "reason", last.String())
}

// lastLine passes everything through and keeps the last complete line.
type lastLine struct {
	to      io.Writer
	partial []byte
	line    string
}

const lastLineLimit = 1024

func (w *lastLine) Write(p []byte) (int, error) {
	rest := p
	for {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			break
		}
		w.keep(rest[:end])
		if line := strings.TrimSpace(string(w.partial)); line != "" {
			w.line = line
		}
		w.partial, rest = w.partial[:0], rest[end+1:]
	}
	w.keep(rest)
	return w.to.Write(p)
}

func (w *lastLine) keep(part []byte) {
	if room := lastLineLimit - len(w.partial); room > 0 {
		w.partial = append(w.partial, part[:min(len(part), room)]...)
	}
}

func (w *lastLine) String() string { return w.line }
