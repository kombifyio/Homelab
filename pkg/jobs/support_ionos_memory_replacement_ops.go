package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// DefaultSupportReplacementStepOps composes Homelab's real Postgres, Guard/Agent,
// Wallet delivery, address registration, homelab identity authority, and native
// lease decommission subsystems without fake fallbacks.
type DefaultSupportReplacementStepOps struct {
	DB             *sql.DB
	ControlPlaneDB *sql.DB
	Sender         StackKitCommandSender
	Decommissioner ManagedLeaseDecommissioner
	Inventory      ManagedStackKitInventoryBuilder
	AdvancedIssuer AdvancedIssuer
	// Copies and RemoteCopies are the store of the home's copies and its record.
	Copies             SupportReplacementCopies
	RemoteCopies       RemoteCopyLedger
	OriginCertificates *originca.Service
	StackKitLifecycle  StackKitLifecycleConfig
	ReleaseResolver    func(ctx context.Context, tenantID, stackID string) (*stackkitrelease.Release, error)
	EnrollmentTimeout  time.Duration
}

type supportReplacementExecContext struct {
	Release            stackkitrelease.Release
	ReleasePin         *agentpb.StackKitReleasePin
	StackKit           string
	StackName          string
	StackKitInstanceID string
	SpecPath           string
	BoundSpecPath      string
	// DestinationSpecPath is the StackSpec the copy brought, or SpecPath until
	// then.
	DestinationSpecPath  string
	AddressPrefix        string
	RouteHosts           []string
	UsesManagedKombifyMe bool
	StoppableServices    []string
	LocalBinding         localExecutionBinding
	SourceAgentID        string
	SourcePublicIP       string
	DestPublicIP         string
}

func (o *DefaultSupportReplacementStepOps) withProviderTenantTx(
	ctx context.Context,
	tenantID string,
	readOnly bool,
	fn func(tx *sql.Tx) error,
) error {
	if o == nil || o.DB == nil {
		return fmt.Errorf("support replacement providerControl DB is not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("tenant_id is required for provider-control transaction")
	}
	tx, err := o.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return fmt.Errorf("begin provider-control transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return fmt.Errorf("set provider-control app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit provider-control transaction: %w", err)
	}
	committed = true
	return nil
}

func (o *DefaultSupportReplacementStepOps) withControlPlaneTenantTx(
	ctx context.Context,
	tenantID string,
	readOnly bool,
	fn func(tx *sql.Tx) error,
) error {
	if o == nil || o.ControlPlaneDB == nil {
		return fmt.Errorf("support replacement control-plane DB is not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("tenant_id is required for control-plane transaction")
	}
	tx, err := tenantcontext.Begin(ctx, o.ControlPlaneDB, &sql.TxOptions{ReadOnly: readOnly}, tenantID)
	if err != nil {
		return fmt.Errorf("begin control-plane tenant transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit control-plane tenant transaction: %w", err)
	}
	committed = true
	return nil
}

func (o *DefaultSupportReplacementStepOps) loadCheckpoint(ctx context.Context, state SupportReplacementState) (SupportReplacementCheckpoint, error) {
	var cp SupportReplacementCheckpoint
	if len(state.CheckpointJSON) > 0 && string(state.CheckpointJSON) != "{}" {
		_ = json.Unmarshal(state.CheckpointJSON, &cp)
	}
	if o == nil || o.DB == nil {
		return cp, nil
	}
	var raw []byte
	err := o.withProviderTenantTx(ctx, state.TenantID, true, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COALESCE(checkpoint_json, '{}'::jsonb)
			FROM managed_runtime_support_replacements
			WHERE tenant_id = $1 AND replacement_id = $2
		`, state.TenantID, state.ReplacementID).Scan(&raw)
	})
	if err != nil {
		return cp, err
	}
	if len(raw) > 0 {
		var dbCP SupportReplacementCheckpoint
		if err := json.Unmarshal(raw, &dbCP); err == nil {
			cp = dbCP
		}
	}
	return cp, nil
}

func (o *DefaultSupportReplacementStepOps) persistCheckpoint(ctx context.Context, state SupportReplacementState, cp SupportReplacementCheckpoint) error {
	if o == nil || o.DB == nil {
		return nil
	}
	encoded, err := json.Marshal(cp)
	if err != nil {
		return fmt.Errorf("encode support replacement checkpoint: %w", err)
	}
	return o.withProviderTenantTx(ctx, state.TenantID, false, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			UPDATE managed_runtime_support_replacements
			SET checkpoint_json = COALESCE(checkpoint_json, '{}'::jsonb) || $3::jsonb
			WHERE tenant_id = $1 AND replacement_id = $2
		`, state.TenantID, state.ReplacementID, string(encoded))
		return execErr
	})
}

