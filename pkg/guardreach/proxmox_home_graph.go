package guardreach

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

const (
	// ProxmoxHomeGraphPath is the Gateway internal ingest route that validates
	// Homelab's dedicated service-auth token and forwards the Proxmox Home Graph
	// projection to Cloud (platform-184qg0.6).
	ProxmoxHomeGraphPath   = "/v1/internal/home-graph/proxmox-projection"
	ProxmoxHomeGraphScope  = "home-graph:proxmox:write"
	ProxmoxHomeGraphSchema = "kombify.home_graph.proxmox_projection.v1"
)

// ProxmoxHomeGraphHost describes one Proxmox hypervisor server for Home Graph
// attach-or-create reconciliation.
type ProxmoxHomeGraphHost struct {
	ServerID       string `json:"server_id"`
	Name           string `json:"name"`
	ConnectNodeID  string `json:"connect_node_id,omitempty"`
	PVENode        string `json:"pve_node,omitempty"`
	ProxmoxVersion string `json:"proxmox_version,omitempty"`
}

// ProxmoxHomeGraphGuest describes one QEMU guest (managed or observed) hosted
// on a Proxmox hypervisor.
type ProxmoxHomeGraphGuest struct {
	GuestID       int    `json:"guest_id"`
	Name          string `json:"name"`
	Management    string `json:"management"`
	Status        string `json:"status,omitempty"`
	ServerID      string `json:"server_id,omitempty"`
	ConnectNodeID string `json:"connect_node_id,omitempty"`
}

// ProxmoxHomeGraphPayload is the wire contract sent from Homelab to Gateway
// and forwarded to Cloud (`kombify.home_graph.proxmox_projection.v1`).
type ProxmoxHomeGraphPayload struct {
	Schema           string                  `json:"schema"`
	SnapshotComplete bool                    `json:"snapshot_complete"`
	Host             ProxmoxHomeGraphHost    `json:"host"`
	Guests           []ProxmoxHomeGraphGuest `json:"guests"`
}

// ProxmoxHomeGraphSpaceResult reports what Cloud reconciled for one household.
type ProxmoxHomeGraphSpaceResult struct {
	SpaceID              string `json:"space_id"`
	Revision             int64  `json:"revision"`
	HostDeviceID         string `json:"host_device_id"`
	HostAction           string `json:"host_action"`
	GuestDevicesCreated  int    `json:"guest_devices_created"`
	GuestDevicesAttached int    `json:"guest_devices_attached"`
	PartOfCreated        int    `json:"part_of_created"`
	GuestsRevoked        int    `json:"guests_revoked"`
}

// ProxmoxHomeGraphResult is Cloud's structured response via Gateway.
type ProxmoxHomeGraphResult struct {
	Schema        string                        `json:"schema"`
	Status        string                        `json:"status"`
	SpacesUpdated int                           `json:"spaces_updated"`
	Results       []ProxmoxHomeGraphSpaceResult `json:"results"`
}

// ProjectProxmoxHomeGraph pushes a Proxmox host and its managed/observed VMs
// to Gateway for Cloud Home Graph attach-or-create reconciliation. Every call
// carries Homelab's dedicated service-auth token bound to the exact request
// body and owner/tenant on_behalf_of.
func (g *Gateway) ProjectProxmoxHomeGraph(
	ctx context.Context,
	ownerSubject, connectTenantID string,
	payload ProxmoxHomeGraphPayload,
) (*ProxmoxHomeGraphResult, error) {
	if g == nil {
		return nil, errors.New("guardreach: Gateway client not configured")
	}
	owner := strings.TrimSpace(ownerSubject)
	tenant := strings.TrimSpace(connectTenantID)
	if owner == "" || tenant == "" {
		return nil, errors.New("guardreach: owner subject and connect tenant are required")
	}
	payload.Schema = ProxmoxHomeGraphSchema
	if payload.Guests == nil {
		payload.Guests = []ProxmoxHomeGraphGuest{}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var result ProxmoxHomeGraphResult
	if _, err := g.do(ctx, ProxmoxHomeGraphScope, http.MethodPost, ProxmoxHomeGraphPath, body, g.obo(owner, tenant), &result); err != nil {
		return nil, err
	}
	return &result, nil
}
