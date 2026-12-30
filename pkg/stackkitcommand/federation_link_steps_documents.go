package stackkitcommand

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// checkLinkDocument checks the signed document a step returned against its
// facts and records the document's stack, node and binding in them. A step
// that returns no document must return none.
//
//nolint:gocyclo // one closed case per document kind
func checkLinkDocument(step string, refs HandoffRefs, facts *LinkFacts, document []byte) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("StackKit inter-site link step %s document "+format, append([]any{step}, args...)...)
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud:
		var statement linkStatementWire
		optional := []string(nil)
		if step == HandoffLinkKeyHome {
			optional = linkStatementHomeFields
		}
		if err := decodeClosedJSON(document, append(slices.Clone(linkStatementFields), optional...), &statement); err != nil {
			return fail("%v", err)
		}
		if err := checkLinkSignature(statement.Signature, false); err != nil {
			return fail("%v", err)
		}
		switch {
		case statement.Schema != linkStatementSchema:
			return fail("names schema %q", statement.Schema)
		case statement.FabricRef != facts.FabricRef || statement.SiteKind != facts.SiteKind ||
			statement.PublicKey != facts.PublicKey || statement.KeyGeneration != facts.KeyGeneration:
			return fail("names another fabric, site kind, key or generation than its result")
		case strings.TrimSpace(statement.StackID) == "" || strings.TrimSpace(statement.SiteRef) == "" ||
			strings.TrimSpace(statement.NodeRef) == "" || strings.TrimSpace(statement.BindingHash) == "":
			return fail("names no stack, site, node or binding")
		case !linkTimeValid(statement.IssuedAt):
			return fail("names no issue time")
		// Home keeps the proposed /30 when it is free on Home and otherwise
		// signs the next free one (S2b); the Cloud takes the addresses from
		// this statement.
		case step == HandoffLinkKeyHome && (!validLinkTunnelAddresses(statement.HomeAddress, statement.CloudAddress) ||
			statement.ServicePort != FederationLinkServicePort):
			return fail("names no valid tunnel addresses or another port than the step")
		}
		facts.DocumentStackID, facts.DocumentNodeRef, facts.DocumentBindingHash = statement.StackID, statement.NodeRef, statement.BindingHash
	case HandoffLinkLeaseSign:
		var lease linkLeaseWire
		if err := decodeClosedJSON(document, linkLeaseFields, &lease); err != nil {
			return fail("%v", err)
		}
		if err := checkLinkSignature(lease.Signature, true); err != nil {
			return fail("%v", err)
		}
		switch {
		case lease.Schema != linkLeaseSchema:
			return fail("names schema %q", lease.Schema)
		case lease.FabricRef != facts.FabricRef || lease.IssuedAt != facts.IssuedAt || lease.NotAfter != facts.NotAfter:
			return fail("names another fabric or window than its result")
		case strings.TrimSpace(lease.StackID) == "" || strings.TrimSpace(lease.BindingHash) == "":
			return fail("names no stack or binding")
		}
		facts.DocumentStackID, facts.DocumentBindingHash = lease.StackID, lease.BindingHash
	case HandoffMemberUpdatePlan:
		request, member, err := decodeMemberKeyRequest(document)
		if err != nil {
			return fail("%v", err)
		}
		if request.PlanHash != facts.PlanHash || request.HomeKeyID != facts.HomeKeyID || request.keyID != facts.EvidenceKeyID {
			return fail("names another plan, Home key or evidence key than its result")
		}
		facts.DocumentStackID, facts.DocumentNodeRef = request.StackID, member.NodeRef
	default:
		if len(document) != 0 {
			return fail("is not one this step returns")
		}
	}
	return nil
}

// memberKeyRequest is a decoded evidence-key request with its key's id.
type memberKeyRequest struct {
	memberEvidenceKeyRequestWire
	keyID string
}

