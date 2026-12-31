package guardreach

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// The homelab identity agent link (HOMELAB-IDENTITY-ACCESS-TARGET section 7,
// Gateway ADR 0042 "Agent node envelope contract"). The Gateway answers the
// Connect registration of a server with the node's agent envelope
// verification key (agent_envelope). Homelab checks it against the
// registration, keeps it on the server's reach row and delivers it, with the
// server, the Connect tenant, the node owner's subject and the D10-linked
// household members, to the node over the Guard (StackKit AGENT_LINK_INSTALL).
// The node pins it and verifies agent envelopes against it; the key is public
// and the references are opaque subjects, so nothing here is a credential.
const (
	agentEnvelopeAlg        = "EdDSA"
	agentEnvelopeTyp        = "kombify-agent-envelope+jwt"
	agentEnvelopeIss        = "kombify-gateway"
	agentLinkRequestSchema  = "stackkit.home-agent-link-request/v1"
	agentLinkMaxMembers     = 63
	agentLinkDeliverTimeout = 45 * time.Second
	agentLinkRecordTimeout  = 10 * time.Second
	// agentKeyRefresh is how often a registered server hands a fresh host
	// proof so the Gateway answers with its current key: a new Gateway master
	// key id reaches the node through the same path within a day.
	agentKeyRefresh = 24 * time.Hour
	// agentLinkQuestion is how long the node keeps its question open. It waits
	// for the Owner itself and pins the link; Homelab reads the result with the
	// regular pass and when the Owner looks at the page, at most once in
	// agentLinkLookPause.
	agentLinkQuestion  = 5 * time.Minute
	agentLinkLookPause = 5 * time.Second
	// agentLinkAskPause is how long the Owner waits between two questions.
	agentLinkAskPause = 30 * time.Second
	// A server that is still being set up cannot take the link yet. For
	// agentLinkSetupWindow it is tried every agentLinkSetupPoll, so the
	// confirmation is open soon after the setup ends.
	agentLinkSetupPoll   = time.Minute
	agentLinkSetupWindow = 2 * time.Hour
	// A node without numbered requests does not wait by itself: it is dispatched
	// to again every agentLinkOwnerPoll while it keeps the request open (five
	// minutes), and asked again after agentLinkOwnerBackoff.
	agentLinkOwnerPoll    = 20 * time.Second
	agentLinkOwnerWindow  = 6 * time.Minute
	agentLinkOwnerBackoff = 6 * time.Hour
	// agentLinkExpiredLook is how often the state of a question that ran out is
	// read: the use of an app may have opened it again on the server since.
	agentLinkExpiredLook = 30 * time.Minute

	ReasonAgentKeyInvalid       = "agent_envelope_key_invalid"
	ReasonAgentLinkMembers      = "agent_link_members_unavailable"
	ReasonAgentLinkDelivery     = "agent_link_delivery_failed"
	ReasonAgentLinkOffline      = "agent_link_server_offline"
	ReasonAgentLinkUpdate       = "agent_link_update_required"
	ReasonAgentLinkRemoveFailed = "agent_link_remove_unreachable"
	ReasonAgentLinkRequested    = "agent_link_requested"
	ReasonAgentLinkOwnerPending = "agent_link_owner_approval_pending"
	ReasonAgentLinkOwnerExpired = "agent_link_owner_approval_expired"
	// ReasonAgentLinkOwnerExpiredOld is an unanswered confirmation on a node
	// without numbered requests, which cannot be asked again on demand.
	ReasonAgentLinkOwnerExpiredOld = "agent_link_owner_approval_expired_old_server"
	// ReasonAgentLinkMoreRights is a finished link whose server offers the
	// assistant more than the Owner confirmed.
	ReasonAgentLinkMoreRights     = "agent_link_more_rights"
	agentLinkDigestPrefix         = "sha256:"
	agentLinkUsernamePatternText  = `^[a-z0-9][a-z0-9._-]{0,63}$`
	agentEnvelopeKeyIDPatternText = `^[A-Za-z0-9._-]{1,48}\.([1-9][0-9]{0,17})$`
)

