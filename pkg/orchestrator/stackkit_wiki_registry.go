package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

func (o *Orchestrator) ConfigureCustomerRegistryIssuer(issuer jobs.CustomerRegistryIssuer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg.CustomerRegistryIssuer = issuer
}

func (o *Orchestrator) customerRegistrySpec(ctx context.Context, req jobs.StackKitLifecycleRequest) ([]byte, error) {
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return nil, err
	}
	if stack.ownerID != req.OwnerID || stack.tenantID != req.TenantID || stack.stackKitInstanceID != req.StackKitInstanceID {
		return nil, ErrStackKitLifecycleUnavailable
	}
	if req.Operation == jobs.StackKitLifecycleRollback {
		store, ok := o.effectiveStackStore().(controlplane.CommittedStackSpecStore)
		if !ok {
			return nil, jobs.ErrManagedWikiInstallNotAdmitted
		}
		target := committedRollbackTarget(req, req.RollbackTargetRef)
		if req.WikiInstallAdmission != "" {
			var admission controlplane.ManagedWikiCommitAdmission
			if json.Unmarshal([]byte(req.WikiInstallAdmission), &admission) != nil || admission.SpecSHA256 == "" {
				return nil, jobs.ErrManagedWikiInstallNotAdmitted
			}
			target.SpecSHA256 = admission.SpecSHA256
		}
		raw, err := store.ReadCommittedStackSpecTarget(ctx, target)
		if errors.Is(err, controlplane.ErrNotFound) || errors.Is(err, controlplane.ErrConflict) {
			return nil, jobs.ErrManagedWikiInstallNotAdmitted
		}
		return raw, err
	}
	return registrySpecJSON(stack.config["stack_spec_v2"])
}

func registrySpecJSON(spec any) ([]byte, error) {
	if spec == nil {
		return nil, nil
	}
	return json.Marshal(spec)
}

