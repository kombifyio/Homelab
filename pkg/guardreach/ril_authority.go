package guardreach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/google/uuid"
)

const rilAuthorityPath = "/v1/internal/ril/authority"
const managedEligibilitySchema = "kombify.ril-managed-restart-eligibility.v1"

// ManagedRestartEligible reads one short-lived owner-bound prerequisite. It
// grants no lease or authority to act and must be requested again at each
// recovery authorization point.
func (g *Gateway) ManagedRestartEligible(ctx context.Context, owner, tenant, server string) (bool, error) {
	if g == nil || owner == "" || tenant == "" || server == "" ||
		strings.TrimSpace(owner) != owner || strings.TrimSpace(tenant) != tenant || strings.TrimSpace(server) != server {
		return false, errors.New("managed restart eligibility input invalid")
	}
	requestID := uuid.NewString()
	body, err := json.Marshal(struct {
		Operation string `json:"operation"`
		ServerID  string `json:"serverId"`
		RequestID string `json:"requestId"`
	}{"managed-restart-eligibility", server, requestID})
	if err != nil {
		return false, err
	}
	start := time.Now()
	var raw json.RawMessage
	status, err := g.do(ctx, "ril-authority:managed-restart-eligibility", http.MethodPost, rilAuthorityPath, body,
		&servicecall.OnBehalfOf{Sub: owner, OrgID: tenant}, &raw)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, errors.New("managed restart eligibility status invalid")
	}
	return parseManagedRestartEligibility(raw, owner, tenant, server, requestID, start, time.Now())
}

func parseManagedRestartEligibility(raw []byte, owner, tenant, server, requestID string, started, now time.Time) (bool, error) {
	invalid := errors.New("managed restart eligibility response invalid")
	decoder := json.NewDecoder(bytes.NewReader(raw))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return false, invalid
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false, invalid
		}
		key, ok := token.(string)
		if !ok {
			return false, invalid
		}
		if _, exists := fields[key]; exists {
			return false, invalid
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return false, invalid
		}
		fields[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return false, invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false, invalid
	}
	if len(fields) != 7 {
		return false, invalid
	}
	for _, key := range []string{"schemaVersion", "ownerSubject", "tenantId", "serverId", "requestId", "eligible", "expiresAt"} {
		if _, ok := fields[key]; !ok {
			return false, invalid
		}
	}
	var response struct {
		SchemaVersion string `json:"schemaVersion"`
		OwnerSubject  string `json:"ownerSubject"`
		TenantID      string `json:"tenantId"`
		ServerID      string `json:"serverId"`
		RequestID     string `json:"requestId"`
		Eligible      *bool  `json:"eligible"`
		ExpiresAt     int64  `json:"expiresAt"`
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&response); err != nil {
		return false, invalid
	}
	if response.SchemaVersion != managedEligibilitySchema || response.OwnerSubject != owner || response.TenantID != tenant ||
		response.ServerID != server || response.RequestID != requestID || response.Eligible == nil ||
		now.Before(started) || response.ExpiresAt <= now.Unix() || response.ExpiresAt > now.Add(15*time.Second).Unix() ||
		response.ExpiresAt > started.Add(30*time.Second).Unix() {
		return false, fmt.Errorf("%w: binding or expiry", invalid)
	}
	return *response.Eligible, nil
}

type RILAuthorityResult struct {
	Allowed     bool            `json:"allowed"`
	DecisionID  string          `json:"decisionId"`
	State       string          `json:"state"`
	Claim       string          `json:"claim"`
	Lease       string          `json:"lease"`
	Receipt     json.RawMessage `json:"receipt"`
	Effect      json.RawMessage `json:"effect"`
	ExecutionID string          `json:"executionId"`
	Fence       string          `json:"fence"`
	LeaseID     string          `json:"leaseId"`
}

// RILAuthority calls the Gateway's request-bound Homelab service route. The
// caller supplies identities already checked by Homelab's owner-scoped route.
func (g *Gateway) RILAuthority(ctx context.Context, owner, tenant, operation, cardID, lease, executionID, fence string) (RILAuthorityResult, error) {
	var result RILAuthorityResult
	if g == nil || owner == "" || tenant == "" || cardID == "" || (operation != "prepare" && operation != "issue" && operation != "claim") {
		return result, errors.New("RIL authority input invalid")
	}
	body := map[string]string{"operation": operation, "cardId": cardID}
	if lease != "" {
		body["lease"] = lease
	}
	if executionID != "" {
		body["executionId"] = executionID
	}
	if fence != "" {
		body["fence"] = fence
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return result, err
	}
	_, err = g.do(ctx, "ril-authority:"+operation, http.MethodPost, rilAuthorityPath, raw, &servicecall.OnBehalfOf{Sub: owner, OrgID: tenant}, &result)
	if err != nil {
		return result, err
	}
	if operation != "prepare" && !result.Allowed {
		return result, errors.New("RIL authority denied")
	}
	return result, nil
}
