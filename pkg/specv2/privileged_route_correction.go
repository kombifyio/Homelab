package specv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// Whether the pinned StackKits release replaces a refused stored StackSpec
// with a prepared candidate.
const (
	// CorrectionReady: the release admitted this exact replacement.
	CorrectionReady = "ready"
	// CorrectionNotSupported: the release refuses the replacement, for example
	// because the stored StackSpec holds more retired settings than the
	// privileged route.
	CorrectionNotSupported = "not_supported"
	// CorrectionNotApplied: Homelab holds no applied StackSpec of this stack
	// that the replacement could replace.
	CorrectionNotApplied = "not_applied"
	// CorrectionOnServer: this control plane cannot confirm the choice; the
	// owner makes it on the server itself with the StackKits CLI.
	CorrectionOnServer = "on_server"
	// CorrectionUnverified: the release could not be asked. Nobody can submit
	// the replacement until it answered.
	CorrectionUnverified = "unverified"
)

const (
	retiredLANStepDownField = "lanStepDown"

	// correctionTimeout bounds one preparation: it runs while the owner waits
	// for the server page, so it is far shorter than a CLI call's own limit.
	correctionTimeout = 30 * time.Second
	// maxCorrectionCacheEntries bounds the prepared corrections kept per
	// process. Only a stack whose stored StackSpec is refused ever adds one.
	maxCorrectionCacheEntries = 64
)

// StackSpecFieldChange is one setting a correction changes. A missing Stored
// value means the setting is new, a missing Proposed value that it is dropped.
type StackSpecFieldChange struct {
	Field    string `json:"field"`
	Stored   any    `json:"stored,omitempty"`
	Proposed any    `json:"proposed,omitempty"`
}

// PrivilegedRouteCorrector prepares the owner's decision with candidates the
// pinned StackKits release accepts, and reports whether it also accepts them
// in place of the stored StackSpec.
type PrivilegedRouteCorrector interface {
	CorrectPrivilegedRoutes(ctx context.Context, committed map[string]any) *PrivilegedRouteDecision
}

// WithoutAppliedStackSpec returns the decision for a stack without an applied
// StackSpec on record: its confirmed choices become not_applied while
// not_supported and unverified remain explicit.
func (d *PrivilegedRouteDecision) WithoutAppliedStackSpec() *PrivilegedRouteDecision {
	return d.withCorrection(CorrectionNotApplied, func(option PrivilegedRouteOption) bool {
		return option.Correction == "" || option.Correction == CorrectionReady
	})
}

// WithoutRemoteReach returns the decision for a control plane that cannot
// verify a second factor: keeping administration reachable from outside is
// decided on the server itself.
func (d *PrivilegedRouteDecision) WithoutRemoteReach() *PrivilegedRouteDecision {
	return d.withCorrection(CorrectionOnServer, func(option PrivilegedRouteOption) bool { return option.Choice == PrivilegedRouteKeepRemote })
}

func (d *PrivilegedRouteDecision) withCorrection(correction string, applies func(PrivilegedRouteOption) bool) *PrivilegedRouteDecision {
	if d == nil {
		return nil
	}
	copied := *d
	copied.Options = slices.Clone(d.Options)
	for index := range copied.Options {
		if applies(copied.Options[index]) {
			copied.Options[index].Correction = correction
		}
	}
	return &copied
}

// PreparedOption returns the option of a decision whose
// candidate is exactly the submitted StackSpec.
func (d *PrivilegedRouteDecision) PreparedOption(candidate map[string]any) (PrivilegedRouteOption, bool) {
	if d == nil || len(candidate) == 0 {
		return PrivilegedRouteOption{}, false
	}
	got, err := json.Marshal(candidate)
	if err != nil {
		return PrivilegedRouteOption{}, false
	}
	for _, option := range d.Options {
		if want, wantErr := json.Marshal(option.CandidateSpec); wantErr == nil && bytes.Equal(want, got) {
			return option, true
		}
	}
	return PrivilegedRouteOption{}, false
}

// refusedStackSpecFields names the stored settings the current contract does
// not accept, given the refused privileged policies.
func refusedStackSpecFields(committed map[string]any, refs []string) []string {
	fields := make([]string, 0, len(refs)+2)
	for _, ref := range refs {
		fields = append(fields, "access."+ref+".exposure")
	}
	access, _ := committed["access"].(map[string]any)
	for ref, raw := range access {
		if policy, _ := raw.(map[string]any); policy != nil {
			if _, stored := policy[retiredLANStepDownField]; stored {
				fields = append(fields, "access."+ref+"."+retiredLANStepDownField)
			}
		}
	}
	if NeedsBootstrapLevelMigration(committed) {
		field := "install.bootstrapLevel"
		install, _ := committed["install"].(map[string]any)
		platform, _ := install["platform"].(map[string]any)
		setupPolicy, _ := platform["setupPolicy"].(map[string]any)
		if _, retired := setupPolicy["applicationDefault"]; retired {
			field = "install.platform.setupPolicy.applicationDefault"
		}
		fields = append(fields, field)
	}
	slices.Sort(fields)
	return fields
}

// addedCorrectionMembers are the settings a correction adds on purpose. The
// CLI also writes contract defaults the stored document left out; those change
// nothing and are not shown.
var addedCorrectionMembers = []string{
	"ownerRemoteOptIn", "authentication", "enrolledDeviceRequired", "ownerStepUpRequired", "bootstrapLevel",
}

