package edgeauth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// Decision verifier configuration and key-handoff faults retain their identity
// through wrapping so origins can return a retryable service fault.
var (
	// ErrDecisionSecretMissing: origin has no decision verification key configured.
	ErrDecisionSecretMissing = errors.New("edge_decision_secret_missing")
	// ErrDecisionAudienceMissing: origin has no expected decision audience configured.
	ErrDecisionAudienceMissing = errors.New("edge_decision_audience_missing")
	// ErrDecisionRotationKeyIDConflict: active decision keys share the same ID.
	ErrDecisionRotationKeyIDConflict = errors.New("edge_decision_rotation_key_id_conflict")
	// ErrDecisionUnknownKeyID: the envelope's key ID has no active decision key.
	ErrDecisionUnknownKeyID = errors.New("edge_decision_unknown_key_id")
	// ErrFlagSecretMissing: origin has no flag verification key configured.
	ErrFlagSecretMissing = errors.New("edge_flags_secret_missing")
	// ErrFlagRotationKeyIDConflict: explicit active flag keys share the same ID.
	ErrFlagRotationKeyIDConflict = errors.New("edge_flags_rotation_key_id_conflict")
	// ErrFlagUnknownKeyID: the envelope's key ID has no active flag key.
	ErrFlagUnknownKeyID = errors.New("edge_flags_unknown_key_id")
)

// Signed feature-flag / token-budget delivery headers.
//
// ENTITLEMENTS-ARCHITECTURE §8.1 removes the feature_flags claim array from the
// session JWT. Instead the Cloudflare Edge Router evaluates Flagship per request
// (sub-ms) and forwards the result to the origin as signed per-request headers.
// This file is the origin-side reference verifier and the test/edge-side signer.
//
// The flag headers carry their OWN signature (HeaderFlagsSignature), separate
// from the identity-header signature in edgeauth.go, so the two evolve and
// verify independently. Legacy verifiers reuse EDGE_AUTH_SECRET[_NEXT]; the
// explicit-key APIs keep decision authority separate from process environment.
const (
	// HeaderFlags is a JSON object {"<dotted.key>": bool, ...}.
	HeaderFlags = "X-Kombify-Flags"
	// HeaderBudgets is a JSON object {"<dotted.key>": {<budget object>}, ...}.
	HeaderBudgets = "X-Kombify-Budgets"
	// HeaderFlagsSignature is "v1=<base64url-hmac>" over the flags payload.
	HeaderFlagsSignature = "X-Kombify-Flags-Signature"
	// HeaderFlagsTimestamp is the unix-seconds timestamp bound into the signature.
	HeaderFlagsTimestamp = "X-Kombify-Flags-Timestamp"
	// HeaderFlagsKeyID identifies which EDGE_AUTH secret signed the payload.
	HeaderFlagsKeyID = "X-Kombify-Flags-Key-ID"

	decisionSignatureVersionV2 = "v2"

	// FlagEvaluationStatePrefix and FlagUnavailablePrefix name the reserved
	// keys of the signed flags map that carry the evaluation state
	// (kombify-Gateway docs/API_REFERENCE.md "Signed flag envelope"): exactly
	// one "$flag_evaluation:<state>" and one "$flag_unavailable:<key>" per key
	// the Gateway could not evaluate, each true. Verification moves every "$"
	// key out of Flags.
	FlagEvaluationStatePrefix = "$flag_evaluation:"
	FlagUnavailablePrefix     = "$flag_unavailable:"
)

// FlagEvaluationState says how complete the Gateway's flag evaluation behind
// a verified FlagSet was.
type FlagEvaluationState string

const (
	// FlagEvaluationComplete: every evaluated flag has a provider answer, so a
	// false value is a denial.
	FlagEvaluationComplete FlagEvaluationState = "complete"
	// FlagEvaluationFailed: the evaluation is incomplete; a false value and
	// every key in UnavailableFlags is not an answer.
	FlagEvaluationFailed FlagEvaluationState = "failed"
	// FlagEvaluationNotEvaluated: the Gateway evaluated no flag for this hop.
	FlagEvaluationNotEvaluated FlagEvaluationState = "not_evaluated"
	// FlagEvaluationUnstated: no readable state, as from a producer that
	// predates it, an application-built set or an expired one.
	FlagEvaluationUnstated FlagEvaluationState = ""
)

// FlagDecision is one flag as an origin may act on it. Only FlagDenied means
// "turned off"; FlagFailed means the Gateway could not evaluate it.
type FlagDecision int

const (
	// FlagUnanswered: no current signed answer (absent key, nothing
	// evaluated, stateless, expired or application-built set).
	FlagUnanswered FlagDecision = iota
	// FlagGranted: the signed value is true.
	FlagGranted
	// FlagDenied: a complete evaluation answered false.
	FlagDenied
	// FlagFailed: the evaluation of this flag, or the whole evaluation, failed.
	FlagFailed
)

