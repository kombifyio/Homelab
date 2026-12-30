package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

const (
	nativeProvisionOperationScope = "providercontrol.provision"
	nativeAdmissionDigestVersion  = "providercontrol/native-provision-admission/v2"
	nativeInitialLedgerRevision   = uint64(1)
	nativeAdmissionSource         = "providercontrol.native-admission"
)

// ErrNativeAdmissionConflict identifies an idempotency replay whose durable
// request digest differs from the newly supplied request.
var ErrNativeAdmissionConflict = errors.New("providercontrol: native admission conflict")

// NativeAdmissionServer carries the secret-free server identity fields needed
// to create the canonical runtime-server aggregate with a native lease.
type NativeAdmissionServer struct {
	InstanceID string
	StackID    string
	Name       string
	Metadata   map[string]any
}

// NativeProvisionAdmissionRequest contains caller intent only. Lease Authority
// generates ResourceGenerationID and database time; callers cannot supply
// either authority value.
type NativeProvisionAdmissionRequest struct {
	TenantID              string
	RuntimeSlotKey        string
	RuntimeSlotID         string
	RuntimeSlotGeneration uint64
	RuntimeServerID       string
	OwnerSubjectID        string
	IdempotencyKey        string
	// ReplayOnly allows a committed managed admission to be read after its
	// first-create permission is disabled. It adds no new request identity.
	ReplayOnly bool
	// ValidFor is measured from the transaction's database time. Zero selects
	// vmleases.DefaultNativeAdmissionValidity; absolute caller times are rejected.
	ValidFor             time.Duration
	Lease                vmlease.Lease
	Server               NativeAdmissionServer
	DesiredSpecRef       string
	DesiredSpec          json.RawMessage
	SupportReplacementID string
	// Replaces names the lease that gives way to this order. PreflightProvision
	// counts the owner's servers without it. AdmitProvision ignores it.
	Replaces string
}

// NativeProvisionAdmissionResult identifies the exact lease/server/generation
// and requested provider operation committed by one admission transaction.
type NativeProvisionAdmissionResult struct {
	RuntimeSlotKey        string
	RuntimeSlotID         string
	RuntimeSlotGeneration uint64
	LeaseID               string
	LeaseRevision         uint64
	RuntimeServerID       string
	ResourceGenerationID  string
	Operation             OperationRecord
	RequestDigest         string
	Created               bool
}

// NativeAdmissionConfig supplies the single durable store, coordinator, and
// mandatory mutation-activation decision used by native admission.
// AbuseGuardrails is the commercial SaaS Managed VPS abuse policy; its zero
// value disables it and production composition passes the section 6.1 policy.
type NativeAdmissionConfig struct {
	Database                     *sql.DB
	Coordinator                  *Coordinator
	ActivationGate               MutationActivationGate
	ProviderCreates              ProviderCreateAuthorizer
	CapacityPolicy               CapacityPolicyResolver
	AbuseGuardrails              AbuseGuardrails
	ManagedCredentialAuthorities ManagedCredentialAuthoritySet
	// LocationReserve is Runtime.RequireLocationReserve where customers order at
	// kombify's providers. Nil leaves every location open.
	LocationReserve func(ctx context.Context, provider, region, offeringID string) error
}

// NativeAdmission atomically creates a native runtime lease, runtime-server
// aggregate, immutable execution authority, idempotency record, desired spec,
// and requested provider-control operation. It never invokes a provider.
type NativeAdmission struct {
	db                           *sql.DB
	coordinator                  *Coordinator
	ledger                       *PostgresLedger
	servers                      *controlplane.PostgresStore
	leases                       *vmleases.PostgresStore
	activation                   MutationActivationGate
	providerCreates              ProviderCreateAuthorizer
	capacity                     CapacityPolicyResolver
	guardrails                   AbuseGuardrails
	managedCredentialAuthorities ManagedCredentialAuthoritySet
	locationReserve              func(ctx context.Context, provider, region, offeringID string) error
}

// NewNativeAdmission creates the Postgres-only native admission module. The
// coordinator must use the same Postgres ledger and activation gate, and its
// profile resolver must support same-transaction resolution.
func NewNativeAdmission(cfg NativeAdmissionConfig) (*NativeAdmission, error) {
	if cfg.Database == nil || cfg.Coordinator == nil || nilProviderControlInterface(cfg.ActivationGate) ||
		nilProviderControlInterface(cfg.ProviderCreates) ||
		nilProviderControlInterface(cfg.CapacityPolicy) {
		return nil, fmt.Errorf("%w: database, coordinator, activation gate, provider create policy, and capacity policy are required", ErrInvalidRequest)
	}
	ledger, ok := cfg.Coordinator.ledger.(*PostgresLedger)
	if !ok || ledger == nil || ledger.db != cfg.Database {
		return nil, fmt.Errorf("%w: coordinator must use the admission database ledger", ErrInvalidRequest)
	}
	if nilProviderControlInterface(cfg.Coordinator.activation) ||
		!sameComparableDependency(cfg.ActivationGate, cfg.Coordinator.activation) {
		return nil, fmt.Errorf("%w: admission and coordinator must use the same activation gate", ErrInvalidRequest)
	}
	resolver, ok := cfg.Coordinator.profiles.(transactionalExecutionProfileResolver)
	if !ok || nilProviderControlInterface(resolver) {
		return nil, fmt.Errorf("%w: transaction-aware execution profile resolver is required", ErrProfileUnavailable)
	}
	guardrails, err := cfg.AbuseGuardrails.normalize()
	if err != nil {
		return nil, err
	}
	return &NativeAdmission{
		db: cfg.Database, coordinator: cfg.Coordinator, ledger: ledger,
		servers: controlplane.NewPostgresStore(cfg.Database), activation: cfg.ActivationGate,
		leases:          vmleases.NewPostgresStore(cfg.Database),
		providerCreates: cfg.ProviderCreates,
		capacity:        cfg.CapacityPolicy, guardrails: guardrails, managedCredentialAuthorities: cfg.ManagedCredentialAuthorities,
		locationReserve: cfg.LocationReserve,
	}, nil
}

func (a *NativeAdmission) configured() bool {
	return a != nil && a.db != nil && a.coordinator != nil && a.ledger != nil && a.servers != nil && a.leases != nil &&
		!nilProviderControlInterface(a.providerCreates) && !nilProviderControlInterface(a.capacity)
}

func nilProviderControlInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func sameComparableDependency(left, right any) bool {
	if nilProviderControlInterface(left) || nilProviderControlInterface(right) || reflect.TypeOf(left) != reflect.TypeOf(right) {
		return false
	}
	typeOf := reflect.TypeOf(left)
	return typeOf.Comparable() && reflect.ValueOf(left).Interface() == reflect.ValueOf(right).Interface()
}
