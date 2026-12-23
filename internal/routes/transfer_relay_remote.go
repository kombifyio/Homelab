package routes

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type remoteTransferRelayClaims struct {
	Iss            string                     `json:"iss"`
	Aud            string                     `json:"aud"`
	Iat            int64                      `json:"iat"`
	Exp            int64                      `json:"exp"`
	Svc            string                     `json:"svc"`
	Scope          string                     `json:"scope"`
	JTI            string                     `json:"jti"`
	RequestBinding servicecall.RequestBinding `json:"request_binding"`
}

type remoteTransferRelayCreateRequest struct {
	TTLSeconds int `json:"ttlSeconds"`
}

type remoteTransferRelayCreateResponse struct {
	SlotID      string `json:"slotId"`
	UploadURL   string `json:"uploadUrl"`
	DownloadURL string `json:"downloadUrl"`
	MaxBytes    int64  `json:"maxBytes"`
	ExpiresAt   string `json:"expiresAt"`
}

type remoteTransferRelayErrorResponse struct {
	ReasonCode string `json:"reason_code"`
}

var (
	remoteTransferRelaySlotIDPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	remoteTransferRelayReasonCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

// The Gateway presigns against one bucket in the company account's EU R2
// jurisdiction; a slot whose URLs name any other host or object is refused.
const (
	remoteTransferRelayObjectHost   = "7720d069e0b29922cb33312282858497.eu.r2.cloudflarestorage.com"
	remoteTransferRelayObjectBucket = "kombify-transfer-relay-eu"
)

var remoteTransferRelayQueryKeys = []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-Signature", "X-Amz-SignedHeaders"}

func (s *TransferRelayStore) mintRemoteServiceToken(scope string, binding servicecall.RequestBinding, now time.Time) (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", fmt.Errorf("mint remote transfer relay token id: %w", err)
	}
	payload, err := json.Marshal(remoteTransferRelayClaims{
		Iss:            "kombify-homelab",
		Aud:            "kombify-gateway",
		Iat:            now.Unix(),
		Exp:            now.Add(remoteTransferRelayTokenTTL).Unix(),
		Svc:            "homelab",
		Scope:          scope,
		JTI:            base64.RawURLEncoding.EncodeToString(id),
		RequestBinding: binding,
	})
	if err != nil {
		return "", err
	}
	signer := s.signEdDSA
	if signer == nil {
		signer = serviceauth.SignEdDSA
	}
	if token, ok, err := signer(payload); err != nil || ok {
		return token, err
	}
	if s.serviceSecret == "" || transferRelayReusesSharedServiceSecret(s.serviceSecret) {
		return "", errors.New("remote transfer relay service signing credential unavailable")
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(s.serviceSecret))
	mac.Write([]byte(signingInput))
	return signingInput + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

// allocateRemoteSlot asks the Gateway for one slot: a random object and a
// presigned PUT and GET for it. It needs no archive digest, so the move mints
// it before the source stops and a relay that cannot serve refuses there.
func (s *TransferRelayStore) allocateRemoteSlot(ttl time.Duration) (jobs.TransferRelaySlot, error) {
	if s == nil || !s.remote || s.baseURL == "" || s.httpClient == nil {
		return jobs.TransferRelaySlot{}, errors.New("remote transfer relay is unavailable")
	}
	ttlSeconds := int(ttl.Seconds())
	if minSec := int(remoteTransferRelayMinTTL.Seconds()); ttlSeconds < minSec {
		ttlSeconds = minSec
	}
	if maxSec := int(transferRelayMaxTTL.Seconds()); ttlSeconds > maxSec {
		ttlSeconds = maxSec
	}
	endpoint := s.baseURL + "/slots"
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" {
		return jobs.TransferRelaySlot{}, errors.New("remote transfer relay endpoint is invalid")
	}
	body, err := json.Marshal(remoteTransferRelayCreateRequest{TTLSeconds: ttlSeconds})
	if err != nil {
		return jobs.TransferRelaySlot{}, err
	}
	binding, err := servicecall.NewRequestBinding(http.MethodPost, parsed.RequestURI(), body)
	if err != nil {
		return jobs.TransferRelaySlot{}, err
	}
	token, err := s.mintRemoteServiceToken(remoteTransferRelayWriteScope, binding, s.now())
	if err != nil {
		return jobs.TransferRelaySlot{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), remoteTransferRelayHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return jobs.TransferRelaySlot{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(servicecall.HeaderServiceAuth, token)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return jobs.TransferRelaySlot{}, fmt.Errorf("remote transfer relay slot request failed: %w", err)
	}
	defer resp.Body.Close()

	rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, remoteTransferRelayMaxRespBytes+1))
	if readErr != nil {
		return jobs.TransferRelaySlot{}, fmt.Errorf("read remote transfer relay response: %w", readErr)
	}
	if len(rawResp) > remoteTransferRelayMaxRespBytes {
		return jobs.TransferRelaySlot{}, errors.New("remote transfer relay response exceeded maximum size")
	}
	if resp.StatusCode != http.StatusCreated {
		// Only a closed reason code reaches the job error; free text from
		// the relay never does.
		var errBody remoteTransferRelayErrorResponse
		_ = json.Unmarshal(rawResp, &errBody)
		reason := strings.TrimSpace(errBody.ReasonCode)
		if !remoteTransferRelayReasonCodePattern.MatchString(reason) {
			reason = "unknown"
		}
		return jobs.TransferRelaySlot{}, fmt.Errorf("remote transfer relay answered HTTP %d (%s)", resp.StatusCode, reason)
	}

	var minted remoteTransferRelayCreateResponse
	decoder := json.NewDecoder(bytes.NewReader(rawResp))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&minted); err != nil {
		return jobs.TransferRelaySlot{}, fmt.Errorf("decode remote transfer relay slot: %w", err)
	}
	if !remoteTransferRelaySlotIDPattern.MatchString(minted.SlotID) {
		return jobs.TransferRelaySlot{}, errors.New("remote transfer relay slot id is invalid")
	}
	if err := s.validateRemoteSlotURLs(minted); err != nil {
		return jobs.TransferRelaySlot{}, err
	}
	if minted.MaxBytes <= 0 {
		return jobs.TransferRelaySlot{}, errors.New("remote transfer relay slot names no size limit")
	}
	expiresAt, err := time.Parse(time.RFC3339, strings.TrimSpace(minted.ExpiresAt))
	if err != nil {
		return jobs.TransferRelaySlot{}, errors.New("remote transfer relay slot names no expiry")
	}
	return jobs.TransferRelaySlot{
		SlotID:      minted.SlotID,
		UploadURL:   minted.UploadURL,
		DownloadURL: minted.DownloadURL,
		Presigned:   true,
		MaxBytes:    minted.MaxBytes,
		ExpiresAt:   expiresAt.UTC(),
	}, nil
}

