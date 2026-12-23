// Package proxmoxhomegraph projects Proxmox hypervisor hosts and their QEMU VMs
// (both kombify-managed and observed) from Homelab to Cloud Home Graph via
// Gateway's dedicated Homelab service-auth ingest endpoint (platform-184qg0.6).
//
// Dispatch is strictly best-effort and non-blocking so a transient Gateway or
// Cloud outage never disrupts Proxmox Guard heartbeats or VM rollout.
package proxmoxhomegraph

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kombifyio/homelab/internal/substrate"
	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/logger"
)

const (
	maxProjectedGuests    = wikisource.MaxSubstrateGuests
	maxConcurrentDispatch = 4
	projectionTimeout     = 15 * time.Second
	dedupeTTL             = 10 * time.Minute
	maxCacheEntries       = 1024
)

var (
	validConnectNodeID = regexp.MustCompile(`^tsn_[0-9A-HJKMNP-TV-Z]{26}$`)
	validServerID      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	validPVENode       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	validProxmoxVer    = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+~-]{0,31}$`)
	validGuestStatus   = regexp.MustCompile(`^[a-z]{1,16}$`)
)

// Sender pushes one owner-scoped Proxmox Home Graph projection to Gateway.
type Sender interface {
	ProjectProxmoxHomeGraph(
		ctx context.Context,
		ownerSubject, connectTenantID string,
		payload guardreach.ProxmoxHomeGraphPayload,
	) (*guardreach.ProxmoxHomeGraphResult, error)
}

type cacheEntry struct {
	digest string
	at     time.Time
}

// Projector builds and dispatches Proxmox Home Graph projections asynchronously.
type Projector struct {
	db            *sql.DB
	sender        Sender
	systemContext func(context.Context) context.Context
	log           *logger.Logger
	sem           chan struct{}

	mu    sync.Mutex
	cache map[string]cacheEntry
}

// New creates a Projector. Returns nil when database or Gateway sender is
// unavailable (for example in local/self-hosted editions without Cloud custody).
func New(db *sql.DB, sender Sender, systemContext func(context.Context) context.Context, log *logger.Logger) *Projector {
	if db == nil || sender == nil {
		return nil
	}
	return &Projector{
		db:            db,
		sender:        sender,
		systemContext: systemContext,
		log:           log,
		sem:           make(chan struct{}, maxConcurrentDispatch),
		cache:         make(map[string]cacheEntry, 32),
	}
}

// Trigger schedules a best-effort asynchronous projection for one Proxmox host.
// It never blocks the caller and never returns an error to Guard heartbeat or
// VM rollout paths.
func (p *Projector) Trigger(tenantID, ownerSubjectID, substrateServerID string) {
	if p == nil {
		return
	}
	tenant := strings.TrimSpace(tenantID)
	owner := strings.TrimSpace(ownerSubjectID)
	serverID := strings.TrimSpace(substrateServerID)
	if tenant == "" || owner == "" || !validServerID.MatchString(serverID) {
		return
	}
	select {
	case p.sem <- struct{}{}:
		go func() {
			defer func() { <-p.sem }()
			ctx, cancel := context.WithTimeout(context.Background(), projectionTimeout)
			defer cancel()
			if p.systemContext != nil {
				ctx = p.systemContext(ctx)
			}
			p.projectOnce(ctx, tenant, owner, serverID)
		}()
	default:
		// Bounded concurrency: drop redundant trigger while in-flight slots are full;
		// the next substrate heartbeat will project the latest state.
	}
}

func (p *Projector) projectOnce(ctx context.Context, tenantID, ownerSubjectID, substrateServerID string) {
	connectTenantID, payload, ok, err := p.buildPayload(ctx, tenantID, ownerSubjectID, substrateServerID)
	if err != nil {
		if p.log != nil {
			p.log.Warn("proxmox_home_graph_build_failed", "server_id", substrateServerID, "error", err.Error())
		}
		return
	}
	if !ok {
		return
	}

	cacheKey := tenantID + "|" + ownerSubjectID + "|" + substrateServerID
	digest := payloadDigest(ownerSubjectID, connectTenantID, payload)
	now := time.Now()
	if p.recentlyProjected(cacheKey, digest, now) {
		return
	}

	if _, err := p.sender.ProjectProxmoxHomeGraph(ctx, ownerSubjectID, connectTenantID, payload); err != nil {
		var gwErr *guardreach.GatewayError
		if errors.As(err, &gwErr) && !gwErr.Retryable {
			// Negative-cache permanent 4xx refusals (e.g. 400/403/409) until
			// state changes or dedupeTTL expires so heartbeats do not hammer
			// Gateway D1 replay or Cloud JTI storage.
			p.recordProjected(cacheKey, digest, now)
		}
		if p.log != nil {
			p.log.Warn("proxmox_home_graph_projection_failed", "server_id", substrateServerID, "error", err.Error())
		}
		return
	}
	p.recordProjected(cacheKey, digest, now)
}

func (p *Projector) buildPayload(
	ctx context.Context,
	tenantID, ownerSubjectID, substrateServerID string,
) (string, guardreach.ProxmoxHomeGraphPayload, bool, error) {
	var empty guardreach.ProxmoxHomeGraphPayload
	tx, err := tenantcontext.Database(ctx, p.db).BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", empty, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return "", empty, false, err
	}

	var hostName, serverOwner, nodeRole string
	var substrateInventoryRaw []byte
	err = tx.QueryRowContext(ctx, `
		SELECT name,
		       COALESCE(owner_subject_id, ''),
		       COALESCE(metadata_json->>'server_node_role', ''),
		       metadata_json->'substrate_inventory'
		FROM servers
		WHERE tenant_id = $1
		  AND id = $2
		  AND lifecycle_state <> 'decommissioned'`,
		tenantID, substrateServerID,
	).Scan(&hostName, &serverOwner, &nodeRole, &substrateInventoryRaw)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", empty, false, nil
		}
		return "", empty, false, err
	}
	if nodeRole != "substrate" {
		return "", empty, false, nil
	}
	resolvedOwner := strings.TrimSpace(serverOwner)
	if resolvedOwner == "" || resolvedOwner != ownerSubjectID {
		return "", empty, false, nil
	}

	// Read active managed guest placements from immutable custody records.
	type managedGuest struct {
		guestID    int
		serverID   string
		serverName string
	}
	managedByGuestID := make(map[int]managedGuest, 8)
	managedServerIDs := make([]string, 0, 8)
	rows, err := tx.QueryContext(ctx, `
		SELECT g.guest_id, g.server_id, COALESCE(gs.name, '')
		FROM substrate_guest_leases g
		JOIN servers gs ON gs.tenant_id = g.tenant_id AND gs.id = g.server_id
		WHERE g.tenant_id = $1
		  AND g.substrate_server_id = $2
		  AND gs.owner_subject_id = $3
		  AND gs.lifecycle_state <> 'decommissioned'
		ORDER BY g.guest_id, g.server_id`,
		tenantID, substrateServerID, resolvedOwner,
	)
	if err != nil {
		return "", empty, false, err
	}
	for rows.Next() {
		var item managedGuest
		if scanErr := rows.Scan(&item.guestID, &item.serverID, &item.serverName); scanErr != nil {
			_ = rows.Close()
			return "", empty, false, scanErr
		}
		if item.guestID < 100 || item.guestID > 999999999 {
			continue
		}
		if _, exists := managedByGuestID[item.guestID]; !exists {
			managedByGuestID[item.guestID] = item
			if validServerID.MatchString(item.serverID) {
				managedServerIDs = append(managedServerIDs, item.serverID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", empty, false, err
	}
	_ = rows.Close()

	// Optional Connect node IDs + authoritative connect_tenant_id from guard_reach_states.
	connectNodes := make(map[string]string, len(managedServerIDs)+1)
	connectTenantID := ""
	managedIDsJSON, _ := json.Marshal(managedServerIDs)
	reachRows, reachErr := tx.QueryContext(ctx, `
		SELECT server_id, COALESCE(connect_node_id, ''), COALESCE(connect_tenant_id, '')
		FROM guard_reach_states
		WHERE tenant_id = $1
		  AND owner_subject_id = $2
		  AND desired_state = 'active'
		  AND connect_state = 'registered'
		  AND (server_id = $3 OR server_id IN (SELECT jsonb_array_elements_text($4::jsonb)))`,
		tenantID, resolvedOwner, substrateServerID, string(managedIDsJSON),
	)
	if reachErr != nil {
		return "", empty, false, reachErr
	}
	for reachRows.Next() {
		var srvID, nodeID, ctID string
		if scanErr := reachRows.Scan(&srvID, &nodeID, &ctID); scanErr != nil {
			_ = reachRows.Close()
			return "", empty, false, scanErr
		}
		if validConnectNodeID.MatchString(nodeID) {
			connectNodes[srvID] = nodeID
		}
		if srvID == substrateServerID && strings.TrimSpace(ctID) != "" {
			connectTenantID = strings.TrimSpace(ctID)
		}
	}
	if err := reachRows.Err(); err != nil {
		_ = reachRows.Close()
		return "", empty, false, err
	}
	_ = reachRows.Close()

	if connectTenantID == "" {
		mapped, mapErr := guardreach.ConnectTenant(tenantID, resolvedOwner)
		if mapErr != nil {
			return "", empty, false, mapErr
		}
		connectTenantID = mapped
	}

	host := guardreach.ProxmoxHomeGraphHost{
		ServerID:      substrateServerID,
		Name:          sanitizeDeviceName(hostName, substrateServerID),
		ConnectNodeID: connectNodes[substrateServerID],
	}

	// Merge observed QEMU guests from the latest Guard substrate_inventory with
	// managed guest leases (same merge semantics as wikisource.Build).
	guestsByID := make(map[int]guardreach.ProxmoxHomeGraphGuest, len(managedByGuestID)+8)
	snapshotComplete := false
	if len(substrateInventoryRaw) > 0 && string(substrateInventoryRaw) != "null" {
		var observed substrate.GuardObservation
		if json.Unmarshal(substrateInventoryRaw, &observed) == nil {
			snapshotComplete = true
			if validPVENode.MatchString(observed.Node) {
				host.PVENode = observed.Node
			}
			if validProxmoxVer.MatchString(observed.Inventory.Version) {
				host.ProxmoxVersion = observed.Inventory.Version
			}
			for _, g := range observed.Inventory.Guests {
				if g.ID < 100 || g.ID > 999999999 {
					continue
				}
				status := strings.ToLower(strings.TrimSpace(g.Status))
				if !validGuestStatus.MatchString(status) {
					status = ""
				}
				guestsByID[g.ID] = guardreach.ProxmoxHomeGraphGuest{
					GuestID:    g.ID,
					Name:       sanitizeDeviceName(g.Name, fmt.Sprintf("vm-%d", g.ID)),
					Management: wikisource.GuestObserved,
					Status:     status,
				}
			}
		}
	}

	for guestID, managed := range managedByGuestID {
		entry := guestsByID[guestID]
		fallback := entry.Name
		if fallback == "" {
			fallback = fmt.Sprintf("vm-%d", guestID)
		}
		entry.GuestID = guestID
		entry.Name = sanitizeDeviceName(managed.serverName, fallback)
		entry.Management = wikisource.GuestManaged
		if validServerID.MatchString(managed.serverID) {
			entry.ServerID = managed.serverID
			entry.ConnectNodeID = connectNodes[managed.serverID]
		}
		guestsByID[guestID] = entry
	}

	guests := make([]guardreach.ProxmoxHomeGraphGuest, 0, len(guestsByID))
	for _, entry := range guestsByID {
		guests = append(guests, entry)
	}
	slices.SortFunc(guests, func(a, b guardreach.ProxmoxHomeGraphGuest) int {
		return cmp.Compare(a.GuestID, b.GuestID)
	})
	if len(guests) > maxProjectedGuests {
		guests = guests[:maxProjectedGuests]
		snapshotComplete = false
	}

	return connectTenantID, guardreach.ProxmoxHomeGraphPayload{
		Schema:           guardreach.ProxmoxHomeGraphSchema,
		SnapshotComplete: snapshotComplete,
		Host:             host,
		Guests:           guests,
	}, true, nil
}

func sanitizeDeviceName(primary, fallback string) string {
	clean := func(raw string) string {
		var b strings.Builder
		for _, r := range strings.TrimSpace(raw) {
			if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
				b.WriteByte(' ')
				continue
			}
			b.WriteRune(r)
		}
		out := strings.Join(strings.Fields(b.String()), " ")
		runes := []rune(out)
		if len(runes) > 80 {
			out = string(runes[:80])
		}
		return strings.TrimSpace(out)
	}
	if name := clean(primary); name != "" {
		return name
	}
	if name := clean(fallback); name != "" {
		return name
	}
	return "proxmox-device"
}

func payloadDigest(owner, tenant string, payload guardreach.ProxmoxHomeGraphPayload) string {
	raw, _ := json.Marshal(struct {
		Owner   string                             `json:"o"`
		Tenant  string                             `json:"t"`
		Payload guardreach.ProxmoxHomeGraphPayload `json:"p"`
	}{Owner: owner, Tenant: tenant, Payload: payload})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (p *Projector) recentlyProjected(key, digest string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.cache[key]
	return ok && entry.digest == digest && now.Sub(entry.at) < dedupeTTL
}

func (p *Projector) recordProjected(key, digest string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cache) >= maxCacheEntries {
		for k, v := range p.cache {
			if now.Sub(v.at) >= dedupeTTL {
				delete(p.cache, k)
			}
		}
		if len(p.cache) >= maxCacheEntries {
			clear(p.cache)
		}
	}
	p.cache[key] = cacheEntry{digest: digest, at: now}
}
