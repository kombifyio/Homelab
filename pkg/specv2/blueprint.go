package specv2

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BlueprintPreviewAPIVersion is the StackKits import report Homelab reads.
const BlueprintPreviewAPIVersion = "stackkit.blueprint-preview/v1"

// ErrBlueprintUnsupported means the pinned StackKits release cannot bind a
// StackBlueprint yet.
var ErrBlueprintUnsupported = errors.New("specv2: the pinned StackKits release has no blueprint preview")

// ErrBlueprintInput rejects a malformed or mutually exclusive source.
var ErrBlueprintInput = errors.New("specv2: invalid blueprint or local binding")

// ErrBlueprintEvaluation is a refusal by a release which implements the command.
var ErrBlueprintEvaluation = errors.New("specv2: blueprint evaluation failed")

// ErrBlueprintGalleryUnavailable means this operator has no locally pinned
// signed gallery index or curator key yet. Private exchange stays unaffected.
var ErrBlueprintGalleryUnavailable = errors.New("specv2: blueprint gallery is unavailable")

// BlueprintProfileSelection requests a document from the same pinned CLI
// that evaluates it. No profile contents come from the browser.
type BlueprintProfileSelection struct {
	ID         string   `json:"id"`
	SetupLevel string   `json:"setupLevel"`
	With       []string `json:"with,omitempty"`
}

// BlueprintPublication identifies one immutable community configuration version.
type BlueprintPublication struct {
	APIVersion      string `json:"apiVersion"`
	Publisher       string `json:"publisher"`
	ID              string `json:"id"`
	Version         string `json:"version"`
	License         string `json:"license"`
	BlueprintDigest string `json:"blueprintDigest"`
	ForkOf          string `json:"forkOf,omitempty"`
}

// BlueprintProvenance binds a curated listing to its curator key and digest.
type BlueprintProvenance struct {
	Policy      string               `json:"policy"`
	Curator     string               `json:"curator"`
	Digest      string               `json:"digest"`
	Publication BlueprintPublication `json:"publication"`
}

// BlueprintGalleryTrust reports the sequence and freshness of the local index.
type BlueprintGalleryTrust struct {
	Sequence   int64  `json:"sequence"`
	IssuedAt   string `json:"issuedAt"`
	ExpiresAt  string `json:"expiresAt"`
	AgeSeconds int64  `json:"ageSeconds"`
	Fresh      bool   `json:"fresh"`
	ClockAhead bool   `json:"clockAhead,omitempty"`
}

// BlueprintGalleryListing is one publication entry in the local gallery index.
type BlueprintGalleryListing struct {
	BlueprintProvenance
	State  string `json:"state"`
	Status string `json:"status"`
}

// BlueprintPublicationReview is the full provenance, trust and lineage block
// attached to a public preview by the pinned CLI.
type BlueprintPublicationReview struct {
	BlueprintGalleryTrust
	BlueprintGalleryListing
	Ancestors []BlueprintPublication `json:"ancestors,omitempty"`
}

// BlueprintPublicationNotice names local choices affected by a revocation.
type BlueprintPublicationNotice struct {
	Digest    string   `json:"digest"`
	Status    string   `json:"status"`
	Workloads []string `json:"workloads"`
}

// BlueprintGalleryReport is the JSON emitted by `stackkit blueprint gallery`.
type BlueprintGalleryReport struct {
	BlueprintGalleryTrust
	Entries      []BlueprintGalleryListing   `json:"entries"`
	AffectedHome *BlueprintPublicationNotice `json:"affectedHome,omitempty"`
	Warning      string                      `json:"warning,omitempty"`
}

// BlueprintForkRequest prepares canonical data-only publication metadata for a
// portable blueprint or profile, optionally forking a listed gallery version.
type BlueprintForkRequest struct {
	Blueprint json.RawMessage
	Profile   *BlueprintProfileSelection
	Publisher string
	ID        string
	Version   string
	License   string
	ForkOf    string
}

// BlueprintForkResult carries canonical data-only publication and blueprint
// JSON with zero inventory or private bindings.
type BlueprintForkResult struct {
	Publication json.RawMessage `json:"publication"`
	Blueprint   json.RawMessage `json:"blueprint"`
}

const MaxBlueprintBytes = 256 << 10