func (o *DefaultSupportReplacementStepOps) resolveRelease(ctx context.Context, tenantID, stackID string) (*stackkitrelease.Release, error) {
	if o != nil && o.ReleaseResolver != nil {
		return o.ReleaseResolver(ctx, tenantID, stackID)
	}
	return TargetStackKitReleaseForStack(ctx, tenantID, stackID)
}

func (o *DefaultSupportReplacementStepOps) loadExecContext(ctx context.Context, state SupportReplacementState, needSourceAgent bool) (supportReplacementExecContext, SupportReplacementCheckpoint, error) {
	cp, err := o.loadCheckpoint(ctx, state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return supportReplacementExecContext{}, cp, fmt.Errorf("load support replacement checkpoint: %w", err)
	}
	release, err := o.resolveRelease(ctx, state.TenantID, state.StackID)
	if err != nil {
		return supportReplacementExecContext{}, cp, fmt.Errorf("resolve pinned StackKits release: %w", err)
	}
	if release == nil {
		return supportReplacementExecContext{}, cp, fmt.Errorf("pinned StackKits release is not configured")
	}
	pin := grpcserver.StackKitReleasePinFor(*release)
	if err := stackkitcommand.ValidateReleasePin(pin); err != nil {
		return supportReplacementExecContext{}, cp, fmt.Errorf("invalid StackKits release pin: %w", err)
	}

	execCtx := supportReplacementExecContext{
		Release:            *release,
		ReleasePin:         pin,
		StackKit:           firstNonEmpty(cp.StackKit, "cloud-kit"),
		StackName:          firstNonEmpty(cp.StackName, state.StackID),
		StackKitInstanceID: cp.StackKitInstanceID,
		SpecPath:           firstNonEmpty(cp.SpecPath, defaultStackKitSpecPath),
		BoundSpecPath:      cp.BoundSpecPath,
		RouteHosts:         append([]string(nil), cp.RouteHosts...),
		StoppableServices:  append([]string(nil), cp.StoppableServices...),
	}

	if o.DB != nil {
		if err := o.withProviderTenantTx(ctx, state.TenantID, true, func(tx *sql.Tx) error {
			var srcWorker sql.NullString
			var srcMetaRaw, srcLeaseRaw []byte
			if err := tx.QueryRowContext(ctx, `
				SELECT s.worker_id, COALESCE(s.metadata_json, '{}'::jsonb), COALESCE(l.lease_json, '{}'::jsonb)
				FROM techstack_vm_leases l
				LEFT JOIN servers s ON s.tenant_id = l.tenant_id AND s.id = $3
				WHERE l.tenant_id = $1 AND l.id = $2
			`, state.TenantID, state.SourceLeaseID, state.SourceServerID).Scan(&srcWorker, &srcMetaRaw, &srcLeaseRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("load source server and lease context: %w", err)
			}
			if srcWorker.Valid {
				execCtx.SourceAgentID = strings.TrimSpace(srcWorker.String)
			}
			execCtx.SourcePublicIP = extractRuntimePublicIP(srcMetaRaw, srcLeaseRaw)
			if len(srcLeaseRaw) > 0 {
				var leaseDoc struct {
					Metadata map[string]string `json:"metadata"`
				}
				if json.Unmarshal(srcLeaseRaw, &leaseDoc) == nil {
					if v := NormalizeStackKitRef(leaseDoc.Metadata["stackkit"]); v != "" {
						execCtx.StackKit = v
					}
					if v := strings.TrimSpace(leaseDoc.Metadata["stack_name"]); v != "" {
						execCtx.StackName = v
					}
					if len(cp.StoppableServices) == 0 {
						execCtx.StoppableServices = filterStoppableServiceKeys(strings.Split(leaseDoc.Metadata["requested_services"], ","))
					}
				}
			}
			if strings.TrimSpace(state.DestinationServerID) != "" {
				var dstMetaRaw, dstLeaseRaw []byte
				if err := tx.QueryRowContext(ctx, `
					SELECT COALESCE(s.metadata_json, '{}'::jsonb), COALESCE(l.lease_json, '{}'::jsonb)
					FROM servers s
					LEFT JOIN techstack_vm_leases l ON l.tenant_id = s.tenant_id AND l.id = s.lease_id
					WHERE s.tenant_id = $1 AND s.id = $2
				`, state.TenantID, state.DestinationServerID).Scan(&dstMetaRaw, &dstLeaseRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("load destination server metadata: %w", err)
				}
				execCtx.DestPublicIP = extractRuntimePublicIP(dstMetaRaw, dstLeaseRaw)
			}
			return nil
		}); err != nil {
			return supportReplacementExecContext{}, cp, err
		}
	}

	if o.ControlPlaneDB != nil {
		if err := o.withControlPlaneTenantTx(ctx, state.TenantID, true, func(tx *sql.Tx) error {
			var stackName, instanceID string
			var configRaw, servicesRaw []byte
			if err := tx.QueryRowContext(ctx, `
				SELECT COALESCE(name, ''), COALESCE(stackkit_instance_id, ''),
				       COALESCE(config_json, '{}'::jsonb), COALESCE(services_json, '[]'::jsonb)
				FROM stacks
				WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
			`, state.TenantID, state.StackID).Scan(&stackName, &instanceID, &configRaw, &servicesRaw); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("load control-plane stack metadata: %w", err)
			}
			if strings.TrimSpace(stackName) != "" {
				execCtx.StackName = strings.TrimSpace(stackName)
			}
			if strings.TrimSpace(instanceID) != "" {
				execCtx.StackKitInstanceID = strings.TrimSpace(instanceID)
			}
			var configDoc map[string]interface{}
			var explicitDomain string
			var hasKombifyMeBinding bool
			if json.Unmarshal(configRaw, &configDoc) == nil && configDoc != nil {
				if rawSpec, ok := configDoc["stack_spec_v2"]; ok && rawSpec != nil {
					if specMap, ok := rawSpec.(map[string]interface{}); ok && specMap != nil {
						// The order of the server names only what it began with. The saved
						// setup names every application there is now.
						if workloads := specWorkloads(specMap); len(cp.StoppableServices) == 0 && len(workloads) > 0 {
							execCtx.StoppableServices = filterStoppableServiceKeys(workloads)
						}
						if d, dErr := stackSpecDomainBase(specMap); dErr == nil {
							explicitDomain = strings.ToLower(strings.TrimSpace(d))
						}
					}
				}
				if binding, ok := DecodeStackKitRolloutBinding(configDoc[StackKitRolloutBindingResultField]); ok {
					if binding.StackKit != "" {
						execCtx.StackKit = NormalizeStackKitRef(binding.StackKit)
					}
					if binding.SpecPath != "" {
						execCtx.SpecPath = binding.SpecPath
					}
					if binding.BoundSpecPath != "" {
						execCtx.BoundSpecPath = binding.BoundSpecPath
					}
				}
				if prefix := strings.TrimSpace(stringFromInterface(configDoc[metadataKeyKombifyMeAddressPrefix])); prefix != "" {
					execCtx.AddressPrefix = prefix
					hasKombifyMeBinding = true
				}
				addrMode := strings.TrimSpace(firstNonEmpty(
					stringFromInterface(configDoc[metadataKeyAddressMode]),
					stringFromInterface(configDoc[metadataKeyRequestedAddressMode]),
				))
				kmStatus := strings.TrimSpace(stringFromInterface(configDoc[metadataKeyKombifyMeAddressStatus]))
				addrZone := strings.TrimSpace(stringFromInterface(configDoc[metadataKeyKombifyMeAddressZone]))
				if strings.EqualFold(addrMode, addressModeKombifyMe) || strings.EqualFold(kmStatus, "registered") || addrZone != "" {
					hasKombifyMeBinding = true
				}
				if len(execCtx.RouteHosts) == 0 {
					var rawHosts []string
					if rawList := stringListFromInterface(configDoc[metadataKeyKombifyMeRouteHosts]); len(rawList) > 0 {
						rawHosts = rawList
					} else if rawStr := strings.TrimSpace(stringFromInterface(configDoc[metadataKeyKombifyMeRouteHosts])); rawStr != "" {
						rawHosts = splitMetadataList(rawStr)
					}
					if len(rawHosts) > 0 {
						if normalized, normErr := originca.NormalizeHosts(rawHosts); normErr == nil {
							execCtx.RouteHosts = normalized
						}
					}
				}
			}
			if explicitDomain == addressModeKombifyMeDomain || strings.HasSuffix(explicitDomain, "."+addressModeKombifyMeDomain) ||
				hasKombifyMeBinding || len(execCtx.RouteHosts) > 0 || len(cp.DestOriginCertHosts) > 0 || explicitDomain == "" {
				execCtx.UsesManagedKombifyMe = true
			}
			if len(execCtx.StoppableServices) == 0 && len(servicesRaw) > 0 {
				var servicesList []string
				if json.Unmarshal(servicesRaw, &servicesList) == nil {
					execCtx.StoppableServices = filterStoppableServiceKeys(servicesList)
				}
			}
			return nil
		}); err != nil {
			return supportReplacementExecContext{}, cp, err
		}
	}

	execCtx.DestinationSpecPath = firstNonEmpty(cp.DestinationSpecPath, execCtx.SpecPath)
	if execCtx.StackKitInstanceID == "" {
		execCtx.StackKitInstanceID = execCtx.StackName
	}
	if cp.LocalSiteRef != "" && cp.LocalNodeRef != "" && cp.LocalExecutionChannelRef != "" {
		execCtx.LocalBinding = localExecutionBinding{
			SiteRef:             cp.LocalSiteRef,
			NodeRef:             cp.LocalNodeRef,
			ExecutionChannelRef: cp.LocalExecutionChannelRef,
		}
	} else {
		binding, bindErr := localExecutionBindingFor(execCtx.StackKit)
		if bindErr != nil {
			return supportReplacementExecContext{}, cp, bindErr
		}
		execCtx.LocalBinding = binding
	}
	if needSourceAgent && execCtx.SourceAgentID == "" {
		return supportReplacementExecContext{}, cp, fmt.Errorf("source server %q has no enrolled worker_id", state.SourceServerID)
	}
	if len(cp.RouteHosts) > 0 || len(cp.DestOriginCertHosts) > 0 || execCtx.AddressPrefix != "" {
		execCtx.UsesManagedKombifyMe = true
	}
	if o.ControlPlaneDB == nil && !execCtx.UsesManagedKombifyMe {
		// Without ControlPlaneDB metadata, managed cloud runtimes default to kombify.me.
		execCtx.UsesManagedKombifyMe = true
	}
	if execCtx.UsesManagedKombifyMe && len(execCtx.RouteHosts) == 0 {
		if cfg := kombifyme.DefaultConfigFromEnv(); strings.TrimSpace(cfg.APIKey) != "" {
			hosts, kmErr := resolveKombifyMeRouteHosts(ctx, state, cfg)
			if kmErr != nil {
				return supportReplacementExecContext{}, cp, fmt.Errorf("resolve kombify.me route hosts: %w", kmErr)
			}
			execCtx.RouteHosts = hosts
		}
	}
	return execCtx, cp, nil
}