var (
	agentEnvelopeNodeID   = regexp.MustCompile(`^tsn_[0-9A-HJKMNP-TV-Z]{26}$`)
	agentEnvelopeKeyID    = regexp.MustCompile(agentEnvelopeKeyIDPatternText)
	agentLinkUsername     = regexp.MustCompile(agentLinkUsernamePatternText)
	errAgentKeyInvalid    = errors.New("guardreach: the Gateway agent envelope key does not match its registration")
	errAgentLinkUnwritten = errors.New("guardreach: the agent link state was not recorded")
	// ErrAgentLinkOwnerPending is the node's answer while a new key or owner
	// waits for the Owner's passkey step-up in the Hub.
	ErrAgentLinkOwnerPending = errors.New("guardreach: the agent link waits for the Owner's passkey approval on the node")
)

// ErrAgentLinkOwnerExpired is its answer once the Owner left the attempt
// unanswered, or another request on the node took its place.
var ErrAgentLinkOwnerExpired = errors.New("guardreach: the agent link attempt ended without the Owner's approval")

// AgentLinkFailure is a delivery the server did not accept. ReasonCode is one of
// the fixed agent link codes, or empty. Answered says that the node itself
// refused; otherwise nothing is known about an attempt it may hold open. Only
// the code is recorded and logged, never what the server or a cause says.
type AgentLinkFailure struct {
	ReasonCode string
	Answered   bool
}

func (e *AgentLinkFailure) Error() string { return "agent link delivery failed: " + e.reason() }

func (e *AgentLinkFailure) reason() string {
	if e.ReasonCode == "" {
		return ReasonAgentLinkDelivery
	}
	return e.ReasonCode
}

func agentLinkFailure(err error) *AgentLinkFailure {
	var failure *AgentLinkFailure
	if errors.As(err, &failure) {
		return failure
	}
	return &AgentLinkFailure{}
}

// AgentEnvelopeJWK is the public Ed25519 key of the key document.
type AgentEnvelopeJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
}

// AgentEnvelopeKey is the Gateway's agent_envelope member, field for field.
type AgentEnvelopeKey struct {
	Alg               string           `json:"alg"`
	Typ               string           `json:"typ"`
	Iss               string           `json:"iss"`
	Aud               string           `json:"aud"`
	Kid               string           `json:"kid"`
	JWK               AgentEnvelopeJWK `json:"jwk"`
	JKT               string           `json:"jkt"`
	BindingGeneration int64            `json:"binding_generation"`
}

// Validate checks the key document against the registration it came with:
// the node id is the audience, the generation is the binding generation (and
// the kid suffix), and jkt is the RFC 7638 thumbprint of the Ed25519 key.
func (k AgentEnvelopeKey) Validate(nodeID string, generation int64) error {
	match := agentEnvelopeKeyID.FindStringSubmatch(k.Kid)
	raw, err := base64.RawURLEncoding.Strict().DecodeString(k.JWK.X)
	switch {
	case k.Alg != agentEnvelopeAlg, k.Typ != agentEnvelopeTyp, k.Iss != agentEnvelopeIss,
		!agentEnvelopeNodeID.MatchString(k.Aud), k.Aud != nodeID,
		k.BindingGeneration < 1, k.BindingGeneration != generation,
		match == nil, match[1] != strconv.FormatInt(k.BindingGeneration, 10),
		k.JWK.Kty != "OKP", k.JWK.Crv != "Ed25519", err != nil, len(raw) != 32,
		k.JKT != agentEnvelopeThumbprint(k.JWK.X):
		return errAgentKeyInvalid
	}
	return nil
}

func agentEnvelopeThumbprint(x string) string {
	digest := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + x + `"}`))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// AgentLinkMember is one household member whose D10 link is verified: the
// kombify (Auth0) subject and the Pocket ID username on the homelab.
type AgentLinkMember struct {
	CloudSubject string `json:"cloudSubject"`
	Username     string `json:"username"`
}

// AgentLinkDelivery reaches the node of one reach row over its Guard and reads
// the D10-linked household members of the row's stack. Install and Remove run
// the StackKit operations AGENT_LINK_INSTALL and AGENT_LINK_REMOVE on the
// row's own Guard worker and return only after the node's result verified. Their
// errors are ErrAgentLinkOwnerPending, ErrAgentLinkOwnerExpired or an
// AgentLinkFailure. Install's moreRights says that the node offers rights the
// Owner has not confirmed. AnswersAttempts reports whether the node knows
// numbered requests; it asks no server.
type AgentLinkDelivery interface {
	AnswersAttempts(ctx context.Context, row Row) (bool, error)
	LinkedMembers(ctx context.Context, row Row) ([]AgentLinkMember, error)
	Install(ctx context.Context, row Row, request []byte) (moreRights bool, err error)
	Remove(ctx context.Context, row Row, request []byte) error
}