func (d FlagDecision) String() string {
	switch d {
	case FlagGranted:
		return "granted"
	case FlagDenied:
		return "denied"
	case FlagFailed:
		return "failed"
	default:
		return "unanswered"
	}
}

// FlagSet is a snapshot of per-request flags and budgets from the edge.
// Verified sets retain their original signature window across copies. Read
// request authority through Bool, FlagsFromContext, or VerifiedBudget; the
// exported maps alone are snapshots, not proof of current authority.
type FlagSet struct {
	Flags   map[string]bool
	Budgets map[string]json.RawMessage

	// decisionBinding is deliberately unexported. Callers may still construct a
	// FlagSet for non-authoritative release flags, but only this package can mark
	// a commercial decision as verified against the request-bound v2 envelope.
	decisionBinding *DecisionBinding
	decisionDigest  [sha256.Size]byte
	validFrom       time.Time
	validUntil      time.Time
	// decision is what verification saw, never changed afterwards and shared
	// by copies. Decision reads only this, so an application-built set or a
	// later change of Flags cannot grant.
	decision *flagDecisionSnapshot
}

// flagDecisionSnapshot is immutable after verification.
type flagDecisionSnapshot struct {
	flags       map[string]bool
	state       FlagEvaluationState
	unavailable []string
}

// DecisionBinding is the immutable provenance of a request-bound v2 flag and
// budget decision. Origins must compare SubjectID and TenantID with their
// authenticated resource operation before treating a budget as authority.
type DecisionBinding struct {
	Version      string
	KeyID        string
	SubjectID    string
	TenantID     string
	Audience     string
	PublicPrefix string
	Method       string
	SignedPath   string
	RequestID    string
	EdgeKeyID    string
	Nonce        string
	IssuedAt     time.Time
}

// VerifiedDecisionBinding returns request-bound commercial-decision
// provenance only when FlagSet came from VerifyDecisionHeaders. A FlagSet
// assembled by application code or restored from a job payload has no such
// provenance and must fail closed for cost-bearing authorization.
func (f FlagSet) VerifiedDecisionBinding() (DecisionBinding, bool) {
	if !f.validAt(time.Now()) || f.decisionBinding == nil || f.decisionDigest == ([sha256.Size]byte{}) || f.decisionDigest != flagSetDigest(f) {
		return DecisionBinding{}, false
	}
	return *f.decisionBinding, true
}

// VerifiedBudget returns a detached copy of one budget together with its
// request binding. It fails closed if application code changed any flag or
// budget after verification.
func (f FlagSet) VerifiedBudget(key string) (json.RawMessage, DecisionBinding, bool) {
	binding, ok := f.VerifiedDecisionBinding()
	if !ok {
		return nil, DecisionBinding{}, false
	}
	raw, ok := f.Budgets[key]
	if !ok {
		return nil, DecisionBinding{}, false
	}
	return append(json.RawMessage(nil), raw...), binding, true
}

// Bool returns the flag value, or def if absent. A verified set outside its
// signature window returns false even when def is true. Application-created
// release flags have no signature window; they confer no commercial provenance.
func (f FlagSet) Bool(key string, def bool) bool {
	if !f.validAt(time.Now()) {
		return false
	}
	if f.Flags == nil {
		return def
	}
	if v, ok := f.Flags[key]; ok {
		return v
	}
	return def
}

// EvaluationState returns the signed evaluation state of a verified set
// within its signature window, otherwise FlagEvaluationUnstated.
func (f FlagSet) EvaluationState() FlagEvaluationState {
	if f.decision == nil || !f.validAt(time.Now()) {
		return FlagEvaluationUnstated
	}
	return f.decision.state
}

// UnavailableFlags returns a copy of the keys the Gateway could not evaluate.
func (f FlagSet) UnavailableFlags() []string {
	if f.decision == nil || !f.validAt(time.Now()) {
		return nil
	}
	return append([]string(nil), f.decision.unavailable...)
}

// Decision tells a denial from a failed evaluation for one flag. It answers
// from the snapshot verification took, so only a set this package verified
// grants or denies: an application-built set, and a key added to or changed
// in Flags afterwards, answer what was signed or FlagUnanswered. It keeps the
// signature window: an expired set answers nothing.
func (f FlagSet) Decision(key string) FlagDecision {
	snapshot := f.decision
	if snapshot == nil || !f.validAt(time.Now()) {
		return FlagUnanswered
	}
	value, ok := snapshot.flags[key]
	if !ok {
		return FlagUnanswered
	}
	for _, unavailable := range snapshot.unavailable {
		if unavailable == key {
			return FlagFailed
		}
	}
	switch {
	case value:
		return FlagGranted
	case snapshot.state == FlagEvaluationComplete:
		return FlagDenied
	case snapshot.state == FlagEvaluationFailed:
		return FlagFailed
	default:
		return FlagUnanswered
	}
}

