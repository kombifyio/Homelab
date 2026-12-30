package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// configureFirstSetup lets a deploy read what already runs on a server and
// whether its owner proved a login of their own. Without a store or posture the
// orchestrator refuses instead of guessing.
func configureFirstSetup(deps *routeDeps) {
	store := controlPlanePostgresStore(deps.v2)
	if store == nil || deps.orch == nil {
		return
	}
	access := firstSetupAccess{}
	if deps.guardPosture != nil {
		access.posture = deps.guardPosture
	}
	deps.orch.ConfigureFirstSetup(orchestrator.FirstSetupSources{
		Installations: routes.FirstSetupInstallations(store, store), AskAccess: access.ask, Access: access.read,
	})
}

type firstSetupPosture interface {
	RequestVerify(ctx context.Context, identity guardposture.Identity, displayName string) error
	Posture(ctx context.Context, tenantID, workerID string) (*guardposture.Posture, error)
}

type firstSetupAccess struct{ posture firstSetupPosture }

var errFirstSetupPosture = errors.New("the server's security report is unavailable")

func (a firstSetupAccess) ask(ctx context.Context, server *controlplane.ServerRuntime) error {
	if a.posture == nil || strings.TrimSpace(server.WorkerID) == "" {
		return errFirstSetupPosture
	}
	name := server.DisplayName
	if name == "" {
		name = server.Name
	}
	return a.posture.RequestVerify(ctx, guardposture.Identity{
		TenantID: server.TenantID, WorkerID: strings.TrimSpace(server.WorkerID), ServerID: server.ID, OwnerSubjectID: server.OwnerSubjectID,
	}, name)
}

// read admits only an observation the Guard started after it was asked, and
// only for exactly this approval.
func (a firstSetupAccess) read(ctx context.Context, server *controlplane.ServerRuntime, approval string, asked time.Time) (jobs.IndependentAccess, error) {
	if a.posture == nil {
		return jobs.IndependentAccess{}, errFirstSetupPosture
	}
	posture, err := a.posture.Posture(ctx, server.TenantID, strings.TrimSpace(server.WorkerID))
	if err != nil {
		return jobs.IndependentAccess{}, err
	}
	if posture == nil || posture.ServerID != server.ID || posture.OwnerSubjectID != server.OwnerSubjectID {
		return jobs.IndependentAccess{Reason: "the server sent no security report yet"}, nil
	}
	evidence := posture.Security.Evidence
	switch {
	case posture.VerifyRequestID != "" || posture.Security.ReportedAt.Before(asked):
		return jobs.IndependentAccess{Reason: "the server has not answered yet"}, nil
	case evidence == nil || !time.Now().Before(evidence.ExpiresAt):
		return jobs.IndependentAccess{Reason: "the server could not report on it"}, nil
	case evidence.IndependentAccess == nil || evidence.IndependentAccess.Approval != approval:
		return jobs.IndependentAccess{Reason: "nobody confirmed a login of their own on the server for this approval"}, nil
	case !evidence.IndependentAccess.Proven:
		return jobs.IndependentAccess{Reason: "the confirmed login would no longer work: " + evidence.IndependentAccess.ReasonCode}, nil
	}
	return jobs.IndependentAccess{Proven: true, CloudReady: evidence.IndependentAccess.CloudReady}, nil
}
