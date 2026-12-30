package activities

import (
	"context"
	"errors"
	"testing"

	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
)

type launcherGateAuthority struct {
	actions.Authority
	card       *actions.GovernedCard
	beginCalls int
	deny       bool
}

func (a *launcherGateAuthority) Get(context.Context, string, string, string) (*actions.GovernedCard, error) {
	return a.card, nil
}

func (a *launcherGateAuthority) Begin(_ context.Context, input actions.BeginExecution) (actions.BeginResult, error) {
	a.beginCalls++
	if a.deny {
		return actions.BeginResult{}, actions.ErrApprovalRequired
	}
	a.card.Status = "executing"
	a.card.IdempotencyKey = input.IdempotencyKey
	a.card.ExecutionID = input.ExecutionID
	a.card.TraceID = input.TraceID
	return actions.BeginResult{Disposition: actions.BeginAcquired, Card: a.card}, nil
}

type launcherGateEngine struct{ calls int }

var errLauncherReached = errors.New("workflow admission reached")

func (e *launcherGateEngine) StartOrResumeRun(context.Context, *workflow.Run) (string, error) {
	e.calls++
	return "", errLauncherReached
}
func (e *launcherGateEngine) GetRun(context.Context, string) (*workflow.Run, error) {
	return nil, errors.New("unexpected read")
}
func TestCanonicalVerifyReachesDecisionAuthorityWithoutGrantBypass(t *testing.T) {
	input := actions.BeginExecution{TenantID: "tenant", OwnerSubjectID: "owner", CardID: "card", ExecutionID: "exec", TraceID: "trace", IdempotencyKey: "idem"}
	base := actions.GovernedCard{Status: "awaiting_approval", ServerID: "server", Template: actions.ActionTemplate{Primitive: rilaction.PrimitiveBinding{ID: "verify-stackkit-state", OperationClass: "product-verify"}, Target: rilaction.TargetBinding{Scope: rilaction.TargetScopeStack}}}
	for _, tc := range []struct {
		name    string
		mutate  func(*actions.GovernedCard)
		reaches bool
	}{
		{"canonical", func(*actions.GovernedCard) {}, true},
		{"restart profile", func(c *actions.GovernedCard) {
			c.Template.Primitive = rilaction.PrimitiveBinding{ID: "restart-service", OperationClass: "runtime-service-action"}
			c.Template.Target = rilaction.TargetBinding{Scope: rilaction.TargetScopeRuntimeInstance, SiteRef: "server", NodeRef: "main", RuntimeInstanceRef: "worker", ExecutionChannelRef: "worker"}
			c.Template.Inputs = []rilaction.Input{{ID: "runtime-instance-ref", Type: rilaction.InputTypeOpaqueReference, OpaqueRef: "object:service/jellyfin"}}
		}, true},
		{"restart without service input", func(c *actions.GovernedCard) {
			c.Template.Primitive = rilaction.PrimitiveBinding{ID: "restart-service", OperationClass: "runtime-service-action"}
			c.Template.Target = rilaction.TargetBinding{Scope: rilaction.TargetScopeRuntimeInstance, SiteRef: "server", NodeRef: "main", RuntimeInstanceRef: "worker", ExecutionChannelRef: "worker"}
		}, false},
		{"other primitive", func(c *actions.GovernedCard) { c.Template.Primitive.ID = "apply-stackkit-change" }, false},
		{"other class", func(c *actions.GovernedCard) { c.Template.Primitive.OperationClass = "product-apply" }, false},
		{"other scope", func(c *actions.GovernedCard) { c.Template.Target.Scope = rilaction.TargetScopeRuntimeInstance }, false},
		{"awaiting grant", func(c *actions.GovernedCard) { c.Status = "awaiting_grant" }, false},
		{"denied", func(c *actions.GovernedCard) { c.Status = "denied" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := base
			tc.mutate(&card)
			engine := &launcherGateEngine{}
			l := RemediationLauncher{Engine: engine, Authority: &launcherGateAuthority{card: &card}}
			_, err := l.Execute(context.Background(), input)
			if tc.reaches {
				if !errors.Is(err, errLauncherReached) || engine.calls != 1 {
					t.Fatalf("canonical action did not reach Gateway-backed admission: %v", err)
				}
			} else if !errors.Is(err, actions.ErrApprovalRequired) || engine.calls != 0 {
				t.Fatalf("other action bypassed approval: %v", err)
			}
		})
	}
}