func (o *Orchestrator) prepareManagedWikiRollout(ctx context.Context, stack *orchestratorStack, spec any) (string, error) {
	committed, err := registrySpecJSON(stack.config["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	candidate, err := registrySpecJSON(spec)
	if err != nil {
		return "", err
	}
	// Provision/deploy consumes committed intent; it never changes that intent.
	req := jobs.StackKitLifecycleRequest{TenantID: stack.tenantID, OwnerID: stack.ownerID, StackID: stack.id, Operation: jobs.StackKitLifecycleApply, CandidateSpecJSON: candidate}
	canonicals, err := controlplane.CommittedStackSpecCanonicals(stack.config, committed)
	if err != nil {
		return "", err
	}
	// The owner's choice rolls out while the refused document is still the
	// stored one; it is as committed as that document's own representations.
	if pending, err := controlplane.PendingSettlementOf(stack.config); err != nil {
		return "", err
	} else if pending != nil {
		choice, err := registrySpecJSON(pending.Candidate)
		if err != nil {
			return "", err
		}
		canonicals = append(canonicals, choice)
	}
	if err := jobs.BindManagedWikiLifecycle(ctx, &req, committed, canonicals...); err != nil {
		return "", err
	}
	return req.WikiInstallAdmission, nil
}

func (o *Orchestrator) bindManagedWikiLifecycle(ctx context.Context, req *jobs.StackKitLifecycleRequest, committed []byte) error {
	if req.Operation == jobs.StackKitLifecycleRollback {
		snapshot, err := o.customerRegistrySpec(ctx, *req)
		if err != nil {
			return err
		}
		return jobs.BindManagedWikiLifecycle(ctx, req, snapshot)
	}
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return err
	}
	canonicals, err := controlplane.CommittedStackSpecCanonicals(stack.config, committed)
	if err != nil {
		return err
	}
	return jobs.BindManagedWikiLifecycle(ctx, req, committed, canonicals...)
}

func customerRegistryRenewal(issuer jobs.CustomerRegistryIssuer, wallet *kombifywallet.Client) jobs.CustomerRegistryRenewal {
	if issuer == nil || !wallet.Enabled() {
		return nil
	}
	return func(ctx context.Context, req jobs.StackKitLifecycleRequest, product string, server jobs.WalletHostTarget) (string, error) {
		scope, ok := kombifywallet.ProjectScope(req.StackID)
		if !ok {
			return "", errors.New("customer registry renewal requires the deployment's Wallet scope")
		}
		grant, err := issuer(ctx, req.TenantID, req.OwnerID, req.StackID, req.AgentID, product)
		if err != nil {
			return "", err
		}
		defer clear(grant)
		workerDigest := sha256.Sum256([]byte(req.AgentID))
		item, err := wallet.Ensure(ctx, req.OwnerID, kombifywallet.ItemSpec{
			Type: kombifywallet.ItemTypeGenericSecret, Scope: scope,
			DisplayName: registryGrantDisplayName(product) + " image pull " + hex.EncodeToString(workerDigest[:8]),
			Description: "Short-lived registry pull grant for this deployment's connected server; delivered only to that server.",
			Value:       grant,
			Server:      walletServer(server),
		})
		if err != nil {
			return "", err
		}
		return item.ItemID, nil
	}
}

func registryGrantDisplayName(product string) string {
	if product == "paperwork" {
		return "Paperwork"
	}
	return "Wiki"
}

func (o *Orchestrator) commitManagedWikiLifecycleCandidate(ctx context.Context, req *jobs.StackKitLifecycleRequest, stack *orchestratorStack) error {
	switch req.Operation {
	case jobs.StackKitLifecycleApply, jobs.StackKitLifecycleAdvancedChangeSet, jobs.StackKitLifecycleDriftReconcile:
	default:
		return nil
	}
	if req.DryRun || req.WizardExtend != nil || len(req.CandidateSpecJSON) == 0 {
		return nil
	}
	committed, err := registrySpecJSON(stack.config["stack_spec_v2"])
	if err != nil {
		return err
	}
	if req.WikiInstallAdmission != "" {
		return jobs.ValidateManagedWikiInstallCheckpoint(committed, *req)
	}
	var candidate map[string]any
	if err := json.Unmarshal(req.CandidateSpecJSON, &candidate); err != nil {
		return err
	}
	if candidate == nil {
		return errors.New("StackSpec candidate must be an object")
	}
	normalizationBase := committed
	if len(normalizationBase) == 0 {
		normalizationBase = []byte(`{}`)
	}
	currentIntent, err := jobs.TerramateGenerationCandidate(normalizationBase)
	if err != nil {
		return err
	}
	candidateIntent, err := jobs.TerramateGenerationCandidate(req.CandidateSpecJSON)
	if err != nil {
		return err
	}
	if string(currentIntent) == string(candidateIntent) {
		return nil
	}
	canonicals, err := controlplane.CommittedStackSpecCanonicals(stack.config, committed)
	if err != nil {
		return err
	}
	candidateDigest, err := controlplane.CommittedStackSpecDigest(req.CandidateSpecJSON)
	if err != nil {
		return err
	}
	for _, canonical := range canonicals {
		digest, err := controlplane.CommittedStackSpecDigest(canonical)
		if err != nil {
			return err
		}
		if digest == candidateDigest {
			return nil
		}
	}
	admission, err := jobs.PrepareManagedWikiChange(ctx, req.TenantID, req.OwnerID, req.StackID, committed, req.CandidateSpecJSON, false)
	if err != nil {
		return err
	}
	if !req.OwnerApproved || specv2.StackKitInstanceID(candidate) != stack.stackKitInstanceID {
		return ErrStackKitLifecycleUnavailable
	}
	validator := o.cfg.RolloutRetrySpecValidator
	if validator == nil {
		cli, err := specv2.NewCLIValidatorFromEnv()
		if err != nil {
			return err
		}
		if cli == nil {
			return fmt.Errorf("%w: pinned candidate validator is unavailable", ErrStackKitLifecycleUnavailable)
		}
		validator = cli
	}
	if err := validator.ValidateSpec(ctx, candidate); err != nil {
		return fmt.Errorf("invalid StackSpec candidate: %w", err)
	}
	store := o.effectiveStackStore()
	if store == nil {
		return ErrStackKitLifecycleUnavailable
	}
	current, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return err
	}
	currentSpec, err := registrySpecJSON(current.Config["stack_spec_v2"])
	if err != nil {
		return err
	}
	if current.OwnerSubjectID != req.OwnerID || current.TenantID != req.TenantID || string(currentSpec) != string(committed) {
		return controlplane.ErrConflict
	}
	config := cloneProvisionSpec(current.Config)
	config["stack_spec_v2"] = candidate
	updated, err := store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: current.UpdatedAt, Config: config, ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission}})
	if err != nil {
		return err
	}
	stack.config, req.WikiInstallAdmission = updated.Config, admission
	return nil
}

