package household

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// SystemWorker composes actual stores and the existing typed dispatcher. The
// private process owns both connections; no listener receives system custody.
type SystemWorker struct {
	Reducer *SystemReducer
	service *Service
	deliver ActivationDelivery
	orch    *orchestrator.Orchestrator
}

func NewSystemWorker(ctx context.Context, cloud, homelab *sql.DB, relay *agentcontrol.HouseholdRelayClient, deliver ActivationDelivery) (*SystemWorker, error) {
	if relay == nil || deliver == nil {
		return nil, errors.New("household relay and dispatch custody required")
	}
	reducer, err := NewSystemReducer(ctx, cloud)
	if err != nil {
		return nil, err
	}
	store, err := controlplane.NewHouseholdSystemStore(ctx, homelab)
	if err != nil {
		return nil, err
	}
	hub := agentcontrol.NewHub(homelab)
	hub.ConfigureHouseholdRelay(relay)
	cfg := orchestrator.DefaultConfig()
	cfg.Workers = 1
	cfg.StackStore = store
	cfg.WorkerStore = store
	cfg.StackKitCommander = &agentcontrol.HouseholdCommandSender{Hub: hub}
	orch := orchestrator.New(cfg, logger.Default())
	service := &Service{Tenants: store, Homelabs: store, Stacks: store, Links: store, PocketID: store, Identity: systemIdentity{orch: orch}}
	return &SystemWorker{Reducer: reducer, service: service, deliver: deliver, orch: orch}, nil
}

func (w *SystemWorker) Close() {
	if w != nil && w.orch != nil {
		w.orch.Stop()
	}
}
func (w *SystemWorker) RunOnce(ctx context.Context) (int, error) {
	return w.Reducer.ProjectPending(ctx, w.service, w.deliver)
}
func (w *SystemWorker) Run(ctx context.Context, onPass func(int, error)) {
	for {
		n, err := w.RunOnce(ctx)
		if onPass != nil {
			onPass(n, err)
		}
		timer := time.NewTimer(15 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type systemIdentity struct{ orch *orchestrator.Orchestrator }

func (r systemIdentity) ResolveProjectionTarget(ctx context.Context, t Target) (Target, error) {
	b, err := r.orch.ResolveStackKitIdentityTarget(ctx, t.TenantID, t.OwnerID, t.StackID)
	if err != nil {
		return Target{}, err
	}
	t.AgentID = b.AgentID
	t.StackKitInstanceID = b.StackKitInstanceID
	return t, nil
}
func (r systemIdentity) Project(ctx context.Context, t Target, p IdentityProjection) (Invitation, error) {
	result, err := r.orch.RunStackKitIdentityCommand(ctx, orchestrator.StackKitIdentityCommandRequest{
		TenantID: t.TenantID, OwnerID: t.OwnerID, DeploymentID: t.StackID, Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT,
		OwnerApproved: true, ExpectedAgentID: t.AgentID, ExpectedStackKitInstanceID: t.StackKitInstanceID,
		HouseholdProjectionKey: p.Key, HouseholdProjectionRevision: p.Revision, HouseholdProjectionAction: p.Action,
		HouseholdUsername: p.Username, HouseholdEmail: p.Email, HouseholdDisplayName: p.DisplayName, HouseholdApps: p.Apps.Apps, HouseholdAppsSet: p.Apps.Set,
		HouseholdApproveExpiredReissue: p.ApproveExpiredReissue, HouseholdPasskeyReset: p.PasskeyReset})
	if err != nil {
		return Invitation{}, err
	}
	defer clear(result.SensitiveResultJson)
	if p.Action == ActionRemove {
		return Invitation{Username: p.Username, Status: "removed"}, nil
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	var data struct {
		Username     string `json:"username"`
		Status       string `json:"status"`
		SetupURL     string `json:"setupURL"`
		ExpiresAt    string `json:"expiresAt"`
		PasskeyReset bool   `json:"passkeyReset"`
	}
	if json.Unmarshal(result.SensitiveResultJson, &envelope) != nil || json.Unmarshal(envelope.Data, &data) != nil {
		return Invitation{}, errors.New("household enrollment response invalid")
	}
	defer clear(envelope.Data)
	// Never report a reset the node did not confirm.
	if p.PasskeyReset != "" && !data.PasskeyReset {
		return Invitation{}, errors.New("household passkey reset is not confirmed by the node")
	}
	invite := Invitation{Username: data.Username, Status: data.Status, ActivationURL: data.SetupURL}
	if expires, err := time.Parse(time.RFC3339, strings.TrimSpace(data.ExpiresAt)); err == nil {
		invite.ExpiresAt = &expires
	}
	return invite, nil
}

// The legacy cleanup lists and removes only under its retained attempt and on
// the exact runtime it resolved (RemoveLegacyAccount).
func (r systemIdentity) legacyCommand(ctx context.Context, t Target, a LegacyAttempt, request orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
	if t.AgentID == "" || t.StackKitInstanceID == "" {
		return nil, errors.New("legacy household command requires the resolved runtime")
	}
	request.TenantID, request.OwnerID, request.DeploymentID = t.TenantID, t.OwnerID, t.StackID
	request.ExpectedAgentID, request.ExpectedStackKitInstanceID = t.AgentID, t.StackKitInstanceID
	return r.orch.RunStackKitIdentityCommand(agentcontrol.WithHouseholdLegacyAttempt(ctx, a.Key, a.Revision), request)
}

func (r systemIdentity) ListLegacyHouseholdUsers(ctx context.Context, t Target, a LegacyAttempt) ([]HouseholdUser, error) {
	result, err := r.legacyCommand(ctx, t, a, orchestrator.StackKitIdentityCommandRequest{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST})
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data struct {
			Users []struct {
				Username string `json:"username"`
				Email    string `json:"email"`
			} `json:"users"`
		} `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return nil, errors.New("household member list response invalid")
	}
	users := make([]HouseholdUser, 0, len(envelope.Data.Users))
	for _, user := range envelope.Data.Users {
		users = append(users, HouseholdUser{Username: user.Username, Email: user.Email})
	}
	return users, nil
}

func (r systemIdentity) RemoveLegacyHouseholdUser(ctx context.Context, t Target, a LegacyAttempt, username string) error {
	_, err := r.legacyCommand(ctx, t, a, orchestrator.StackKitIdentityCommandRequest{
		Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE, OwnerApproved: true, HouseholdUsername: username})
	return err
}

// The private worker has no legacy unfenced mutation surface.
func (systemIdentity) Invite(context.Context, Target, string, string, string, AppGrant, bool) (Invitation, error) {
	return Invitation{}, errors.New("revision required")
}
func (systemIdentity) Remove(context.Context, Target, string) error {
	return errors.New("revision required")
}
func (systemIdentity) UpdateApps(context.Context, Target, string, AppGrant) error {
	return errors.New("revision required")
}
