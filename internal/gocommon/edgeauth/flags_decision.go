package edgeauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// DecisionSignInput binds one flags/budgets decision to the already minted
// Edge identity envelope and exact origin request. EdgeTimestamp, EdgeNonce,
// EdgeKeyID, and EdgeSignature must be copied from that same identity envelope.
type DecisionSignInput struct {
	Secret        string
	KeyID         string
	Method        string
	SignedPath    string
	Audience      string
	PublicPrefix  string
	SubjectID     string
	TenantID      string
	RequestID     string
	EdgeKeyID     string
	EdgeTimestamp string
	EdgeNonce     string
	EdgeSignature string
	Flags         map[string]bool
	Budgets       map[string]any
}

// DecisionVerifyConfig fixes the trusted signing keys and intended origin
// audience. ExpectedAudience is mandatory; ExpectedPublicPrefix is optional
// and should be set when one origin serves multiple public route prefixes.
type DecisionVerifyConfig struct {
	PrimarySecret        string
	NextSecret           string
	PrimaryKeyID         string
	NextKeyID            string
	ExpectedAudience     string
	ExpectedPublicPrefix string
	SignatureWindow      time.Duration
	// Now selects the ingress validation clock only. Retained FlagSet authority
	// always expires against the wall clock, including after request detachment.
	Now func() time.Time
	// IdentityConfig verifies the exact Edge identity envelope whose
	// signature/timestamp/nonce are bound into the decision signature. It must
	// use the Edge identity keys, which may differ from the decision keys.
	IdentityConfig Config
}

// BuildDecisionSignaturePayload is the canonical v2 flags/budgets payload.
// Its field order is a cross-language wire contract shared with kombify-Gateway.
func BuildDecisionSignaturePayload(
	keyID, method, signedPath, audience, publicPrefix, subjectID, tenantID,
	requestID, edgeKeyID, timestamp, nonce, edgeSignature, flagsJSON, budgetsJSON string,
) string {
	methodUpper := upperMethod(method)
	var b strings.Builder
	b.Grow(len(decisionSignatureVersionV2) + len(keyID) + len(methodUpper) + len(signedPath) +
		len(audience) + len(publicPrefix) + len(subjectID) + len(tenantID) + len(requestID) +
		len(edgeKeyID) + len(timestamp) + len(nonce) + len(edgeSignature) + len(flagsJSON) + len(budgetsJSON) + 14)
	b.WriteString(decisionSignatureVersionV2)
	b.WriteByte('\n')
	b.WriteString(keyID)
	b.WriteByte('\n')
	b.WriteString(methodUpper)
	b.WriteByte('\n')
	b.WriteString(signedPath)
	b.WriteByte('\n')
	b.WriteString(audience)
	b.WriteByte('\n')
	b.WriteString(publicPrefix)
	b.WriteByte('\n')
	b.WriteString(subjectID)
	b.WriteByte('\n')
	b.WriteString(tenantID)
	b.WriteByte('\n')
	b.WriteString(requestID)
	b.WriteByte('\n')
	b.WriteString(edgeKeyID)
	b.WriteByte('\n')
	b.WriteString(timestamp)
	b.WriteByte('\n')
	b.WriteString(nonce)
	b.WriteByte('\n')
	b.WriteString(edgeSignature)
	b.WriteByte('\n')
	b.WriteString(flagsJSON)
	b.WriteByte('\n')
	b.WriteString(budgetsJSON)
	return b.String()
}

