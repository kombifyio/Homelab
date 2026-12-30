package guardreach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/google/uuid"
)

const (
	rilAuthorityPath         = "/v1/internal/ril/authority"
	managedEligibilitySchema = "kombify.ril-managed-restart-eligibility.v1"
	targetKindAdoptedApp     = "adopted-application"
)

var (
	rilStableIDPattern            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,191}$`)
	rilContainerIDPattern         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	rilAdoptedEvidenceSinkPattern = regexp.MustCompile(`^evidence:service-action/adopted-ha-[a-f0-9]{32}$`)
	rilIncidentKeyPattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{1,255}$`)
)

// AdoptedRestartEligibilityTarget carries the canonical adopted-application
// target identity for Gateway K40 managed-restart-eligibility checks so active
// adopted-HA escalation interlocks are enforced without affecting native
// StackKits server recovery.
type AdoptedRestartEligibilityTarget struct {
	ServerID          string
	ServiceID         string
	ServiceControlKey string
	ContainerID       string
	EvidenceSinkRef   string
	IncidentKey       string
}

func validateAdoptedRestartEligibilityTarget(target AdoptedRestartEligibilityTarget) error {
	if !rilStableIDPattern.MatchString(target.ServerID) {
		return errors.New("adopted restart eligibility serverId invalid")
	}
	if target.ServiceID != "" && !rilStableIDPattern.MatchString(target.ServiceID) {
		return errors.New("adopted restart eligibility serviceId invalid")
	}
	if target.ServiceControlKey != "" && !rilStableIDPattern.MatchString(target.ServiceControlKey) {
		return errors.New("adopted restart eligibility serviceControlKey invalid")
	}
	if target.ContainerID != "" && !rilContainerIDPattern.MatchString(target.ContainerID) {
		return errors.New("adopted restart eligibility containerId invalid")
	}
	if target.EvidenceSinkRef != "" && !rilAdoptedEvidenceSinkPattern.MatchString(target.EvidenceSinkRef) {
		return errors.New("adopted restart eligibility evidenceSinkRef invalid")
	}
	if target.IncidentKey != "" && !rilIncidentKeyPattern.MatchString(target.IncidentKey) {
		return errors.New("adopted restart eligibility incidentKey invalid")
	}
	if target.ContainerID == "" && target.EvidenceSinkRef == "" && target.IncidentKey == "" &&
		target.ServiceID == "" && target.ServiceControlKey == "" {
		return errors.New("adopted restart eligibility target identity required")
	}
	return nil
}

// AdoptedRestartEligible reads one short-lived owner-bound prerequisite for an
// adopted application target, passing its canonical target identity so Gateway
// K40 enforces any active escalation retry interlock for that target.
func (g *Gateway) AdoptedRestartEligible(ctx context.Context, owner, tenant string, target AdoptedRestartEligibilityTarget) (bool, error) {
	if g == nil || owner == "" || tenant == "" ||
		strings.TrimSpace(owner) != owner || strings.TrimSpace(tenant) != tenant ||
		strings.ContainsAny(owner, " \t\r\n") || len(owner) > 255 {
		return false, errors.New("adopted restart eligibility input invalid")
	}
	if err := validateAdoptedRestartEligibilityTarget(target); err != nil {
		return false, err
	}
	requestID := uuid.NewString()
	body, err := json.Marshal(struct {
		Operation         string `json:"operation"`
		ServerID          string `json:"serverId"`
		RequestID         string `json:"requestId"`
		TargetKind        string `json:"targetKind"`
		ServiceID         string `json:"serviceId,omitempty"`
		ServiceControlKey string `json:"serviceControlKey,omitempty"`
		ContainerID       string `json:"containerId,omitempty"`
		EvidenceSinkRef   string `json:"evidenceSinkRef,omitempty"`
		IncidentKey       string `json:"incidentKey,omitempty"`
	}{
		Operation:         "managed-restart-eligibility",
		ServerID:          target.ServerID,
		RequestID:         requestID,
		TargetKind:        targetKindAdoptedApp,
		ServiceID:         target.ServiceID,
		ServiceControlKey: target.ServiceControlKey,
		ContainerID:       target.ContainerID,
		EvidenceSinkRef:   target.EvidenceSinkRef,
		IncidentKey:       target.IncidentKey,
	})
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
	return parseManagedRestartEligibility(raw, owner, tenant, target.ServerID, requestID, start, time.Now())
}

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
