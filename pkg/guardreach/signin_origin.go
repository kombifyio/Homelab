package guardreach

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// Homelab sign-in origin validation and projection for kombify-account human
// sign-in (D-2026-12-16-08, D-2026-12-17-01, platform-4693ag).
//
// Gateway's PUT /v1/internal/connect/homelab-nodes stores signin_origin and
// builds the POST /v1/homelab-signin/assertion callback URL exclusively from
// it. Validation here matches Gateway's parseHomelabSignInOrigin and StackKits'
// ParseHomeKombifySignInOrigin fail-closed:
//   - Only canonical https://<host> origins (no port, userinfo, path, query,
//     fragment, trailing dot, uppercase or IP literal).
//   - Local-only / reserved zones (.home, .local, .lan, .internal, .arpa, etc.)
//     and kombify control-plane domains (.kombify.io, .kombify.dev,
//     .kombify.space) are refused.
//   - The shared address domain kombify.me is refused entirely.
//   - Below kombifyid.com only the single-level key-bound site
//     h<24 lowercase hex>.kombifyid.com is admitted.
//   - Explicit local-only homelabs (placement.mode == "local-only", lab.home,
//     or any reserved local zone) never register a public signin_origin with
//     Gateway even when they carry an offline-derived key-bound name.
const (
	signInOriginMaxLen          = 255
	signInOriginHostMaxLen      = 253
	signInNameDerivationContext = "kombifyid-signin-name-v1"
	signInSiteLabelPrefix       = "h"
	signInSiteDigestBytes       = 12
	signInDomainSuffix          = ".kombifyid.com"
	signInOriginLookupTimeout   = 5 * time.Second
)

