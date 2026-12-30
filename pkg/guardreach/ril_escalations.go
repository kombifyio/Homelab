package guardreach

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
)

const (
	rilEscalationsPath     = "/v1/internal/ril/escalations"
	rilEscalationOpenScope = "ril-escalation:open"

	rilEscalationMinAckTimeoutSeconds = 30
	rilEscalationMaxAckTimeoutSeconds = 86400
)

var (
	// ErrEscalationRequestInvalid reports a malformed or contract-violating
	// escalation payload caught before calling Gateway.
	ErrEscalationRequestInvalid = errors.New("ril escalation request invalid")
	// ErrEscalationSecretForbidden reports raw secret or credential material
	// blocked locally before leaving Homelab (parity with Gateway K40 400).
	ErrEscalationSecretForbidden = errors.New("ril escalation secret material forbidden")
	// ErrEscalationPIIForbidden reports raw PII or external contact/URL text
	// blocked locally before leaving Homelab (parity with Gateway K40 403).
	ErrEscalationPIIForbidden = errors.New("ril escalation PII forbidden")

	rilEpisodeIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	rilEscalationIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{3,127}$`)
	rilOrgTenantPattern    = regexp.MustCompile(`^org_[A-Za-z0-9]{1,128}$`)

	escalationEmailPIIPattern          = regexp.MustCompile(`(?i)[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}`)
	escalationURISchemePIIPattern      = regexp.MustCompile(`(?i)\b(?:mailto|tel|sms|whatsapp|tg|signal):`)
	escalationURLInTextPattern         = regexp.MustCompile(`(?i)https?://`)
	escalationE164PhonePIIPattern      = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])\+[1-9](?:[\s.-]?\d){6,14}(?:$|[^A-Za-z0-9_-])`)
	escalationFormattedPhonePIIPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(?:\(\d{2,5}\)[\s.-]?\d{3,4}[\s.-]?\d{3,5}|\d{3}[\s.-]\d{3}[\s.-]\d{4}|\d{3,5}[\s.]\d{3,4}[\s.]\d{3,5}|0\d{2,4}[\s./-]\d{5,9}|\d{10,15})(?:$|[^A-Za-z0-9_-])`)

	escalationBasicLiteralPairPattern     = regexp.MustCompile(`(?i)\bbasic\s+[^\s"'` + "`" + `,;!?)\]}]+:[^\s"'` + "`" + `,;!?)\]}]+`)
	escalationBasicBase64CandidatePattern = regexp.MustCompile(`(?i)\bbasic\s+([A-Za-z0-9+/]{4,}={0,2})(?:$|[\s"'` + "`" + `,.;:!?)}\]])`)
	escalationBasicNonAlphaPattern        = regexp.MustCompile(`[0-9+/=]`)
	escalationRawSecretPatterns           = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bBearer\s+\S+`),
		regexp.MustCompile(`(?i)\bAuthorization\s*:\s*\S+`),
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`),
		regexp.MustCompile(`(?i)(?:^|[\s"'` + "`" + `=:,;({\[])_*(?:sk[-_](?:proj[-_]|ant[-_]|live[-_]|test[-_])?[A-Za-z0-9_-]{6,}|pk[-_](?:live|test)[-_][A-Za-z0-9_-]{6,}|gh[pousr]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{12,}|AKIA[0-9A-Z]{16}|AIza[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{8,}|whsec_[A-Za-z0-9]{8,}|kacd1\.[A-Za-z0-9._-]{8,}|kaed1\.[A-Za-z0-9._-]{8,})\b`),
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
		regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/\s@]+:[^/\s@]*@`),
		regexp.MustCompile(`(?i)\b(?:api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|password|passwd|secret[_-]?key)\s*[:=]\s*\S{4,}`),
	}
	escalationTokenSuffixDigitPattern = regexp.MustCompile(`\d`)
	escalationTokenPattern            = regexp.MustCompile(`(?i)(?:^|[\s"'` + "`" + `=:,;({\[])_*(?:[A-Za-z0-9]+_)?token[-_]([A-Za-z0-9_-]{4,})\b`)
)

// RILIncidentEscalationOpenRequest matches Gateway K40 POST /v1/internal/ril/escalations.
// Optional channel/recipient/timeout fields are omitted when zero so Gateway
// applies its authorized test-channel defaults.
type RILIncidentEscalationOpenRequest struct {
	IncidentKey       string `json:"incidentKey"`
	EpisodeID         string `json:"episodeId"`
	ServerID          string `json:"serverId"`
	ServiceID         string `json:"serviceId"`
	ServiceControlKey string `json:"serviceControlKey,omitempty"`
	ContainerID       string `json:"containerId"`
	ActionCardID      string `json:"actionCardId,omitempty"`
	ChannelID         string `json:"channelId,omitempty"`
	PrimaryRecipient  string `json:"primaryRecipient,omitempty"`
	DeputyRecipient   string `json:"deputyRecipient,omitempty"`
	AckTimeoutSeconds int    `json:"ackTimeoutSeconds,omitempty"`
	Summary           string `json:"summary,omitempty"`
}

// RILIncidentEscalationRecord mirrors Gateway K40's persisted escalation row.
type RILIncidentEscalationRecord struct {
	EscalationID      string  `json:"escalationId"`
	OrgID             string  `json:"orgId"`
	IncidentKey       string  `json:"incidentKey"`
	EpisodeID         string  `json:"episodeId"`
	ServerID          string  `json:"serverId"`
	ServiceID         string  `json:"serviceId"`
	ServiceControlKey *string `json:"serviceControlKey,omitempty"`
	ContainerID       string  `json:"containerId"`
	ActionCardID      *string `json:"actionCardId,omitempty"`
	Status            string  `json:"status"`
	RetryInterlocked  bool    `json:"retryInterlocked"`
	ChannelID         string  `json:"channelId"`
	PrimaryRecipient  string  `json:"primaryRecipient"`
	DeputyRecipient   string  `json:"deputyRecipient"`
	AckDeadlineAt     string  `json:"ackDeadlineAt"`
	DeliveryStatus    string  `json:"deliveryStatus"`
	CreatedAt         string  `json:"createdAt"`
	UpdatedAt         string  `json:"updatedAt"`
}

// RILIncidentEscalationDelivery mirrors Gateway K40's test-channel delivery metadata.
type RILIncidentEscalationDelivery struct {
	OK              bool   `json:"ok"`
	Status          string `json:"status"`
	AttemptedStatus string `json:"attemptedStatus,omitempty"`
	Persisted       bool   `json:"persisted"`
	HTTPStatus      int    `json:"httpStatus,omitempty"`
}

// RILIncidentEscalationOpenResult is returned by OpenRILIncidentEscalation for
// both initial creation (201 Created) and idempotent replay (200 OK).
type RILIncidentEscalationOpenResult struct {
	Status           int
	Escalation       RILIncidentEscalationRecord    `json:"escalation"`
	Created          bool                           `json:"created"`
	IdempotentReplay bool                           `json:"idempotentReplay,omitempty"`
	Warning          string                         `json:"warning,omitempty"`
	Delivery         *RILIncidentEscalationDelivery `json:"delivery,omitempty"`
}

// OpenRILIncidentEscalation dispatches an idempotent adopted-HA incident
// escalation to Gateway K40 POST /v1/internal/ril/escalations using the
// dedicated Homelab service assertion (scope ril-escalation:open, <=60s TTL,
// one-use JTI, exact request binding).
func (g *Gateway) OpenRILIncidentEscalation(
	ctx context.Context,
	owner, tenant string,
	req RILIncidentEscalationOpenRequest,
) (RILIncidentEscalationOpenResult, error) {
	var result RILIncidentEscalationOpenResult
	if g == nil {
		return result, fmt.Errorf("%w: gateway client unavailable", ErrEscalationRequestInvalid)
	}
	if err := validateEscalationCaller(owner, tenant); err != nil {
		return result, err
	}
	if err := ValidateRILIncidentEscalationOpenRequest(req); err != nil {
		return result, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	status, err := g.do(ctx, rilEscalationOpenScope, http.MethodPost, rilEscalationsPath, body,
		&servicecall.OnBehalfOf{Sub: owner, OrgID: tenant}, &result)
	if err != nil {
		return result, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return result, errors.New("Gateway answered RIL escalation open with unexpected status")
	}
	result.Status = status
	if !rilEscalationIDPattern.MatchString(result.Escalation.EscalationID) ||
		result.Escalation.OrgID != tenant ||
		result.Escalation.IncidentKey != req.IncidentKey ||
		result.Escalation.EpisodeID != req.EpisodeID ||
		result.Escalation.ServerID != req.ServerID ||
		result.Escalation.ContainerID != req.ContainerID {
		return RILIncidentEscalationOpenResult{}, errors.New("Gateway answered RIL escalation open with invalid binding")
	}
	return result, nil
}

func validateEscalationCaller(owner, tenant string) error {
	if owner == "" || tenant == "" ||
		strings.TrimSpace(owner) != owner || strings.TrimSpace(tenant) != tenant ||
		len(owner) > 255 || strings.ContainsAny(owner, " \t\r\n") ||
		strings.HasPrefix(owner, "anonymous:") || strings.HasSuffix(owner, "@clients") {
		return fmt.Errorf("%w: owner invalid", ErrEscalationRequestInvalid)
	}
	if strings.HasPrefix(tenant, "usr:") {
		if tenant != "usr:"+owner {
			return fmt.Errorf("%w: personal tenant mismatch", ErrEscalationRequestInvalid)
		}
		return nil
	}
	if !rilOrgTenantPattern.MatchString(tenant) {
		return fmt.Errorf("%w: tenant invalid", ErrEscalationRequestInvalid)
	}
	return nil
}

// ValidateRILIncidentEscalationOpenRequest validates required/optional fields
// and enforces secret and PII guard parity with Gateway K40 before dispatch.
func ValidateRILIncidentEscalationOpenRequest(req RILIncidentEscalationOpenRequest) error {
	for _, field := range []string{
		req.IncidentKey, req.EpisodeID, req.ServerID, req.ServiceID,
		req.ServiceControlKey, req.ContainerID, req.ActionCardID,
		req.ChannelID, req.PrimaryRecipient, req.DeputyRecipient, req.Summary,
	} {
		if field == "" {
			continue
		}
		if ContainsEscalationSecret(field) {
			return ErrEscalationSecretForbidden
		}
	}
	if !rilIncidentKeyPattern.MatchString(req.IncidentKey) ||
		!rilEpisodeIDPattern.MatchString(req.EpisodeID) ||
		!rilStableIDPattern.MatchString(req.ServerID) ||
		!rilStableIDPattern.MatchString(req.ServiceID) ||
		!rilContainerIDPattern.MatchString(req.ContainerID) {
		return ErrEscalationRequestInvalid
	}
	if req.ServiceControlKey != "" && !rilStableIDPattern.MatchString(req.ServiceControlKey) {
		return ErrEscalationRequestInvalid
	}
	if req.ActionCardID != "" && !rilStableIDPattern.MatchString(req.ActionCardID) {
		return ErrEscalationRequestInvalid
	}
	if req.ChannelID != "" && !isSafeEscalationText(req.ChannelID, 128) {
		return ErrEscalationRequestInvalid
	}
	if req.PrimaryRecipient != "" && !isSafeEscalationText(req.PrimaryRecipient, 128) {
		return ErrEscalationRequestInvalid
	}
	if req.DeputyRecipient != "" && !isSafeEscalationText(req.DeputyRecipient, 128) {
		return ErrEscalationRequestInvalid
	}
	if req.PrimaryRecipient != "" && req.DeputyRecipient != "" && req.PrimaryRecipient == req.DeputyRecipient {
		return ErrEscalationRequestInvalid
	}
	if req.AckTimeoutSeconds != 0 &&
		(req.AckTimeoutSeconds < rilEscalationMinAckTimeoutSeconds || req.AckTimeoutSeconds > rilEscalationMaxAckTimeoutSeconds) {
		return ErrEscalationRequestInvalid
	}
	if req.Summary != "" && !isSafeEscalationText(req.Summary, 512) {
		return ErrEscalationRequestInvalid
	}
	for _, recipient := range []string{req.PrimaryRecipient, req.DeputyRecipient} {
		if recipient != "" && (strings.Contains(recipient, "@") || ContainsEscalationPII(recipient)) {
			return ErrEscalationPIIForbidden
		}
	}
	for _, field := range []string{req.IncidentKey, req.ServiceID, req.ServiceControlKey, req.ChannelID, req.Summary} {
		if field != "" && ContainsEscalationPII(field) {
			return ErrEscalationPIIForbidden
		}
	}
	return nil
}

func isSafeEscalationText(value string, maxLen int) bool {
	if value == "" || len(value) > maxLen || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r <= 0x1f || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}

// ContainsEscalationPII reports whether value matches any raw PII/URL pattern
// refused by Gateway K40 with 403 ril_escalation_pii_forbidden.
func ContainsEscalationPII(value string) bool {
	return escalationEmailPIIPattern.MatchString(value) ||
		escalationURISchemePIIPattern.MatchString(value) ||
		escalationURLInTextPattern.MatchString(value) ||
		escalationE164PhonePIIPattern.MatchString(value) ||
		escalationFormattedPhonePIIPattern.MatchString(value)
}

// ContainsEscalationSecret reports whether value matches any raw secret/token
// pattern refused by Gateway K40 with 400 ril_escalation_secret_forbidden.
func ContainsEscalationSecret(value string) bool {
	if containsBasicAuthCredential(value) {
		return true
	}
	for _, match := range escalationTokenPattern.FindAllStringSubmatch(value, -1) {
		if len(match) < 2 {
			continue
		}
		suffix := match[1]
		if len(suffix) >= 16 || escalationTokenSuffixDigitPattern.MatchString(suffix) {
			return true
		}
	}
	for _, pattern := range escalationRawSecretPatterns {
		if pattern.MatchString(value) {
			return true
		}
	}
	return false
}

func containsBasicAuthCredential(value string) bool {
	if escalationBasicLiteralPairPattern.MatchString(value) {
		return true
	}
	for _, match := range escalationBasicBase64CandidatePattern.FindAllStringSubmatch(value, -1) {
		if len(match) < 2 {
			continue
		}
		token := match[1]
		if escalationBasicNonAlphaPattern.MatchString(token) {
			return true
		}
		if len(token)%4 == 0 {
			if decoded, err := base64.StdEncoding.DecodeString(token); err == nil && strings.Contains(string(decoded), ":") {
				return true
			}
		}
	}
	return false
}
