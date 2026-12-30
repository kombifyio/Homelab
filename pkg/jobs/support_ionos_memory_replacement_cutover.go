package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

func (o *DefaultSupportReplacementStepOps) SwitchAddressesAndIdentityAuthority(ctx context.Context, state SupportReplacementState) error {
	if o == nil || o.ControlPlaneDB == nil {
		return fmt.Errorf("support replacement control-plane DB is not configured")
	}
	execCtx, _, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return err
	}

	if execCtx.UsesManagedKombifyMe {
		cfg := kombifyme.DefaultConfigFromEnv()
		if strings.TrimSpace(cfg.APIKey) == "" {
			return fmt.Errorf("kombify.me cutover requires KOMBIFYME API key for managed stack %q", state.StackID)
		}
		if err := o.switchManagedKombifyMeRoutes(ctx, state, execCtx, cfg); err != nil {
			return err
		}
	}

	return o.withControlPlaneTenantTx(ctx, state.TenantID, false, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE homelabs
			SET identity_authority_server_id = $3,
			    identity_authority_stack_id = COALESCE(NULLIF($4, ''), identity_authority_stack_id),
			    identity_authority_observed_at = now(),
			    updated_at = now()
			WHERE tenant_id = $1
			  AND identity_authority_server_id = $2
			  AND deleted_at IS NULL
		`, state.TenantID, state.SourceServerID, state.DestinationServerID, state.StackID); err != nil {
			return fmt.Errorf("update homelab identity authority server pointer: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE stack_routing_desired
			SET server_id = $4,
			    lease_id = $5,
			    revision = revision + 1,
			    updated_at = now()
			WHERE tenant_id = $1
			  AND stack_id = $2
			  AND server_id = $3
		`, state.TenantID, state.StackID, state.SourceServerID, state.DestinationServerID, state.DestinationLeaseID); err != nil {
			return fmt.Errorf("update stack_routing_desired target server/lease: %w", err)
		}
		return nil
	})
}

func (o *DefaultSupportReplacementStepOps) switchManagedKombifyMeRoutes(
	ctx context.Context,
	state SupportReplacementState,
	execCtx supportReplacementExecContext,
	cfg kombifyme.Config,
) error {
	address, err := kombifyme.NewManagedAddress(state.TenantID, state.OwnerSubjectID, state.StackID)
	if err != nil {
		return err
	}
	client := kombifyme.NewClient(cfg)
	readback, err := client.Forward(ctx, http.MethodGet, "subdomains?binding_stack_ref="+url.QueryEscape(address.StackRef), nil, "")
	if err != nil {
		return fmt.Errorf("read existing kombify.me routes: %w", withUpstreamErrorCode(err))
	}
	routes, ok := readback.Body.([]any)
	if !ok || len(routes) == 0 {
		return fmt.Errorf("kombify.me route cutover expected registered routes for stack %q, found none", state.StackID)
	}
	destIP := strings.TrimSpace(execCtx.DestPublicIP)
	parsedIP, ipErr := netip.ParseAddr(strings.Trim(destIP, "[]"))
	if ipErr != nil || !parsedIP.IsGlobalUnicast() || parsedIP.IsPrivate() || parsedIP.IsLoopback() || parsedIP.IsLinkLocalUnicast() || parsedIP.IsMulticast() {
		return fmt.Errorf("kombify.me cutover requires a public destination server IP (got %q)", destIP)
	}
	destTarget := &ManagedRuntimeTarget{PublicIP: parsedIP.String()}
	destOrigin := "https://" + net.JoinHostPort(parsedIP.String(), "443")

	var baseName, layout string
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil || route["subdomain_kind"] != "base" {
			continue
		}
		baseName, _ = route["name"].(string)
		layout, _ = route["layout"].(string)
		if baseName != "" {
			break
		}
	}
	if baseName == "" {
		return fmt.Errorf("kombify.me route cutover found no base route for stack %q", state.StackID)
	}
	var services []stackKitAddressPlanService
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil || route["subdomain_kind"] != "service" {
			continue
		}
		name, _ := route["name"].(string)
		fqdn, _ := route["fqdn"].(string)
		svcKey := strings.TrimPrefix(name, baseName+"-")
		if layout == managedAddressLayoutZone || strings.Contains(name, ".") {
			svcKey = strings.SplitN(name, ".", 2)[0]
		}
		if svcKey != "" && fqdn != "" {
			services = append(services, stackKitAddressPlanService{ServiceKey: svcKey, Host: fqdn})
		}
	}
	if len(services) == 0 {
		return fmt.Errorf("kombify.me route cutover found no service routes for stack %q", state.StackID)
	}
	plan := stackKitAddressPlan{
		APIVersion:      stackKitAddressPlanV1,
		Provider:        addressModeKombifyMe,
		StackName:       execCtx.StackName,
		Domain:          addressModeKombifyMeDomain,
		SubdomainPrefix: baseName,
		Services:        services,
	}
	if layout == managedAddressLayoutZone {
		plan.RegisteredZone = baseName + "." + addressModeKombifyMeDomain
	}
	if _, err := allocateManagedAddressPlan(ctx, plan, destTarget, address); err != nil {
		return fmt.Errorf("switch kombify.me addresses to destination %s: %w", destOrigin, err)
	}
	return verifyKombifyMeRoutesTarget(ctx, client, address, destOrigin)
}

