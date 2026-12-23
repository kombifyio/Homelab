package orchestrator

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// joinedAppSignInTarget resolves the homelab's Authority for a deploy on
// another server of the homelab (docs/plans/homelab-joined-app-sign-in.md),
// with the sign-in Homelab recorded at that server's last bind. It returns nil
// when the stack belongs to no homelab, the homelab has no current Authority
// or the stack is the Authority itself; the deploy then runs as before.
func (o *Orchestrator) joinedAppSignInTarget(ctx context.Context, tenant, owner, stackID string) (*jobs.JoinedAppSignInTarget, error) {
	store := o.effectiveStackStore()
	homelabs, ok := store.(controlplane.HomelabStore)
	if store == nil || !ok {
		return nil, nil
	}
	stack, err := store.GetStack(ctx, tenant, stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if stack == nil || stack.HomelabID == "" || stack.OwnerSubjectID != owner {
		return nil, nil
	}
	homelab, err := homelabs.GetHomelabByOwner(ctx, tenant, owner)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pointer := homelab.IdentityAuthority
	if homelab.ID != stack.HomelabID || pointer == nil || pointer.StackID == "" || pointer.Departed || pointer.StackID == stackID {
		return nil, nil
	}
	authorityStack, authorityServer := pointer.StackID, pointer.ServerID
	return &jobs.JoinedAppSignInTarget{
		AuthorityStackID: authorityStack,
		AuthorityNode: func(ctx context.Context) (jobs.HomelabIdentityJoinNode, error) {
			return o.identityJoinNode(ctx, tenant, owner, authorityStack, authorityServer)
		},
		Recorded: jobs.RecordedJoinedAppSignIn(stack.RuntimeSummary[jobs.JoinedAppSignInResultField]),
	}, nil
}
