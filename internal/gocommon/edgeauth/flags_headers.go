package edgeauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SignFlagHeaders produces the signed flag-delivery headers. Edge/runtime and
// tests use this; secret is an EDGE_AUTH secret, keyID its identifier. Map keys
// are marshaled in sorted order by encoding/json, so signing is deterministic.
func SignFlagHeaders(secret, keyID string, flags map[string]bool, budgets map[string]any, ts time.Time) (http.Header, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, fmt.Errorf("edge_flags_secret_missing")
	}
	if keyID == "" {
		keyID = defaultEdgeKeyID
	}
	if flags == nil {
		flags = map[string]bool{}
	}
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
	timestamp := fmt.Sprintf("%d", ts.Unix())
	sig := signPayload(secret, flagsPayload(keyID, timestamp, string(flagsJSON), string(budgetsJSON)))

	h := http.Header{}
	h.Set(HeaderFlags, string(flagsJSON))
	h.Set(HeaderBudgets, string(budgetsJSON))
	h.Set(HeaderFlagsTimestamp, timestamp)
	h.Set(HeaderFlagsKeyID, keyID)
	h.Set(HeaderFlagsSignature, edgeSignatureVersion+"="+sig)
	return h, nil
}

// VerifyFlagHeaders verifies and parses the signed flag headers on r. It is
// fail-closed: any missing header, bad signature, or stale timestamp yields an
// error and an empty FlagSet. Reuses the EDGE_AUTH secrets/window from Config.
func VerifyFlagHeaders(r *http.Request, cfg Config) (FlagSet, error) {
	return verifyFlagHeaders(r, FlagVerifyConfig{
		PrimarySecret:   resolveEnv(cfg.EdgeAuthSecret, "EDGE_AUTH_SECRET"),
		NextSecret:      resolveEnv(cfg.EdgeAuthNextSecret, "EDGE_AUTH_SECRET_NEXT"),
		PrimaryKeyID:    resolveEnvWithDefault(cfg.EdgeAuthKeyID, "EDGE_AUTH_KEY_ID", defaultEdgeKeyID),
		NextKeyID:       resolveEnvWithDefault(cfg.EdgeAuthNextKeyID, "EDGE_AUTH_KEY_ID_NEXT", defaultEdgeNextKeyID),
		SignatureWindow: cfg.SignatureWindow,
	}, false)
}

// FlagVerifyConfig explicitly selects the signed v1 flag/budget verifier keys.
// Empty secrets disable their slot; no field is resolved from environment.
// Empty key IDs use primary and next respectively.
type FlagVerifyConfig struct {
	PrimarySecret   string
	NextSecret      string
	PrimaryKeyID    string
	NextKeyID       string
	SignatureWindow time.Duration
}

// VerifyFlagHeadersWithKeys verifies signed v1 flags with only cfg's key set.
// It fails closed for nil input, absent keys, duplicate active key IDs and any
// invalid signature, timestamp or payload. It does not confer v2 provenance.
func VerifyFlagHeadersWithKeys(r *http.Request, cfg FlagVerifyConfig) (FlagSet, error) {
	return verifyFlagHeaders(r, cfg, true)
}

func verifyFlagHeaders(r *http.Request, cfg FlagVerifyConfig, rejectDuplicateIDs bool) (FlagSet, error) {
	if r == nil {
		return FlagSet{}, fmt.Errorf("edge_flags_request_missing")
	}
	keys, keyErr := flagVerificationKeys(cfg, rejectDuplicateIDs)
	if keyErr != nil {
		return FlagSet{}, keyErr
	}

	h := r.Header
	flagsJSON := headerGet(h, canonHeaderFlags)
	budgetsJSON := headerGet(h, canonHeaderBudgets)
	timestamp := headerTrimmed(h, canonHeaderFlagsTimestamp)
	keyID := headerTrimmed(h, canonHeaderFlagsKeyID)
	signature := headerTrimmed(h, canonHeaderFlagsSignature)
	if flagsJSON == "" || timestamp == "" || keyID == "" || signature == "" {
		return FlagSet{}, fmt.Errorf("edge_flags_missing")
	}
	if budgetsJSON == "" {
		budgetsJSON = "{}"
	}
	if !strings.HasPrefix(signature, edgeSignatureVersion+"=") {
		return FlagSet{}, fmt.Errorf("edge_flags_signature_version_invalid")
	}
	if err := validateTimestamp(timestamp, cfg.SignatureWindow); err != nil {
		return FlagSet{}, err
	}

	presented := strings.TrimPrefix(signature, edgeSignatureVersion+"=")
	payload := flagsPayload(keyID, timestamp, flagsJSON, budgetsJSON)
	if err := verifyFlagSignature(presented, payload, keyID, keys); err != nil {
		return FlagSet{}, err
	}

	fs := FlagSet{Flags: map[string]bool{}, Budgets: map[string]json.RawMessage{}}
	if err := json.Unmarshal([]byte(flagsJSON), &fs.Flags); err != nil {
		return FlagSet{}, fmt.Errorf("edge_flags_payload_invalid")
	}
	if err := json.Unmarshal([]byte(budgetsJSON), &fs.Budgets); err != nil {
		return FlagSet{}, fmt.Errorf("edge_budgets_payload_invalid")
	}
	fs.bindFlagEvaluation()
	issuedSeconds, _ := strconv.ParseInt(timestamp, 10, 64)
	fs.setValidity(time.Unix(issuedSeconds, 0), cfg.SignatureWindow)
	return fs, nil
}

type flagSigningKey struct{ keyID, secret string }

func flagVerificationKeys(cfg FlagVerifyConfig, rejectDuplicateIDs bool) ([]flagSigningKey, error) {
	primary := strings.TrimSpace(cfg.PrimarySecret)
	next := strings.TrimSpace(cfg.NextSecret)
	primaryKeyID := strings.TrimSpace(firstNonEmpty(cfg.PrimaryKeyID, defaultEdgeKeyID))
	nextKeyID := strings.TrimSpace(firstNonEmpty(cfg.NextKeyID, defaultEdgeNextKeyID))
	if rejectDuplicateIDs && primary != "" && next != "" && primaryKeyID == nextKeyID {
		return nil, ErrFlagRotationKeyIDConflict
	}
	if primary == "" && next == "" {
		return nil, ErrFlagSecretMissing
	}
	return []flagSigningKey{{primaryKeyID, primary}, {nextKeyID, next}}, nil
}

func verifyFlagSignature(presented, payload, keyID string, keys []flagSigningKey) error {
	if len(presented) != 43 {
		return fmt.Errorf("edge_flags_signature_invalid")
	}
	var decBuf [sha256.Size]byte
	var encBuf [43]byte
	copy(encBuf[:], presented)
	if n, err := base64.RawURLEncoding.Decode(decBuf[:], encBuf[:]); err != nil || n != sha256.Size {
		return fmt.Errorf("edge_flags_signature_invalid")
	}
	matchedKey := false
	for _, candidate := range keys {
		if candidate.secret == "" || keyID != candidate.keyID {
			continue
		}
		matchedKey = true
		if verifyHMACPayload(candidate.secret, payload, presented) {
			return nil
		}
	}
	if !matchedKey {
		return ErrFlagUnknownKeyID
	}
	return fmt.Errorf("edge_flags_signature_invalid")
}
