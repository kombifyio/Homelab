package routes

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/androidreadiness"
	"github.com/kombifyio/homelab/pkg/androidwatchdog"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/artifactdelivery"
	"github.com/kombifyio/homelab/pkg/availability"
	"github.com/kombifyio/homelab/pkg/guardpower"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// AndroidSatellitePrincipal is resolved from verified enrollment custody. The
// route never accepts a satellite ID, key thumbprint or lease from client claims.
type AndroidSatellitePrincipal struct {
	SatelliteID           string
	DPoPThumbprint        string
	LeaseExpiresAt        time.Time
	NonUPSOutletConfirmed bool
}
type AndroidAuthorityTrustSignature struct {
	OwnerPublicKey []byte `json:"owner_public_key"`
	KeyID          string `json:"key_id"`
	Value          []byte `json:"value"`
}
type androidAuthorityTrustStatement struct {
	Schema                 string `json:"schema"`
	SatelliteID            string `json:"satellite_id"`
	AuthorityJWKThumbprint string `json:"authority_jwk_thumbprint"`
	HomeSiteRef            string `json:"home_site_ref"`
	ExpiresAtMS            int64  `json:"expires_at_ms"`
}

const androidAuthorityTrustSchema = "homelab.continuity-authority-trust/v1"

type AndroidSatelliteTrust struct {
	AuthorityTrustStatement string
	AuthorityTrustSignature *AndroidAuthorityTrustSignature
	OwnerKey                androidwatchdog.OwnerKeyClaims
	WakeAllowlist           androidwatchdog.WakeAllowlistClaims
}

// AndroidRecoveryArchive is an immutable completed tar.gz.age generation. Open
// must return exactly the generation described here, not a mutable latest path.
type AndroidRecoveryArchive struct {
	Generation int64
	SizeBytes  int64
	Open       func() (io.ReadCloser, error)
}
type AndroidSatelliteRouteConfig struct {
	Broker *androidwatchdog.Broker
	Clock  func() time.Time
	// Enabled is a single-feature admission hook; nil leaves route admission on.
	Enabled                  func(*httpx.Event) bool
	ResolveSatellite         func(*httpx.Event) (AndroidSatellitePrincipal, error)
	Attestation              *androidreadiness.X509AttestationVerifier
	LocalOnly                bool
	RevocationListObservedAt time.Time
	RevocationListMaxAge     time.Duration
	AuthoritySigner          *ecdsa.PrivateKey
	Trust                    func(context.Context, AndroidSatellitePrincipal) (AndroidSatelliteTrust, error)
	Power                    func(context.Context, AndroidSatellitePrincipal) (*guardpower.PowerReport, time.Time, error)
	Availability             func(context.Context, AndroidSatellitePrincipal) (*availability.ServerReport, error)
	Archive                  func(context.Context, AndroidSatellitePrincipal) (AndroidRecoveryArchive, error)
}
type androidChallenge struct {
	owner, tenant, satellite string
	bytes                    []byte
	expires                  time.Time
}
type androidSatelliteHandlers struct {
	cfg        AndroidSatelliteRouteConfig
	mu         sync.Mutex
	challenges map[string]androidChallenge
}