func stackSpecFieldChanges(committed, candidate map[string]any) []StackSpecFieldChange {
	changes := []StackSpecFieldChange{}
	var walk func(path string, stored, proposed map[string]any)
	walk = func(path string, stored, proposed map[string]any) {
		keys := maps.Clone(stored)
		if keys == nil {
			keys = map[string]any{}
		}
		maps.Copy(keys, proposed)
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			before, had := stored[key]
			after, has := proposed[key]
			field := strings.TrimPrefix(path+"."+key, ".")
			beforeMap, beforeIsMap := before.(map[string]any)
			afterMap, afterIsMap := after.(map[string]any)
			switch {
			case beforeIsMap && afterIsMap:
				walk(field, beforeMap, afterMap)
			case had && has && reflect.DeepEqual(before, after):
			case had || slices.Contains(addedCorrectionMembers, key):
				changes = append(changes, StackSpecFieldChange{Field: field, Stored: before, Proposed: after})
			}
		}
	}
	walk("", committed, candidate)
	return changes
}

// preparedCorrection serializes the CLI runs of one stored StackSpec, so a
// page that reads twice asks the release once.
type preparedCorrection struct {
	sync.Mutex
	decision *PrivilegedRouteDecision
}

var correctionCache = struct {
	sync.Mutex
	entries map[string]*preparedCorrection
}{entries: map[string]*preparedCorrection{}}

func cachedCorrection(key string) *preparedCorrection {
	correctionCache.Lock()
	defer correctionCache.Unlock()
	entry := correctionCache.entries[key]
	if entry == nil {
		if len(correctionCache.entries) >= maxCorrectionCacheEntries {
			clear(correctionCache.entries)
		}
		entry = &preparedCorrection{}
		correctionCache.entries[key] = entry
	}
	return entry
}

// CorrectPrivilegedRoutes completes the prepared decision through the pinned
// CLI. The CLI's own migrations replace the other settings the release has
// retired (Homelab never translates them), and its own init answers whether
// this candidate replaces the stored StackSpec, on a private copy of both. The
// node repeats that check on its own file and stays the authority.
//
// The answer depends only on the release and the two documents, so it is kept
// for the process and must not be changed by a caller. An answer the CLI could
// not give is not kept.
func (v *CLIValidator) CorrectPrivilegedRoutes(ctx context.Context, committed map[string]any) *PrivilegedRouteDecision {
	decision := PreparePrivilegedRouteDecision(committed)
	if decision == nil || v == nil || strings.TrimSpace(v.Binary) == "" {
		return decision
	}
	document, err := json.Marshal(committed)
	if err != nil {
		return decision
	}
	entry := cachedCorrection(fmt.Sprintf("%s\x00%s\x00%x", v.Binary, v.ReleaseVersion, sha256.Sum256(document)))
	entry.Lock()
	defer entry.Unlock()
	if entry.decision != nil {
		return entry.decision
	}
	runCtx, cancel := context.WithTimeout(ctx, correctionTimeout)
	defer cancel()
	answered := true
	for index := range decision.Options {
		option := &decision.Options[index]
		completed, completeErr := v.completeRetiredSettings(runCtx, option.CandidateSpec)
		if completeErr != nil {
			option.Correction = correctionRefusal(runCtx, completeErr.Error())
		} else {
			option.CandidateSpec = completed
			option.Changes = stackSpecFieldChanges(committed, completed)
			option.Correction = v.replacementCorrection(runCtx, committed, completed)
		}
		answered = answered && option.Correction != CorrectionUnverified
	}
	if answered {
		entry.decision = decision
	}
	return decision
}

func (v *CLIValidator) completeRetiredSettings(ctx context.Context, settled map[string]any) (map[string]any, error) {
	if NeedsBootstrapLevelMigration(settled) {
		result, err := v.MigrateBootstrapLevel(ctx, settled)
		if err != nil {
			return nil, err
		}
		settled = result.CanonicalSpec
	}
	if NeedsAdminConsolePoliciesMigration(settled) {
		result, err := v.MigrateAdminConsolePolicies(ctx, settled)
		if err != nil {
			return nil, err
		}
		settled = result.CanonicalSpec
	}
	return settled, nil
}

// replacementCorrection asks the pinned CLI to replace the stored StackSpec
// with the candidate in a scratch workspace, exactly as INIT does on the node.
func (v *CLIValidator) replacementCorrection(ctx context.Context, committed, candidate map[string]any) string {
	kit, _ := committed["kit"].(map[string]any)
	slug, _ := kit["slug"].(string)
	if !IsKnownKitSlug(slug) {
		return CorrectionUnverified
	}
	workDir, err := os.MkdirTemp("", "specv2-correction-")
	if err != nil {
		return CorrectionUnverified
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	const candidateName = "candidate-stack-spec.json"
	for name, spec := range map[string]map[string]any{"stack-spec.yaml": committed, candidateName: candidate} {
		handoff := deepCopyValue(spec).(map[string]any)
		DropBindingRejectedFields(handoff)
		if writeErr := writeMigrationDocument(filepath.Join(workDir, name), handoff); writeErr != nil {
			return CorrectionUnverified
		}
	}
	output, err := v.runCLI(ctx, []string{
		"--no-log", "--chdir", workDir, "init", slug, "--candidate-spec", filepath.Join(workDir, candidateName), "--non-interactive",
	}, workDir)
	if err != nil {
		return correctionRefusal(ctx, string(output))
	}
	return CorrectionReady
}

// correctionRefusal separates the release's typed refusal of a StackSpec from
// a CLI that did not get to answer.
func correctionRefusal(ctx context.Context, output string) string {
	if ctx.Err() == nil && (strings.Contains(output, "[invalid_stackspec]") ||
		strings.Contains(output, "privileged-route-settlement-only")) {
		return CorrectionNotSupported
	}
	return CorrectionUnverified
}

var _ PrivilegedRouteCorrector = (*CLIValidator)(nil)
