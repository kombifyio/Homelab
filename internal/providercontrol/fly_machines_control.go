package providercontrol

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

const (
	FlyMachinesFlag              = "homelab.managed.apps.fly.machines"
	FlyMachinesSynchronousBudget = 2 * time.Minute
	flyMachinesClaimTTL          = 3 * time.Minute
	flyMachinesCustodyWriteTTL   = 15 * time.Second
	flyMachinesDefaultMaxWorkers = 4
)

type FlyMachineAction string

const (
	FlyMachineActionProvision    FlyMachineAction = "provision"
	FlyMachineActionStart        FlyMachineAction = "start"
	FlyMachineActionStop         FlyMachineAction = "stop"
	FlyMachineActionWake         FlyMachineAction = "wake"
	FlyMachineActionObserve      FlyMachineAction = "observe"
	FlyMachineActionBackup       FlyMachineAction = "backup"
	FlyMachineActionRestore      FlyMachineAction = "restore"
	FlyMachineActionDecommission FlyMachineAction = "decommission"
)

type FlyMachinesReadinessError struct {
	Code string `json:"code"`
}

func (e *FlyMachinesReadinessError) Error() string {
	return "fly-machines: " + e.Code
}

type FlyMachinesStatus struct {
	Enabled          bool                       `json:"enabled"`
	State            string                     `json:"state"`
	Region           string                     `json:"region,omitempty"`
	IsolationMode    string                     `json:"isolation_mode,omitempty"`
	BackupConfigured bool                       `json:"backup_configured"`
	Error            *FlyMachinesReadinessError `json:"error,omitempty"`
}

type FlyMachinesIdentity = ManagedAppIdentity

// FlyMachinesTenantBinding binds exactly one tenant to its own dedicated,
// privately routed Fly app, isolated Fly network, and app-scoped API token.
// Sharing an app, network, or token across tenants is rejected fail-closed at startup.
type FlyMachinesTenantBinding struct {
	App     string `json:"app"`
	Network string `json:"network"`
	Token   string `json:"token"`
}

// FlyMachinesRequest carries no tenant, image, region, isolation, or resource limits.
// The authenticated context, server catalog, and durable custody ledger supply them.
type FlyMachinesRequest struct {
	CommandID    string             `json:"command_id"`
	GenerationID string             `json:"generation_id"`
	AppID        string             `json:"app_id"`
	Action       FlyMachineAction   `json:"action"`
	MachineID    string             `json:"machine_id,omitempty"`
	Backup       *FlyBackupArtifact `json:"backup,omitempty"`
}

// FlyMachineCommandResult is returned by the Fly Machines control plane without
// exposing internal custody hashes, tokens, or R2 credentials.
type FlyMachineCommandResult struct {
	App          string             `json:"app"`
	Region       string             `json:"region"`
	GenerationID string             `json:"generation_id"`
	AppID        string             `json:"app_id"`
	MachineID    string             `json:"machine_id,omitempty"`
	State        string             `json:"state"`
	Health       FlyMachineHealth   `json:"health,omitempty"`
	EvidenceRef  string             `json:"evidence_ref,omitempty"`
	Backup       *FlyBackupArtifact `json:"backup,omitempty"`
}

type FlyMachineGeneration struct {
	TenantID           string
	GenerationID       string
	SubjectID          string
	AppID              string
	FlyApp             string
	MachineID          string
	CustodyHash        string
	Spec               FlyMachineSpec
	Released           bool
	AbsenceEvidenceRef string
	ProvisionInFlight  bool
}

type FlyMachineClaimRequest struct {
	Identity      FlyMachinesIdentity
	Request       FlyMachinesRequest
	FlyApp        string
	CustodyHash   string
	Spec          FlyMachineSpec
	RequestDigest string
	Budget        ManagedAppBudget
}

type FlyMachineClaimOutcome struct {
	Cached     *FlyMachineCommandResult
	Generation FlyMachineGeneration
}

// FlyMachinesLockedCustody is a durable generation-scoped store serialized across
// control-plane instances. RecordMachineID, MarkReleased, and RejectAndRelease
// commit independently before returning so handles and tombstones survive errors.
type FlyMachinesLockedCustody interface {
	Claim(context.Context, FlyMachineClaimRequest) (FlyMachineClaimOutcome, error)
	RecordMachineID(ctx context.Context, tenantID, generationID, machineID string) error
	MarkReleased(ctx context.Context, tenantID, generationID, evidenceRef string) error
	Complete(ctx context.Context, identity FlyMachinesIdentity, request FlyMachinesRequest, digest string, result FlyMachineCommandResult) error
	Reject(ctx context.Context, identity FlyMachinesIdentity, request FlyMachinesRequest, digest string, refusal *ManagedAppRefusal) error
	RejectAndRelease(ctx context.Context, identity FlyMachinesIdentity, request FlyMachinesRequest, digest, evidenceRef string, refusal *ManagedAppRefusal) error
}