// decodeMemberKeyRequest reads the whole evidence-key request contract
// (StackKits fleetmember DecodeEvidenceKeyRequest) except the proof's
// signature, which Home verifies: its closed fields, a key id derived from the
// key, a proof by that key, the Home and Cloud bindings and the admission.
func decodeMemberKeyRequest(document []byte) (memberKeyRequest, memberExecutionBindingWire, error) {
	var request memberKeyRequest
	var authority, member memberExecutionBindingWire
	var key memberEvidenceKeyWire
	var proof linkSignatureWire
	fail := func(format string, args ...any) (memberKeyRequest, memberExecutionBindingWire, error) {
		return memberKeyRequest{}, memberExecutionBindingWire{}, fmt.Errorf("evidence-key request "+format, args...)
	}
	if err := decodeClosedJSON(document, memberKeyRequestFields, &request.memberEvidenceKeyRequestWire); err != nil {
		return fail("%v", err)
	}
	for _, part := range []struct {
		name   string
		raw    json.RawMessage
		fields []string
		target any
	}{
		{"authority", request.Authority, memberExecutionFields, &authority},
		{"member", request.Member, memberExecutionFields, &member},
		{"key", request.Key, memberEvidenceKeyFields, &key},
		{"proof", request.Proof, linkSignatureFields, &proof},
	} {
		if err := decodeClosedJSON(part.raw, part.fields, part.target); err != nil {
			return fail("%s %v", part.name, err)
		}
	}
	public, err := base64.RawStdEncoding.Strict().DecodeString(key.PublicKey)
	digest := sha256.Sum256(public)
	switch {
	case request.APIVersion != memberKeyRequestAPIVersion || request.Kind != memberKeyRequestKind || request.Capability != memberKeyRequestCapability:
		return fail("has another contract identity or capability")
	case strings.TrimSpace(request.StackID) == "" || strings.TrimSpace(request.PlanHash) == "" || strings.TrimSpace(request.AdmissionDigest) == "":
		return fail("names no stack, plan or admission")
	case !handoffKeyIDPattern.MatchString(request.HomeKeyID) || !linkTimeValid(request.RequestedAt):
		return fail("names no Home owner key or request time")
	case !completeMemberBinding(authority, "home") || !completeMemberBinding(member, "cloud") ||
		authority.SiteRef == member.SiteRef || authority.NodeRef == member.NodeRef:
		return fail("names no Home authority and Cloud member")
	case err != nil || len(public) != ed25519.PublicKeySize || key.KeyID != "ed25519://sha256/"+hex.EncodeToString(digest[:]):
		return fail("carries a key its key id is not derived from")
	case proof.KeyID != key.KeyID || proof.Value == "":
		return fail("carries no proof by its key")
	}
	request.keyID = key.KeyID
	return request, member, nil
}

func completeMemberBinding(binding memberExecutionBindingWire, siteKind string) bool {
	return binding.SiteKind == siteKind && strings.TrimSpace(binding.SiteRef) != "" &&
		strings.TrimSpace(binding.NodeRef) != "" && strings.TrimSpace(binding.ChannelRef) != ""
}

// checkLinkSignature checks a signature object's closed shape: keyId and
// value, and ownerRef when the signer is an owner key. A lease always names
// its owner.
func checkLinkSignature(raw json.RawMessage, owned bool) error {
	var signature linkSignatureWire
	err := decodeClosedJSON(raw, linkSignatureOwnedFields, &signature)
	if err != nil && !owned {
		signature = linkSignatureWire{}
		err = decodeClosedJSON(raw, linkSignatureFields, &signature)
	}
	if err != nil {
		return fmt.Errorf("signature %v", err)
	}
	if signature.KeyID == "" || signature.Value == "" || (owned && signature.OwnerRef == "") {
		return errors.New("carries no signature")
	}
	return nil
}

func linkTimeValid(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

// linkLeaseWindowValid reports an ordered lease window of StackKits' length.
func linkLeaseWindowValid(issuedAt, notAfter string) bool {
	issued, issuedErr := time.Parse(time.RFC3339Nano, issuedAt)
	until, untilErr := time.Parse(time.RFC3339Nano, notAfter)
	if issuedErr != nil || untilErr != nil {
		return false
	}
	window := until.Sub(issued)
	return window >= FederationLinkLeaseMin && window <= FederationLinkLeaseMax
}