type agentLinkRequest struct {
	Schema        string            `json:"schema"`
	ServerID      string            `json:"serverId"`
	TenantID      string            `json:"tenantId"`
	AgentEnvelope json.RawMessage   `json:"agentEnvelope,omitempty"`
	OwnerSubject  string            `json:"ownerSubject,omitempty"`
	Members       []AgentLinkMember `json:"members,omitzero"`
	Attempt       int64             `json:"attempt,omitempty"`
	Ask           bool              `json:"ask,omitempty"`
	Look          bool              `json:"look,omitempty"`
}

// AgentLinkRequest builds the exact request bytes for a row: the stored key,
// the server, the Connect tenant (the envelope's tid), the owner (the only
// person the Gateway issues envelopes for on this node) and the members in a
// stable order. A member without a valid username, the owner's own subject
// and duplicates are left out; the node maps each to its account. attempt is the
// number of the request, 0 for none, and ask the Owner's wish to confirm what the
// node offers beyond the confirmed rights. look only reads a finished link: the
// node asks nobody, also when the link is gone there.
func AgentLinkRequest(row Row, members []AgentLinkMember, attempt int64, ask, look bool) ([]byte, error) {
	if row.AgentKey == "" || row.ServerID == "" || row.ConnectTenantID == "" || row.OwnerSubjectID == "" {
		return nil, errAgentKeyInvalid
	}
	seenSubject, seenUser := map[string]bool{row.OwnerSubjectID: true}, map[string]bool{}
	selected := make([]AgentLinkMember, 0, len(members))
	for _, member := range members {
		member.CloudSubject, member.Username = strings.TrimSpace(member.CloudSubject), strings.TrimSpace(member.Username)
		if member.CloudSubject == "" || !agentLinkUsername.MatchString(member.Username) || seenSubject[member.CloudSubject] || seenUser[member.Username] {
			continue
		}
		seenSubject[member.CloudSubject], seenUser[member.Username] = true, true
		selected = append(selected, member)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Username < selected[j].Username })
	if len(selected) > agentLinkMaxMembers {
		selected = selected[:agentLinkMaxMembers]
	}
	return json.Marshal(agentLinkRequest{
		Schema: agentLinkRequestSchema, ServerID: row.ServerID, TenantID: row.ConnectTenantID,
		AgentEnvelope: json.RawMessage(row.AgentKey), OwnerSubject: row.OwnerSubjectID, Members: selected, Attempt: attempt, Ask: ask, Look: look,
	})
}

func agentLinkDigest(request []byte) string {
	digest := sha256.Sum256(request)
	return agentLinkDigestPrefix + hex.EncodeToString(digest[:])
}

// agentKeyRefreshWanted reports a registered server whose key was last read
// more than agentKeyRefresh ago: the Guard is asked for one more Connect host
// proof and the registration is repeated to read the Gateway's current key.
func (r Row) agentKeyRefreshWanted(now time.Time) bool {
	if r.Desired != DesiredActive || r.Generation < 1 || r.ConnectTenantID == "" || !r.Connect.registeredAt(r.Generation) || r.Connect.UpdatedAt == nil {
		return false
	}
	if r.Connect.RetryAt != nil && now.Before(*r.Connect.RetryAt) {
		return false
	}
	return !now.Before(r.Connect.UpdatedAt.Add(agentKeyRefresh))
}

// dailyRefreshWanted repeats a registration for what is not told otherwise: the
// Gateway's current agent key, and the enrollment dates it needs to offer a
// server it listed earlier for pairing by its own key.
func (s *Service) dailyRefreshWanted(row Row, now time.Time) bool {
	return (s.cfg.AgentLinks != nil || s.cfg.ServerKeyPairing) && row.agentKeyRefreshWanted(now)
}

// enrolledFacts is what the owner is shown about this server, only while the
// key being registered is the one Homelab holds for it. It comes with the
// Guard's own request (ExchangeRequest.Identity) and is never looked up: a
// registration does not wait for it. Without it Gateway offers the pairing text.
func (s *Service) enrolledFacts(row Row, identity *controlplane.WorkerIdentity, now time.Time) (since, keyChanged time.Time) {
	if !s.cfg.ServerKeyPairing || identity == nil || identity.TenantID != row.TenantID || identity.WorkerID != row.WorkerID ||
		identity.State != controlplane.WorkerIdentityBound || identity.Thumbprint != row.KeyThumbprint || identity.CredentialEpoch != row.CredentialEpoch {
		return since, keyChanged
	}
	since, keyChanged = enrollmentDates(*identity)
	// A routine change is dated by the end of the short overlap of both keys.
	if keyChanged.After(now) {
		keyChanged = now
	}
	return since, keyChanged
}