func RegisterAndroidSatelliteRoutes(r *httpx.Router, cfg AndroidSatelliteRouteConfig) {
	if r == nil {
		return
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Broker == nil {
		cfg.Broker = androidwatchdog.NewBroker()
	}
	h := &androidSatelliteHandlers{cfg: cfg, challenges: make(map[string]androidChallenge)}
	r.GET("/api/v1/satellite/readiness/challenge", h.authorized(false, h.challenge))
	r.POST("/api/v1/satellite/readiness", h.authorized(false, h.readiness))
	r.POST("/api/v1/satellite/watchdog/observations", h.authorized(false, h.observations))
	r.GET("/api/v1/satellite/watchdog/events", h.authorized(true, h.events))
	r.GET("/api/v1/satellite/continuity-trust", h.authorized(true, h.continuityTrust))
	r.GET("/api/v1/satellite/recovery-cache/manifest", h.authorized(true, h.manifest))
	r.GET("/api/v1/satellite/recovery-cache/archive/{generation}", h.authorized(true, h.archive))
}

type androidRoutePrincipal struct {
	AndroidSatellitePrincipal
	owner, tenant string
}
type androidSatelliteHandler func(*httpx.Event, androidRoutePrincipal) error

func (h *androidSatelliteHandlers) authorized(enrolled bool, next androidSatelliteHandler) httpx.HandlerFunc {
	return func(e *httpx.Event) error {
		owner, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		if h.cfg.Enabled != nil && !h.cfg.Enabled(e) {
			return httpx.NotFound(e, "Satellite capability is unavailable")
		}
		tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.android-satellite")
		if err != nil {
			return httpx.Forbidden(e, "Tenant binding rejected")
		}
		p := androidRoutePrincipal{owner: owner, tenant: tenant}
		if h.cfg.ResolveSatellite != nil {
			p.AndroidSatellitePrincipal, err = h.cfg.ResolveSatellite(e)
			if err != nil || p.SatelliteID == "" || (!p.LeaseExpiresAt.After(h.cfg.Clock()) || p.LeaseExpiresAt.After(h.cfg.Clock().Add(time.Hour))) {
				return httpx.Forbidden(e, "Satellite enrollment or lease rejected")
			}
		} else if enrolled {
			return satelliteUnavailable(e)
		}
		e.Response.Header().Set("Cache-Control", "no-store")
		return next(e, p)
	}
}
func satelliteUnavailable(e *httpx.Event) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Satellite authority is unavailable", nil)
}
func satelliteJSON(e *httpx.Event, payload any) error {
	e.Response.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(e.Response).Encode(payload)
}
func (h *androidSatelliteHandlers) challenge(e *httpx.Event, p androidRoutePrincipal) error {
	nonce := make([]byte, 32)
	id := make([]byte, 24)
	if _, err := rand.Read(nonce); err != nil {
		return satelliteUnavailable(e)
	}
	if _, err := rand.Read(id); err != nil {
		return satelliteUnavailable(e)
	}
	now := h.cfg.Clock()
	expires := now.Add(5 * time.Minute)
	challengeID := base64.RawURLEncoding.EncodeToString(id)
	h.mu.Lock()
	for key, c := range h.challenges {
		if !now.Before(c.expires) {
			delete(h.challenges, key)
		}
	}
	// Bound both per-principal issuance and total live challenge memory.
	for key, c := range h.challenges {
		if c.owner == p.owner && c.tenant == p.tenant && c.satellite == p.SatelliteID {
			delete(h.challenges, key)
		}
	}
	if len(h.challenges) >= 4096 {
		h.mu.Unlock()
		return satelliteUnavailable(e)
	}
	h.challenges[challengeID] = androidChallenge{p.owner, p.tenant, p.SatelliteID, nonce, expires}
	h.mu.Unlock()
	return satelliteJSON(e, map[string]any{"challenge_id": challengeID, "challenge": base64.RawURLEncoding.EncodeToString(nonce), "expires_at_ms": expires.UnixMilli()})
}
func (h *androidSatelliteHandlers) consumeChallenge(id string, p androidRoutePrincipal, now time.Time) ([]byte, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.challenges[id]
	if !ok || c.owner != p.owner || c.tenant != p.tenant || c.satellite != p.SatelliteID {
		return nil, false
	}
	delete(h.challenges, id)
	return c.bytes, now.Before(c.expires)
}

