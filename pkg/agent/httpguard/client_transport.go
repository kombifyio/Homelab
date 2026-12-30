package httpguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardidentity"
)

func (c *Client) postJSONResponse(ctx context.Context, endpoint string, payload any) (int, []byte, error) {
	return c.postJSONResponseLimit(ctx, endpoint, payload, maxResponseBody)
}

func (c *Client) postJSONResponseLimit(ctx context.Context, endpoint string, payload any, limit int64) (int, []byte, error) {
	status, body, _, err := c.postJSONExchange(ctx, endpoint, payload, limit)
	return status, body, err
}

// postJSONExchange posts once and also returns the pause a 429 or 503 asked
// for with Retry-After (zero for any other answer).
func (c *Client) postJSONExchange(ctx context.Context, endpoint string, payload any, limit int64) (int, []byte, time.Duration, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AgentToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kombify-homelab-guard/"+firstNonEmpty(c.cfg.AgentVersion, "unknown"))
	if tenantID := strings.TrimSpace(c.cfg.TenantID); tenantID != "" {
		req.Header.Set("X-Kombify-Tenant-ID", tenantID)
	}
	response, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, 0, err
	}
	defer response.Body.Close()
	retryAfter := retryAfterOfResponse(response)
	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if int64(len(responseBody)) > limit {
		return response.StatusCode, nil, retryAfter, fmt.Errorf("guard response exceeds %d bytes", limit)
	}
	return response.StatusCode, responseBody, retryAfter, readErr
}

func unexpectedStatusError(status int, payload []byte) error {
	if detail := compactResponseDetail(payload); detail != "" {
		return fmt.Errorf("unexpected HTTP status %d: %s", status, detail)
	}
	return fmt.Errorf("unexpected HTTP status %d", status)
}

func (c *Client) postJSON(ctx context.Context, endpoint string, payload any) error {
	return c.postJSONWith(ctx, endpoint, payload, nil)
}

// postHeartbeat posts one heartbeat and hands its answer to the tenant rebind
// custody: the heartbeat is the authenticated channel that carries an offer.
func (c *Client) postHeartbeat(ctx context.Context, heartbeat Heartbeat) error {
	custody := c.cfg.TenantRebind
	if custody == nil {
		return c.postJSON(ctx, c.cfg.HeartbeatURL, heartbeat)
	}
	heartbeat.GuardTenantRebindStaged = custody.StagedTenantRebindID()
	return c.postJSONWith(ctx, c.cfg.HeartbeatURL, heartbeat, func(_ int, answer []byte) {
		c.stageTenantRebindOffer(answer)
	})
}

func (c *Client) stageTenantRebindOffer(answer []byte) {
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(answer, &envelope) != nil {
		return
	}
	raw, ok := envelope.Data[guardidentity.TenantRebindOfferField]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return
	}
	var offer guardidentity.TenantRebindOffer
	if err := json.Unmarshal(raw, &offer); err != nil {
		c.log.Warn("guard_tenant_rebind_offer_unreadable")
		return
	}
	if err := c.cfg.TenantRebind.StageTenantRebind(offer); err != nil {
		c.log.Warn("guard_tenant_rebind_offer_refused", "reason", err.Error())
		return
	}
	c.log.Info("guard_tenant_rebind_offer_stored", "directive_id", offer.Directive.DirectiveID,
		"from_tenant", offer.Directive.FromTenantID, "to_tenant", offer.Directive.ToTenantID)
}

// Preserve the HTTP status separately from untrusted response detail.
type postStatusError struct {
	status int
	error
}

func (c *Client) postJSONWith(ctx context.Context, endpoint string, payload any, onOK func(int, []byte)) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var lastErr error
	// asked is the pause the last load answer (429, 503) named with Retry-After.
	var asked time.Duration
	for attempt := 0; attempt < c.cfg.RetryAttempts; attempt++ {
		c.progress()
		if attempt > 0 {
			delay := max(time.Duration(1<<uint(attempt-1))*250*time.Millisecond, asked)
			if err := waitContext(ctx, delay); err != nil {
				return err
			}
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if reqErr != nil {
			return reqErr
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.AgentToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "kombify-homelab-guard/"+firstNonEmpty(c.cfg.AgentVersion, "unknown"))
		if tenantID := strings.TrimSpace(c.cfg.TenantID); tenantID != "" {
			req.Header.Set("X-Kombify-Tenant-ID", tenantID)
		}
		resp, doErr := c.httpClient.Do(req)
		if doErr != nil {
			lastErr = doErr
			continue
		}
		// Keep the rejection envelope instead of discarding it. A status code
		// alone cannot distinguish a benign race from a permanently rejected
		// agent, which is exactly how a fail-closed conflict can retry for hours
		// without anyone being able to name the cause from the agent journal.
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
		_ = resp.Body.Close()
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			if onOK != nil {
				onOK(resp.StatusCode, payload)
			}
			return nil
		}
		// A refused credential while a tenant rebind offer for exactly this
		// tenant is stored means the rows moved: restart under the offer.
		if resp.StatusCode == http.StatusUnauthorized && c.cfg.TenantRebind != nil &&
			c.cfg.TenantRebind.TenantRebindReadyAfterRefusal(ctx) {
			return ErrTenantRebindReady
		}
		lastErr = &postStatusError{status: resp.StatusCode, error: unexpectedStatusError(resp.StatusCode, payload)}
		if resp.StatusCode < http.StatusInternalServerError && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
		// A longer pause than one request should wait goes to the caller's
		// schedule instead of being retried early.
		if asked = retryAfterOfResponse(resp); asked > maxInlineRetryAfter {
			return withRetryAfter(lastErr, asked)
		}
	}
	return withRetryAfter(lastErr, asked)
}

// compactResponseDetail renders a rejection envelope as one bounded log-safe
// line. Only the control plane's own error code, message, and reason are kept;
// the agent never echoes an arbitrary body back into its journal.
func compactResponseDetail(payload []byte) string {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return ""
	}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, part := range []string{
		strings.TrimSpace(envelope.Error.Code),
		strings.TrimSpace(envelope.Error.Message),
		strings.TrimSpace(envelope.Error.Details.Reason),
	} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	detail := strings.Join(parts, ": ")
	if len(detail) > 300 {
		detail = detail[:300]
	}
	return detail
}

func validateEndpointURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return errors.New("absolute URL is required")
	}
	if parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return errors.New("credentials, query parameters, and fragments are not allowed")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	host := parsed.Hostname()
	if parsed.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()) {
		return nil
	}
	return errors.New("HTTPS is required for non-loopback runtime channels")
}
