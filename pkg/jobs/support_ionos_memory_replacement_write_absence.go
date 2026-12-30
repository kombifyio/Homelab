package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

const (
	supportReplacementPhaseCompleted = "completed"
	kombifyMeServiceRouteKind        = "service"
)

// supportReplacementDestination is the durable destination state the provider
// database records for one replacement.
type supportReplacementDestination struct {
	writesObserved bool
	phase          string
	cutoverAt      sql.NullTime
}

func (d supportReplacementDestination) writesRecorded() bool {
	return d.writesObserved || d.cutoverAt.Valid || d.phase == "cutover_verified" || d.phase == "source_decommissioning" || d.phase == supportReplacementPhaseCompleted
}

// VerifyNoDestinationWrites proves that nobody could write on the destination
// yet. People reach it only after the switch, which is recorded before it begins,
// so the record and every address and authority still name the source. What the
// restore put there is the source's own data. Every probe fails closed: an
// unreadable authority is an error, never an absence.
func (o *DefaultSupportReplacementStepOps) VerifyNoDestinationWrites(ctx context.Context, state SupportReplacementState) (bool, error) {
	if o == nil || o.DB == nil {
		return false, fmt.Errorf("support replacement DB is not configured")
	}
	dest, err := o.loadReplacementDestination(ctx, state)
	if err != nil {
		return false, err
	}
	if dest.writesRecorded() {
		return false, nil
	}

	cp, cpErr := o.loadCheckpoint(ctx, state)
	if cpErr != nil && !errors.Is(cpErr, sql.ErrNoRows) {
		return false, fmt.Errorf("load replacement checkpoint: %w", cpErr)
	}

	if o.ControlPlaneDB != nil {
		observed, probeErr := o.controlPlaneObservedDestinationWrite(ctx, state, cp)
		if probeErr != nil {
			return false, probeErr
		}
		if observed {
			return false, nil
		}
	}

	execCtx, _, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return false, err
	}
	routed, err := managedRoutesReachDestination(ctx, state, execCtx)
	if err != nil {
		return false, err
	}
	return !routed, nil
}

func (o *DefaultSupportReplacementStepOps) loadReplacementDestination(ctx context.Context, state SupportReplacementState) (supportReplacementDestination, error) {
	var dest supportReplacementDestination
	err := o.withProviderTenantTx(ctx, state.TenantID, true, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT destination_writes_observed, phase, cutover_verified_at
			FROM managed_runtime_support_replacements
			WHERE tenant_id = $1 AND replacement_id = $2
		`, state.TenantID, state.ReplacementID).Scan(&dest.writesObserved, &dest.phase, &dest.cutoverAt)
	})
	return dest, err
}

// controlPlaneObservedDestinationWrite reads every control-plane authority in
// one transaction and stops at the first one that already names the destination.
func (o *DefaultSupportReplacementStepOps) controlPlaneObservedDestinationWrite(ctx context.Context, state SupportReplacementState, cp SupportReplacementCheckpoint) (bool, error) {
	probes := []func(*sql.Tx) (bool, error){
		func(tx *sql.Tx) (bool, error) { return originCertificateObservedWrite(ctx, tx, state, cp) },
		func(tx *sql.Tx) (bool, error) { return identityAuthorityObservedWrite(ctx, tx, state) },
		func(tx *sql.Tx) (bool, error) { return desiredRoutingObservedWrite(ctx, tx, state) },
	}
	var observedWrite bool
	err := o.withControlPlaneTenantTx(ctx, state.TenantID, true, func(tx *sql.Tx) error {
		for _, probe := range probes {
			observed, err := probe(tx)
			if err != nil {
				return err
			}
			if observed {
				observedWrite = true
				return nil
			}
		}
		return nil
	})
	return observedWrite, err
}

func originCertificateObservedWrite(ctx context.Context, tx *sql.Tx, state SupportReplacementState, cp SupportReplacementCheckpoint) (bool, error) {
	if strings.TrimSpace(cp.DestOriginCertID) == "" {
		return false, nil
	}
	var activeCertID sql.NullString
	if cErr := tx.QueryRowContext(ctx, `
					SELECT certificate_id
					FROM stack_origin_certificates
					WHERE tenant_id = $1 AND stack_id = $2
				`, state.TenantID, state.StackID).Scan(&activeCertID); cErr != nil && !errors.Is(cErr, sql.ErrNoRows) {
		return false, fmt.Errorf("inspect active origin certificate: %w", cErr)
	}
	return activeCertID.Valid && activeCertID.String == cp.DestOriginCertID, nil
}

func identityAuthorityObservedWrite(ctx context.Context, tx *sql.Tx, state SupportReplacementState) (bool, error) {
	if strings.TrimSpace(state.DestinationServerID) == "" {
		return false, nil
	}
	var homelabActive bool
	if hlErr := tx.QueryRowContext(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM homelabs
						WHERE tenant_id = $1 AND identity_authority_server_id = $2 AND deleted_at IS NULL
					)
				`, state.TenantID, state.DestinationServerID).Scan(&homelabActive); hlErr != nil {
		return false, fmt.Errorf("inspect homelab identity authority: %w", hlErr)
	}
	return homelabActive, nil
}