// SignDecisionHeaders signs a request-bound v2 decision. It does not mint the
// Edge identity envelope; callers must pass fields from the exact envelope
// already created for the same upstream request.
func SignDecisionHeaders(input DecisionSignInput) (http.Header, error) {
	secret := strings.TrimSpace(input.Secret)
	if secret == "" {
		return nil, fmt.Errorf("edge_decision_secret_missing")
	}
	keyID := strings.TrimSpace(input.KeyID)
	if keyID == "" {
		keyID = defaultEdgeKeyID
	}
	for name, value := range map[string]string{
		"method":         input.Method,
		"signed_path":    input.SignedPath,
		"audience":       input.Audience,
		"subject":        input.SubjectID,
		"tenant":         input.TenantID,
		"request_id":     input.RequestID,
		"edge_key_id":    input.EdgeKeyID,
		"edge_timestamp": input.EdgeTimestamp,
		"edge_nonce":     input.EdgeNonce,
		"edge_signature": input.EdgeSignature,
	} {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("edge_decision_binding_missing: %s", name)
		}
	}
	if !supportsEntitlementIdentitySignature(input.EdgeSignature) {
		return nil, fmt.Errorf("edge_decision_identity_version_invalid")
	}
	if err := validateTimestampAt(input.EdgeTimestamp, defaultSignatureWindow, time.Now()); err != nil {
		return nil, err
	}

	flags := input.Flags
	if flags == nil {
		flags = map[string]bool{}
	}
	budgets := input.Budgets
	if budgets == nil {
		budgets = map[string]any{}
	}
	flagsJSON, err := json.Marshal(flags)
	if err != nil {
		return nil, err
	}
	budgetsJSON, err := json.Marshal(budgets)
	if err != nil {
		return nil, err
	}
	payload := BuildDecisionSignaturePayload(
		keyID,
		input.Method,
		input.SignedPath,
		strings.TrimSpace(input.Audience),
		strings.TrimSpace(input.PublicPrefix),
		strings.TrimSpace(input.SubjectID),
		strings.TrimSpace(input.TenantID),
		strings.TrimSpace(input.RequestID),
		strings.TrimSpace(input.EdgeKeyID),
		strings.TrimSpace(input.EdgeTimestamp),
		strings.TrimSpace(input.EdgeNonce),
		strings.TrimSpace(input.EdgeSignature),
		string(flagsJSON),
		string(budgetsJSON),
	)

	h := http.Header{}
	h.Set(HeaderFlags, string(flagsJSON))
	h.Set(HeaderBudgets, string(budgetsJSON))
	h.Set(HeaderFlagsTimestamp, strings.TrimSpace(input.EdgeTimestamp))
	h.Set(HeaderFlagsKeyID, keyID)
	h.Set(HeaderFlagsSignature, decisionSignatureVersionV2+"="+signPayload(secret, payload))
	return h, nil
}

// VerifyDecisionHeaders verifies a request-bound v2 flags/budgets decision.
// It rejects detached v1 headers and binds the decision to subject, tenant,
// intended audience, method/path, request id, and the exact Edge identity
// timestamp/nonce/signature. Exact HTTP retries remain the origin's durable
// idempotency responsibility; changing any bound field invalidates the HMAC.
func VerifyDecisionHeaders(r *http.Request, cfg DecisionVerifyConfig) (FlagSet, error) {
	cfg.PrimarySecret = firstNonEmpty(cfg.PrimarySecret, os.Getenv("EDGE_FLAGS_SECRET"), os.Getenv("EDGE_AUTH_SECRET"))
	cfg.NextSecret = firstNonEmpty(cfg.NextSecret, os.Getenv("EDGE_FLAGS_SECRET_NEXT"), os.Getenv("EDGE_AUTH_SECRET_NEXT"))
	cfg.PrimaryKeyID = firstNonEmpty(cfg.PrimaryKeyID, os.Getenv("EDGE_FLAGS_KEY_ID"), defaultEdgeKeyID)
	cfg.NextKeyID = firstNonEmpty(cfg.NextKeyID, os.Getenv("EDGE_FLAGS_KEY_ID_NEXT"), defaultEdgeNextKeyID)
	return VerifyDecisionHeadersWithKeys(r, cfg)
}

// VerifyDecisionHeadersWithKeys verifies a request-bound v2 decision using only
// the decision keys supplied in cfg. Empty key IDs default to primary/next;
// empty secrets stay disabled, regardless of environment. IdentityConfig still
// follows the separate edge identity verifier contract and never uses these
// decision keys as identity authority. It verifies headers only: a route that
// does not stand behind Middleware compares the body a bound nonce states and
// claims the nonce itself.
func VerifyDecisionHeadersWithKeys(r *http.Request, cfg DecisionVerifyConfig) (FlagSet, error) {
	if r == nil {
		return FlagSet{}, fmt.Errorf("edge_decision_request_missing")
	}
	if strings.TrimSpace(cfg.ExpectedAudience) == "" {
		return FlagSet{}, ErrDecisionAudienceMissing
	}
	keys, err := resolveDecisionVerificationKeys(cfg)
	if err != nil {
		return FlagSet{}, err
	}
	envelope, err := readDecisionEnvelope(r, cfg)
	if err != nil {
		return FlagSet{}, err
	}
	if err := verifyDecisionEnvelopeSignature(r.Method, envelope, keys); err != nil {
		return FlagSet{}, err
	}
	window := cfg.SignatureWindow
	if window <= 0 {
		window = defaultSignatureWindow
	}
	// The identity is independently verified; a decision cannot outlive it.
	if identityWindow := cfg.IdentityConfig.SignatureWindow; identityWindow > 0 && identityWindow < window {
		window = identityWindow
	}
	return decodeVerifiedDecision(r.Method, envelope, window)
}