func committedRollbackTarget(req jobs.StackKitLifecycleRequest, target string) controlplane.CommittedStackSpecTarget {
	return controlplane.CommittedStackSpecTarget{TenantID: req.TenantID, OwnerID: req.OwnerID, StackID: req.StackID, AgentID: req.AgentID, NodeRef: req.NodeRef, TargetRef: target}
}

func (o *Orchestrator) hasCommittedSpec(ctx context.Context, req jobs.StackKitLifecycleRequest, raw []byte) (bool, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return false, nil
	}
	stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return false, err
	}
	if stack.OwnerSubjectID != req.OwnerID {
		return false, jobs.ErrManagedWikiInstallNotAdmitted
	}
	known, err := controlplane.HasCommittedStackSpec(stack.Config, raw)
	if errors.Is(err, controlplane.ErrConflict) {
		return false, jobs.ErrManagedWikiInstallNotAdmitted
	}
	return known, err
}

// savedSpec returns the setup a node holds when this homelab saved it. Without
// a hash it returns the newest one that names the home's sign-in key.
func (o *Orchestrator) savedSpec(ctx context.Context, req jobs.StackKitLifecycleRequest, specHash string) ([]byte, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return nil, nil
	}
	stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return nil, err
	}
	if stack.TenantID != req.TenantID || stack.OwnerSubjectID != req.OwnerID {
		return nil, jobs.ErrManagedWikiInstallNotAdmitted
	}
	if specHash == "" {
		return controlplane.CommittedSignInSpec(stack.Config)
	}
	return controlplane.CommittedStackSpecByHash(stack.Config, specHash)
}

// savedSetupAtAddress reports whether the document a node holds is a setup this
// homelab saved, bound to the home's address.
func (o *Orchestrator) savedSetupAtAddress(ctx context.Context, req jobs.StackKitLifecycleRequest, held []byte) (bool, error) {
	source, err := o.savedSourceOf(ctx, req, held)
	return source != nil, err
}

// savedSourceOf returns the newest saved setup that bound is the server's form
// of, or nil when this homelab saved none. The rollout adds the additional
// domains recorded for the home, so exactly those may answer beside its address;
// one connected since the last rollout is not on the server yet.
func (o *Orchestrator) savedSourceOf(ctx context.Context, req jobs.StackKitLifecycleRequest, bound []byte) ([]byte, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return nil, nil
	}
	stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return nil, err
	}
	if stack.TenantID != req.TenantID || stack.OwnerSubjectID != req.OwnerID {
		return nil, jobs.ErrManagedWikiInstallNotAdmitted
	}
	var document map[string]any
	if err := json.Unmarshal(bound, &document); err != nil {
		return nil, err
	}
	// The key a server reported here before stays the home's key.
	signIn, err := controlplane.CommittedSignInSpec(stack.Config)
	if err != nil {
		return nil, err
	}
	if len(signIn) != 0 {
		var known map[string]any
		if err := json.Unmarshal(signIn, &known); err != nil {
			return nil, err
		}
		if specv2.SignInKeyOf(known) != specv2.SignInKeyOf(document) {
			return nil, nil
		}
	}
	domains, err := o.recordedDomainsOn(ctx, req, document)
	if err != nil {
		return nil, err
	}
	saved, err := controlplane.CommittedStackSpecs(stack.Config)
	if err != nil {
		return nil, err
	}
	for _, raw := range saved {
		var spec map[string]any
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		rolledOut := specv2.SavedSetupAt(spec, document)
		stackrouting.ApplyAdditionalDomainsToCanonicalV2(rolledOut, domains)
		if specv2.SameSetupOnServer(rolledOut, document) {
			return raw, nil
		}
	}
	return nil, nil
}