type androidWireFact struct {
	Observed bool            `json:"observed"`
	Source   string          `json:"source"`
	Value    json.RawMessage `json:"value,omitempty"`
	Status   string          `json:"status,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}
type androidReadinessRequest struct {
	Schema        string                     `json:"schema"`
	CollectedAtMS int64                      `json:"collected_at_ms"`
	Facts         map[string]androidWireFact `json:"facts"`
	Attestation   *struct {
		ChallengeID   string   `json:"challenge_id"`
		KeyThumbprint string   `json:"key_thumbprint"`
		Chain         [][]byte `json:"cert_chain_b64"`
	} `json:"attestation,omitempty"`
}

func wireFact[T any](facts map[string]androidWireFact, name string) androidreadiness.Fact[T] {
	f := facts[name]
	var value T
	if !f.Observed || (f.Source != "platform" && f.Source != "self_reported" && f.Source != "hardware_attestation") || len(f.Value) == 0 || bytes.Equal(f.Value, []byte("null")) || json.Unmarshal(f.Value, &value) != nil {
		return androidreadiness.Fact[T]{}
	}
	return androidreadiness.Fact[T]{Observed: true, Value: value}
}
func (h *androidSatelliteHandlers) readiness(e *httpx.Event, p androidRoutePrincipal) error {
	var request androidReadinessRequest
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, 512<<10)
	if err := decodeExactJSON(e, &request); err != nil {
		return err
	}
	if request.Schema != androidreadiness.SchemaVersion || request.CollectedAtMS <= 0 || request.Facts == nil {
		return httpx.BadRequest(e, "Unsupported or incomplete Android readiness payload", nil)
	}
	now := h.cfg.Clock()
	f := androidreadiness.Facts{
		SchemaVersion: request.Schema, ObservedAt: time.UnixMilli(request.CollectedAtMS),
		API: wireFact[int](request.Facts, "sdk_int"), RAMBytes: wireFact[int64](request.Facts, "total_ram_bytes"), FreeBytes: wireFact[int64](request.Facts, "free_storage_bytes"),
		IgnoringBatteryOptimizations: wireFact[bool](request.Facts, "ignoring_battery_optimizations"), BackgroundRestricted: wireFact[bool](request.Facts, "background_restricted"),
		AppStandbyBucket: wireFact[string](request.Facts, "standby_bucket"), OEMKillerClass: wireFact[string](request.Facts, "oem_killer_class"), LocalNetworkPermitted: wireFact[bool](request.Facts, "local_network_permission"),
		DeviceOwner: wireFact[bool](request.Facts, "device_owner"), LockTaskSupported: wireFact[bool](request.Facts, "lock_task"), BatteryCycleCount: wireFact[int](request.Facts, "battery_cycle_count"),
	}
	// Platform package presence, self-reported key_attestation and security_patch
	// never establish the independently verified readiness requirements.
	if p.SatelliteID != "" {
		f.NonUPSOutlet = androidreadiness.Fact[bool]{Observed: true, Value: p.NonUPSOutletConfirmed}
	}
	var trust androidreadiness.Trust
	if request.Attestation != nil {
		challenge, ok := h.consumeChallenge(request.Attestation.ChallengeID, p, now)
		if !ok {
			return httpx.BadRequest(e, "Attestation challenge expired or already used", nil)
		}
		if h.cfg.Attestation != nil && p.DPoPThumbprint != "" && request.Attestation.KeyThumbprint == p.DPoPThumbprint {
			verifier := *h.cfg.Attestation
			verifier.Challenge = challenge
			verifier.DPoPThumbprint = p.DPoPThumbprint
			verifier.Now = func() time.Time { return now }
			evidence, err := json.Marshal(request.Attestation.Chain)
			if err != nil {
				return httpx.BadRequest(e, "Invalid attestation chain", nil)
			}
			// Each release signer is admitted independently; the verifier rejects any
			// additional unapproved signer or package in the attested application ID.
			for _, signer := range verifier.SigningDigests {
				admission := androidreadiness.Admission{Evidence: evidence, Challenge: challenge, DPoPPublicKey: []byte(p.DPoPThumbprint), Package: verifier.Package, SigningDigest: signer, LocalOnly: h.cfg.LocalOnly, RevocationListObservedAt: h.cfg.RevocationListObservedAt, RevocationListMaxAge: h.cfg.RevocationListMaxAge}
				if verified, err := androidreadiness.VerifyAdmission(e.Request.Context(), &verifier, admission, now); err == nil {
					trust = verified
					break
				}
			}
		}
	}
	report := androidreadiness.Evaluate(f, trust, now)
	// The existing evaluator's provisional burn-in state is unavailable in the
	// Companion verdict vocabulary and remains blocked until measured complete.
	for id, v := range report.UseCases {
		if v.Status == "provisional" {
			v.Status = "blocked"
			v.Eligible = false
			report.UseCases[id] = v
		}
	}
	return satelliteJSON(e, map[string]any{"schema": report.SchemaVersion, "evaluated_at_ms": now.UnixMilli(), "use_cases": report.UseCases, "ai_tracks": report.AITracks, "advisories": report.Advisories})
}

type androidObservationRequest struct {
	ObservedAtMS int64  `json:"observed_at_ms"`
	LAN          string `json:"lan"`
	WAN          string `json:"wan"`
	Plugged      *bool  `json:"plugged"`
	Cause        string `json:"cause"`
	Confidence   string `json:"confidence"`
}

func networkObservation(value string) (*bool, bool) {
	var reachable bool
	switch value {
	case "reachable":
		reachable = true
	case "unreachable":
	case "nowifi", "no_wifi", "notprobed", "not_probed":
		return nil, true
	default:
		return nil, false
	}
	return &reachable, true
}
func (h *androidSatelliteHandlers) power(ctx context.Context, p AndroidSatellitePrincipal) (*guardpower.PowerReport, time.Time) {
	if h.cfg.Power != nil {
		r, at, err := h.cfg.Power(ctx, p)
		if err == nil {
			return r, at
		}
	}
	return nil, time.Time{}
}
func (h *androidSatelliteHandlers) observations(e *httpx.Event, p androidRoutePrincipal) error {
	var request androidObservationRequest
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, 8192)
	if err := decodeExactJSON(e, &request); err != nil {
		return err
	}
	lan, lok := networkObservation(request.LAN)
	wan, wok := networkObservation(request.WAN)
	if !lok || !wok || request.ObservedAtMS <= 0 {
		return httpx.BadRequest(e, "Invalid continuity observation", nil)
	}
	var plugged *int
	if request.Plugged != nil {
		value := 0
		if *request.Plugged {
			value = 1
		}
		plugged = &value
	}
	report, at := h.power(e.Request.Context(), p.AndroidSatellitePrincipal)
	var server *availability.ServerReport
	if h.cfg.Availability != nil {
		value, err := h.cfg.Availability(e.Request.Context(), p.AndroidSatellitePrincipal)
		if err == nil {
			server = value
		}
	}
	result := androidwatchdog.CorrelateOutage(androidwatchdog.Observation{ObservedAt: time.UnixMilli(request.ObservedAtMS), ExtraPlugged: plugged, NonUPSOutletConfirmed: p.NonUPSOutletConfirmed, WifiBoundLANServerReachable: lan, WifiBoundWANReachable: wan}, report, at, server, h.cfg.Clock())
	confidence := "suspected"
	if result.Verdict == androidwatchdog.VerdictUnknown {
		confidence = "unknown"
	} else if result.Verdict == androidwatchdog.VerdictHealthy {
		confidence = "corroborated"
	}
	return satelliteJSON(e, map[string]any{"verdict": result.Verdict, "confidence": confidence, "reason_codes": result.Reasons})
}
func (h *androidSatelliteHandlers) events(e *httpx.Event, p androidRoutePrincipal) error {
	_, ok := e.Response.(http.Flusher)
	if !ok {
		return satelliteUnavailable(e)
	}
	sub, err := h.cfg.Broker.Subscribe(e.Request.Context(), p.SatelliteID, p.LeaseExpiresAt, func() { _ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now()) })
	if err != nil {
		return httpx.Forbidden(e, "Satellite lease or revocation rejected")
	}
	defer sub.Release()
	e.Response.Header().Set("Content-Type", "text/event-stream")
	e.Response.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(e.Response)
	// A short write deadline bounds a stalled peer even when its lease is revoked.
	flush := func() error {
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return controller.Flush()
	}
	if _, err := io.WriteString(e.Response, ": connected\n\n"); err != nil {
		return nil
	}
	if flush() != nil {
		return nil
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.Request.Context().Done():
			return nil
		case <-httpx.Draining(e.Request.Context()):
			return nil
		case <-sub.Done():
			return nil
		case event := <-sub.Events():
			select {
			case <-sub.Done():
				return nil
			default:
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			// Fixed SSE event name prevents publisher data from injecting SSE fields.
			if err := sendSSEEvent(e.Response, "continuity", event); err != nil {
				return nil
			}
			if flush() != nil {
				return nil
			}
		case <-ticker.C:
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(e.Response, ": keepalive\n\n"); err != nil {
				return nil
			}
			if flush() != nil {
				return nil
			}
		}
	}
}
func (h *androidSatelliteHandlers) continuityTrust(e *httpx.Event, p androidRoutePrincipal) error {
	if h.cfg.AuthoritySigner == nil || h.cfg.Trust == nil {
		return satelliteUnavailable(e)
	}
	material, err := h.cfg.Trust(e.Request.Context(), p.AndroidSatellitePrincipal)
	if err != nil || material.OwnerKey.SatelliteID != p.SatelliteID || material.WakeAllowlist.SatelliteID != p.SatelliteID {
		return satelliteUnavailable(e)
	}
	now := h.cfg.Clock()
	owner, err := androidwatchdog.SignOwnerKeyJWS(material.OwnerKey, h.cfg.AuthoritySigner, now)
	if err != nil {
		return satelliteUnavailable(e)
	}
	allowlist, err := androidwatchdog.SignWakeAllowlistJWS(material.WakeAllowlist, h.cfg.AuthoritySigner, now)
	if err != nil {
		return satelliteUnavailable(e)
	}
	jwk, err := androidwatchdog.PublicJWK(&h.cfg.AuthoritySigner.PublicKey)
	if err != nil {
		return satelliteUnavailable(e)
	}
	response := map[string]any{"satellite_id": p.SatelliteID, "authority_jwk": json.RawMessage(jwk), "owner_key": owner, "wake_allowlist": allowlist}
	statement, signature, err := h.authorityTrust(p.AndroidSatellitePrincipal, material, now)
	if err != nil {
		return satelliteUnavailable(e)
	}
	if statement != "" {
		response["authority_trust_statement"] = statement
		response["authority_trust_sig"] = signature
	}
	return satelliteJSON(e, response)
}
func (h *androidSatelliteHandlers) powerSafe(ctx context.Context, p AndroidSatellitePrincipal) bool {
	report, at := h.power(ctx, p)
	now := h.cfg.Clock()
	if report == nil || at.IsZero() || at.After(now) || report.Validate(now) != nil {
		return false
	}
	view := guardpower.Project(report, at, now)
	return view.State == guardpower.StateLine && view.Phase == guardpower.PhaseIdle && !view.OnBattery && view.HostRequestedAt == nil
}
func validRecoveryArchive(a AndroidRecoveryArchive) bool {
	return a.Generation > 0 && a.SizeBytes >= int64(len("age-encryption.org/v1\n")) && a.SizeBytes <= androidwatchdog.MaxMirrorBytes && a.Open != nil
}
func (h *androidSatelliteHandlers) manifest(e *httpx.Event, p androidRoutePrincipal) error {
	if !h.powerSafe(e.Request.Context(), p.AndroidSatellitePrincipal) {
		return satelliteJSON(e, map[string]any{"guardpower": "unsafe", "manifest": ""})
	}
	if h.cfg.AuthoritySigner == nil || h.cfg.Archive == nil {
		return satelliteUnavailable(e)
	}
	archive, err := h.cfg.Archive(e.Request.Context(), p.AndroidSatellitePrincipal)
	if err != nil || !validRecoveryArchive(archive) {
		return satelliteUnavailable(e)
	}
	reader, err := archive.Open()
	if err != nil {
		return satelliteUnavailable(e)
	}
	defer reader.Close()
	digest := sha256.New()
	prefix := make([]byte, len("age-encryption.org/v1\n"))
	if _, err := io.ReadFull(reader, prefix); err != nil || string(prefix) != "age-encryption.org/v1\n" {
		return satelliteUnavailable(e)
	}
	digest.Write(prefix)
	n, err := io.Copy(digest, io.LimitReader(reader, archive.SizeBytes-int64(len(prefix))+1))
	if err != nil || n+int64(len(prefix)) != archive.SizeBytes || !h.powerSafe(e.Request.Context(), p.AndroidSatellitePrincipal) {
		return satelliteUnavailable(e)
	}
	claims := androidwatchdog.MirrorManifestClaims{SatelliteID: p.SatelliteID, Kind: "emergency-export", Generation: archive.Generation, ArchiveSHA256: hex.EncodeToString(digest.Sum(nil)), SizeBytes: archive.SizeBytes}
	signed, err := androidwatchdog.SignMirrorManifestJWS(claims, h.cfg.AuthoritySigner)
	if err != nil {
		return satelliteUnavailable(e)
	}
	return satelliteJSON(e, map[string]any{"guardpower": "safe", "manifest": signed})
}
func (h *androidSatelliteHandlers) archive(e *httpx.Event, p androidRoutePrincipal) error {
	// The recovery archive is a file download: a Render-served runtime refuses it before
	// anything is read (Render download prohibition, D-2026-10-25-03).
	if err := artifactdelivery.RequireAllowed(e); err != nil {
		return err
	}
	if !h.powerSafe(e.Request.Context(), p.AndroidSatellitePrincipal) {
		return httpx.Forbidden(e, "Recovery cache unavailable during unsafe power state")
	}
	if h.cfg.Archive == nil {
		return satelliteUnavailable(e)
	}
	archive, err := h.cfg.Archive(e.Request.Context(), p.AndroidSatellitePrincipal)
	if err != nil || !validRecoveryArchive(archive) {
		return satelliteUnavailable(e)
	}
	if strconv.FormatInt(archive.Generation, 10) != e.Request.PathValue("generation") {
		return httpx.NotFound(e, "Recovery generation is unavailable")
	}
	reader, err := archive.Open()
	if err != nil {
		return satelliteUnavailable(e)
	}
	defer reader.Close()
	prefix := make([]byte, len("age-encryption.org/v1\n"))
	if _, err := io.ReadFull(reader, prefix); err != nil || string(prefix) != "age-encryption.org/v1\n" || archive.SizeBytes < int64(len(prefix)) || !h.powerSafe(e.Request.Context(), p.AndroidSatellitePrincipal) {
		return satelliteUnavailable(e)
	}
	e.Response.Header().Set("Content-Type", "application/octet-stream")
	e.Response.Header().Set("Content-Disposition", `attachment; filename="emergency-export.tar.gz.age"`)
	e.Response.Header().Set("Content-Length", strconv.FormatInt(archive.SizeBytes, 10))
	// Recheck the live power projection at least once per second while streaming,
	// and never stream beyond the immutable archive's declared size.
	remaining := io.LimitReader(io.MultiReader(bytes.NewReader(prefix), reader), archive.SizeBytes)
	buffer := make([]byte, 32<<10)
	lastPowerCheck := h.cfg.Clock()
	for {
		if e.Request.Context().Err() != nil {
			return nil
		}
		if now := h.cfg.Clock(); now.Sub(lastPowerCheck) >= time.Second {
			if !h.powerSafe(e.Request.Context(), p.AndroidSatellitePrincipal) {
				return nil
			}
			lastPowerCheck = now
		}
		n, readErr := remaining.Read(buffer)
		if n > 0 {
			if _, err := e.Response.Write(buffer[:n]); err != nil {
				return nil
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return nil
			}
			return nil
		}
	}
}

func (h *androidSatelliteHandlers) authorityTrust(p AndroidSatellitePrincipal, material AndroidSatelliteTrust, now time.Time) (string, *AndroidAuthorityTrustSignature, error) {
	statement, signature := material.AuthorityTrustStatement, material.AuthorityTrustSignature
	thumbprint, err := androidreadiness.P256JWKThumbprint(&h.cfg.AuthoritySigner.PublicKey)
	if err != nil {
		return "", nil, err
	}
	if statement == "" && signature == nil {
		return "", nil, nil
	}
	var claims androidAuthorityTrustStatement
	if signature == nil || json.Unmarshal([]byte(statement), &claims) != nil || claims.Schema != androidAuthorityTrustSchema || claims.SatelliteID != p.SatelliteID || claims.AuthorityJWKThumbprint != thumbprint || claims.HomeSiteRef == "" || claims.ExpiresAtMS <= now.UnixMilli() || len(signature.OwnerPublicKey) != ed25519.PublicKeySize {
		return "", nil, androidwatchdog.ErrJWS
	}
	id := sha256.Sum256(signature.OwnerPublicKey)
	digest := sha256.Sum256(append([]byte(androidAuthorityTrustSchema+"\x00"), []byte(statement)...))
	if signature.KeyID != "ed25519://sha256/"+hex.EncodeToString(id[:]) || !ed25519.Verify(signature.OwnerPublicKey, digest[:], signature.Value) {
		return "", nil, androidwatchdog.ErrJWS
	}
	return statement, signature, nil
}