// BlueprintPreviewRequest holds the documents of one import. Current is
// the existing StackSpec and stays nil for a new home.
type BlueprintPreviewRequest struct {
	Blueprint         json.RawMessage
	Profile           *BlueprintProfileSelection
	PublicationDigest string
	Binding           json.RawMessage
	Inventory         InventoryDocument
	Current           map[string]any
	// Lock is the local accepted source from the owning deployment.
	// An uploaded blueprint cannot supply it.
	Lock json.RawMessage
}

// BlueprintPreview is the StackKits evidence for one import. Candidate is a
// native StackSpec for the normal Homelab change set. Homelab submits it only
// while Status is ready and a fresh preview still returns the same approval.
type BlueprintPreview struct {
	Kind       string `json:"kind"`
	CLIVersion string `json:"cliVersion"`
	// Keep the full release-owned fit report intact. Only the pinned
	// compiler can interpret measurements and grade the evidence.
	Fit                  json.RawMessage             `json:"fit,omitempty"`
	APIVersion           string                      `json:"apiVersion"`
	Status               string                      `json:"status"`
	Kit                  string                      `json:"kit"`
	NewHome              bool                        `json:"newHome"`
	Execution            BlueprintExecution          `json:"execution"`
	Choices              []BlueprintChoice           `json:"choices"`
	Issues               []BlueprintIssue            `json:"issues"`
	Effects              []BlueprintEffect           `json:"effects"`
	Update               json.RawMessage             `json:"update,omitempty"`
	Changes              json.RawMessage             `json:"changes"`
	Binding              json.RawMessage             `json:"binding"`
	Candidate            map[string]any              `json:"candidate,omitempty"`
	BaseSpecHash         string                      `json:"baseSpecHash,omitempty"`
	CandidateSpecHash    string                      `json:"candidateSpecHash,omitempty"`
	NormalizedIntentHash string                      `json:"normalizedIntentHash,omitempty"`
	PlanHash             string                      `json:"planHash,omitempty"`
	Feasibility          *FeasibilityReport          `json:"feasibility,omitempty"`
	Publication          *BlueprintPublicationReview `json:"publication,omitempty"`
	RetainedPublication  *BlueprintProvenance        `json:"retainedPublication,omitempty"`
	Approval             *BlueprintApproval          `json:"approval,omitempty"`
}

// BlueprintExecution names who may dispatch the candidate.
type BlueprintExecution struct {
	Mode     string `json:"mode"`
	Dispatch string `json:"dispatch"`
}

// BlueprintChoice is one selected application and what it needs here.
type BlueprintChoice struct {
	Fit         json.RawMessage  `json:"fit,omitempty"`
	Group       string           `json:"group"`
	Workload    string           `json:"workload"`
	Alternative string           `json:"alternative"`
	Required    bool             `json:"required"`
	Disposition string           `json:"disposition"`
	Status      string           `json:"status"`
	NodeRef     string           `json:"nodeRef,omitempty"`
	SetupLevel  string           `json:"setupLevel,omitempty"`
	Issues      []BlueprintIssue `json:"issues"`
	Because     []string         `json:"because,omitempty"`
}

// BlueprintIssue is one open point with its machine-usable repairs.
type BlueprintIssue struct {
	Code     string            `json:"code"`
	Severity string            `json:"severity"`
	Message  string            `json:"message"`
	NodeRef  string            `json:"nodeRef,omitempty"`
	Axis     string            `json:"axis,omitempty"`
	Repairs  []BlueprintRepair `json:"repairs"`
}

// BlueprintRepair carries a JSON Patch for the returned Binding, or names the
// input that is missing.
type BlueprintRepair struct {
	Kind  string          `json:"kind"`
	Input string          `json:"input,omitempty"`
	Patch json.RawMessage `json:"patch,omitempty"`
}

// BlueprintEffect is one access, device, listener, egress or data right.
type BlueprintEffect struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Workload string `json:"workload,omitempty"`
	Detail   string `json:"detail"`
	Origin   string `json:"origin"`
	Consent  string `json:"consent"`
}

// BlueprintApproval binds a consent to the plan, policy, catalog and Inventory.
type BlueprintApproval struct {
	Digest string            `json:"digest"`
	Binds  map[string]string `json:"binds"`
}