func verifyKombifyMeRoutesTarget(ctx context.Context, client *kombifyme.Client, address kombifyme.ManagedAddress, destOrigin string) error {
	wantOrigin := normalizedHTTPOrigin(destOrigin)
	verifyResp, err := client.Forward(ctx, http.MethodGet, "subdomains?binding_stack_ref="+url.QueryEscape(address.StackRef), nil, "")
	if err != nil {
		return fmt.Errorf("verify kombify.me route cutover readback: %w", withUpstreamErrorCode(err))
	}
	routes, ok := verifyResp.Body.([]any)
	if !ok {
		return fmt.Errorf("kombify.me route readback returned invalid payload")
	}
	serviceCount := 0
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil || route["subdomain_kind"] != "service" {
			continue
		}
		serviceCount++
		targetAddr, _ := route["target_addr"].(string)
		if normalizedHTTPOrigin(targetAddr) != wantOrigin {
			name, _ := route["name"].(string)
			return fmt.Errorf("kombify.me route %q still points to %q instead of %q", name, targetAddr, destOrigin)
		}
	}
	if serviceCount == 0 {
		return fmt.Errorf("kombify.me route verification found zero service routes for stack %q", address.StackRef)
	}
	return nil
}

func (o *DefaultSupportReplacementStepOps) VerifyLiveCutover(ctx context.Context, state SupportReplacementState, destAgentID string) error {
	execCtx, cp, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return err
	}
	if cp.DestinationPlanHash == "" {
		return fmt.Errorf("live cutover verify requires destination plan hash")
	}
	verifyCmd := execCtx.command(freshCommandID(state.ReplacementID+"-verify-live"), agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY, execCtx.DestinationSpecPath, stackKitReadCommandTimeout)
	verifyCmd.ExpectedPlanHash = cp.DestinationPlanHash
	res, err := o.validateAndSend(ctx, state.TenantID, destAgentID, verifyCmd)
	if err != nil {
		return err
	}
	if _, err := stackkitcommand.ParseVerifyPlanEvidence(verifyCmd, res); err != nil {
		return fmt.Errorf("admit live verify plan evidence: %w", err)
	}
	if execCtx.UsesManagedKombifyMe {
		cfg := kombifyme.DefaultConfigFromEnv()
		if strings.TrimSpace(cfg.APIKey) == "" {
			return fmt.Errorf("live cutover verify requires KOMBIFYME API key for managed stack %q", state.StackID)
		}
		destIP := strings.TrimSpace(execCtx.DestPublicIP)
		parsedIP, ipErr := netip.ParseAddr(strings.Trim(destIP, "[]"))
		if ipErr != nil || !parsedIP.IsGlobalUnicast() || parsedIP.IsPrivate() || parsedIP.IsLoopback() || parsedIP.IsLinkLocalUnicast() || parsedIP.IsMulticast() {
			return fmt.Errorf("live cutover verify requires a valid public destination IP (got %q)", execCtx.DestPublicIP)
		}
		addr, err := kombifyme.NewManagedAddress(state.TenantID, state.OwnerSubjectID, state.StackID)
		if err != nil {
			return err
		}
		if err := verifyKombifyMeRoutesTarget(ctx, kombifyme.NewClient(cfg), addr, "https://"+net.JoinHostPort(parsedIP.String(), "443")); err != nil {
			return err
		}
	}
	return nil
}

func (o *DefaultSupportReplacementStepOps) FinalizeCutoverCustody(ctx context.Context, state SupportReplacementState) error {
	cp, err := o.loadCheckpoint(ctx, state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load checkpoint for cutover finalization: %w", err)
	}
	if cp.DestOriginCertID != "" && o.OriginCertificates != nil {
		expiresOn, parseErr := time.Parse(time.RFC3339, cp.DestOriginCertNotAfter)
		if parseErr != nil {
			expiresOn = time.Now().UTC().Add(365 * 24 * time.Hour)
		}
		destCert := originca.Certificate{
			ID:        cp.DestOriginCertID,
			Hosts:     append([]string(nil), cp.DestOriginCertHosts...),
			ExpiresOn: expiresOn,
		}
		if err := o.OriginCertificates.Track(ctx, state.TenantID, state.StackID, destCert); err != nil {
			return fmt.Errorf("promote destination origin certificate custody: %w", err)
		}
		if err := o.OriginCertificates.CompleteInstall(ctx, state.TenantID, state.StackID, cp.DestOriginCertID, cp.DestOriginCertSHA256, time.Now().UTC()); err != nil {
			return fmt.Errorf("complete destination origin certificate cutover: %w", err)
		}
	}
	// The store of the copies stays the home's, the key of the source to it ends
	// here. The first copy of the destination gets one of its own.
	if o.Copies == nil {
		return errSupportReplacementCopiesMissing
	}
	if err := o.Copies.HandOverStore(ctx, state.TenantID, state.StackID); err != nil {
		return fmt.Errorf("hand the store of the copies over to the destination: %w", err)
	}
	return nil
}