type decisionVerificationKeys struct {
	primarySecret string
	nextSecret    string
	primaryKeyID  string
	nextKeyID     string
}

func resolveDecisionVerificationKeys(cfg DecisionVerifyConfig) (decisionVerificationKeys, error) {
	keys := decisionVerificationKeys{
		primarySecret: strings.TrimSpace(cfg.PrimarySecret),
		nextSecret:    strings.TrimSpace(cfg.NextSecret),
		primaryKeyID:  strings.TrimSpace(firstNonEmpty(cfg.PrimaryKeyID, defaultEdgeKeyID)),
		nextKeyID:     strings.TrimSpace(firstNonEmpty(cfg.NextKeyID, defaultEdgeNextKeyID)),
	}
	if keys.primarySecret == "" && keys.nextSecret == "" {
		return decisionVerificationKeys{}, ErrDecisionSecretMissing
	}
	if keys.primarySecret != "" && keys.nextSecret != "" && keys.primaryKeyID == keys.nextKeyID {
		return decisionVerificationKeys{}, ErrDecisionRotationKeyIDConflict
	}
	return keys, nil
}

type decisionEnvelope struct {
	flagsJSON     string
	budgetsJSON   string
	timestamp     string
	keyID         string
	signature     string
	audience      string
	publicPrefix  string
	subjectID     string
	tenantID      string
	requestID     string
	edgeKeyID     string
	nonce         string
	edgeSignature string
	signedPath    string
}

func readDecisionEnvelope(r *http.Request, cfg DecisionVerifyConfig) (decisionEnvelope, error) {
	h := r.Header
	envelope := decisionEnvelope{
		flagsJSON: headerGet(h, canonHeaderFlags), budgetsJSON: headerGet(h, canonHeaderBudgets),
		timestamp:    headerTrimmed(h, canonHeaderFlagsTimestamp),
		keyID:        headerTrimmed(h, canonHeaderFlagsKeyID),
		signature:    headerTrimmed(h, canonHeaderFlagsSignature),
		audience:     headerTrimmed(h, canonHeaderEdgeService),
		publicPrefix: headerTrimmed(h, canonHeaderPublicPrefix),
		subjectID:    headerTrimmed(h, canonHeaderUserID), tenantID: headerTrimmed(h, canonHeaderOrgID),
		requestID: headerTrimmed(h, canonHeaderRequestID), edgeKeyID: headerTrimmed(h, canonHeaderEdgeKeyID),
		nonce: headerTrimmed(h, canonHeaderEdgeNonce), edgeSignature: headerTrimmed(h, canonHeaderEdgeSignature),
		signedPath: headerTrimmed(h, canonHeaderEdgeSignedPath),
	}
	if decisionEnvelopeMissing(envelope) {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_binding_missing")
	}
	if !strings.HasPrefix(envelope.signature, decisionSignatureVersionV2+"=") {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_signature_version_invalid")
	}
	if envelope.audience != strings.TrimSpace(cfg.ExpectedAudience) {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_audience_mismatch")
	}
	if expectedPrefix := strings.TrimSpace(cfg.ExpectedPublicPrefix); expectedPrefix != "" && envelope.publicPrefix != expectedPrefix {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_public_prefix_mismatch")
	}
	if !signedPathMatches(r, envelope.signedPath) {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_path_mismatch")
	}
	if envelope.timestamp != headerTrimmed(h, canonHeaderEdgeTimestamp) {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_timestamp_mismatch")
	}
	if !supportsEntitlementIdentitySignature(envelope.edgeSignature) {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_identity_version_invalid")
	}
	identityConfig := cfg.IdentityConfig
	if identityConfig.SignatureWindow <= 0 {
		identityConfig.SignatureWindow = cfg.SignatureWindow
	}
	if err := verifyEdgeSignature(r, identityConfig); err != nil {
		return decisionEnvelope{}, fmt.Errorf("edge_decision_identity_invalid: %w", err)
	}
	now := time.Now()
	if cfg.Now != nil {
		now = cfg.Now()
	}
	if err := validateTimestampAt(envelope.timestamp, cfg.SignatureWindow, now); err != nil {
		return decisionEnvelope{}, err
	}
	return envelope, nil
}