// enrollmentDates is when the current enrollment began and when its key last
// changed since then.
func enrollmentDates(identity controlplane.WorkerIdentity) (since, keyChanged time.Time) {
	switch {
	case identity.PreviousThumbprint == "":
		return identity.IssuedAt, keyChanged
	case identity.PreviousValidUntil == nil:
		// Changed, but not known when: the enrollment date alone would mislead.
		return since, keyChanged
	}
	return identity.IssuedAt, *identity.PreviousValidUntil
}

// storeAgentKey records the key document of a successful registration on the
// row. It returns true when the stored key changed, so the link is delivered
// again.
func storeAgentKey(r *Row, node *Node, now time.Time) bool {
	key := ""
	if node != nil && node.AgentEnvelope != nil {
		if raw, err := json.Marshal(node.AgentEnvelope); err == nil {
			key = string(raw)
		}
	}
	if node != nil && node.AgentEnvelopeInvalid {
		r.AgentLink = Target{State: TargetFailed, Generation: r.Generation, ReasonCode: ReasonAgentKeyInvalid, UpdatedAt: &now}
	}
	if key == r.AgentKey {
		// Read a finished link once a day too: a newer release on the server may
		// offer more, and only a request it knows can be asked again from an app.
		// A node without request numbers is not asked (deliverAgentLink).
		if key != "" && r.AgentLink.registeredAt(r.Generation) && r.AgentLink.RetryAt == nil {
			r.AgentLink.RetryAt = &now
		}
		return false
	}
	r.AgentKey = key
	if key != "" {
		r.AgentLink = Target{State: TargetPending, Generation: r.Generation, Ref: r.AgentLink.Ref, UpdatedAt: &now}
	}
	return true
}