// recordedDomainsOn are the additional domains recorded for the home that its
// server's setup answers under already.
func (o *Orchestrator) recordedDomainsOn(ctx context.Context, req jobs.StackKitLifecycleRequest, document map[string]any) ([]string, error) {
	if o.routingStore == nil {
		return nil, nil
	}
	state, err := o.routingStore.Get(ctx, req.TenantID, req.StackID)
	if errors.Is(err, stackrouting.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the domains of stack %s: %w", req.StackID, err)
	}
	if state.OwnerSubjectID != req.OwnerID {
		return nil, jobs.ErrManagedWikiInstallNotAdmitted
	}
	routes, _ := document["routes"].(map[string]any)
	return slices.DeleteFunc(state.AdditionalDomainNames(), func(domain string) bool {
		for _, raw := range routes {
			route, _ := raw.(map[string]any)
			addresses, _ := route["addresses"].([]any)
			for _, raw := range addresses {
				address, _ := raw.(map[string]any)
				if host, _ := address["host"].(string); host == domain || strings.HasSuffix(host, "."+domain) {
					return false
				}
			}
		}
		return true
	}), nil
}

func (o *Orchestrator) commitRollbackTarget(ctx context.Context, req jobs.StackKitLifecycleRequest, target string, baseline []byte) error {
	if len(baseline) == 0 {
		return nil
	}
	store, ok := o.effectiveStackStore().(controlplane.CommittedStackSpecStore)
	if !ok {
		return nil
	}
	binding := committedRollbackTarget(req, target)
	digest, err := controlplane.CommittedStackSpecDigest(baseline)
	if err != nil {
		return err
	}
	_, err = store.ReadCommittedStackSpecTarget(ctx, binding)
	// Optional provenance capture never replaces an existing alias or fails an
	// unrelated change set. Target consumers enforce the saved digest on use.
	if err == nil || errors.Is(err, controlplane.ErrConflict) {
		return nil
	}
	if !errors.Is(err, controlplane.ErrNotFound) {
		return err
	}
	known, err := o.hasCommittedSpec(ctx, req, baseline)
	if err != nil {
		return err
	}
	if !known {
		return nil
	}
	var document map[string]any
	if err := json.Unmarshal(baseline, &document); err != nil {
		return err
	}
	if specv2.StackKitInstanceID(document) != req.StackKitInstanceID {
		return jobs.ErrManagedWikiInstallNotAdmitted
	}
	binding.SpecSHA256 = digest
	if err := store.BindCommittedStackSpecTarget(ctx, binding); err != nil {
		if errors.Is(err, controlplane.ErrNotFound) || errors.Is(err, controlplane.ErrConflict) {
			return nil
		}
		return err
	}
	return nil
}