func decisionEnvelopeMissing(envelope decisionEnvelope) bool {
	return envelope.flagsJSON == "" || envelope.budgetsJSON == "" || envelope.timestamp == "" ||
		envelope.keyID == "" || envelope.signature == "" || envelope.audience == "" ||
		envelope.subjectID == "" || envelope.tenantID == "" || envelope.requestID == "" ||
		envelope.edgeKeyID == "" || envelope.nonce == "" || envelope.edgeSignature == "" ||
		envelope.signedPath == ""
}

func verifyDecisionEnvelopeSignature(method string, envelope decisionEnvelope, keys decisionVerificationKeys) error {
	payload := BuildDecisionSignaturePayload(
		envelope.keyID, method, envelope.signedPath, envelope.audience, envelope.publicPrefix,
		envelope.subjectID, envelope.tenantID, envelope.requestID, envelope.edgeKeyID,
		envelope.timestamp, envelope.nonce, envelope.edgeSignature, envelope.flagsJSON, envelope.budgetsJSON,
	)
	presented := envelope.signature[len(decisionSignatureVersionV2)+1:]
	if len(presented) != 43 {
		return fmt.Errorf("edge_decision_signature_invalid")
	}
	var decBuf [sha256.Size]byte
	var encBuf [43]byte
	copy(encBuf[:], presented)
	if n, err := base64.RawURLEncoding.Decode(decBuf[:], encBuf[:]); err != nil || n != sha256.Size {
		return fmt.Errorf("edge_decision_signature_invalid")
	}
	candidates := [2]struct{ keyID, secret string }{
		{keys.primaryKeyID, keys.primarySecret},
		{keys.nextKeyID, keys.nextSecret},
	}
	for _, candidate := range candidates {
		if candidate.secret == "" || envelope.keyID != candidate.keyID {
			continue
		}
		if verifyHMACPayload(candidate.secret, payload, presented) {
			return nil
		}
		return fmt.Errorf("edge_decision_signature_invalid")
	}
	return ErrDecisionUnknownKeyID
}

func decodeVerifiedDecision(method string, envelope decisionEnvelope, window time.Duration) (FlagSet, error) {
	fs := FlagSet{Flags: map[string]bool{}, Budgets: map[string]json.RawMessage{}}
	if err := json.Unmarshal([]byte(envelope.flagsJSON), &fs.Flags); err != nil {
		return FlagSet{}, fmt.Errorf("edge_flags_payload_invalid")
	}
	if err := json.Unmarshal([]byte(envelope.budgetsJSON), &fs.Budgets); err != nil {
		return FlagSet{}, fmt.Errorf("edge_budgets_payload_invalid")
	}
	fs.bindFlagEvaluation()
	issuedSeconds, _ := strconv.ParseInt(envelope.timestamp, 10, 64)
	fs.decisionBinding = &DecisionBinding{
		Version: decisionSignatureVersionV2, KeyID: envelope.keyID,
		SubjectID: envelope.subjectID, TenantID: envelope.tenantID, Audience: envelope.audience,
		PublicPrefix: envelope.publicPrefix, Method: strings.ToUpper(method), SignedPath: envelope.signedPath,
		RequestID: envelope.requestID, EdgeKeyID: envelope.edgeKeyID, Nonce: envelope.nonce,
		IssuedAt: time.Unix(issuedSeconds, 0).UTC(),
	}
	fs.setValidity(fs.decisionBinding.IssuedAt, window)
	fs.decisionDigest = flagSetDigest(fs)
	return fs, nil
}

// supportsEntitlementIdentitySignature admits the identity versions a
// request-bound decision may pair with: v2 and its supersets v7 and v9.
func supportsEntitlementIdentitySignature(signature string) bool {
	signature = strings.TrimSpace(signature)
	return strings.HasPrefix(signature, edgeSignatureVersionV2+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV9+"=")
}
