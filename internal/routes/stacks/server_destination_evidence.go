package stacks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// serverDestinationEvidencePath is the Gateway's read of which SSH
// destinations the person set themselves (kombify-Gateway ADR 0045 section 3a,
// platform-pjs4av). Only the Gateway's signed envelope reaches it; it is not on
// the public API or MCP surface.
const serverDestinationEvidencePath = "/internal/mcp/server-destination-evidence"

type serverDestinationEvidenceRequest struct {
	Hosts []string `json:"hosts"`
}

// serverDestinationEvidence answers, for each `host:port` the Gateway's
// untrusted-read check is about to let an agent reach over SSH, whether it is
// the connect-remote target the person entered themselves on one of their live
// stacks (preenrollment.SetByPerson). It reads the person's own stacks in the
// signed tenant and changes nothing.
func (h crudRouteHandlers) serverDestinationEvidence(e *httpx.Event) error {
	ctx := e.Request.Context()
	envelope := middleware.VerifiedEdgeEnvelopeFromContext(ctx)
	if envelope == nil || envelope.Method != http.MethodPost {
		return httpx.Forbidden(e, "Signed Gateway authority is required")
	}
	owner, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenant, err := tenantguard.TenantScope(tenantIDFromRequest(e), owner, "homelab.servers.destination-evidence")
	if err != nil {
		return err
	}
	const maxBody = 32 << 10
	body, err := io.ReadAll(io.LimitReader(e.Request.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return httpx.BadRequest(e, "Invalid destination evidence request")
	}
	// The signature covers the path and this exact body.
	if envelope.RequestURI != fmt.Sprintf("%s?body_sha256=%x", serverDestinationEvidencePath, sha256.Sum256(body)) {
		return httpx.Forbidden(e, "Signed Gateway authority is required")
	}
	var input serverDestinationEvidenceRequest
	if err := decodeStrictJSONBody(bytes.NewReader(body), &input); err != nil ||
		len(input.Hosts) == 0 || len(input.Hosts) > preenrollment.MaxDestinations {
		return httpx.BadRequest(e, "Invalid destination evidence request")
	}
	for _, host := range input.Hosts {
		if strings.TrimSpace(host) == "" || len(host) > 300 {
			return httpx.BadRequest(e, "Invalid destination evidence request")
		}
	}
	if h.stackStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Destination evidence is unavailable", nil)
	}
	stacks, err := h.stackStore.ListStacksByTenant(ctx, tenant)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Destination evidence is unavailable", nil)
	}
	configs := make([]map[string]any, 0, len(stacks))
	for _, stack := range stacks {
		if stack.DeletedAt == nil && strings.TrimSpace(stack.OwnerSubjectID) == owner {
			configs = append(configs, stack.Config)
		}
	}
	answer := preenrollment.SetByPerson(configs, input.Hosts)
	destinations := make([]map[string]any, 0, len(input.Hosts))
	for _, host := range input.Hosts {
		destinations = append(destinations, map[string]any{"host": host, "set_by_person": answer[host]})
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"destinations": destinations})
}