// PreviewBlueprint runs the pinned `stackkit blueprint preview` in a scratch
// workspace. StackKits compiles and judges. Homelab reads only the report.
func (v *CLIValidator) PreviewBlueprint(ctx context.Context, request BlueprintPreviewRequest) (BlueprintPreview, error) {
	var none BlueprintPreview
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return none, fmt.Errorf("specv2: validator not configured")
	}
	if (request.Profile != nil) == (len(request.Blueprint) != 0) || len(request.Blueprint) > MaxBlueprintBytes ||
		!blueprintObject(request.Binding) || (request.Profile == nil && !blueprintObject(request.Blueprint)) ||
		(request.PublicationDigest != "" && !IsBlueprintDigest(request.PublicationDigest)) {
		return none, ErrBlueprintInput
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	release, err := v.acquireCandidateSlot(runCtx)
	if err != nil {
		return none, err
	}
	defer release()
	workDir, err := os.MkdirTemp("", "specv2-blueprint-")
	if err != nil {
		return none, fmt.Errorf("specv2: create blueprint workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	if request.Profile != nil {
		request.Blueprint, err = v.blueprintProfile(runCtx, workDir, *request.Profile)
		if err != nil {
			return none, err
		}
	}
	if request.Inventory.SchemaVersion == "" {
		request.Inventory.SchemaVersion = "stackkit.inventory/v1"
	}
	documents := map[string]any{"blueprint.json": request.Blueprint, "binding.json": request.Binding, "inventory.json": request.Inventory}
	if request.Current != nil {
		if err := RequireCanonicalV2(request.Current); err != nil {
			return none, err
		}
		current := deepCopyValue(request.Current).(map[string]any)
		DropBindingRejectedFields(current)
		documents["stack-spec.yaml"] = current
	}
	if trimmed := bytes.TrimSpace(request.Lock); len(trimmed) != 0 && !bytes.Equal(trimmed, []byte("null")) {
		if request.Current == nil {
			return none, errors.New("specv2: a blueprint lock requires its installed StackSpec")
		}
		if err := os.Mkdir(filepath.Join(workDir, ".stackkit"), 0o700); err != nil {
			return none, fmt.Errorf("specv2: create local import directory: %w", err)
		}
		documents[".stackkit/blueprint-lock.json"] = request.Lock
	}
	for name, document := range documents {
		data, err := json.Marshal(document)
		if err == nil {
			err = os.WriteFile(filepath.Join(workDir, name), data, 0o600)
		}
		if err != nil {
			return none, fmt.Errorf("specv2: write %s: %w", name, err)
		}
	}
	args := []string{
		"--no-log", "--chdir", workDir, "--spec", "stack-spec.yaml", "blueprint", "preview", "blueprint.json",
		"--binding", "binding.json", "--inventory", "inventory.json", "--json",
	}
	if request.PublicationDigest != "" {
		args = append(args, "--publication", request.PublicationDigest)
	}
	stdout, stderr, runErr := v.runCLIStdout(runCtx, args, workDir)
	if runCtx.Err() != nil {
		return none, fmt.Errorf("specv2: StackKits blueprint preview timed out after %s: %w", timeout, runCtx.Err())
	}
	if runErr != nil {
		return none, blueprintFailure("preview", runErr, stdout, stderr)
	}
	preview, err := parseBlueprintPreview(stdout)
	if err == nil && v.ReleaseVersion != "" && strings.TrimPrefix(preview.CLIVersion, "v") != strings.TrimPrefix(v.ReleaseVersion, "v") {
		return none, ErrBlueprintUnsupported
	}
	return preview, err
}

// CLI diagnostics can quote arbitrary parts of a private document. Only
// report a known category and operational metadata, never the diagnostic.
func blueprintFailure(command string, err error, stdout, stderr []byte) error {
	output := strings.TrimSpace(strings.ToLower(string(stderr)))
	if output == "" {
		output = strings.TrimSpace(strings.ToLower(string(stdout)))
	}
	output = strings.TrimSpace(strings.TrimPrefix(output, "error:"))
	if strings.HasPrefix(output, "unknown command") || strings.HasPrefix(output, "unknown flag") {
		return ErrBlueprintUnsupported
	}
	for _, document := range []string{"stackblueprint", "deploymentbinding"} {
		if strings.HasPrefix(output, "invalid "+document) || strings.HasPrefix(output, "read "+document) ||
			strings.HasPrefix(output, document+" ") {
			return ErrBlueprintInput
		}
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() < 0 {
		return ErrBlueprintUnsupported
	}
	slog.Warn("blueprint_evaluation_failed", "command", command, "exit", exit.ExitCode(), "stdout_bytes", len(stdout), "stderr_bytes", len(stderr))
	return ErrBlueprintEvaluation
}

func blueprintObject(data []byte) bool {
	return len(data) > 0 && len(data) <= MaxBlueprintBytes && jsontext.Value(data).Kind() == '{' && jsontext.Value(data).IsValid()
}

func (v *CLIValidator) blueprintProfile(ctx context.Context, workDir string, selection BlueprintProfileSelection) (json.RawMessage, error) {
	if selection.ID == "" || len(selection.ID) > 96 || len(selection.With) > 128 {
		return nil, ErrBlueprintInput
	}
	switch selection.SetupLevel {
	case "clean", "identity", "tailored":
	default:
		return nil, ErrBlueprintInput
	}
	args := []string{"--no-log", "--chdir", workDir, "blueprint", "profile", "--setup-level=" + selection.SetupLevel}
	for _, ref := range selection.With {
		if ref == "" || len(ref) > 96 {
			return nil, ErrBlueprintInput
		}
		args = append(args, "--with="+ref)
	}
	args = append(args, "--", selection.ID)
	stdout, stderr, err := v.runCLIStdout(ctx, args, workDir)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, blueprintFailure("profile", err, stdout, stderr)
	}
	if !blueprintObject(stdout) {
		return nil, ErrBlueprintUnsupported
	}
	return json.RawMessage(stdout), nil
}

func parseBlueprintPreview(stdout []byte) (BlueprintPreview, error) {
	var envelope commandResultEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &envelope); err != nil {
		// A release before the preview prints the help of its blueprint group.
		if bytes.Contains(stdout, []byte("Available Commands:")) || bytes.Contains(stdout, []byte("stackkit blueprint [command]")) {
			return BlueprintPreview{}, ErrBlueprintUnsupported
		}
		return BlueprintPreview{}, fmt.Errorf("specv2: blueprint preview is not a command result: %w", err)
	}
	if envelope.SchemaVersion != "stackkit.command-result/v1" || envelope.Command != "blueprint.preview" || envelope.Status != "success" {
		return BlueprintPreview{}, fmt.Errorf("specv2: blueprint preview returned status %q", envelope.Status)
	}
	var preview BlueprintPreview
	if err := json.Unmarshal(envelope.Data, &preview); err != nil {
		return BlueprintPreview{}, fmt.Errorf("specv2: decode blueprint preview: %w", err)
	}
	if preview.APIVersion != BlueprintPreviewAPIVersion || preview.Kind != "BlueprintPreview" || preview.CLIVersion == "" ||
		!blueprintObject(preview.Binding) {
		return BlueprintPreview{}, ErrBlueprintUnsupported
	}
	switch preview.Status {
	case "ready":
		if preview.Approval == nil || preview.Approval.Digest == "" || preview.Candidate == nil {
			return BlueprintPreview{}, errors.New("specv2: a ready blueprint preview carries no approval or candidate")
		}
	case "decisions-needed", "cannot-deploy":
	default:
		return BlueprintPreview{}, fmt.Errorf("specv2: blueprint preview status %q is not part of the contract", preview.Status)
	}
	return preview, nil
}