// deliverAgentLink brings the node's pin to the row's current key and linked
// members. A request the node already pinned for this generation is not sent
// again; a failed delivery of the same request waits for its retry time. A new
// key or owner needs the Owner's passkey step-up on the node.
func (s *Service) deliverAgentLink(ctx context.Context, tenantID, workerID string) error {
	if s.cfg.AgentLinks == nil {
		return nil
	}
	row, err := s.cfg.Store.Get(ctx, tenantID, workerID)
	if err != nil {
		return err
	}
	current := row.AgentLink
	thisLink := current.Generation == row.Generation
	if row.Desired != DesiredActive || row.AgentKey == "" || !row.Connect.registeredAt(row.Generation) ||
		(thisLink && current.State == TargetRevoked) {
		return nil
	}
	now := s.now()
	members, err := s.cfg.AgentLinks.LinkedMembers(ctx, *row)
	if err != nil {
		if thisLink && current.awaitsOwner() {
			return nil
		}
		retry, at := now.Add(connectRetryable), &now
		if current.UpdatedAt != nil {
			at = current.UpdatedAt
		}
		return s.recordAgentLink(ctx, *row, Target{State: TargetFailed, Generation: row.Generation, Ref: current.Ref, ReasonCode: ReasonAgentLinkMembers, UpdatedAt: at, RetryAt: &retry}, "", nil)
	}
	request, err := AgentLinkRequest(*row, members, 0, false, false)
	if err != nil {
		return s.recordAgentLink(ctx, *row, Target{State: TargetFailed, Generation: row.Generation, ReasonCode: ReasonAgentKeyInvalid, UpdatedAt: &now}, "", nil)
	}
	digest := agentLinkDigest(request)
	same := thisLink && current.Ref == digest
	if same && (current.State == TargetRegistered && current.RetryAt == nil || current.RetryAt != nil && now.Before(*current.RetryAt)) {
		return nil
	}
	numbered, err := s.cfg.AgentLinks.AnswersAttempts(ctx, *row)
	finished := same && current.State == TargetRegistered
	if err == nil && !numbered {
		if finished {
			// A look means nothing there: the node would ask the Owner again for
			// a link that was removed at its console.
			current.RetryAt = nil
			return s.recordAgentLink(ctx, *row, current, "", nil)
		}
		return s.deliverUnnumberedAgentLink(ctx, *row, request, digest, same)
	}
	if !same {
		// The number and the request it belongs to are recorded before the first
		// dispatch, so a repeated one never asks a second time.
		next := Target{State: TargetPending, Generation: row.Generation, Ref: digest, UpdatedAt: current.UpdatedAt}
		if thisLink && current.requested() {
			next.ReasonCode = ReasonAgentLinkRequested
		}
		if !(thisLink && current.requested() && current.Ref == "") {
			next.UpdatedAt = nextAgentLinkNumber(current, now)
		}
		if recorded, setErr := s.setAgentLink(ctx, *row, next); setErr != nil || !recorded {
			return setErr
		}
		row.AgentLink, current = next, next
	}
	var moreRights bool
	if err == nil {
		if current.UpdatedAt == nil {
			return nil
		}
		if request, err = AgentLinkRequest(*row, members, current.UpdatedAt.UnixMicro(), current.requested(), finished); err != nil {
			return err
		}
		if err := s.noteAgentLink(ctx, *row, digest); err != nil {
			return err
		}
		callCtx, cancel := context.WithTimeout(ctx, agentLinkDeliverTimeout)
		moreRights, err = s.cfg.AgentLinks.Install(callCtx, *row, request)
		cancel()
	}
	done := s.now()
	outcome := Target{State: TargetPending, Generation: row.Generation, Ref: digest, UpdatedAt: current.UpdatedAt}
	failure := agentLinkFailure(err)
	switch {
	case err == nil:
		outcome.State = TargetRegistered
		if moreRights {
			outcome.ReasonCode = ReasonAgentLinkMoreRights
		}
		return s.recordAgentLink(ctx, *row, outcome, digest, nil)
	case errors.Is(err, ErrAgentLinkOwnerPending),
		!failure.Answered && !errors.Is(err, ErrAgentLinkOwnerExpired) && current.awaitsOwner() && done.Sub(*current.UpdatedAt) < agentLinkQuestion:
		// A server that does not answer this time still waits for the Owner.
		look := done.Add(agentLinkLookPause)
		outcome.ReasonCode, outcome.RetryAt = ReasonAgentLinkOwnerPending, &look
		return s.recordAgentLink(ctx, *row, outcome, "", nil)
	case errors.Is(err, ErrAgentLinkOwnerExpired):
		later := done.Add(agentLinkExpiredLook)
		outcome.ReasonCode, outcome.RetryAt = ReasonAgentLinkOwnerExpired, &later
		return s.recordAgentLink(ctx, *row, outcome, "", nil)
	case current.State == TargetRegistered:
		// Only a look at a finished link: it stays as it was.
		outcome = current
		outcome.RetryAt = nil
		return s.recordAgentLink(ctx, *row, outcome, "", nil)
	}
	target, due := s.failedAgentLink(*row, failure, digest, done)
	target.UpdatedAt = current.UpdatedAt
	return s.recordAgentLink(ctx, *row, target, "", due)
}

// deliverUnnumberedAgentLink is the delivery to a node whose StackKits release
// does not wait for the Owner by itself: while its question is open the request
// is dispatched again every agentLinkOwnerPoll so the node picks up the approval
// within its 60 s window. A step-up the Owner left unanswered is raised again
// only after agentLinkOwnerBackoff.
func (s *Service) deliverUnnumberedAgentLink(ctx context.Context, row Row, request []byte, digest string, same bool) error {
	now, current := s.now(), row.AgentLink
	if err := s.noteAgentLink(ctx, row, digest); err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, agentLinkDeliverTimeout)
	_, err := s.cfg.AgentLinks.Install(callCtx, row, request)
	cancel()
	switch {
	case errors.Is(err, ErrAgentLinkOwnerPending):
		// The window starts with the first pending answer for this request.
		started := now
		if same && current.awaitsOwner() {
			started = *current.UpdatedAt
		}
		if now.Sub(started) >= agentLinkOwnerWindow {
			retry := now.Add(agentLinkOwnerBackoff)
			return s.recordAgentLink(ctx, row, Target{State: TargetPending, Generation: row.Generation, Ref: digest, ReasonCode: ReasonAgentLinkOwnerExpiredOld, UpdatedAt: &now, RetryAt: &retry}, "", nil)
		}
		retry := now.Add(agentLinkOwnerPoll)
		return s.recordAgentLink(ctx, row, Target{State: TargetPending, Generation: row.Generation, Ref: digest, ReasonCode: ReasonAgentLinkOwnerPending, UpdatedAt: &started, RetryAt: &retry}, "", &retry)
	case err != nil:
		target, due := s.failedAgentLink(row, agentLinkFailure(err), digest, now)
		return s.recordAgentLink(ctx, row, target, "", due)
	}
	return s.recordAgentLink(ctx, row, Target{State: TargetRegistered, Generation: row.Generation, Ref: digest, UpdatedAt: &now}, digest, nil)
}