type FlyMachinesCustody interface {
	WithGeneration(ctx context.Context, tenantID, generationID string, fn func(context.Context, FlyMachinesLockedCustody) error) error
}

type FlyMachinesAdmission func(context.Context, FlyMachinesIdentity, FlyMachinesRequest) (ManagedAppBudget, error)

type FlyMachinesConfig struct {
	Database      *sql.DB
	Custody       FlyMachinesCustody
	Region        string
	Tenants       map[string]FlyMachinesTenantBinding
	APIBase       string
	R2            FlyMachineR2Store
	Admit         FlyMachinesAdmission
	MaxConcurrent int
}

type FlyMachinesControl struct {
	custody FlyMachinesCustody
	tenants map[string]FlyMachinesTenantBinding
	apiBase string
	apps    map[string]stackkitrelease.ManagedApplication
	r2      FlyMachineR2Store
	admit   FlyMachinesAdmission
}

func NewFlyMachinesControl(cfg FlyMachinesConfig) (*FlyMachinesControl, error) {
	if cfg.Region != FlyMachinesRegion {
		return nil, &FlyMachinesReadinessError{Code: "fly_region_refused"}
	}
	tenants, err := flyMachinesTenants(cfg.Tenants)
	if err != nil {
		return nil, err
	}
	custody := cfg.Custody
	if custody == nil {
		if cfg.Database == nil {
			return nil, &FlyMachinesReadinessError{Code: "fly_custody_unavailable"}
		}
		maxWorkers := cfg.MaxConcurrent
		if maxWorkers <= 0 {
			maxWorkers = flyMachinesDefaultMaxWorkers
		}
		custody = newFlyMachinesPostgresCustody(cfg.Database, maxWorkers)
	}
	if cfg.Admit == nil {
		return nil, &FlyMachinesReadinessError{Code: "fly_configuration_invalid"}
	}
	catalog, err := flyMachinesCatalog()
	if err != nil {
		return nil, err
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = flyMachinesAPIBase
	}
	return &FlyMachinesControl{
		custody: custody,
		tenants: tenants,
		apiBase: apiBase,
		apps:    catalog,
		r2:      cfg.R2,
		admit:   cfg.Admit,
	}, nil
}

// flyMachinesTenants copies the tenant bindings and refuses any app, network or
// token two tenants would share.
func flyMachinesTenants(bindings map[string]FlyMachinesTenantBinding) (map[string]FlyMachinesTenantBinding, error) {
	if len(bindings) == 0 {
		return nil, &FlyMachinesReadinessError{Code: "fly_tenant_isolation_invalid"}
	}
	tenants := make(map[string]FlyMachinesTenantBinding, len(bindings))
	seenApps := make(map[string]struct{}, len(bindings))
	seenNetworks := make(map[string]struct{}, len(bindings))
	seenTokens := make(map[string]struct{}, len(bindings))
	for tenantID, binding := range bindings {
		_, appShared := seenApps[binding.App]
		_, networkShared := seenNetworks[binding.Network]
		_, tokenShared := seenTokens[binding.Token]
		if !flyTenantIDValid(tenantID) || !flyTenantBindingValid(binding) || appShared || networkShared || tokenShared {
			return nil, &FlyMachinesReadinessError{Code: "fly_tenant_isolation_invalid"}
		}
		seenApps[binding.App] = struct{}{}
		seenNetworks[binding.Network] = struct{}{}
		seenTokens[binding.Token] = struct{}{}
		tenants[tenantID] = binding
	}
	return tenants, nil
}

func flyTenantIDValid(tenantID string) bool {
	return tenantID != "" && strings.TrimSpace(tenantID) == tenantID && len(tenantID) <= 256 && !strings.ContainsAny(tenantID, "\x00\r\n")
}

func flyTenantBindingValid(binding FlyMachinesTenantBinding) bool {
	return flyMachinePathID(binding.App) && flyMachinePathID(binding.Network) && binding.Network != "default" &&
		strings.TrimSpace(binding.Token) != "" && !strings.ContainsAny(binding.Token, "\r\n")
}

// flyMachinesCatalog admits only released applications without a persistent
// volume: a Fly Machine here has no volume, so an application that keeps its
// data on one would lose it on the first stop. The catalog may be empty; an
// existing generation stays removable.
func flyMachinesCatalog() (map[string]stackkitrelease.ManagedApplication, error) {
	catalog, err := stackkitrelease.OperableManagedApplications()
	if err != nil {
		return nil, &FlyMachinesReadinessError{Code: "fly_catalog_invalid"}
	}
	for id, app := range catalog {
		if app.StorageClass != stackkitrelease.ManagedStorageObject || !flyMachineMemoryAllowed(app.MemoryMB) {
			delete(catalog, id)
		}
	}
	return catalog, nil
}