func resolveKombifyMeRouteHosts(ctx context.Context, state SupportReplacementState, cfg kombifyme.Config) ([]string, error) {
	address, err := kombifyme.NewManagedAddress(state.TenantID, state.OwnerSubjectID, state.StackID)
	if err != nil {
		return nil, err
	}
	client := kombifyme.NewClient(cfg)
	readback, err := client.Forward(ctx, http.MethodGet, "subdomains?binding_stack_ref="+url.QueryEscape(address.StackRef), nil, "")
	if err != nil {
		return nil, fmt.Errorf("read existing kombify.me routes: %w", withUpstreamErrorCode(err))
	}
	routes, ok := readback.Body.([]any)
	if !ok || len(routes) == 0 {
		return nil, nil
	}
	var rawHosts []string
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil || route["subdomain_kind"] != "service" {
			continue
		}
		if fqdn := strings.TrimSpace(stringFromInterface(route["fqdn"])); fqdn != "" {
			rawHosts = append(rawHosts, fqdn)
		}
	}
	if len(rawHosts) == 0 {
		return nil, nil
	}
	return originca.NormalizeHosts(rawHosts)
}

func extractRuntimePublicIP(metaRaw, leaseRaw []byte) string {
	var meta map[string]any
	if len(metaRaw) > 0 && json.Unmarshal(metaRaw, &meta) == nil && meta != nil {
		for _, key := range []string{"runtime_public_ip", "public_ip", "node_public_ip"} {
			if ip := strings.TrimSpace(stringFromInterface(meta[key])); ip != "" {
				return ip
			}
		}
		if host, ok := meta["host"].(map[string]any); ok {
			if ip := strings.TrimSpace(stringFromInterface(host["public_ip"])); ip != "" {
				return ip
			}
		}
	}
	var leaseDoc struct {
		Metadata map[string]string `json:"metadata"`
		Resource struct {
			PublicIP string `json:"public_ip"`
		} `json:"resource"`
	}
	if len(leaseRaw) > 0 && json.Unmarshal(leaseRaw, &leaseDoc) == nil {
		for _, cand := range []string{leaseDoc.Resource.PublicIP, leaseDoc.Metadata["runtime_public_ip"], leaseDoc.Metadata["public_ip"]} {
			if strings.TrimSpace(cand) != "" {
				return strings.TrimSpace(cand)
			}
		}
	}
	return ""
}