// failedAgentLink is the target of a delivery the server did not take, and when
// the pass looks at a server that is still being set up again.
func (s *Service) failedAgentLink(row Row, failure *AgentLinkFailure, digest string, now time.Time) (Target, *time.Time) {
	reason := failure.reason()
	s.log.Warn("guard_reach_agent_link_failed", "worker_id", row.WorkerID, "reason", reason)
	retry := now.Add(connectRetryable)
	if row.AgentLink.State == TargetFailed && row.AgentLink.Ref == digest {
		retry = now.Add(connectPermanent)
	}
	var due *time.Time
	if (reason == ReasonAgentLinkOffline || reason == ReasonAgentLinkUpdate) && now.Sub(row.CreatedAt) < agentLinkSetupWindow {
		retry = now.Add(agentLinkSetupPoll)
		due = &retry
	}
	return Target{State: TargetFailed, Generation: row.Generation, Ref: digest, ReasonCode: reason, UpdatedAt: &now, RetryAt: &retry}, due
}

// noteAgentLink records, before a request leaves, that the node may pin it. Its
// answer can be lost or never be asked for again, so the note stays until the
// node confirms a removal (removeAgentLink).
func (s *Service) noteAgentLink(ctx context.Context, row Row, digest string) error {
	if row.AgentLinkPinned != "" {
		return nil
	}
	_, err := s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
		if r.AgentLinkPinned != "" {
			return false
		}
		r.AgentLinkPinned = digest
		return true
	})
	return err
}

// recordAgentLink stores the outcome of one dispatch. What a request that is no
// longer the row's newest still answered is dropped, except the pin.
func (s *Service) recordAgentLink(ctx context.Context, row Row, target Target, pinned string, due *time.Time) error {
	// The record outlives the end of this process's work, else a pin is unknown.
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), agentLinkRecordTimeout)
	defer stop()
	_, err := s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
		// What the node pinned is recorded whatever happened meanwhile,
		// so a removal always knows there is a pin to remove.
		changed := pinned != "" && r.AgentLinkPinned != pinned
		if changed {
			r.AgentLinkPinned = pinned
		}
		if r.Generation != row.Generation || r.AgentKey != row.AgentKey || r.Desired != DesiredActive || !r.AgentLink.sameRequest(row.AgentLink) {
			return changed
		}
		r.AgentLink = target
		if due != nil {
			r.NextAttemptAt = *due
		}
		return true
	})
	return err
}

// setAgentLink records target if the row still carries the request it was read
// with.
func (s *Service) setAgentLink(ctx context.Context, row Row, target Target) (bool, error) {
	set := false
	_, err := s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
		set = r.Generation == row.Generation && r.AgentKey == row.AgentKey && r.Desired == DesiredActive && r.AgentLink.sameRequest(row.AgentLink)
		if set {
			r.AgentLink = target
		}
		return set
	})
	return set && err == nil, err
}

// nextAgentLinkNumber numbers a request or a removal by its time, in the
// database's microseconds and always above the one before it.
func nextAgentLinkNumber(current Target, now time.Time) *time.Time {
	number := now.Truncate(time.Microsecond)
	if current.UpdatedAt != nil && !number.After(*current.UpdatedAt) {
		number = current.UpdatedAt.Truncate(time.Microsecond).Add(time.Microsecond)
	}
	return &number
}

func (t Target) requested() bool {
	return t.State == TargetPending && t.ReasonCode == ReasonAgentLinkRequested && t.UpdatedAt != nil
}

func (t Target) awaitsOwner() bool {
	return t.State == TargetPending && t.ReasonCode == ReasonAgentLinkOwnerPending && t.UpdatedAt != nil
}

// sameRequest reports whether both name the same request: its content and its
// number.
func (t Target) sameRequest(other Target) bool {
	if t.Generation != other.Generation || t.Ref != other.Ref || (t.UpdatedAt == nil) != (other.UpdatedAt == nil) {
		return false
	}
	return t.UpdatedAt == nil || t.UpdatedAt.Truncate(time.Microsecond).Equal(other.UpdatedAt.Truncate(time.Microsecond))
}