// validateRemoteSlotURLs admits exactly one presigned object: both URLs name
// the configured EU endpoint of the relay account and the exact path of this
// slot's object, carry only the SigV4 query parameters, and differ only in
// their signature.
func (s *TransferRelayStore) validateRemoteSlotURLs(minted remoteTransferRelayCreateResponse) error {
	wantPath := "/" + s.objectBucket + "/slots/" + minted.SlotID + ".age"
	for _, raw := range []string{minted.UploadURL, minted.DownloadURL} {
		if err := stackkitcommand.ValidateApplicationTransferRelayURL(raw, false); err != nil {
			return fmt.Errorf("remote transfer relay object URL is invalid: %w", err)
		}
		if err := stackkitcommand.ValidateApplicationTransferPresignedURL(raw); err != nil {
			return fmt.Errorf("remote transfer relay object URL is invalid: %w", err)
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Opaque != "" {
			return errors.New("remote transfer relay object URL is invalid")
		}
		if parsed.Host != s.objectHost {
			return errors.New("remote transfer relay object URL is not on the relay object store")
		}
		if parsed.Path != wantPath || (parsed.RawPath != "" && parsed.RawPath != wantPath) {
			return errors.New("remote transfer relay object URL names another object")
		}
		query, err := url.ParseQuery(parsed.RawQuery)
		if err != nil || len(query) != len(remoteTransferRelayQueryKeys) {
			return errors.New("remote transfer relay object URL carries other query parameters")
		}
		for _, key := range remoteTransferRelayQueryKeys {
			if len(query[key]) != 1 {
				return errors.New("remote transfer relay object URL carries other query parameters")
			}
		}
	}
	if minted.UploadURL == minted.DownloadURL {
		return errors.New("remote transfer relay upload and download URLs are the same")
	}
	return nil
}

func (s *TransferRelayStore) releaseRemoteSlot(slotID string) {
	if s == nil || !s.remote || s.baseURL == "" || s.httpClient == nil {
		return
	}
	if !remoteTransferRelaySlotIDPattern.MatchString(slotID) {
		return
	}
	endpoint := s.baseURL + "/slots/" + slotID
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" {
		return
	}
	binding, err := servicecall.NewRequestBinding(http.MethodDelete, parsed.RequestURI(), nil)
	if err != nil {
		return
	}
	token, err := s.mintRemoteServiceToken(remoteTransferRelayDeleteScope, binding, s.now())
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
}