// restoreRolledBackSetup saves the setup a verified rollback took the server
// back to as the desired one, so that the next rollout and the next change start
// from it and do not redo what was undone. The setup is the one recorded for the
// change set when it was created and admitted when the Owner approved the
// rollback. It replaces only the setup that was saved at that approval; any
// other one is kept and the reason returned. A repeated call finds the setup
// already back.
//
// A kept setup still contains what was undone, so the same write records that:
// nothing applies it until the Owner confirms it or a repeated rollback takes it
// back (controlplane.RolledBackSetup). The server is already back, so neither a
// shutdown nor a failure may leave the setup without that record.
func (o *Orchestrator) restoreRolledBackSetup(ctx context.Context, req jobs.StackKitLifecycleRequest) (string, error) {
	store := o.effectiveStackStore()
	if store == nil || req.Operation != jobs.StackKitLifecycleRollback {
		return "", ErrStackKitLifecycleUnavailable
	}
	ctx = context.WithoutCancel(ctx)
	kept, err := o.takeSavedSetupBack(ctx, store, req)
	if err == nil {
		return kept, nil
	}
	ctx, cancel := context.WithTimeout(ctx, rolledBackSetupLimit)
	defer cancel()
	if _, holdErr := o.decideRolledBackSetup(ctx, store, req, func(*controlplane.Stack) (string, error) {
		return jobs.SavedSetupNotRestored, nil
	}); holdErr != nil {
		err = errors.Join(err, fmt.Errorf("record the rollback beside the saved setup: %w", holdErr))
	}
	return "", err
}

func (o *Orchestrator) takeSavedSetupBack(ctx context.Context, store controlplane.StackStore, req jobs.StackKitLifecycleRequest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, rolledBackSetupLimit)
	defer cancel()
	target, err := o.customerRegistrySpec(ctx, req)
	if err != nil {
		return "", err
	}
	if err := jobs.ValidateManagedWikiInstallCheckpoint(target, req); err != nil {
		return "", err
	}
	return o.decideRolledBackSetup(ctx, store, req, func(stack *controlplane.Stack) (string, error) {
		return o.saveRolledBackSetup(ctx, store, stack, req, target)
	})
}

// rolledBackSetupLimit bounds each of the two writes after the job was cut off.
const rolledBackSetupLimit = 15 * time.Second

// decideRolledBackSetup runs save on the stack as it stands and, when save keeps
// the setup, records the rollback on that same revision.
func (o *Orchestrator) decideRolledBackSetup(ctx context.Context, store controlplane.StackStore, req jobs.StackKitLifecycleRequest, save func(*controlplane.Stack) (string, error)) (string, error) {
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
		if err != nil {
			return "", err
		}
		if stack.OwnerSubjectID != req.OwnerID || stack.StackKitInstanceID != req.StackKitInstanceID {
			return "", ErrStackKitLifecycleUnavailable
		}
		kept, err := save(stack)
		if errors.Is(err, controlplane.ErrSettlementPending) || errors.Is(err, controlplane.ErrHomeReachOpen) {
			kept, err = jobs.SavedSetupChangeOpen, nil
		}
		if err == nil && kept != "" {
			err = o.recordRolledBackSetup(ctx, store, stack, req, kept)
		}
		if errors.Is(err, controlplane.ErrConflict) && attempt < 4 {
			// Something else in the stack's row changed; look at it again.
			continue
		}
		if err != nil {
			return "", err
		}
		return kept, nil
	}
}

func (o *Orchestrator) recordRolledBackSetup(ctx context.Context, store controlplane.StackStore, stack *controlplane.Stack, req jobs.StackKitLifecycleRequest, reason string) error {
	digest, err := controlplane.StoredSpecDigest(stack.Config)
	if err != nil {
		return err
	}
	_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: stack.Config,
		RolledBackSetup: &controlplane.RolledBackSetupWrite{Record: &controlplane.RolledBackSetup{
			JobID: req.DurableJobID, AgentID: req.AgentID, RollbackTargetRef: req.RollbackTargetRef,
			Reason: reason, KeptSpecSHA256: digest, RolledBackAt: o.now().UTC(),
		}},
	})
	return err
}

