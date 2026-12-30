package executioncustody

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/executionchannel"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Provider transports existing ports only. All admissions, replay decisions,
// claims, provider calls and receipts still belong to the canonical runtime.
type Provider struct {
	Database      *sql.DB
	AuditDatabase *sql.DB
	Runtime       *providercontrol.Runtime
	Actions       jobs.RuntimeActions
	Power         monthlyruntime.PowerController
	Channel       *executionchannel.Channel
	Envelopes     *GatewayAdmission
	BindingBase   []byte
	LocalGrant    func(context.Context, string, string, int64) (*guardbinding.LocalRepairGrant, error)
}

type providerRequest struct {
	Envelope                                                                             *middleware.VerifiedEdgeEnvelope
	Cursor                                                                               string
	Limit                                                                                int
	NativeAdmission                                                                      *providercontrol.NativeProvisionAdmissionRequest
	StackID, ServerID                                                                    string
	Target                                                                               *jobs.ManagedRuntimeTargetRequest
	Lease                                                                                *jobs.ManagedLeaseRequest
	Decommission                                                                         *jobs.ManagedLeaseDecommissionRequest
	Slot                                                                                 *jobs.ManagedRuntimeSlotGenerationRequest
	Power                                                                                *monthlyruntime.PowerRequest
	SSH                                                                                  *monthlyruntime.SSHAccessRequest
	Reconnect                                                                            *monthlyruntime.AgentReconnectRequest
	Discovery                                                                            *providercontrol.ProvisionDiscoveryWorkflowRequest
	Resolution                                                                           *providercontrol.ProvisionResolutionWorkflowRequest
	TenantID, OwnerID, LeaseID, OperationID, ProviderID, Region, OfferingID, IncidentKey string
}
type providerReply struct {
	Value       json.RawMessage
	Error       string
	Kind        string
	WaitReason  string
	ResumeAfter time.Duration
	Domain      json.RawMessage
}

func (p *Provider) scopeLease(ctx context.Context, grant CallerGrant, tenant, lease string, expectedGeneration ...string) error {
	if tenant != grant.TenantID || lease == "" {
		return errors.New("execution lease scope denied")
	}
	tx, err := db.BeginTenantTransaction(ctx, p.Database, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner, stack, generation string
	err = tx.QueryRowContext(ctx, `SELECT l.owner_subject_id,s.stack_id,l.resource_generation_id::text FROM techstack_vm_leases l JOIN servers s ON s.tenant_id=l.tenant_id AND s.id=l.server_id AND s.lease_id=l.id WHERE l.tenant_id=$1 AND l.id=$2`, tenant, lease).Scan(&owner, &stack, &generation)
	if err != nil || owner != grant.OwnerID {
		return errors.New("execution lease custody denied")
	}
	// Stack ownership belongs to the existing application pool. The provider
	// role deliberately cannot read stacks and receives no broader grant.
	if err := p.scopeDeployment(ctx, grant, tenant, stack, owner); err != nil {
		return err
	}
	if len(expectedGeneration) > 0 && (expectedGeneration[0] == "" || expectedGeneration[0] != generation) {
		return errors.New("execution lease generation differs from admitted action")
	}
	return nil
}

func (p *Provider) scopeOperation(ctx context.Context, grant CallerGrant, tenant, operation string) (providercontrol.OperationRecord, error) {
	if tenant != grant.TenantID {
		return providercontrol.OperationRecord{}, errors.New("execution operation tenant denied")
	}
	record, err := p.Runtime.LoadProvisionResolutionOperation(ctx, tenant, operation)
	if err != nil {
		return record, err
	}
	return record, p.scopeLease(ctx, grant, tenant, record.Command.LeaseID)
}

func (p *Provider) serve(w http.ResponseWriter, r *http.Request, grant CallerGrant) {
	if p.Database == nil || p.Runtime == nil || p.Actions.LeaseManager == nil || p.Actions.LeaseDecommissioner == nil || p.Power == nil || p.Channel == nil {
		http.Error(w, "native execution unavailable", http.StatusServiceUnavailable)
		return
	}
	var request providerRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "execution request invalid", http.StatusBadRequest)
		return
	}
	ctx, ok := p.admitProviderRequest(w, r, grant, request)
	if !ok {
		return
	}
	call := providerDispatch{Provider: p, w: w, grant: grant, request: request}
	call.dispatch(ctx, r)
}