// ErrAgentLinkNotReady means the server has no key to deliver yet.
var ErrAgentLinkNotReady = errors.New("guardreach: the server has no agent link to confirm yet")

// ErrAgentLinkTooSoon means the Owner was asked only a moment ago.
var ErrAgentLinkTooSoon = errors.New("guardreach: the agent link was asked for a moment ago")

// RequestAgentLink is the Owner asking for the confirmation: a new request with
// a new number goes out with the next pass, and the server raises its question
// in the Hub. It approves nothing; the passkey does. An open question and a
// finished link without anything left to confirm stay as they are.
func (s *Service) RequestAgentLink(ctx context.Context, tenantID, workerID, owner string) (*Row, error) {
	now := s.now()
	return s.updateAgentLink(ctx, tenantID, workerID, owner, func(r *Row) (bool, error) {
		link := r.AgentLink
		if link.registeredAt(r.Generation) && link.ReasonCode != ReasonAgentLinkMoreRights ||
			link.awaitsOwner() || link.requested() || link.ReasonCode == ReasonAgentLinkOwnerExpiredOld {
			return false, nil
		}
		if !link.registeredAt(r.Generation) && link.UpdatedAt != nil && now.Sub(*link.UpdatedAt) < agentLinkAskPause {
			return false, ErrAgentLinkTooSoon
		}
		r.AgentLink = Target{State: TargetPending, Generation: r.Generation, ReasonCode: ReasonAgentLinkRequested, UpdatedAt: nextAgentLinkNumber(link, now)}
		r.NextAttemptAt = now
		return true, nil
	})
}

// LookAtAgentLink reads the server's own state with the next pass, for the Owner
// who looks at it: whether the open question is answered, and whether a finished
// link has something new to confirm.
func (s *Service) LookAtAgentLink(ctx context.Context, tenantID, workerID, owner string) (*Row, error) {
	now := s.now()
	return s.updateAgentLink(ctx, tenantID, workerID, owner, func(r *Row) (bool, error) {
		switch link := &r.AgentLink; {
		case link.registeredAt(r.Generation) && link.RetryAt == nil:
			link.RetryAt = &now
		case link.State == TargetPending && link.ReasonCode == ReasonAgentLinkOwnerExpired &&
			(link.RetryAt == nil || now.Before(link.RetryAt.Add(agentLinkLookPause-agentLinkExpiredLook))):
			return false, nil
		case link.State == TargetPending && link.ReasonCode == ReasonAgentLinkOwnerExpired:
			link.RetryAt = &now
		case !link.awaitsOwner() || link.RetryAt != nil && now.Before(*link.RetryAt):
			return false, nil
		}
		r.NextAttemptAt = now
		return true, nil
	})
}

func (s *Service) updateAgentLink(ctx context.Context, tenantID, workerID, owner string, change func(*Row) (bool, error)) (*Row, error) {
	if s.cfg.AgentLinks == nil {
		return nil, ErrAgentLinkNotReady
	}
	var refused error
	row, err := s.cfg.Store.Update(ctx, tenantID, workerID, func(r *Row) (changed bool) {
		switch {
		case r.OwnerSubjectID != owner || r.Desired != DesiredActive:
			refused = ErrNotFound
		case r.AgentKey == "" || !r.Connect.registeredAt(r.Generation):
			refused = ErrAgentLinkNotReady
		default:
			changed, refused = change(r)
		}
		return changed
	})
	if err := errors.Join(err, refused); err != nil {
		return nil, err
	}
	row.PaperworkSignInAvailable = s.paperworkAvailable()
	return row, nil
}

// States of the agent link as the owner sees them.
const (
	AgentLinkPreparing            = "preparing"
	AgentLinkAwaitingConfirmation = "awaiting_confirmation"
	AgentLinkNotConfirmed         = "not_confirmed"
	AgentLinkLinked               = "linked"
	AgentLinkFailed               = "failed"
	AgentLinkWithdrawalOpen       = "withdrawal_open"
)

// ViewAgentLink says whether the owner's assistant may use this server and what
// is missing. It carries no key, subject or digest.
type ViewAgentLink struct {
	State      string     `json:"state"`
	ReasonCode string     `json:"reason_code,omitempty"`
	UpdatedAt  *time.Time `json:"updated_at,omitempty"`
}

