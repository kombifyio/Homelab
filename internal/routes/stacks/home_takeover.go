package stacks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

// TakenOverHomeRequest names one home its owner confirmed: the server it runs
// on, its folder, its identity and its kit, exactly as that server reported
// them and the owner saw them.
type TakenOverHomeRequest struct {
	TenantID, OwnerID string
	StackKit          string
	Takeover          nodehome.Takeover
}

// maxTakenOverHomeRecords bounds how often one home can be confirmed again
// after its earlier record was deleted.
const maxTakenOverHomeRecords = 50

// CreateTakenOverHome records a confirmed home in the owner's own homelab. The
// record carries the binding every later job reads: the folder and the
// identity of the home. Its id follows from the server, the folder and the
// identity, so a repeated confirmation finds the same record. created is false
// for a record that was already there.
func CreateTakenOverHome(ctx context.Context, stackStore controlplane.StackStore, homelabs controlplane.HomelabStore, req TakenOverHomeRequest) (stack *controlplane.Stack, created bool, err error) {
	archive, ok := stackStore.(controlplane.ArchivedStackReceiptReader)
	if !ok || homelabs == nil {
		return nil, false, errors.New("the stack store cannot record a taken-over home")
	}
	homelab, err := homelabs.GetOrCreateHomelabForOwner(ctx, controlplane.CreateHomelabRequest{
		ID: deterministicHomelabID(req.TenantID, req.OwnerID), TenantID: req.TenantID, OwnerSubjectID: req.OwnerID, Name: defaultCreateStackName,
	})
	if err != nil {
		return nil, false, err
	}
	identity := strings.Join([]string{"home-takeover", req.Takeover.WorkerID, req.Takeover.Workspace, req.Takeover.InstanceID}, "\x00")
	for record := 0; record < maxTakenOverHomeRecords; record++ {
		id := deterministicStackID(req.TenantID, req.OwnerID, fmt.Sprintf("%s\x00%d", identity, record))
		existing, readErr := archive.GetStackIncludingDeleted(ctx, req.TenantID, id)
		if errors.Is(readErr, controlplane.ErrNotFound) {
			return createTakenOverHome(ctx, stackStore, id, homelab.ID, req)
		}
		if readErr != nil {
			return nil, false, readErr
		}
		if existing.OwnerSubjectID != req.OwnerID {
			return nil, false, controlplane.ErrConflict
		}
		if existing.DeletedAt == nil {
			return existing, false, nil
		}
	}
	return nil, false, controlplane.ErrConflict
}

func createTakenOverHome(ctx context.Context, stackStore controlplane.StackStore, id, homelabID string, req TakenOverHomeRequest) (*controlplane.Stack, bool, error) {
	binding := jobs.StackKitRolloutBinding{
		WorkingDirectory: req.Takeover.Workspace, InstanceID: req.Takeover.InstanceID, StackKit: req.StackKit, SpecPath: nodehome.SpecPath,
	}
	create := controlplane.CreateStackRequest{
		ID: id, TenantID: req.TenantID, OwnerSubjectID: req.OwnerID, HomelabID: homelabID,
		StackKitInstanceID: req.Takeover.InstanceID, Mode: "easy", Status: "pending",
		Config: map[string]any{
			"stackkit": req.StackKit, "stackkit_catalog_ref": req.StackKit,
			jobs.StackKitRolloutBindingResultField: binding.Map(),
			nodehome.TakeoverConfigKey:             req.Takeover.Map(),
		},
	}
	for attempt := 0; attempt <= maxStackNameAutoFixAttempts; attempt++ {
		create.Name = stackNameCandidate(req.Takeover.InstanceID, attempt)
		if attempt == maxStackNameAutoFixAttempts {
			create.Name = uniqueStackNameFallback(req.Takeover.InstanceID)
		}
		request := create
		request.Config = maps.Clone(create.Config)
		stack, err := stackStore.CreateStack(ctx, request)
		if errors.Is(err, controlplane.ErrStackKitInstanceConflict) && create.StackKitInstanceID != "" {
			// Every home installed with the installer's default folder has the
			// same identity, and the column admits it once per homelab. The
			// binding above names the identity for this record too.
			create.StackKitInstanceID = ""
			stack, err = stackStore.CreateStack(ctx, controlplane.CreateStackRequest{
				ID: create.ID, TenantID: create.TenantID, OwnerSubjectID: create.OwnerSubjectID, HomelabID: create.HomelabID,
				Name: create.Name, Mode: create.Mode, Status: create.Status, Config: maps.Clone(create.Config),
			})
		}
		if err == nil {
			return stack, true, nil
		}
		if !errors.Is(err, controlplane.ErrConflict) {
			return nil, false, err
		}
		if existing, readErr := stackStore.GetStack(ctx, req.TenantID, id); readErr == nil && existing.OwnerSubjectID == req.OwnerID {
			return existing, false, nil
		}
	}
	return nil, false, controlplane.ErrConflict
}