func denyProviderScope(w http.ResponseWriter) {
	http.Error(w, "execution scope denied", http.StatusForbidden)
}

func (p *Provider) admitProviderRequest(w http.ResponseWriter, r *http.Request, grant CallerGrant, request providerRequest) (context.Context, bool) {
	ctx := r.Context()
	if request.Envelope == nil {
		return ctx, true
	}
	if p.Envelopes == nil {
		denyProviderScope(w)
		return nil, false
	}
	original, parseErr := url.ParseRequestURI(request.Envelope.RequestURI)
	if parseErr != nil {
		denyProviderScope(w)
		return nil, false
	}
	if strings.HasPrefix(original.Path, "/api/v1/monthly-runtimes/") && strings.HasSuffix(original.Path, "/recreate") {
		lease := strings.TrimSuffix(strings.TrimPrefix(original.Path, "/api/v1/monthly-runtimes/"), "/recreate")
		if request.Lease == nil || p.scopeLease(ctx, grant, grant.TenantID, lease) != nil {
			denyProviderScope(w)
			return nil, false
		}
		tx, lookupErr := db.BeginTenantTransaction(ctx, p.Database, grant.TenantID)
		if lookupErr != nil {
			denyProviderScope(w)
			return nil, false
		}
		var sameStack bool
		lookupErr = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM servers WHERE tenant_id=$1 AND lease_id=$2 AND stack_id=$3 AND owner_subject_id=$4)`, grant.TenantID, lease, request.Lease.StackID, grant.OwnerID).Scan(&sameStack)
		_ = tx.Rollback()
		if lookupErr != nil || !sameStack {
			denyProviderScope(w)
			return nil, false
		}
	}
	ctx, err := p.Envelopes.admit(ctx, grant, r.URL.Path, request)
	if err != nil {
		if middleware.IsEdgeHopVerificationFault(err) {
			slog.Warn("execution custody: edge hop verification unavailable", "error", err,
				"reason_code", edgeauth.ErrorCodeEdgeHopUnverifiable, "path", r.URL.Path)
			w.Header().Set("Retry-After", "2")
			w.Header().Set(edgeauth.HeaderErrorCode, edgeauth.ErrorCodeEdgeHopUnverifiable)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, edgeauth.ErrorCodeEdgeHopUnverifiable, http.StatusServiceUnavailable)
			return nil, false
		}
		denyProviderScope(w)
		return nil, false
	}
	return ctx, true
}

type providerDispatch struct {
	*Provider
	w       http.ResponseWriter
	grant   CallerGrant
	request providerRequest
}

func (p *providerDispatch) reply(value any, err error) {
	reply := providerReply{}
	reply.Value, _ = json.Marshal(value)
	if err != nil {
		// Domain reasons are returned only from the existing redacted error
		// contracts; arbitrary database/provider strings never cross this seam.
		reply.Error = "native execution operation denied"
		encodeProviderError(&reply, err)
	}
	_ = json.NewEncoder(p.w).Encode(reply)
}

func (p *providerDispatch) dispatch(ctx context.Context, r *http.Request) {
	action := strings.TrimPrefix(r.URL.Path, remotePath)
	switch action {
	case "provider/provision-waits", "provider/decommission-waits":
		p.waits(ctx, action)
	case "provider/preflight", "provider/create":
		p.lease(ctx, strings.HasSuffix(r.URL.Path, "preflight"))
	case "provider/slot":
		p.slot(ctx)
	case "provider/target", "provider/prepare-target":
		p.target(ctx, action)
	case "provider/decommission":
		p.decommission(ctx)
	case "provider/ready":
		p.ready(ctx)
	case "provider/verify-customer-guest":
		p.verifyGuest(ctx)
	case "provider/admit-customer-guest":
		p.admitGuest(ctx)
	case "provider/cleanup", "provider/protection", "provider/held", "provider/operation":
		p.lookup(ctx, action)
	case "provider/discover", "provider/resolve":
		p.resolveOperation(ctx, action)
	case "provider/power", "provider/latest-power":
		p.power(ctx, action)
	case "provider/ssh-access", "provider/reconnect":
		p.access(ctx, action)
	default:
		http.NotFound(p.w, r)
	}
}

func (p *providerDispatch) waits(ctx context.Context, action string) {
	request, grant := p.request, p.grant
	var err error
	var value any
	switch action {
	case "provider/provision-waits":
		value, err = p.Runtime.Ledger().ListProviderProvisionWaitsForTenant(ctx, grant.TenantID, request.Cursor, request.Limit)
	case "provider/decommission-waits":
		if request.Limit < 1 || request.Limit > 100 || (request.Cursor != "" && request.Cursor != grant.TenantID) {
			denyProviderScope(p.w)
			return
		}
		page := providercontrol.RunnableTenantPage{TenantIDs: []string{}}
		if request.Cursor == "" {
			var due bool
			due, err = p.Runtime.Ledger().DueProviderDecommissionTenant(ctx, grant.TenantID)
			if due {
				page.TenantIDs = append(page.TenantIDs, grant.TenantID)
			}
		}
		value = page
	}

	p.reply(value, err)
}

func (p *providerDispatch) lease(ctx context.Context, preflightOnly bool) {
	request, grant := p.request, p.grant
	var err error
	var value any

	if request.Lease == nil || request.Lease.TenantID != grant.TenantID || request.Lease.OwnerID != grant.OwnerID || request.Lease.OwnerID == "" {
		denyProviderScope(p.w)
		return
	}
	const ownedRecords = "owned-records"
	if grant.DeploymentAdmission != ownedRecords && !grant.admits(request.Lease.TenantID, request.Lease.StackID, request.Lease.OwnerID) {
		denyProviderScope(p.w)
		return
	}
	if preflightOnly {
		preflight, ok := p.Actions.LeaseManager.(jobs.ManagedLeaseAdmissionPreflighter)
		if !ok {
			err = errors.New("native preflight unavailable")
		} else {
			err = preflight.PreflightCreateOrBindLease(ctx, *request.Lease)
		}
	} else {
		if p.scopeDeployment(ctx, grant, request.Lease.TenantID, request.Lease.StackID, request.Lease.OwnerID) != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Actions.LeaseManager.CreateOrBindLease(ctx, *request.Lease)
	}

	p.reply(value, err)
}

func (p *providerDispatch) slot(ctx context.Context) {
	request, grant := p.request, p.grant
	if request.Slot == nil || p.scopeDeployment(ctx, grant, request.Slot.TenantID, request.Slot.StackID, grant.OwnerID) != nil {
		denyProviderScope(p.w)
		return
	}
	resolver, ok := p.Actions.LeaseManager.(jobs.ManagedRuntimeSlotGenerationResolver)
	if !ok {
		p.reply(nil, errors.New("native slot resolver unavailable"))
		return
	}
	p.reply(resolver.ResolveManagedRuntimeSlotGeneration(ctx, *request.Slot))
}

func (p *providerDispatch) target(ctx context.Context, action string) {
	request, grant := p.request, p.grant
	if request.Target == nil || p.scopeDeployment(ctx, grant, request.Target.TenantID, request.Target.StackID, request.Target.OwnerID) != nil || p.scopeLease(ctx, grant, request.Target.TenantID, request.Target.LeaseID) != nil {
		denyProviderScope(p.w)
		return
	}
	if action == "provider/prepare-target" {
		p.reply(p.Channel.PrepareManagedRuntimeTarget(ctx, *request.Target))
		return
	}
	target, err := p.Channel.Targets.ResolveManagedRuntimeTarget(ctx, *request.Target)
	var value any
	if err == nil && target != nil {
		// Only the address projection crosses the seam. In particular no
		// node private key, password or provider-local file path is returned.
		value = &jobs.ManagedRuntimeTarget{Host: target.Host, PublicIP: target.PublicIP, PrivateIP: target.PrivateIP, SSHUser: target.SSHUser, SSHPort: target.SSHPort, SSHHostKey: target.SSHHostKey, Source: "native-execution"}
	}

	p.reply(value, err)
}

func (p *providerDispatch) decommission(ctx context.Context) {
	request, grant := p.request, p.grant
	if request.Decommission == nil || request.Decommission.TenantID != grant.TenantID || request.Decommission.OwnerID != grant.OwnerID || (request.Decommission.StackID == "" && request.Decommission.LeaseID == "") {
		denyProviderScope(p.w)
		return
	}
	if request.Decommission.StackID != "" && p.scopeDeployment(ctx, grant, request.Decommission.TenantID, request.Decommission.StackID, request.Decommission.OwnerID) != nil {
		denyProviderScope(p.w)
		return
	}
	if request.Decommission.LeaseID != "" && p.scopeLease(ctx, grant, request.Decommission.TenantID, request.Decommission.LeaseID) != nil {
		denyProviderScope(p.w)
		return
	}
	p.reply(p.Actions.LeaseDecommissioner.DecommissionManagedLeases(ctx, *request.Decommission))
}

func (p *providerDispatch) ready(ctx context.Context) {
	ready, ok := p.Actions.LeaseDecommissioner.(interface{ ManagedLeaseDecommissionReady(context.Context) error })
	if !ok {
		p.reply(nil, errors.New("native decommission unavailable"))
		return
	}
	p.reply(nil, ready.ManagedLeaseDecommissionReady(ctx))
}

func (p *providerDispatch) verifyGuest(ctx context.Context) {
	request, grant := p.request, p.grant
	if p.scopeDeployment(ctx, grant, request.TenantID, request.StackID, request.OwnerID) != nil || p.scopeLease(ctx, grant, request.TenantID, request.LeaseID) != nil {
		denyProviderScope(p.w)
		return
	}
	verifier, ok := p.Actions.LeaseManager.(interface {
		VerifyCustomerGuest(context.Context, string, string, string, string, string, string) error
	})
	if !ok {
		p.reply(nil, errors.New("native customer guest verifier unavailable"))
		return
	}
	p.reply(nil, verifier.VerifyCustomerGuest(ctx, request.TenantID, request.OwnerID, request.StackID, request.LeaseID, request.ServerID, request.OperationID))
}

func (p *providerDispatch) admitGuest(ctx context.Context) {
	request, grant := p.request, p.grant
	if request.NativeAdmission == nil || p.scopeDeployment(ctx, grant, request.NativeAdmission.TenantID, request.NativeAdmission.Server.StackID, request.NativeAdmission.OwnerSubjectID) != nil {
		denyProviderScope(p.w)
		return
	}
	admission, ok := p.Actions.LeaseManager.(interface {
		AdmitSubstrateGuest(context.Context, providercontrol.NativeProvisionAdmissionRequest) (providercontrol.NativeProvisionAdmissionResult, error)
	})
	if !ok {
		p.reply(nil, errors.New("native customer guest admission unavailable"))
		return
	}
	p.reply(admission.AdmitSubstrateGuest(ctx, *request.NativeAdmission))
}

func (p *providerDispatch) lookup(ctx context.Context, action string) {
	request, grant := p.request, p.grant
	var err error
	var value any
	switch action {
	case "provider/cleanup":
		if p.scopeLease(ctx, grant, request.TenantID, request.LeaseID) != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Runtime.ReadManagedRuntimeCleanup(ctx, request.TenantID, vmlease.LeaseID(request.LeaseID))
	case "provider/protection":
		if request.TenantID != grant.TenantID {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Runtime.ReadCreateProtectionForOffering(ctx, request.TenantID, request.ProviderID, request.Region, request.OfferingID)
	case "provider/held":
		if request.TenantID != grant.TenantID || request.OwnerID != grant.OwnerID {
			denyProviderScope(p.w)
			return
		}
		value, err = providercontrol.HeldManagedRuntimeCapacity(ctx, p.Database, request.TenantID, request.OwnerID)
	case "provider/operation":
		value, err = p.scopeOperation(ctx, grant, request.TenantID, request.OperationID)
	}

	p.reply(value, err)
}

func (p *providerDispatch) resolveOperation(ctx context.Context, action string) {
	request, grant := p.request, p.grant
	var err error
	var value any
	switch action {
	case "provider/discover":
		if request.Discovery == nil || request.Discovery.OperatorSubjectID != grant.OwnerID {
			denyProviderScope(p.w)
			return
		}
		if _, scopeErr := p.scopeOperation(ctx, grant, request.Discovery.TenantID, request.Discovery.OperationID); scopeErr != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Runtime.DiscoverProvisionOperation(ctx, *request.Discovery)
	case "provider/resolve":
		if request.Resolution == nil || request.Resolution.OperatorSubjectID != grant.OwnerID {
			denyProviderScope(p.w)
			return
		}
		if _, scopeErr := p.scopeOperation(ctx, grant, request.Resolution.TenantID, request.Resolution.OperationID); scopeErr != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Runtime.CommitProvisionOperation(ctx, *request.Resolution)
	}

	p.reply(value, err)
}

func (p *providerDispatch) power(ctx context.Context, action string) {
	request, grant := p.request, p.grant
	var err error
	var value any
	switch action {
	case "provider/power":
		if request.Power == nil || request.Power.OwnerID != grant.OwnerID || p.scopeLease(ctx, grant, request.Power.TenantID, request.Power.LeaseID) != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Power.RequestPower(ctx, *request.Power)
	case "provider/latest-power":
		if p.scopeLease(ctx, grant, request.TenantID, request.LeaseID) != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Power.LatestPower(ctx, request.TenantID, request.LeaseID)
	}

	p.reply(value, err)
}

func (p *providerDispatch) access(ctx context.Context, action string) {
	request, grant := p.request, p.grant
	var err error
	var value any
	switch action {
	case "provider/ssh-access":
		if request.SSH == nil || request.SSH.OwnerID != grant.OwnerID || request.SSH.Actor != grant.OwnerID || p.scopeLease(ctx, grant, request.SSH.TenantID, request.SSH.LeaseID, request.SSH.ResourceGenerationID) != nil {
			denyProviderScope(p.w)
			return
		}
		value, err = p.Channel.SetOwnerSSHAccess(ctx, *request.SSH)
	case "provider/reconnect":
		if request.Reconnect == nil || request.Reconnect.OwnerID != grant.OwnerID || p.scopeLease(ctx, grant, request.Reconnect.TenantID, request.Reconnect.LeaseID) != nil {
			denyProviderScope(p.w)
			return
		}
		err = p.Channel.RestartAgent(ctx, *request.Reconnect)
	}

	p.reply(value, err)
}

func (client *Remote) providerCall(ctx context.Context, action string, input providerRequest, output any) error {
	// An order of Homelab's own rests on no request of the owner, also when one
	// happens to run: its plan is read where it is admitted.
	if (action == "preflight" || action == "create") && !input.Lease.OwnOrder {
		input.Envelope = middleware.VerifiedEdgeEnvelopeFromContext(ctx)
	}
	var reply providerReply
	if err := client.call(ctx, "provider/"+action, input, &reply); err != nil {
		return err
	}
	if output != nil && len(reply.Value) > 0 && string(reply.Value) != "null" {
		if err := json.Unmarshal(reply.Value, output); err != nil {
			return errors.New("execution response invalid")
		}
	}
	if reply.Error == "" {
		return nil
	}
	return decodeProviderError(reply)
}