// WithFlagEvaluation returns flags for a signer with the evaluation state in
// the reserved keys. Caller keys starting with "$" are dropped; unavailable
// keys are de-duplicated.
func WithFlagEvaluation(flags map[string]bool, state FlagEvaluationState, unavailable ...string) map[string]bool {
	out := make(map[string]bool, len(flags)+1+len(unavailable))
	for key, value := range flags {
		if !strings.HasPrefix(key, "$") {
			out[key] = value
		}
	}
	out[FlagEvaluationStatePrefix+string(state)] = true
	for _, key := range sortedUnique(unavailable) {
		out[FlagUnavailablePrefix+key] = true
	}
	return out
}

func sortedUnique(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// bindFlagEvaluation moves every reserved "$" key out of Flags and takes the
// decision snapshot. A state is readable only as exactly one known
// "$flag_evaluation:<state>" set to true; a missing, unknown or contradictory
// reserved entry is unstated, never an error: it cannot deny anything.
func (f *FlagSet) bindFlagEvaluation() {
	var states, unavailable []string
	malformed := false
	for key, value := range f.Flags {
		if !strings.HasPrefix(key, "$") {
			continue
		}
		delete(f.Flags, key)
		switch {
		case strings.HasPrefix(key, FlagEvaluationStatePrefix) && value:
			states = append(states, strings.TrimPrefix(key, FlagEvaluationStatePrefix))
		case strings.HasPrefix(key, FlagUnavailablePrefix) && value && len(key) > len(FlagUnavailablePrefix):
			unavailable = append(unavailable, strings.TrimPrefix(key, FlagUnavailablePrefix))
		default:
			malformed = true
		}
	}
	snapshot := &flagDecisionSnapshot{flags: make(map[string]bool, len(f.Flags)), state: FlagEvaluationUnstated}
	for key, value := range f.Flags {
		snapshot.flags[key] = value
	}
	if !malformed && len(states) == 1 {
		switch state := FlagEvaluationState(states[0]); state {
		case FlagEvaluationComplete, FlagEvaluationFailed, FlagEvaluationNotEvaluated:
			snapshot.state, snapshot.unavailable = state, sortedUnique(unavailable)
		}
	}
	f.decision = snapshot
}

// validAt uses the same inclusive window as ingress timestamp validation.
// The zero window belongs only to application-created, non-authoritative flags.
func (f FlagSet) validAt(now time.Time) bool {
	return f.validUntil.IsZero() || (!now.Before(f.validFrom) && !now.After(f.validUntil))
}

func (f *FlagSet) setValidity(issuedAt time.Time, window time.Duration) {
	if window <= 0 {
		window = defaultSignatureWindow
	}
	f.validFrom = issuedAt.Add(-window)
	f.validUntil = issuedAt.Add(window)
}

type flagsCtxKey struct{}

// FlagsToContext stores a verified FlagSet for downstream handlers.
func FlagsToContext(ctx context.Context, fs FlagSet) context.Context {
	return context.WithValue(ctx, flagsCtxKey{}, cloneFlagSet(fs))
}

// FlagsFromContext retrieves a detached snapshot only while its original
// signature window is valid. Copying or reattaching a set never renews it.
func FlagsFromContext(ctx context.Context) (FlagSet, bool) {
	fs, ok := ctx.Value(flagsCtxKey{}).(FlagSet)
	if !ok || !fs.validAt(time.Now()) {
		return FlagSet{}, false
	}
	return cloneFlagSet(fs), true
}

func cloneFlagSet(in FlagSet) FlagSet {
	out := FlagSet{
		Flags:          make(map[string]bool, len(in.Flags)),
		Budgets:        make(map[string]json.RawMessage, len(in.Budgets)),
		decisionDigest: in.decisionDigest,
		validFrom:      in.validFrom,
		validUntil:     in.validUntil,
		decision:       in.decision,
	}
	for key, value := range in.Flags {
		out.Flags[key] = value
	}
	for key, value := range in.Budgets {
		out.Budgets[key] = append(json.RawMessage(nil), value...)
	}
	if in.decisionBinding != nil {
		binding := *in.decisionBinding
		out.decisionBinding = &binding
	}
	return out
}

func flagSetDigest(set FlagSet) [sha256.Size]byte {
	flagsJSON, flagsErr := json.Marshal(set.Flags)
	budgetsJSON, budgetsErr := json.Marshal(set.Budgets)
	if flagsErr != nil || budgetsErr != nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(append(append(flagsJSON, '\n'), budgetsJSON...))
}

func flagsPayload(keyID, timestamp, flagsJSON, budgetsJSON string) string {
	var b strings.Builder
	b.Grow(len(edgeSignatureVersion) + len(keyID) + len(timestamp) + len(flagsJSON) + len(budgetsJSON) + 4)
	b.WriteString(edgeSignatureVersion)
	b.WriteByte('\n')
	b.WriteString(keyID)
	b.WriteByte('\n')
	b.WriteString(timestamp)
	b.WriteByte('\n')
	b.WriteString(flagsJSON)
	b.WriteByte('\n')
	b.WriteString(budgetsJSON)
	return b.String()
}