// IsBlueprintDigest checks the canonical sha256:<64 lower hex> format used for
// gallery publication digests.
func IsBlueprintDigest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 {
		return false
	}
	for _, ch := range value[len("sha256:"):] {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// InspectBlueprintGallery reads the operator's locally pinned signed gallery
// index through the pinned CLI. Missing trust returns ErrBlueprintGalleryUnavailable
// so private exchange and installed homes remain unaffected.
func (v *CLIValidator) InspectBlueprintGallery(ctx context.Context) (BlueprintGalleryReport, error) {
	var none BlueprintGalleryReport
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return none, fmt.Errorf("specv2: validator not configured")
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	release, err := v.acquireCandidateSlot(runCtx)
	if err != nil {
		return none, err
	}
	defer release()
	workDir, err := os.MkdirTemp("", "specv2-gallery-")
	if err != nil {
		return none, fmt.Errorf("specv2: create gallery workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	stdout, stderr, runErr := v.runCLIStdout(runCtx, []string{"--no-log", "--chdir", workDir, "blueprint", "gallery"}, workDir)
	if runCtx.Err() != nil {
		return none, fmt.Errorf("specv2: StackKits blueprint gallery timed out after %s: %w", timeout, runCtx.Err())
	}
	if runErr != nil {
		return none, blueprintGalleryFailure(runErr, stdout, stderr)
	}
	if bytes.Contains(stdout, []byte("Available Commands:")) || bytes.Contains(stdout, []byte("stackkit blueprint [command]")) {
		return none, ErrBlueprintUnsupported
	}
	var report BlueprintGalleryReport
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &report); err != nil {
		return none, fmt.Errorf("specv2: decode blueprint gallery: %w", err)
	}
	if report.Entries == nil {
		report.Entries = []BlueprintGalleryListing{}
	}
	return report, nil
}

func blueprintGalleryFailure(err error, stdout, stderr []byte) error {
	output := strings.TrimSpace(strings.ToLower(string(stderr)))
	if output == "" {
		output = strings.TrimSpace(strings.ToLower(string(stdout)))
	}
	output = strings.TrimSpace(strings.TrimPrefix(output, "error:"))
	if strings.HasPrefix(output, "unknown command") || strings.HasPrefix(output, "unknown flag") {
		return ErrBlueprintUnsupported
	}
	for _, marker := range []string{
		"no local blueprint index",
		"open local blueprint trust",
		"read the operator's pinned",
		"blueprint-curator.pem",
	} {
		if strings.Contains(output, marker) {
			return ErrBlueprintGalleryUnavailable
		}
	}
	return blueprintFailure("gallery", err, stdout, stderr)
}

// PrepareBlueprintFork runs `stackkit blueprint publish` in an isolated scratch
// directory containing only the portable blueprint. No inventory, bindings or
// secrets are written or uploaded.
func (v *CLIValidator) PrepareBlueprintFork(ctx context.Context, request BlueprintForkRequest) (BlueprintForkResult, error) {
	var none BlueprintForkResult
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return none, fmt.Errorf("specv2: validator not configured")
	}
	if !validBlueprintForkRequest(request) {
		return none, ErrBlueprintInput
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	release, err := v.acquireCandidateSlot(runCtx)
	if err != nil {
		return none, err
	}
	defer release()
	workDir, err := os.MkdirTemp("", "specv2-fork-")
	if err != nil {
		return none, fmt.Errorf("specv2: create fork workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	blueprint := request.Blueprint
	if request.Profile != nil {
		blueprint, err = v.blueprintProfile(runCtx, workDir, *request.Profile)
		if err != nil {
			return none, err
		}
	}
	if err := os.WriteFile(filepath.Join(workDir, "blueprint.json"), blueprint, 0o600); err != nil {
		return none, fmt.Errorf("specv2: write blueprint.json: %w", err)
	}
	args := []string{
		"--no-log", "--chdir", workDir, "blueprint", "publish", "blueprint.json",
		"--publisher", request.Publisher,
		"--id", request.ID,
		"--release", request.Version,
		"--license", request.License,
	}
	if request.ForkOf != "" {
		args = append(args, "--fork-of", request.ForkOf)
	}
	stdout, stderr, runErr := v.runCLIStdout(runCtx, args, workDir)
	if runCtx.Err() != nil {
		return none, fmt.Errorf("specv2: StackKits blueprint publish timed out after %s: %w", timeout, runCtx.Err())
	}
	if runErr != nil {
		return none, blueprintFailure("publish", runErr, stdout, stderr)
	}
	trimmed := bytes.TrimSpace(stdout)
	if !blueprintObject(trimmed) {
		return none, ErrBlueprintUnsupported
	}
	return BlueprintForkResult{
		Publication: json.RawMessage(trimmed),
		Blueprint:   json.RawMessage(bytes.TrimSpace(blueprint)),
	}, nil
}

func validBlueprintForkRequest(request BlueprintForkRequest) bool {
	if (request.Profile != nil) == (len(request.Blueprint) != 0) || len(request.Blueprint) > MaxBlueprintBytes {
		return false
	}
	if request.Profile == nil && !blueprintObject(request.Blueprint) {
		return false
	}
	if strings.TrimSpace(request.Publisher) == "" || strings.TrimSpace(request.ID) == "" ||
		strings.TrimSpace(request.Version) == "" || strings.TrimSpace(request.License) == "" {
		return false
	}
	if len(request.Publisher) > 96 || len(request.ID) > 96 || len(request.Version) > 64 || len(request.License) > 32 {
		return false
	}
	if request.ForkOf != "" && !IsBlueprintDigest(request.ForkOf) {
		return false
	}
	return true
}