var (
	// ErrSignInOriginInvalid is returned when a caller passes a malformed or
	// forbidden signin_origin directly to Gateway.PutNode.
	ErrSignInOriginInvalid = errors.New("guardreach: signin_origin is invalid or forbidden")

	errSignInOriginConflict   = errors.New("guardreach: stack spec sign-in identity fields conflict")
	errSignInOwnerKeyMismatch = errors.New("guardreach: guard sign_in_origin_url does not match spec identity.signInOwnerKey")

	signInOriginHostPattern = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])$`)
	signInSiteHostPattern   = regexp.MustCompile(`^h[0-9a-f]{24}\.kombifyid\.com$`)
	signInOwnerKeyPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

	localOnlyReservedZones = []string{
		"localhost", "local", "localdomain", "lan", "home", "home.arpa",
		"internal", "test", "invalid", "example", "onion", "alt", "arpa",
	}
	kombifyControlAndAddressDomains = []string{
		"kombify.io", "kombify.dev", "kombify.space", "kombify.me",
	}
)

// SignInOrigins resolves the validated public https://<host> sign-in origin
// for one Guard row, or "" when the server has no Gateway-admitted public
// sign-in origin (local-only, legacy kombify.me without a key-bound
// kombifyid.com site, unapplied stack, or non-Authority server).
type SignInOrigins interface {
	SignInOrigin(ctx context.Context, row Row) (string, error)
}

// ParseSignInOrigin validates a canonical https://<host> homelab sign-in
// origin, matching Gateway's parseHomelabSignInOrigin rules fail-closed.
func ParseSignInOrigin(raw string) (string, bool) {
	if raw == "" || len(raw) > signInOriginMaxLen || strings.TrimSpace(raw) != raw {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Host == "" ||
		parsed.Port() != "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.ForceQuery {
		return "", false
	}
	host := parsed.Hostname()
	if "https://"+host != raw || len(host) > signInOriginHostMaxLen || !signInOriginHostPattern.MatchString(host) {
		return "", false
	}
	if IsLocalOnlyDomain(host) || isKombifyControlOrAddressDomain(host) || host == "kombifyid.com" {
		return "", false
	}
	if strings.HasSuffix(host, signInDomainSuffix) && !signInSiteHostPattern.MatchString(host) {
		return "", false
	}
	return raw, true
}

// SignInOriginForHost turns a bare DNS host (such as h<24 hex>.kombifyid.com
// or id.example.com) into a validated canonical https://<host> origin.
func SignInOriginForHost(host string) (string, bool) {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" || strings.ContainsAny(host, " \t\r\n/:@?#") {
		return "", false
	}
	return ParseSignInOrigin("https://" + host)
}

// IsLocalOnlyDomain reports whether domain is a local-only, single-label, or
// special-use reserved DNS zone (lab.home, *.home, *.local, *.lan, *.internal,
// *.arpa, etc.) that must never register a public sign-in origin with Gateway.
func IsLocalOnlyDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" {
		return false
	}
	if !strings.Contains(d, ".") {
		return true
	}
	for _, reserved := range localOnlyReservedZones {
		if d == reserved || strings.HasSuffix(d, "."+reserved) {
			return true
		}
	}
	return false
}

func isKombifyControlOrAddressDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	for _, blocked := range kombifyControlAndAddressDomains {
		if d == blocked || strings.HasSuffix(d, "."+blocked) {
			return true
		}
	}
	return false
}

func isManagedSignInOrAddressDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	return isKombifyControlOrAddressDomain(d) || d == "kombifyid.com" || strings.HasSuffix(d, signInDomainSuffix)
}

// ownerSignInIdentity derives the key-bound sign-in site and enrollment pin
// from the 43-character unpadded base64url Ed25519 Owner public key,
// matching StackKits foundation.SignInSiteForEncodedOwnerKey.
func ownerSignInIdentity(encoded string) (site, fingerprint string, ok bool) {
	if !signInOwnerKeyPattern.MatchString(encoded) {
		return "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != encoded {
		return "", "", false
	}
	h := sha256.New()
	h.Write([]byte(signInNameDerivationContext))
	h.Write([]byte{0})
	h.Write(raw)
	sum := h.Sum(nil)
	site = signInSiteLabelPrefix + hex.EncodeToString(sum[:signInSiteDigestBytes]) + signInDomainSuffix
	pin := sha256.Sum256(raw)
	return site, base64.RawURLEncoding.EncodeToString(pin[:]), true
}

// ControlPlaneSignInOrigins resolves a Guard server's public signin_origin
// from Homelab's control-plane stores without requiring any new schema:
//  1. Local-only / reserved stacks and non-Authority servers fail closed to "".
//  2. Host-key-bound Guard inventory (worker.Resources["deployment"]["sign_in_origin_url"])
//     takes precedence when present and valid, capturing offline-derived
//     key-bound h<24 hex>.kombifyid.com origins from .stackkit/access.json.
//  3. Committed stack_spec_v2 explicit identity fields (signInOwnerKey,
//     signInDomainOverride, signInOrigin) and own-domain network.domain.base.
//  4. Current Homelab IdentityAuthority own-domain pointer for this server.
type ControlPlaneSignInOrigins struct {
	Stacks   controlplane.StackStore
	Workers  controlplane.WorkerStore
	Homelabs controlplane.HomelabStore
}

// SignInOrigin implements SignInOrigins.
func (c ControlPlaneSignInOrigins) SignInOrigin(ctx context.Context, row Row) (string, error) {
	var authority *controlplane.HomelabIdentityAuthority
	if c.Homelabs != nil && strings.TrimSpace(row.OwnerSubjectID) != "" {
		homelab, err := c.Homelabs.GetHomelabByOwner(ctx, row.TenantID, row.OwnerSubjectID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", err
		}
		if homelab != nil && homelab.IdentityAuthority != nil && !homelab.IdentityAuthority.Departed {
			authority = homelab.IdentityAuthority
			if authority.ServerID != "" && authority.ServerID != row.ServerID {
				return "", nil
			}
			if authority.Origin.Source == controlplane.HomelabIdentityOriginLocalOnly ||
				authority.Origin.Source == controlplane.HomelabIdentityOriginReservedName {
				return "", nil
			}
		}
	}

	var specExplicit specSignInOrigin
	var specDomainFallback string
	if c.Stacks != nil && strings.TrimSpace(row.StackID) != "" {
		stack, err := c.Stacks.GetStack(ctx, row.TenantID, row.StackID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", err
		}
		if stack != nil {
			if owner := strings.TrimSpace(stack.OwnerSubjectID); owner != "" && owner != strings.TrimSpace(row.OwnerSubjectID) {
				return "", errStackSpecDomain
			}
			spec, present, err := decodeStackSpecV2(stack)
			if err != nil {
				return "", err
			}
			if present {
				if stackSpecIsLocalOnly(spec) {
					return "", nil
				}
				domainBase := stackSpecDomainBase(spec)
				if IsLocalOnlyDomain(domainBase) {
					return "", nil
				}
				explicit, err := stackSpecExplicitSignInOrigin(spec)
				if err != nil {
					return "", err
				}
				specExplicit = explicit
				if domainBase != "" && !isManagedSignInOrAddressDomain(domainBase) {
					if origin, ok := SignInOriginForHost("id." + domainBase); ok {
						specDomainFallback = origin
					}
				}
			}
		}
	}

	if c.Workers != nil && strings.TrimSpace(row.WorkerID) != "" {
		worker, err := c.Workers.GetWorker(ctx, row.TenantID, row.WorkerID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", err
		}
		if worker != nil {
			if owner := strings.TrimSpace(worker.OwnerSubjectID); owner != "" && owner != strings.TrimSpace(row.OwnerSubjectID) {
				return "", errStackSpecDomain
			}
			if deployment, ok := worker.Resources["deployment"].(map[string]any); ok {
				if observedDomain, _ := deployment["domain"].(string); IsLocalOnlyDomain(observedDomain) {
					return "", nil
				}
				if rawOrigin, _ := deployment["sign_in_origin_url"].(string); rawOrigin != "" {
					if origin, ok := ParseSignInOrigin(strings.TrimSpace(rawOrigin)); ok {
						// When the committed spec pins identity.signInOwnerKey, a Guard
						// cannot substitute a different h<hex>.kombifyid.com origin.
						if specExplicit.ownerKeyPin && strings.HasSuffix(origin, signInDomainSuffix) && origin != specExplicit.origin {
							return "", errSignInOwnerKeyMismatch
						}
						return origin, nil
					}
				}
			}
		}
	}

	if specExplicit.origin != "" {
		return specExplicit.origin, nil
	}
	if specDomainFallback != "" {
		return specDomainFallback, nil
	}
	if authority != nil && authority.ServerID == row.ServerID &&
		authority.Origin.Source == controlplane.HomelabIdentityOriginOwnDomain {
		if origin, ok := SignInOriginForHost(authority.Origin.Host()); ok {
			return origin, nil
		}
	}
	return "", nil
}

func stackSpecIsLocalOnly(spec map[string]any) bool {
	placement, ok := spec["placement"].(map[string]any)
	if !ok {
		return false
	}
	mode, _ := placement["mode"].(string)
	return strings.EqualFold(strings.TrimSpace(mode), "local-only")
}

type specSignInOrigin struct {
	origin      string
	ownerKeyPin bool
}

func stackSpecExplicitSignInOrigin(spec map[string]any) (specSignInOrigin, error) {
	identitySpec, ok := spec["identity"].(map[string]any)
	if !ok {
		return specSignInOrigin{}, nil
	}
	ownerKey, _ := identitySpec["signInOwnerKey"].(string)
	override, _ := identitySpec["signInDomainOverride"].(string)
	explicit, _ := identitySpec["signInOrigin"].(string)
	ownerKey = strings.TrimSpace(ownerKey)
	override = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(override), "."))
	explicit = strings.TrimSpace(explicit)

	if ownerKey != "" && override != "" {
		return specSignInOrigin{}, errSignInOriginConflict
	}
	if ownerKey != "" {
		site, _, ok := ownerSignInIdentity(ownerKey)
		if !ok {
			return specSignInOrigin{}, ErrSignInOriginInvalid
		}
		origin, ok := ParseSignInOrigin("https://" + site)
		if !ok {
			return specSignInOrigin{}, ErrSignInOriginInvalid
		}
		return specSignInOrigin{origin: origin, ownerKeyPin: true}, nil
	}
	if override != "" {
		if IsLocalOnlyDomain(override) || isManagedSignInOrAddressDomain(override) {
			return specSignInOrigin{}, ErrSignInOriginInvalid
		}
		origin, ok := SignInOriginForHost("id." + override)
		if !ok {
			return specSignInOrigin{}, ErrSignInOriginInvalid
		}
		return specSignInOrigin{origin: origin}, nil
	}
	if explicit != "" {
		if origin, ok := SignInOriginForHost(explicit); ok {
			return specSignInOrigin{origin: origin}, nil
		}
		return specSignInOrigin{}, nil
	}
	return specSignInOrigin{}, nil
}

type confirmedSignIn struct {
	generation int64
	origin     string
}

type signInOriginDecision struct {
	origin   string
	resolved bool
}

func (s *Service) signInOriginOf(ctx context.Context, row Row) signInOriginDecision {
	if s.cfg.SignInOrigins == nil {
		return signInOriginDecision{}
	}
	lookupCtx, cancel := context.WithTimeout(ctx, signInOriginLookupTimeout)
	defer cancel()
	raw, err := s.cfg.SignInOrigins.SignInOrigin(lookupCtx, row)
	if err != nil {
		s.log.Warn("guard_reach_signin_origin_unresolved", "server_id", row.ServerID, "error", err.Error())
		return signInOriginDecision{}
	}
	if raw == "" {
		return signInOriginDecision{resolved: true}
	}
	origin, ok := ParseSignInOrigin(raw)
	if !ok {
		return signInOriginDecision{resolved: true}
	}
	return signInOriginDecision{origin: origin, resolved: true}
}

func (s *Service) confirmedSignInOrigin(tenantID, workerID string, generation int64) string {
	s.signInMu.Lock()
	defer s.signInMu.Unlock()
	entry, ok := s.signInConfirmed[Key{TenantID: tenantID, WorkerID: workerID}]
	if !ok || entry.generation != generation {
		return ""
	}
	return entry.origin
}

func (s *Service) rememberSignInOrigin(tenantID, workerID string, generation int64, origin string) {
	s.signInMu.Lock()
	defer s.signInMu.Unlock()
	if s.signInConfirmed == nil {
		s.signInConfirmed = map[Key]confirmedSignIn{}
	}
	s.signInConfirmed[Key{TenantID: tenantID, WorkerID: workerID}] = confirmedSignIn{
		generation: generation,
		origin:     origin,
	}
}

func (s *Service) forgetSignInOrigin(tenantID, workerID string) {
	s.signInMu.Lock()
	defer s.signInMu.Unlock()
	delete(s.signInConfirmed, Key{TenantID: tenantID, WorkerID: workerID})
}

func (s *Service) signInOriginEligible(row Row, now time.Time) bool {
	if s.cfg.SignInOrigins == nil || row.Desired != DesiredActive || row.Generation < 1 ||
		row.ConnectTenantID == "" || !row.Connect.registeredAt(row.Generation) {
		return false
	}
	if row.Connect.RetryAt != nil && now.Before(*row.Connect.RetryAt) {
		return false
	}
	if row.PaperworkSignIn.State == "revoking" && row.PaperworkSignIn.Generation == row.Generation {
		return false
	}
	return true
}

func (s *Service) signInOriginRefresh(row Row, want signInOriginDecision, now time.Time) bool {
	if !want.resolved || !s.signInOriginEligible(row, now) {
		return false
	}
	return s.confirmedSignInOrigin(row.TenantID, row.WorkerID, row.Generation) != want.origin
}