func (c *FlyMachinesControl) backupReady() bool {
	if c.r2 == nil {
		return false
	}
	if avail, ok := c.r2.(FlyMachineR2Availability); ok {
		return avail.BackupReady()
	}
	return true
}

func (c *FlyMachinesControl) Status() FlyMachinesStatus {
	return FlyMachinesStatus{
		Enabled:          true,
		State:            "ready",
		Region:           FlyMachinesRegion,
		IsolationMode:    "dedicated-app-per-tenant",
		BackupConfigured: c.backupReady(),
	}
}

func (c *FlyMachinesControl) purgeR2(ctx context.Context, tenantID, generationID string) error {
	purger, ok := c.r2.(FlyMachineR2Purger)
	if !ok || purger == nil {
		return nil
	}
	return purger.PurgeWorkload(ctx, tenantID, generationID)
}

func recordMachineIDDetached(ctx context.Context, store FlyMachinesLockedCustody, tenantID, generationID, machineID string) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flyMachinesCustodyWriteTTL)
	defer cancel()
	return store.RecordMachineID(wctx, tenantID, generationID, machineID)
}

func markReleasedDetached(ctx context.Context, store FlyMachinesLockedCustody, tenantID, generationID, evidenceRef string) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flyMachinesCustodyWriteTTL)
	defer cancel()
	return store.MarkReleased(wctx, tenantID, generationID, evidenceRef)
}

func completeDetached(ctx context.Context, store FlyMachinesLockedCustody, identity FlyMachinesIdentity, request FlyMachinesRequest, digest string, result FlyMachineCommandResult) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flyMachinesCustodyWriteTTL)
	defer cancel()
	return store.Complete(wctx, identity, request, digest, result)
}

func rejectDetached(ctx context.Context, store FlyMachinesLockedCustody, identity FlyMachinesIdentity, request FlyMachinesRequest, digest string, refusal *ManagedAppRefusal) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flyMachinesCustodyWriteTTL)
	defer cancel()
	return store.Reject(wctx, identity, request, digest, refusal)
}

func rejectAndReleaseDetached(ctx context.Context, store FlyMachinesLockedCustody, identity FlyMachinesIdentity, request FlyMachinesRequest, digest, evidenceRef string, refusal *ManagedAppRefusal) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flyMachinesCustodyWriteTTL)
	defer cancel()
	return store.RejectAndRelease(wctx, identity, request, digest, evidenceRef, refusal)
}

func isDefinitiveFlyCreateRefusal(err error) bool {
	var apiErr *FlyMachinesAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode >= http.StatusBadRequest &&
		apiErr.StatusCode < http.StatusInternalServerError &&
		apiErr.StatusCode != http.StatusRequestTimeout &&
		apiErr.StatusCode != http.StatusConflict
}

var managedAppIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func flyIdentifierValid(value string) bool {
	return managedAppIdentifier.MatchString(value) && !strings.Contains(value, "..")
}

func flyMachineCustodyHash(tenantID, subjectID, generationID, appID, flyApp, flyNetwork string) string {
	sum := sha256.Sum256([]byte(tenantID + "\x00" + subjectID + "\x00" + generationID + "\x00" + appID + "\x00" + flyApp + "\x00" + flyNetwork))
	return hex.EncodeToString(sum[:])
}

func flyAbsenceEvidenceRef(app, machineID, generationID string) string {
	return "fly:" + app + ":" + machineID + ":" + generationID
}

func flyAbsenceNeverCreatedRef(app, generationID string) string {
	return "fly-never-created:" + app + ":" + generationID
}

func flyCreateRefusedEvidenceRef(app, generationID string) string {
	return "fly-create-refused:" + app + ":" + generationID
}

func flyNetworkRefusedEvidenceRef(app, generationID string) string {
	return "fly-network-refused:" + app + ":" + generationID
}

func flyProvisionEvidenceRef(app, machineID, generationID string) string {
	return "fly-provision:" + app + ":" + machineID + ":" + generationID
}

func flyMachineRequestDigest(identity FlyMachinesIdentity, request FlyMachinesRequest, flyApp string, spec FlyMachineSpec) (string, error) {
	payload := struct {
		Identity FlyMachinesIdentity
		Request  FlyMachinesRequest
		FlyApp   string
		Spec     *FlyMachineSpec `json:"spec,omitempty"`
	}{
		Identity: identity,
		Request:  request,
		FlyApp:   flyApp,
	}
	if request.Action == FlyMachineActionProvision {
		payload.Spec = &spec
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
