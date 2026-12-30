package stackkitcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// closedJSONFields decodes raw as one JSON object whose key set is exactly
// names, with no null value. Present zero values (false, 0, "") pass; a
// missing or extra key does not.
func closedJSONFields(raw []byte, names []string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("is not one JSON object")
	}
	if len(fields) != len(names) {
		return nil, fmt.Errorf("has %d fields, not the %d of the contract", len(fields), len(names))
	}
	for _, name := range names {
		value, ok := fields[name]
		if !ok {
			return nil, fmt.Errorf("has no %s", name)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, fmt.Errorf("has a null %s", name)
		}
	}
	return fields, nil
}

// decodeClosedJSON applies closedJSONFields, then decodes raw strictly into
// target.
func decodeClosedJSON(raw []byte, names []string, target any) error {
	if _, err := closedJSONFields(raw, names); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("does not decode: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("carries trailing data")
	}
	return nil
}

// sameJSON reports two JSON documents equal after compaction.
func sameJSON(left, right []byte) bool {
	var a, b bytes.Buffer
	return len(bytes.TrimSpace(left)) != 0 && json.Compact(&a, left) == nil && json.Compact(&b, right) == nil && bytes.Equal(a.Bytes(), b.Bytes())
}

// DecodeLinkStepData decodes the StackKits result `data` of one link step
// strictly into its S1b wire shape, checks that a statement or lease equals
// the --out document, and returns the projected public facts after
// verifyLinkFacts. The Guard runs it before a result leaves the node.
//
//nolint:gocyclo // one closed case per step of the table
func DecodeLinkStepData(step string, refs HandoffRefs, data, document []byte) (LinkFacts, error) {
	facts := LinkFacts{Step: step}
	fail := func(format string, args ...any) (LinkFacts, error) {
		return LinkFacts{}, fmt.Errorf("StackKit inter-site link step %s result "+format, append([]any{step}, args...)...)
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud:
		var wire linkKeyWire
		if err := decodeClosedJSON(data, linkKeyWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		if !sameJSON(wire.Statement, document) {
			return fail("statement differs from its output file")
		}
		facts.FabricRef, facts.Interface, facts.SiteKind, facts.PublicKey, facts.KeyGeneration =
			wire.FabricRef, wire.Interface, wire.SiteKind, wire.PublicKey, wire.KeyGeneration
	case HandoffLinkBindHome, HandoffLinkBindCloud:
		var wire linkBindWire
		if err := decodeClosedJSON(data, linkBindWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.FabricRef, facts.Interface, facts.SiteKind, facts.PeerNodeRef, facts.PeerPublicKey, facts.Bound, facts.Unchanged =
			wire.FabricRef, wire.Interface, wire.SiteKind, wire.PeerNodeRef, wire.PeerPublicKey, wire.Bound, wire.Unchanged
	case HandoffLinkLeaseSign:
		var wire linkLeaseSignWire
		if err := decodeClosedJSON(data, linkLeaseSignWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		if !sameJSON(wire.Lease, document) {
			return fail("lease differs from its output file")
		}
		facts.FabricRef, facts.IssuedAt, facts.NotAfter = wire.FabricRef, wire.IssuedAt, wire.NotAfter
	case HandoffLinkLeaseInstall:
		var wire linkLeaseInstallWire
		if err := decodeClosedJSON(data, linkLeaseInstallWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.FabricRef, facts.IssuedAt, facts.NotAfter, facts.Kernel, facts.TimeoutSeconds =
			wire.FabricRef, wire.IssuedAt, wire.NotAfter, wire.Kernel, wire.TimeoutSeconds
	case HandoffLinkRemove:
		var wire linkRemoveWire
		if err := decodeClosedJSON(data, linkRemoveWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.FabricRef, facts.Removed, facts.AlreadyAbsent = wire.FabricRef, wire.Removed, wire.AlreadyAbsent
	case HandoffMemberRevoke:
		var wire memberRevokeWire
		if err := decodeClosedJSON(data, memberRevokeWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.Outcome, facts.Node, facts.KeyID, facts.PinState, facts.JoinedServerRemoved, facts.LinkFlushed =
			wire.Outcome, wire.Node, wire.KeyID, wire.PinState, wire.JoinedServerRemoved, wire.LinkFlushed
	case HandoffMemberUpdatePlan:
		var wire memberUpdatePlanWire
		if err := decodeClosedJSON(data, memberUpdatePlanWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		var binding memberLocalBindingWire
		if err := decodeClosedJSON(wire.LocalBinding, memberLocalBindingFields, &binding); err != nil {
			return fail("local binding %v", err)
		}
		switch {
		case binding.SiteRef == "" || binding.NodeRef == "" || binding.ChannelRef == "":
			return fail("local binding is incomplete")
		case wire.EvidenceKeyRequestPath != MemberEvidenceKeyRequestPath:
			return fail("names another evidence-key request path")
		case strings.TrimSpace(wire.StackID) == "":
			return fail("names no stack")
		}
		facts.PlanHash, facts.AdmittedAt, facts.EvidenceKeyID, facts.HomeKeyID = wire.PlanHash, wire.AdmittedAt, wire.EvidenceKeyID, wire.HomeKeyID
	default:
		return LinkFacts{}, fmt.Errorf("StackKit federation hand-off step %q is not an inter-site link step", step)
	}
	return verifyLinkFacts(step, refs, facts, document)
}

// EncodeLinkFacts renders the step's projection: exactly its fields, zero
// values included.
func EncodeLinkFacts(facts LinkFacts) (json.RawMessage, error) {
	names, ok := linkStepProjection[facts.Step]
	if !ok {
		return nil, fmt.Errorf("StackKit federation hand-off step %q has no link facts", facts.Step)
	}
	projection := make(map[string]any, len(names))
	for _, name := range names {
		projection[name] = linkFactFields[name](&facts)
	}
	return json.Marshal(projection)
}

// DecodeLinkFacts reads the projection of one step strictly: exactly its
// fields, none null, each of its own type. It checks no invariant; the Hub
// reads a result through VerifyLinkFacts.
func DecodeLinkFacts(step string, raw []byte) (LinkFacts, error) {
	names, ok := linkStepProjection[step]
	if !ok {
		return LinkFacts{}, fmt.Errorf("StackKit federation hand-off step %q has no link facts", step)
	}
	fields, err := closedJSONFields(raw, names)
	if err != nil {
		return LinkFacts{}, fmt.Errorf("StackKit inter-site link facts of %s %v", step, err)
	}
	facts := LinkFacts{Step: step}
	for _, name := range names {
		if err := json.Unmarshal(fields[name], linkFactFields[name](&facts)); err != nil {
			return LinkFacts{}, fmt.Errorf("StackKit inter-site link fact %s of %s is not of its type", name, step)
		}
	}
	return facts, nil
}