// specWorkloads are the applications a StackSpec v2 runs. StackKits controls
// each of them under this name.
func specWorkloads(spec map[string]interface{}) []string {
	workloads, _ := spec["workloads"].(map[string]interface{})
	maps.DeleteFunc(workloads, func(_ string, workload interface{}) bool { return !stackKitServiceEnabled(workload) })
	return slices.Sorted(maps.Keys(workloads))
}

func filterStoppableServiceKeys(keys []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range keys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		// Per cmd/stackkit/commands/service.go:26-32, base, id (PocketID), and auth (TinyAuth) cannot be stopped.
		if k == "base" || k == "id" || k == "auth" {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// command addresses one typed StackKits command to the home on either server.
func (c supportReplacementExecContext) command(id string, operation agentpb.StackKitOperation, specPath string, timeout time.Duration) *agentpb.StackKitCommand {
	return &agentpb.StackKitCommand{
		CommandId:                id,
		Operation:                operation,
		WorkingDirectory:         defaultStackKitNodeWorkspace,
		SpecPath:                 specPath,
		TimeoutSeconds:           int32(timeout.Seconds()),
		Release:                  c.ReleasePin,
		LocalSiteRef:             c.LocalBinding.SiteRef,
		LocalNodeRef:             c.LocalBinding.NodeRef,
		LocalExecutionChannelRef: c.LocalBinding.ExecutionChannelRef,
		Stackkit:                 c.StackKit,
		StackName:                c.StackName,
		StackkitInstanceId:       c.StackKitInstanceID,
	}
}

// freshCommandID names a command that has to run again in a later round of the
// same move. Every other command answers from its record then.
func freshCommandID(id string) string {
	return fmt.Sprintf("%s-%d", id, time.Now().UnixNano())
}
