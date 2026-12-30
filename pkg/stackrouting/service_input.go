package stackrouting

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

func normalizeIdempotencyKey(value string) (string, error) {
	key := strings.TrimSpace(value)
	if key == "" || len(key) > 256 {
		return "", fmt.Errorf("%w: Idempotency-Key is required and must not exceed 256 characters", ErrInvalid)
	}
	return key, nil
}

func removeRequestHash(principal Principal, stackID string, input RemoveAdditionalDomainInput) (string, error) {
	payload := struct {
		Op             string `json:"op"`
		StackID        string `json:"stack_id"`
		OwnerSubjectID string `json:"owner_subject_id"`
		Domain         string `json:"domain"`
		EnsureRollout  bool   `json:"ensure_rollout"`
	}{"remove_additional_domain", stackID, principal.OwnerSubjectID, input.Domain, input.EnsureRollout}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func normalizeEnsureInput(input EnsureInput) (EnsureInput, error) {
	input.ServerID = strings.TrimSpace(input.ServerID)
	input.LeaseID = strings.TrimSpace(input.LeaseID)
	input.Mode = strings.ToLower(strings.TrimSpace(input.Mode))
	input.Domain = normalizeDomainName(input.Domain)
	input.Provenance.Source = strings.TrimSpace(input.Provenance.Source)
	input.Provenance.DNSProvider = strings.ToLower(strings.TrimSpace(input.Provenance.DNSProvider))
	input.Provenance.ZoneID = strings.TrimSpace(input.Provenance.ZoneID)
	input.Provenance.ExternalDomainID = strings.TrimSpace(input.Provenance.ExternalDomainID)
	if input.Mode == "" {
		input.Mode = ModeCustomDomain
	}
	if input.ServerID == "" {
		return input, fmt.Errorf("%w: server_id is required", ErrInvalid)
	}
	if input.Mode != ModeCustomDomain {
		return input, fmt.Errorf("%w: mode must be %q", ErrInvalid, ModeCustomDomain)
	}
	if err := validateDomain(input.Domain); err != nil {
		return input, err
	}
	if input.Expectations != nil {
		expected, expectationsErr := NormalizeExpectations(*input.Expectations, input.Domain)
		if expectationsErr != nil {
			return input, expectationsErr
		}
		input.Expectations = &expected
	}
	if input.Provenance.Source == "" || input.Provenance.DNSProvider == "" {
		return input, fmt.Errorf("%w: provenance.source and provenance.dns_provider are required", ErrInvalid)
	}
	if len(input.Provenance.Source) > 128 || len(input.Provenance.DNSProvider) > 64 || len(input.Provenance.ZoneID) > 256 || len(input.Provenance.ExternalDomainID) > 256 {
		return input, fmt.Errorf("%w: provenance field exceeds its maximum length", ErrInvalid)
	}
	if input.Provenance.DNSProvider == cloudflareDNSProvider && input.Provenance.ZoneID == "" {
		return input, fmt.Errorf("%w: provenance.zone_id is required for Cloudflare", ErrInvalid)
	}
	return input, nil
}

func managedServerRequiresLease(server controlplane.ServerRuntime) bool {
	if strings.TrimSpace(server.LeaseID) != "" {
		return true
	}
	if isManagedProviderIdentity(strings.SplitN(server.ProviderRef, ":", 2)[0]) {
		return true
	}
	for _, key := range []string{"runtime_lane", "server_mode", "server_connection_mode", "server_provisioning_mode", "lease_provider"} {
		value := strings.ToLower(strings.TrimSpace(fmt.Sprint(server.Metadata[key])))
		if isManagedProviderIdentity(value) {
			return true
		}
		switch value {
		case "monthly-runtime", "managed-cloud", "managed-subscription", "kombify-cloud":
			return true
		}
	}
	return false
}

// isManagedProviderIdentity reports whether a stored provider label denotes a
// managed-runtime provider. Persisted rows carry both the canonical vendor
// identity and the historical composite alias ("ionos-managed"), so this must
// fail closed on either; providercatalog owns both vocabularies.
func isManagedProviderIdentity(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return false
	}
	_, err := providercatalog.CanonicalProviderID(value)
	return err == nil || errors.Is(err, providercatalog.ErrCompositeProviderID)
}

func validateDomain(domain string) error {
	if domain == "" || len(domain) > 253 || strings.ContainsAny(domain, "/:@_ \\") {
		return fmt.Errorf("%w: domain must be a DNS hostname", ErrInvalid)
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%w: domain must include a public suffix", ErrInvalid)
	}
	for _, label := range labels {
		if !dnsLabelPattern.MatchString(label) {
			return fmt.Errorf("%w: domain contains an invalid DNS label", ErrInvalid)
		}
	}
	return nil
}

// requestHash hashes only the normalized caller request (never mutable current
// routing state) so replaying an idempotency key after later domain additions
// returns the original receipt and matches receipts stored before this release.
func requestHash(principal Principal, stackID string, input EnsureInput) (string, error) {
	payload := struct {
		StackID        string        `json:"stack_id"`
		OwnerSubjectID string        `json:"owner_subject_id"`
		ServerID       string        `json:"server_id"`
		LeaseID        string        `json:"lease_id"`
		Mode           string        `json:"mode"`
		Domain         string        `json:"domain"`
		Provenance     Provenance    `json:"provenance"`
		EnsureRollout  bool          `json:"ensure_rollout"`
		Expectations   *Expectations `json:"expectations,omitempty"`
	}{stackID, principal.OwnerSubjectID, input.ServerID, input.LeaseID, input.Mode, input.Domain, input.Provenance, input.EnsureRollout, input.Expectations}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}