func (o *Orchestrator) saveRolledBackSetup(ctx context.Context, store controlplane.StackStore, stack *controlplane.Stack, req jobs.StackKitLifecycleRequest, target []byte) (string, error) {
	current, err := registrySpecJSON(stack.Config["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	setups, err := setupsBefore(stack.Config, target)
	if err != nil {
		return "", err
	}
	back, kept, err := rolledBackSetupState(current, setups, req.RollbackFromSpecSHA256)
	if err != nil || kept != "" {
		return kept, err
	}
	if back {
		if controlplane.RequireDecidedRollback(stack.Config) == nil {
			return "", nil
		}
		// An earlier rollback kept a setup that has gone back since.
		_, err := store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: stack.Config,
			RolledBackSetup: &controlplane.RolledBackSetupWrite{},
		})
		return "", err
	}
	setup, config, kept, err := setupToGoBackTo(stack.Config, current, setups, req.StackKitInstanceID)
	if err != nil || kept != "" {
		return kept, err
	}
	// The Owner approved going back to exactly this recorded setup, and the
	// server runs it: a Wiki in it is no new installation, and one the undone
	// change added is gone from the server.
	admitted := jobs.WithManagedWikiInstallAdmission(ctx, req.TenantID, req.OwnerID)
	admission, err := jobs.PrepareManagedWikiChange(admitted, req.TenantID, req.OwnerID, req.StackID, current, setup, true)
	if err != nil {
		return "", err
	}
	_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission, ExplicitRemoval: true},
		RolledBackSetup:   &controlplane.RolledBackSetupWrite{},
	})
	return "", err
}

// rolledBackSetupState reports whether the saved setup is already one of the
// setups the rollback went back to, and otherwise why it may not be replaced.
func rolledBackSetupState(current []byte, setups [][]byte, replaces string) (back bool, kept string, err error) {
	currentDigest, err := controlplane.CommittedStackSpecDigest(current)
	if err != nil {
		return false, "", err
	}
	for _, setup := range setups {
		digest, err := controlplane.CommittedStackSpecDigest(setup)
		if err != nil {
			return false, "", err
		}
		if digest == currentDigest {
			return true, "", nil
		}
	}
	switch replaces {
	case currentDigest:
		return false, "", nil
	case "":
		return false, jobs.SavedSetupBaseUnknown, nil
	default:
		return false, jobs.SavedSetupChangedMeanwhile, nil
	}
}

func severalNodes(spec map[string]any) bool {
	nodes, _ := spec["nodes"].([]any)
	return len(nodes) > 1
}

// The authenticated native command compiled this committed candidate. Retain
// its CUE-normalized representation so defaults are not mistaken for new intent.
func (o *Orchestrator) commitSpecCanonical(ctx context.Context, req jobs.StackKitLifecycleRequest, canonical []byte) error {
	if len(canonical) == 0 || len(req.CandidateSpecJSON) == 0 {
		return nil
	}
	known, err := o.hasCommittedSpec(ctx, req, req.CandidateSpecJSON)
	if err != nil {
		return err
	}
	source := req.CandidateSpecJSON
	if !known {
		// The candidate carries the address a rollout bound after the setup was
		// saved. Its saved source keeps the node's form, by whose hash the next
		// rollout replaces it.
		if source, err = o.savedSourceOf(ctx, req, canonical); err != nil || source == nil {
			return err
		}
	}
	store, ok := o.effectiveStackStore().(controlplane.CommittedStackSpecStore)
	if !ok {
		return nil
	}
	if _, err := jobs.PrepareManagedWikiChange(ctx, req.TenantID, req.OwnerID, req.StackID, source, canonical, false); err != nil {
		return err
	}
	var document map[string]any
	if err := json.Unmarshal(canonical, &document); err != nil {
		return err
	}
	if specv2.StackKitInstanceID(document) != req.StackKitInstanceID {
		return jobs.ErrManagedWikiInstallNotAdmitted
	}
	digest, err := controlplane.CommittedStackSpecDigest(source)
	if err != nil {
		return err
	}
	err = store.BindCommittedStackSpecCanonical(ctx, req.TenantID, req.OwnerID, req.StackID, controlplane.CommittedStackSpecCanonical{SourceSHA256: digest, SpecJSON: canonical})
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	return err
}