func desiredRoutingObservedWrite(ctx context.Context, tx *sql.Tx, state SupportReplacementState) (bool, error) {
	var routingCount int
	if rErr := tx.QueryRowContext(ctx, `
				SELECT count(*)
				FROM stack_routing_desired
				WHERE tenant_id = $1 AND stack_id = $2 AND (server_id = $3 OR lease_id = $4)
			`, state.TenantID, state.StackID, state.DestinationServerID, state.DestinationLeaseID).Scan(&routingCount); rErr != nil {
		return false, fmt.Errorf("inspect desired routing authority: %w", rErr)
	}
	return routingCount > 0, nil
}

// managedRoutesReachDestination reports whether a kombify.me service route
// already targets the destination's public origin. A stack without a managed
// address, or a destination without a public one, has no such route.
func managedRoutesReachDestination(ctx context.Context, state SupportReplacementState, execCtx supportReplacementExecContext) (bool, error) {
	if !execCtx.UsesManagedKombifyMe || strings.TrimSpace(execCtx.DestPublicIP) == "" {
		return false, nil
	}
	cfg := kombifyme.DefaultConfigFromEnv()
	if strings.TrimSpace(cfg.APIKey) == "" {
		return false, fmt.Errorf("kombify.me readback requires KOMBIFYME API key before rollback")
	}
	destIP := strings.TrimSpace(execCtx.DestPublicIP)
	parsedIP, ipErr := netip.ParseAddr(strings.Trim(destIP, "[]"))
	if ipErr != nil {
		return false, fmt.Errorf("invalid destination public IP %q during write-absence verification: %w", destIP, ipErr)
	}
	wantDestOrigin := normalizedHTTPOrigin("https://" + net.JoinHostPort(parsedIP.String(), "443"))
	addr, addrErr := kombifyme.NewManagedAddress(state.TenantID, state.OwnerSubjectID, state.StackID)
	if addrErr != nil {
		return false, addrErr
	}
	client := kombifyme.NewClient(cfg)
	readback, kmErr := client.Forward(ctx, http.MethodGet, "subdomains?binding_stack_ref="+url.QueryEscape(addr.StackRef), nil, "")
	if kmErr != nil {
		return false, fmt.Errorf("verify kombify.me routes absent for destination: %w", withUpstreamErrorCode(kmErr))
	}
	routes, ok := readback.Body.([]any)
	if !ok {
		return false, fmt.Errorf("kombify.me route readback returned invalid payload")
	}
	return serviceRouteTargets(routes, wantDestOrigin), nil
}

func serviceRouteTargets(routes []any, wantOrigin string) bool {
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil || route["subdomain_kind"] != kombifyMeServiceRouteKind {
			continue
		}
		targetAddr, _ := route["target_addr"].(string)
		if normalizedHTTPOrigin(targetAddr) == wantOrigin {
			return true
		}
	}
	return false
}