// agentLinkView is nil for a server without a link: not a registered Connect
// server, or the Gateway gave it no key. A withdrawal the server has not
// confirmed stays visible.
func agentLinkView(row Row) *ViewAgentLink {
	link := row.AgentLink
	if row.Desired != DesiredActive {
		if link.State == TargetFailed && link.ReasonCode == ReasonAgentLinkRemoveFailed {
			return &ViewAgentLink{State: AgentLinkWithdrawalOpen, UpdatedAt: link.UpdatedAt}
		}
		return nil
	}
	if !row.Connect.registeredAt(row.Generation) || (row.AgentKey == "" && link.ReasonCode != ReasonAgentKeyInvalid) {
		return nil
	}
	view := &ViewAgentLink{State: AgentLinkPreparing, UpdatedAt: link.UpdatedAt}
	switch {
	case link.Generation != row.Generation:
		view.UpdatedAt = nil
	case link.State == TargetRegistered:
		view.State, view.ReasonCode = AgentLinkLinked, link.ReasonCode
	case link.State == TargetFailed:
		view.State, view.ReasonCode = AgentLinkFailed, link.ReasonCode
	case link.ReasonCode == ReasonAgentLinkOwnerPending:
		view.State = AgentLinkAwaitingConfirmation
	case link.ReasonCode == ReasonAgentLinkOwnerExpired:
		view.State = AgentLinkNotConfirmed
	case link.ReasonCode == ReasonAgentLinkOwnerExpiredOld:
		view.State, view.ReasonCode = AgentLinkNotConfirmed, ReasonAgentLinkUpdate
	}
	return view
}

// removeAgentLink deletes the node's pin and ends its open question while the
// Guard still answers: on a detach before the Connect revocation, and on a
// Gateway revocation event before the Guard's access ends. It runs whenever the
// node pinned a link, may have pinned one or may still ask, whatever the delivery
// state says. A
// removal the node did not confirm is repeated under its own number with every
// pass while guardAnswers; a Guard that no longer answers leaves the pin, and
// the Gateway issues no envelope for a revoked node anyway. It returns the
// target to record.
func (s *Service) removeAgentLink(ctx context.Context, row Row, guardAnswers bool) (Target, bool) {
	current := row.AgentLink
	repeated := current.State == TargetFailed && current.ReasonCode == ReasonAgentLinkRemoveFailed
	if s.cfg.AgentLinks == nil || (repeated && !guardAnswers) ||
		(row.AgentLinkPinned == "" && !repeated && current.State != TargetPending && (current.State != TargetFailed || current.Ref == "")) {
		return current, false
	}
	target := Target{State: TargetRevoked, Generation: current.Generation, Ref: row.AgentLinkPinned, UpdatedAt: current.UpdatedAt}
	if !repeated || current.UpdatedAt == nil {
		target.UpdatedAt = nextAgentLinkNumber(current, s.now())
	}
	numbered, err := s.cfg.AgentLinks.AnswersAttempts(ctx, row)
	if err == nil {
		var request []byte
		if numbered {
			request, err = json.Marshal(agentLinkRequest{Schema: agentLinkRequestSchema, ServerID: row.ServerID, TenantID: row.ConnectTenantID, Attempt: target.UpdatedAt.UnixMicro()})
		}
		if err == nil {
			callCtx, cancel := context.WithTimeout(ctx, agentLinkDeliverTimeout)
			err = s.cfg.AgentLinks.Remove(callCtx, row, request)
			cancel()
		}
	}
	if err != nil {
		s.log.Warn("guard_reach_agent_link_remove_failed", "worker_id", row.WorkerID, "reason", agentLinkFailure(err).reason())
		target.State, target.ReasonCode = TargetFailed, ReasonAgentLinkRemoveFailed
	}
	return target, true
}

// recordAgentLinkRemoval stores the outcome of removeAgentLink; a removed
// link clears the pin record.
func (s *Service) recordAgentLinkRemoval(ctx context.Context, row Row, target Target) error {
	_, err := s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
		if r.AgentLinkPinned != row.AgentLinkPinned {
			return false
		}
		r.AgentLink = target
		if target.State == TargetRevoked {
			r.AgentLinkPinned = ""
		}
		return true
	})
	if err != nil {
		return fmt.Errorf("%w: %w", errAgentLinkUnwritten, err)
	}
	return nil
}
