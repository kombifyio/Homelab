package guardreach

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// StackDomains reads the spec domain a stack was created with.
type StackDomains interface {
	// SpecDomain returns network.domain.base of the owner's stack's committed
	// spec, or "" when the stack is unknown or carries no Architecture v2
	// spec. A spec of an unexpected shape, or a stack of another owner, is an
	// error.
	SpecDomain(ctx context.Context, tenantID, ownerSubjectID, stackID string) (string, error)
}

// errStackSpecDomain is a committed spec or stack the reach cannot place a
// route from: a spec of an unexpected shape, or a stack of another owner.
var errStackSpecDomain = errors.New("guardreach: stack spec domain unreadable")

// stackSpecConfigKey is the stack config_json key that holds the committed
// Architecture v2 spec (the wizard run writes it).
const stackSpecConfigKey = "stack_spec_v2"

// ControlPlaneStacks reads stack spec domains from the control-plane stack
// store.
type ControlPlaneStacks struct{ Stacks controlplane.StackStore }

// SpecDomain implements StackDomains. A stack the store does not know, or one
// without an Architecture v2 spec, has no spec domain. Every other case that
// does not read as a domain is an error, so that the caller holds the route
// back instead of guessing: the layout of a stack's first route is final.
func (c ControlPlaneStacks) SpecDomain(ctx context.Context, tenantID, ownerSubjectID, stackID string) (string, error) {
	if c.Stacks == nil {
		return "", errStackSpecDomain
	}
	stack, err := c.Stacks.GetStack(ctx, tenantID, stackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && stack == nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// A shared org tenant holds stacks of several owners; a reach row only
	// takes its placement from a stack of its own owner.
	if owner := strings.TrimSpace(stack.OwnerSubjectID); owner != "" && owner != strings.TrimSpace(ownerSubjectID) {
		return "", errStackSpecDomain
	}
	spec, present, err := decodeStackSpecV2(stack)
	if err != nil {
		return "", err
	}
	if !present {
		return "", nil
	}
	if _, ok := spec["network"].(map[string]any); !ok {
		return "", errStackSpecDomain
	}
	base := stackSpecDomainBase(spec)
	if base == "" {
		return "", errStackSpecDomain
	}
	return base, nil
}

func decodeStackSpecV2(stack *controlplane.Stack) (map[string]any, bool, error) {
	if stack == nil {
		return nil, false, nil
	}
	raw, present := stack.Config[stackSpecConfigKey]
	if !present || raw == nil {
		return nil, false, nil
	}
	spec, ok := raw.(map[string]any)
	if !ok {
		// Stores hand the spec back as decoded JSON; anything else (raw JSON
		// bytes) is decoded the same way before it is read.
		encoded, err := json.Marshal(raw)
		if err != nil || json.Unmarshal(encoded, &spec) != nil || spec == nil {
			return nil, false, errStackSpecDomain
		}
	}
	return spec, true, nil
}

// stackSpecDomainBase reads network.domain.base (see
// specv2.ApplySeedDeploymentDomain) or the legacy network.domain string.
func stackSpecDomainBase(spec map[string]any) string {
	network, ok := spec["network"].(map[string]any)
	if !ok {
		return ""
	}
	var base string
	switch domain := network["domain"].(type) {
	case map[string]any:
		base, _ = domain["base"].(string)
	case string:
		base = domain
	}
	return strings.TrimSpace(base)
}

// installZoneOf returns the install zone (<base>.kombify.me) that is the
// row's stack's spec domain, or "" for a stack with an own domain, with a
// LAN domain or without a stack of its own. A stack read that fails is an
// error: the layout of a stack's first route is not undoable.
func (s *Service) installZoneOf(ctx context.Context, row *Row) (string, error) {
	if s.cfg.StackDomains == nil || strings.TrimSpace(row.StackID) == "" {
		return "", nil
	}
	domain, err := s.cfg.StackDomains.SpecDomain(ctx, row.TenantID, row.OwnerSubjectID, row.StackID)
	if err != nil {
		return "", err
	}
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if !specv2.IsInstallZone(domain) {
		return "", nil
	}
	return domain, nil
}

// ControlPlane resolves the live worker and host-key binding from the
// control-plane stores.
type ControlPlane struct {
	Workers    controlplane.WorkerStore
	Identities controlplane.WorkerIdentityStore
	// Servers, when set, lets a retired server (decommissioning or
	// decommissioned) end its reach even if the worker record lingers.
	Servers controlplane.ServerRuntimeStore
}

// Resolve reports the worker, server retirement and identity state. A worker
// that is gone, whose status is revoked or rejected, or whose server has
// reached terminal retirement is not active: its reach must end.
func (c ControlPlane) Resolve(ctx context.Context, tenantID, workerID, serverID string) (Subject, error) {
	var subject Subject
	var serverErr error
	if c.Servers != nil && strings.TrimSpace(serverID) != "" {
		server, err := c.Servers.GetServerRuntime(ctx, tenantID, serverID)
		switch {
		case errors.Is(err, controlplane.ErrNotFound):
		case err != nil:
			serverErr = err
		case server != nil && retiredServer(*server):
			subject.ServerRetired = true
		}
	}
	worker, err := c.Workers.GetWorker(ctx, tenantID, workerID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && worker == nil) {
		// A gone worker revokes at once. Retirement is only known from a
		// server read that answered; an unread server leaves the stackless
		// deregistration to a later recheck instead of delaying the revoke.
		return subject, nil
	}
	if err != nil {
		return Subject{}, err
	}
	if serverErr != nil {
		return Subject{}, serverErr
	}
	subject.Found = true
	subject.WorkerActive = !subject.ServerRetired
	switch strings.ToLower(strings.TrimSpace(worker.Status)) {
	case "revoked", "rejected":
		subject.WorkerActive = false
	}
	identity, err := c.Identities.GetWorkerIdentity(ctx, tenantID, workerID)
	switch {
	case errors.Is(err, controlplane.ErrNotFound):
		return subject, nil
	case err != nil:
		return Subject{}, err
	}
	subject.IdentityState = identity.State
	subject.Thumbprint = identity.Thumbprint
	subject.CredentialEpoch = identity.CredentialEpoch
	subject.KeyReset = identity.KeyReset
	return subject, nil
}

func retiredServer(server controlplane.ServerRuntime) bool {
	switch strings.ToLower(strings.TrimSpace(server.LifecycleState)) {
	case string(serverregistry.LifecycleDecommissioning), string(serverregistry.LifecycleDecommissioned):
		return true
	}
	return strings.EqualFold(strings.TrimSpace(server.DesiredState), string(serverregistry.DesiredAbsent))
}
