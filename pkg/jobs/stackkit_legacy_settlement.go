package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	legacyComposeGenerationTarget  = "compose"
	legacyOpenTofuGenerationTarget = "opentofu"
)

func isLegacyPreAdvancedTarget(target string) bool {
	return target == legacyComposeGenerationTarget || target == legacyOpenTofuGenerationTarget
}

func readCanonicalV2SpecFile(path string) []byte {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	_, _, candidate, err := stackKitInitFacts(path)
	if err != nil || len(candidate) == 0 {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(candidate, &doc) != nil || specv2.RequireCanonicalV2(doc) != nil {
		return nil
	}
	return candidate
}

// resolveLegacySettlementSources loads the stack's pre-generation canonical v2
// StackSpec (before ensureExecutedStackSpecBootstrapLevel upgraded
// generation.target from "compose" to "opentofu", injected hosted telemetry, or
// bound routes) and, when the executed spec is address-bound, the sibling
// post-migration pre-bind canonical document (stack-spec.v2.json).
//
// For managed-runtime stacks whose deploy workspace keeps a v1 handoff in
// stack-spec.yaml beside stack-spec.projected.v2.json, sourceSpecPath points to
// the v1 handoff file; we therefore fall back to the sibling projected v2 file
// and finally to the job's stack_spec_v2 payload snapshot.
func resolveLegacySettlementSources(sourceSpecPath, canonicalSpecPath string, jobPayload map[string]any) (sourceSpecJSON, preBindSpecJSON []byte) {
	sourceSpecJSON = readCanonicalV2SpecFile(sourceSpecPath)
	if len(sourceSpecJSON) == 0 && strings.TrimSpace(sourceSpecPath) != "" {
		siblingProjected := filepath.Join(filepath.Dir(sourceSpecPath), projectedStackSpecFilename)
		sourceSpecJSON = readCanonicalV2SpecFile(siblingProjected)
	}
	if len(sourceSpecJSON) == 0 && strings.TrimSpace(canonicalSpecPath) != "" {
		siblingProjected := filepath.Join(filepath.Dir(canonicalSpecPath), projectedStackSpecFilename)
		sourceSpecJSON = readCanonicalV2SpecFile(siblingProjected)
	}
	if len(sourceSpecJSON) == 0 && len(jobPayload) > 0 {
		if projected := mapFromInterface(jobPayload[payloadKeyStackSpecV2]); len(projected) > 0 && specv2.RequireCanonicalV2(projected) == nil {
			if encoded, err := json.Marshal(projected); err == nil {
				sourceSpecJSON = encoded
			}
		}
	}
	if strings.TrimSpace(canonicalSpecPath) != "" {
		preBindPath := filepath.Join(filepath.Dir(canonicalSpecPath), canonicalStackSpecFilename)
		if filepath.Clean(preBindPath) != filepath.Clean(canonicalSpecPath) {
			preBindSpecJSON = readCanonicalV2SpecFile(preBindPath)
		}
	}
	return sourceSpecJSON, preBindSpecJSON
}

func generationTargetOfJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	gen := mapFromInterface(doc["generation"])
	return strings.ToLower(strings.TrimSpace(stringFromInterface(gen["target"])))
}

func hasTelemetryCapability(doc map[string]any) bool {
	caps := mapFromInterface(doc["capabilities"])
	for _, item := range interfaceSlice(caps["enable"]) {
		if strings.TrimSpace(stringFromInterface(item)) == firstPartyTelemetryCapability {
			return true
		}
	}
	return false
}

func hasObservabilityBlock(doc map[string]any) bool {
	return len(mapFromInterface(doc["observability"])) > 0
}

// withoutInjectedFirstPartyTelemetry returns a copy of candidate with hosted
// first-party telemetry (capabilities.enable += telemetry-collection and
// observability) removed when and only when canonicalFromProjected added them
// on top of a sourceSpecJSON that did not declare either.
func withoutInjectedFirstPartyTelemetry(candidate, sourceSpecJSON []byte) ([]byte, bool) {
	if len(candidate) == 0 || len(sourceSpecJSON) == 0 {
		return nil, false
	}
	var sourceDoc, candDoc map[string]any
	if json.Unmarshal(sourceSpecJSON, &sourceDoc) != nil || sourceDoc == nil {
		return nil, false
	}
	if json.Unmarshal(candidate, &candDoc) != nil || candDoc == nil {
		return nil, false
	}
	if hasTelemetryCapability(sourceDoc) || hasObservabilityBlock(sourceDoc) {
		return nil, false
	}
	if !hasTelemetryCapability(candDoc) && !hasObservabilityBlock(candDoc) {
		return nil, false
	}
	delete(candDoc, "observability")
	if caps := mapFromInterface(candDoc["capabilities"]); caps != nil {
		if rawEnable, hadEnable := caps["enable"]; hadEnable {
			filtered := make([]any, 0, len(interfaceSlice(rawEnable)))
			for _, item := range interfaceSlice(rawEnable) {
				if strings.TrimSpace(stringFromInterface(item)) == firstPartyTelemetryCapability {
					continue
				}
				filtered = append(filtered, item)
			}
			sourceCaps := mapFromInterface(sourceDoc["capabilities"])
			_, sourceHadEnable := sourceCaps["enable"]
			if len(filtered) == 0 && !sourceHadEnable {
				delete(caps, "enable")
			} else {
				caps["enable"] = filtered
			}
		}
		if len(caps) == 0 {
			if _, sourceHadCaps := sourceDoc["capabilities"]; !sourceHadCaps {
				delete(candDoc, "capabilities")
			}
		} else {
			candDoc["capabilities"] = caps
		}
	}
	encoded, err := json.Marshal(candDoc)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func sourceSpecNeedsMigration(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return true
	}
	return specv2.NeedsBootstrapLevelMigration(doc) || specv2.NeedsAdminConsolePoliciesMigration(doc)
}

func candidateWithGenerationTarget(candidate []byte, target string) ([]byte, bool) {
	if len(candidate) == 0 || !isLegacyPreAdvancedTarget(target) {
		return nil, false
	}
	var doc map[string]any
	if json.Unmarshal(candidate, &doc) != nil || doc == nil {
		return nil, false
	}
	gen := mapFromInterface(doc["generation"])
	if gen == nil {
		gen = map[string]any{}
	}
	gen["target"] = target
	doc["generation"] = gen
	encoded, err := json.Marshal(doc)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func appendUniqueBytes(dst [][]byte, item []byte) [][]byte {
	if len(item) == 0 {
		return dst
	}
	for _, existing := range dst {
		if bytes.Equal(existing, item) {
			return dst
		}
	}
	return append(dst, append([]byte(nil), item...))
}

// buildLegacySettlementCandidates derives bounded pre-transformation copies of
// the owner-approved StackSpec that Homelab itself transformed before node INIT
// (retired generation.target compose/opentofu upgraded to terramate, optional
// hosted telemetry injection, and/or prefix-bound routes derived from the
// stack's stored spec). StackKits enforces exact settlement-only matching on
// the node, so a candidate is accepted only if it equals the node's own refused
// intent with solely the owner's settled access policies and retired-setting
// migrations applied.
func buildLegacySettlementCandidates(preAdvancedCandidate, sourceSpecJSON, preBindSpecJSON []byte, addressPrefix string) (initCandidates, boundCandidates [][]byte) {
	sourceTarget := generationTargetOfJSON(sourceSpecJSON)
	preTarget := generationTargetOfJSON(preAdvancedCandidate)
	hasPrefix := strings.TrimSpace(addressPrefix) != ""

	addWithTarget := func(base []byte, target string, forBound bool) {
		restored, ok := candidateWithGenerationTarget(base, target)
		if !ok {
			return
		}
		initCandidates = appendUniqueBytes(initCandidates, restored)
		if forBound {
			boundCandidates = appendUniqueBytes(boundCandidates, restored)
		}
		if preTelemetry, stripped := withoutInjectedFirstPartyTelemetry(restored, sourceSpecJSON); stripped {
			initCandidates = appendUniqueBytes(initCandidates, preTelemetry)
			if forBound {
				boundCandidates = appendUniqueBytes(boundCandidates, preTelemetry)
			}
		}
	}

	if isLegacyPreAdvancedTarget(sourceTarget) {
		addWithTarget(preAdvancedCandidate, sourceTarget, hasPrefix)
	}
	if hasPrefix && len(preBindSpecJSON) > 0 && isLegacyPreAdvancedTarget(sourceTarget) {
		addWithTarget(preBindSpecJSON, sourceTarget, false)
	}
	if hasPrefix && len(sourceSpecJSON) > 0 && json.Valid(sourceSpecJSON) && !bytes.Equal(sourceSpecJSON, preAdvancedCandidate) && !sourceSpecNeedsMigration(sourceSpecJSON) {
		initCandidates = appendUniqueBytes(initCandidates, sourceSpecJSON)
	}
	if isLegacyPreAdvancedTarget(preTarget) {
		addWithTarget(preAdvancedCandidate, preTarget, hasPrefix)
		if hasPrefix && len(preBindSpecJSON) > 0 {
			addWithTarget(preBindSpecJSON, preTarget, false)
		}
	}
	return initCandidates, boundCandidates
}

// isLegacySettlementOnlyRefusal reports the exact StackKits ErrSettlementOnly
// refusal emitted when a node holds a refused privileged-route intent and the
// candidate carries extra changes (such as Homelab's generation.target upgrade
// to terramate) beyond the refused access-policy settlement.
func isLegacySettlementOnlyRefusal(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	stderr := strings.ToLower(result.Stderr)
	return strings.Contains(stderr, "only their settlement is accepted until then") &&
		strings.Contains(stderr, "the candidate changes more than the refused access policies")
}

// isAddressBindLegacyBoundSpecError reports an ADDRESS_BIND failure caused by
// an existing bound StackSpec file on the node that either still holds an
// un-migrated/refused legacy intent or an already-settled legacy-target copy
// awaiting CAS upgrade to terramate.
func isAddressBindLegacyBoundSpecError(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	stderr := strings.ToLower(result.Stderr)
	if !strings.Contains(stderr, "persist bound stackspec intent") {
		return false
	}
	return strings.Contains(stderr, "existing intent is not cue-valid stackspec v2") ||
		strings.Contains(stderr, "expected_spec_hash is required to replace existing stackspec v2 intent") ||
		isLegacySettlementOnlyRefusal(result)
}

// addressBindOwnerRefusal recognizes the plain-text actionable error from
// "stackkit address bind". Guard can append the process exit status. Unlike
// INIT, this message carries no revision and does not identify which file was
// refused. Only a matching authenticated read of the bound file can do that.
func addressBindOwnerRefusal(result *agentpb.StackKitResult) []string {
	if result == nil || result.Success || result.ExitCode != 1 {
		return nil
	}
	const prefix = "[privileged_route_owner_decision_required] Privileged access policies without owner opt-in: "
	const suffix = ". Next: The owner can choose local-only administration, without opting in to remote access."
	line, trailer, _ := strings.Cut(strings.TrimSpace(result.Stderr), "\n")
	if rest := strings.TrimSpace(trailer); rest != "" && rest != "exit status 1" {
		return nil
	}
	names, ok := strings.CutPrefix(strings.TrimSpace(line), prefix)
	if !ok {
		return nil
	}
	names, ok = strings.CutSuffix(names, suffix)
	if !ok {
		return nil
	}
	refs := strings.Split(names, ", ")
	for i, ref := range refs {
		if !stackKitAccessPolicyRefPattern.MatchString(ref) || (i > 0 && ref <= refs[i-1]) {
			return nil
		}
	}
	return refs
}

const (
	legacySettlementPoliciesPrefix = "the stored intent needs the owner's decision for access policies "
	legacySettlementPoliciesSuffix = " first; only their settlement is accepted until then:"
	legacySettlementRevisionPrefix = "; stored intent revision: "
	legacyCloudCoreStandaloneMod   = "stackkits-cloud-core-standalone-runtime"
)

// parseLegacySettlementOnlyRefusal extracts the refused access policy names and
// exact stored intent sha256 revision from StackKits ErrSettlementOnly stderr.
func parseLegacySettlementOnlyRefusal(stderr string) (policyRefs []string, storedRevision string, ok bool) {
	lower := strings.ToLower(stderr)
	if !strings.Contains(lower, "only their settlement is accepted until then") ||
		!strings.Contains(lower, "the candidate changes more than the refused access policies") {
		return nil, "", false
	}
	start := strings.Index(stderr, legacySettlementPoliciesPrefix)
	if start < 0 {
		return nil, "", false
	}
	rest := stderr[start+len(legacySettlementPoliciesPrefix):]
	end := strings.Index(rest, legacySettlementPoliciesSuffix)
	if end <= 0 {
		return nil, "", false
	}
	rawRefs := strings.Split(rest[:end], ",")
	refs := make([]string, 0, len(rawRefs))
	for _, item := range rawRefs {
		ref := strings.TrimSpace(item)
		if ref == "" || strings.ContainsAny(ref, " \t\r\n") {
			return nil, "", false
		}
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	refs = slices.Compact(refs)
	if len(refs) == 0 {
		return nil, "", false
	}
	afterPolicies := rest[end+len(legacySettlementPoliciesSuffix):]
	revIdx := strings.Index(afterPolicies, legacySettlementRevisionPrefix)
	if revIdx < 0 {
		return nil, "", false
	}
	revRest := afterPolicies[revIdx+len(legacySettlementRevisionPrefix):]
	const sha256DigestLen = len("sha256:") + 64
	if len(revRest) < sha256DigestLen {
		return nil, "", false
	}
	rev := revRest[:sha256DigestLen]
	if !ValidRolloutRetryCurrentSpecHash(rev) {
		return nil, "", false
	}
	if len(revRest) > sha256DigestLen {
		next := revRest[sha256DigestLen]
		if (next >= '0' && next <= '9') || (next >= 'a' && next <= 'f') || (next >= 'A' && next <= 'F') {
			return nil, "", false
		}
	}
	return refs, rev, true
}

func isValidOwnerPolicyDecision(ownerPolicy map[string]any) bool {
	if len(ownerPolicy) == 0 {
		return false
	}
	optIn, hasOptIn := ownerPolicy["ownerRemoteOptIn"].(bool)
	if ownerPolicy["exposure"] == "local-only" && (!hasOptIn || !optIn) {
		return true
	}
	if hasOptIn && optIn && ownerPolicy["privilege"] == "sign-in" {
		return true
	}
	return hasOptIn && optIn &&
		ownerPolicy["authentication"] == "human+device" &&
		ownerPolicy["enrolledDeviceRequired"] == true &&
		ownerPolicy["ownerStepUpRequired"] == true
}

func candidateHasExplicitOwnerChoices(candidateRaw []byte, refs []string) bool {
	if len(candidateRaw) == 0 || len(refs) == 0 {
		return false
	}
	var doc map[string]any
	if json.Unmarshal(candidateRaw, &doc) != nil || doc == nil {
		return false
	}
	access := mapFromInterface(doc["access"])
	if len(access) == 0 {
		return false
	}
	for _, ref := range refs {
		if !isValidOwnerPolicyDecision(mapFromInterface(access[ref])) {
			return false
		}
	}
	return true
}

func ownerSettlementChoiceFor(storedPolicy, ownerPolicy map[string]any) (string, bool) {
	if len(storedPolicy) == 0 || len(ownerPolicy) == 0 {
		return "", false
	}
	optIn, hasOptIn := ownerPolicy["ownerRemoteOptIn"].(bool)
	if ownerPolicy["exposure"] == "local-only" && (!hasOptIn || !optIn) {
		return specv2.PrivilegedRouteLocalOnly, true
	}
	if hasOptIn && optIn && ownerPolicy["exposure"] == storedPolicy["exposure"] &&
		storedPolicy["privilege"] == "identity" && ownerPolicy["privilege"] == "sign-in" {
		return specv2.PrivilegedRouteKeepRemote, true
	}
	if hasOptIn && optIn && ownerPolicy["exposure"] == storedPolicy["exposure"] &&
		ownerPolicy["authentication"] == "human+device" &&
		ownerPolicy["enrolledDeviceRequired"] == true &&
		ownerPolicy["ownerStepUpRequired"] == true {
		return specv2.PrivilegedRouteKeepRemote, true
	}
	return "", false
}

// migrateLegacyCloudSignInPolicies mirrors StackKits's MigrateSignInPolicies
// for settled specs that already carry install.bootstrapLevel (so CLI
// --bootstrap-level migration does not run). It moves Cloud Kit sign-in-only
// access policies with ownerRemoteOptIn from privilege identity to sign-in.
func migrateLegacyCloudSignInPolicies(spec map[string]any) {
	kit := mapFromInterface(spec["kit"])
	if stringFromInterface(kit["slug"]) != "cloud-kit" {
		return
	}
	guardsOnlySignIn := map[string]bool{}
	routes := mapFromInterface(spec["routes"])
	for _, raw := range routes {
		route := mapFromInterface(raw)
		ref := stringFromInterface(route["accessPolicyRef"])
		signIn := stringFromInterface(route["moduleRef"]) == legacyCloudCoreStandaloneMod &&
			(stringFromInterface(route["serviceRef"]) == "id" || stringFromInterface(route["serviceRef"]) == "auth")
		previous, seen := guardsOnlySignIn[ref]
		guardsOnlySignIn[ref] = signIn && (previous || !seen)
	}
	access := mapFromInterface(spec["access"])
	for ref, raw := range access {
		policy := mapFromInterface(raw)
		if !guardsOnlySignIn[ref] || policy["privilege"] != "identity" || policy["ownerRemoteOptIn"] != true ||
			policy["authentication"] != "human+device" || policy["enrolledDeviceRequired"] != true || policy["ownerStepUpRequired"] != true {
			continue
		}
		policy["privilege"] = "sign-in"
		policy["authentication"] = "human"
		policy["enrolledDeviceRequired"] = false
		policy["ownerStepUpRequired"] = false
	}
}

func resolveNodeLegacyMigrationBinary(ctx context.Context, tenantID, stackID string, release stackkitrelease.Release) (string, error) {
	if binary := strings.TrimSpace(release.BinaryPath()); binary != "" {
		return binary, nil
	}
	if pinned, err := PinnedStackKitReleaseForStack(ctx, tenantID, stackID); err != nil {
		return "", fmt.Errorf("resolve pinned StackKits CLI for node legacy migration: %w", err)
	} else if pinned != nil {
		if binary := strings.TrimSpace(pinned.BinaryPath()); binary != "" {
			return binary, nil
		}
	}
	if validator, err := specv2.NewCandidateCLIValidatorFromEnv(); err != nil {
		return "", fmt.Errorf("resolve StackKits CLI validator for node legacy migration: %w", err)
	} else if validator != nil {
		if binary := strings.TrimSpace(validator.Binary); binary != "" {
			return binary, nil
		}
	}
	return "", errors.New("pinned StackKits CLI is required to migrate retired bootstrapLevel on the node stored StackSpec")
}

// buildNodeExactSettlementCandidate builds the exact settlement of the node's
// own stored StackSpec using solely the owner's explicitly settled policy
// choices from ownerCandidateRaw plus StackKits's retired-setting migrations.
// It fails closed on any kit/home mismatch, refused-policy mismatch, or missing
// explicit owner choice so it can never fabricate owner consent.
func buildNodeExactSettlementCandidate(
	ctx context.Context,
	tenantID, stackID string,
	nodeStoredRaw, ownerCandidateRaw []byte,
	refs []string,
	release stackkitrelease.Release,
) ([]byte, error) {
	var nodeStored, ownerCandidate map[string]any
	if err := json.Unmarshal(nodeStoredRaw, &nodeStored); err != nil || nodeStored == nil {
		return nil, fmt.Errorf("decode node stored StackSpec: %w", err)
	}
	if err := json.Unmarshal(ownerCandidateRaw, &ownerCandidate); err != nil || ownerCandidate == nil {
		return nil, fmt.Errorf("decode owner candidate StackSpec: %w", err)
	}
	if err := specv2.RequireCanonicalV2(nodeStored); err != nil {
		return nil, fmt.Errorf("node stored StackSpec is not canonical v2: %w", err)
	}
	if err := specv2.RequireCanonicalV2(ownerCandidate); err != nil {
		return nil, fmt.Errorf("owner candidate StackSpec is not canonical v2: %w", err)
	}
	nodeKit := NormalizeStackKitRef(stringFromInterface(mapFromInterface(nodeStored["kit"])["slug"]))
	ownerKit := NormalizeStackKitRef(stringFromInterface(mapFromInterface(ownerCandidate["kit"])["slug"]))
	if nodeKit == "" || nodeKit != ownerKit {
		return nil, fmt.Errorf("node stored StackKit %q does not match rollout StackKit %q", nodeKit, ownerKit)
	}
	nodeID := specv2.ResolvedStackKitInstanceID(nodeStored)
	ownerID := specv2.ResolvedStackKitInstanceID(ownerCandidate)
	if nodeID == "" || nodeID != ownerID {
		return nil, fmt.Errorf("node stored home %q does not match rollout home %q", nodeID, ownerID)
	}
	storedRefs := specv2.LegacyPrivilegedPolicies(nodeStored)
	if !slices.Equal(storedRefs, refs) {
		return nil, fmt.Errorf("node stored refused policies %v do not match CLI refusal %v", storedRefs, refs)
	}
	nodeAccess := mapFromInterface(nodeStored["access"])
	ownerAccess := mapFromInterface(ownerCandidate["access"])
	admittedChoices := specv2.PrivilegedRouteChoices(nodeStored)
	choices := make(map[string]string, len(refs))
	for _, ref := range refs {
		choice, ok := ownerSettlementChoiceFor(mapFromInterface(nodeAccess[ref]), mapFromInterface(ownerAccess[ref]))
		if !ok {
			return nil, fmt.Errorf("owner candidate carries no explicit settlement choice for refused policy %q", ref)
		}
		if !slices.Contains(admittedChoices, choice) {
			return nil, fmt.Errorf("StackKit %q does not admit choice %q for refused policy %q", nodeKit, choice, ref)
		}
		choices[ref] = choice
	}
	settled, _, err := specv2.SettlePrivilegedRoutes(nodeStored, choices)
	if err != nil {
		return nil, fmt.Errorf("apply owner settlement to node stored StackSpec: %w", err)
	}
	if specv2.NeedsBootstrapLevelMigration(settled) {
		binary, binErr := resolveNodeLegacyMigrationBinary(ctx, tenantID, stackID, release)
		if binErr != nil {
			return nil, binErr
		}
		migrator := &specv2.CLIValidator{Binary: binary, Timeout: managedStackKitInitTimeout}
		migrated, migErr := migrator.MigrateBootstrapLevel(ctx, settled)
		if migErr != nil {
			return nil, fmt.Errorf("migrate retired settings on node stored StackSpec: %w", migErr)
		}
		settled = migrated.CanonicalSpec
	}
	migrateLegacyCloudSignInPolicies(settled)
	encoded, err := json.Marshal(settled)
	if err != nil {
		return nil, fmt.Errorf("marshal exact legacy node settlement: %w", err)
	}
	return encoded, nil
}

// settleLegacyNodeIntentFromTrustImport reads the exact refused StackSpec file
// from the node via an owner-approved ADVANCED_TRUST_IMPORT (which attaches the
// file's SHA-256 WorkspaceRevision and CommittedBaselineSpec without validating
// the refused spec), derives its exact settlement strictly from the owner's
// explicitly approved access choices in baseInit.CandidateSpecJSON, and settles
// the node file under exact compare-and-swap against storedRevision.
func settleLegacyNodeIntentFromTrustImport(
	ctx context.Context,
	sender StackKitCommandSender,
	scopePrefix string,
	baseInit StackKitLifecycleRequest,
	release stackkitrelease.Release,
	admitTrust advancedTrustAdmission,
	origResult *agentpb.StackKitResult,
) (settledResult *agentpb.StackKitResult, settledHash string, matched bool, fatalResult *agentpb.StackKitResult, fatalCommandID string, fatalErr error) {
	if origResult == nil {
		return nil, "", false, nil, "", nil
	}
	refs, storedRevision, ok := parseLegacySettlementOnlyRefusal(origResult.GetStderr())
	if !ok || storedRevision == "" {
		return nil, "", false, nil, "", nil
	}
	return settleRefusedNodePolicies(ctx, sender, scopePrefix, baseInit, release, admitTrust, refs, storedRevision)
}

// An INIT refusal names the revision that the authenticated read must match.
// A plain ADDRESS_BIND refusal names only policies. For that case the Guard's
// read supplies the CAS revision, never a guess or an unguarded INIT probe.
func settleRefusedNodePolicies(
	ctx context.Context,
	sender StackKitCommandSender,
	scopePrefix string,
	baseInit StackKitLifecycleRequest,
	release stackkitrelease.Release,
	admitTrust advancedTrustAdmission,
	refs []string,
	storedRevision string,
) (settledResult *agentpb.StackKitResult, settledHash string, matched bool, fatalResult *agentpb.StackKitResult, fatalCommandID string, fatalErr error) {
	if !baseInit.OwnerApproved || len(baseInit.AdvancedTrustBundle) == 0 ||
		!candidateHasExplicitOwnerChoices(baseInit.CandidateSpecJSON, refs) {
		return nil, "", false, nil, "", nil
	}
	readReq := baseInit
	readReq.Operation = StackKitLifecycleAdvancedTrustImport
	readReq.ExpectedSpecHash = ""
	readReq.CandidateSpecJSON = nil
	readReq.InventoryJSON = nil
	readReq, err := NormalizeStackKitLifecycleRequest(readReq)
	if err != nil {
		return nil, "", false, nil, "", err
	}
	var trustCmd *agentpb.StackKitCommand
	trustRes, trustCmdID, err := dispatchTypedStackKitOperation(ctx, sender, scopePrefix+"-read", readReq, release, func(cmd *agentpb.StackKitCommand) {
		trustCmd = cmd
	})
	if err != nil {
		return nil, "", false, trustRes, trustCmdID, err
	}
	if admitErr := admitTypedAdvancedTrustImport(ctx, admitTrust, trustCmd, trustRes); admitErr != nil {
		return nil, "", false, trustRes, trustCmdID, &typedStackKitOperationError{
			Operation: StackKitLifecycleAdvancedTrustImport, CommandID: trustCmdID, Err: admitErr,
		}
	}
	nodeStoredRaw, baselineErr := stackkitcommand.CommittedBaselineSpec(trustRes)
	if baselineErr != nil || len(nodeStoredRaw) == 0 {
		return nil, "", false, nil, "", nil
	}
	observedRev := strings.TrimSpace(trustRes.GetWorkspaceRevision())
	if !ValidRolloutRetryCurrentSpecHash(observedRev) && storedRevision == "" {
		// The plain bind refusal is still the owner's actionable error.
		return nil, "", false, nil, "", nil
	}
	if storedRevision != "" && observedRev != storedRevision {
		return nil, "", false, trustRes, trustCmdID, &typedStackKitOperationError{
			Operation: StackKitLifecycleInit, CommandID: trustCmdID,
			Err: fmt.Errorf("stored node StackSpec revision mismatch before legacy settlement (expected %s, observed %q)", storedRevision, observedRev),
		}
	}
	settledNodeSpecJSON, buildErr := buildNodeExactSettlementCandidate(ctx, baseInit.TenantID, baseInit.StackID, nodeStoredRaw, baseInit.CandidateSpecJSON, refs, release)
	if buildErr != nil {
		return nil, "", false, trustRes, trustCmdID, &typedStackKitOperationError{
			Operation: StackKitLifecycleInit, CommandID: trustCmdID,
			Err: fmt.Errorf("prepare exact legacy node settlement: %w", buildErr),
		}
	}
	attempt := baseInit
	attempt.CandidateSpecJSON = settledNodeSpecJSON
	attempt.ExpectedSpecHash = observedRev
	res, cmdID, err := dispatchTypedStackKitOperation(ctx, sender, scopePrefix+"-node", attempt, release, nil)
	if err != nil {
		return nil, "", false, res, cmdID, err
	}
	hash := strings.TrimSpace(res.GetWorkspaceRevision())
	if !ValidRolloutRetryCurrentSpecHash(hash) {
		return nil, "", false, res, cmdID, &typedStackKitOperationError{
			Operation: StackKitLifecycleInit, CommandID: cmdID,
			Err: errors.New("legacy privileged route settlement returned no valid workspace revision"),
		}
	}
	return res, hash, true, nil, "", nil
}

// initOverLegacyRefusedIntent performs a fail-closed two-phase INIT when a
// node's refused legacy StackSpec rejects the Advanced terramate candidate with
// ErrSettlementOnly (or when a retry resumes after Phase 1 already settled the
// legacy-target spec). Phase 1 settles the exact node-stored spec (read via
// ADVANCED_TRUST_IMPORT when refused, or matched against Homelab's bounded
// pre-transformation copies for crash recovery); StackKits accepts it solely if
// it matches the node's stored intent with only the settled access policies and
// retired-setting migrations applied. Phase 2 then upgrades that settled intent
// to the target Advanced candidate under exact compare-and-swap
// (ExpectedSpecHash = settled WorkspaceRevision).
func initOverLegacyRefusedIntent(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	request StackKitLifecycleRequest,
	release stackkitrelease.Release,
	admitTrust advancedTrustAdmission,
	origResult *agentpb.StackKitResult,
	origCommandID string,
	origErr error,
) (*agentpb.StackKitResult, string, error) {
	if request.modern != nil || request.ExpectedSpecHash != "" ||
		(len(request.legacyInitSettlementCandidates) == 0 && len(request.AdvancedTrustBundle) == 0) {
		return origResult, origCommandID, origErr
	}
	settledResult, settledHash, matched, fatalResult, fatalCommandID, fatalErr := settleLegacyNodeIntentFromTrustImport(
		ctx, sender, jobID+"-settle", request, release, admitTrust, origResult,
	)
	if fatalErr != nil {
		return fatalResult, fatalCommandID, fatalErr
	}
	if !matched && len(request.legacyInitSettlementCandidates) > 0 {
		settledResult, settledHash, matched, fatalResult, fatalCommandID, fatalErr = settleLegacyTargetWithCandidates(
			ctx, sender, jobID+"-settle", request, release, request.legacyInitSettlementCandidates,
		)
		if fatalErr != nil {
			return fatalResult, fatalCommandID, fatalErr
		}
	}
	if !matched {
		return origResult, origCommandID, origErr
	}
	upgrade := request
	upgrade.ExpectedSpecHash = settledHash
	if saved, err := stackkitcommand.CommittedBaselineSpec(settledResult); err == nil && len(saved) > 0 {
		if kept, keepErr := withSignInKeyOf(saved, upgrade.CandidateSpecJSON); keepErr != nil {
			return settledResult, jobID + "-after-settle-" + StackKitLifecycleInit, fmt.Errorf("keep the home's sign-in key after legacy settlement: %w", keepErr)
		} else {
			upgrade.CandidateSpecJSON = kept
		}
	}
	return dispatchTypedStackKitOperation(ctx, sender, jobID+"-after-settle", upgrade, release, nil)
}

// addressBindOverLegacyRefusedBoundSpec handles prefix-bound legacy homes whose
// node-side BoundSpecPath (stack-spec.address-bound.v2.json) still holds the
// pre-ADR-0045 refused spec. Because `stackkit address bind` persists without
// settlement admission or CAS hash, we first settle and CAS-upgrade
// BoundSpecPath through `stackkit init` (using the exact node-read settlement
// or bounded pre-transformation copy), then re-run ADDRESS_BIND so StackKits
// confirms OutcomeAlreadyApplied.
func addressBindOverLegacyRefusedBoundSpec(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	request StackKitLifecycleRequest,
	release stackkitrelease.Release,
	admitTrust advancedTrustAdmission,
	origResult *agentpb.StackKitResult,
	origCommandID string,
	origErr error,
) (*agentpb.StackKitResult, string, error) {
	refs := addressBindOwnerRefusal(origResult)
	if request.modern != nil || request.AddressPrefix == "" || request.BoundSpecPath == "" ||
		(len(request.legacyBoundSettlementCandidates) == 0 && len(request.AdvancedTrustBundle) == 0) ||
		(len(refs) == 0 && !isAddressBindLegacyBoundSpecError(origResult)) {
		return origResult, origCommandID, origErr
	}
	if len(refs) > 0 && (request.Operation != StackKitLifecycleAddressBind || request.SpecPath != defaultStackKitSpecPath ||
		(request.BoundSpecPath != "stack-spec.address-bound.v2.json" && request.BoundSpecPath != canonicalStackSpecFilename)) {
		return origResult, origCommandID, origErr
	}
	boundInit := request
	boundInit.Operation = StackKitLifecycleInit
	boundInit.SpecPath = request.BoundSpecPath
	boundInit.BoundSpecPath = ""
	boundInit.AddressPrefix = ""
	boundInit.ExpectedSpecHash = ""
	boundInit.InventoryJSON = nil
	boundInit, err := NormalizeStackKitLifecycleRequest(boundInit)
	if err != nil {
		return origResult, origCommandID, origErr
	}
	var settledResult *agentpb.StackKitResult
	var settledHash string
	var matched bool
	var fatalResult *agentpb.StackKitResult
	var fatalCommandID string
	var fatalErr error

	if len(refs) > 0 {
		settledResult, settledHash, matched, fatalResult, fatalCommandID, fatalErr = settleRefusedNodePolicies(
			ctx, sender, jobID+"-bound-settle", boundInit, release, admitTrust, refs, "",
		)
		if fatalErr != nil {
			return fatalResult, fatalCommandID, fatalErr
		}
		if !matched {
			// The message alone never authorizes a fallback candidate.
			return origResult, origCommandID, origErr
		}
	} else if boundInit.OwnerApproved && len(boundInit.AdvancedTrustBundle) > 0 {
		refusalRes := origResult
		if !isLegacySettlementOnlyRefusal(refusalRes) &&
			strings.Contains(strings.ToLower(origResult.GetStderr()), "existing intent is not cue-valid stackspec v2") {
			probeRes, probeCmdID, probeErr := dispatchTypedStackKitOperation(ctx, sender, jobID+"-bound-probe", boundInit, release, nil)
			if probeErr == nil {
				return dispatchTypedStackKitOperation(ctx, sender, jobID+"-bind-retry", request, release, nil)
			}
			if ctx.Err() != nil {
				return probeRes, probeCmdID, probeErr
			}
			if isLegacySettlementOnlyRefusal(probeRes) {
				refusalRes = probeRes
			}
		}
		if isLegacySettlementOnlyRefusal(refusalRes) {
			settledResult, settledHash, matched, fatalResult, fatalCommandID, fatalErr = settleLegacyNodeIntentFromTrustImport(
				ctx, sender, jobID+"-bound-settle", boundInit, release, admitTrust, refusalRes,
			)
			if fatalErr != nil {
				return fatalResult, fatalCommandID, fatalErr
			}
		}
	}
	if !matched && len(request.legacyBoundSettlementCandidates) > 0 {
		settledResult, settledHash, matched, fatalResult, fatalCommandID, fatalErr = settleLegacyTargetWithCandidates(
			ctx, sender, jobID+"-bound-settle", boundInit, release, request.legacyBoundSettlementCandidates,
		)
		if fatalErr != nil {
			return fatalResult, fatalCommandID, fatalErr
		}
	}
	if !matched {
		return origResult, origCommandID, origErr
	}
	upgrade := boundInit
	upgrade.ExpectedSpecHash = settledHash
	if saved, err := stackkitcommand.CommittedBaselineSpec(settledResult); err == nil && len(saved) > 0 {
		if kept, keepErr := withSignInKeyOf(saved, upgrade.CandidateSpecJSON); keepErr != nil {
			return settledResult, jobID + "-bound-after-" + StackKitLifecycleInit, fmt.Errorf("keep the home's sign-in key on bound spec after legacy settlement: %w", keepErr)
		} else {
			upgrade.CandidateSpecJSON = kept
		}
	}
	upResult, upCommandID, upErr := dispatchTypedStackKitOperation(ctx, sender, jobID+"-bound-after", upgrade, release, nil)
	if upErr != nil {
		return upResult, upCommandID, upErr
	}
	return dispatchTypedStackKitOperation(ctx, sender, jobID+"-bind-retry", request, release, nil)
}

func settleLegacyTargetWithCandidates(
	ctx context.Context,
	sender StackKitCommandSender,
	scopePrefix string,
	baseInit StackKitLifecycleRequest,
	release stackkitrelease.Release,
	candidates [][]byte,
) (settledResult *agentpb.StackKitResult, settledHash string, matched bool, fatalResult *agentpb.StackKitResult, fatalCommandID string, fatalErr error) {
	for index, candidate := range candidates {
		attempt := baseInit
		attempt.ExpectedSpecHash = ""
		if kept, err := withSignInKeyOf(baseInit.CandidateSpecJSON, candidate); err == nil {
			attempt.CandidateSpecJSON = kept
		} else {
			attempt.CandidateSpecJSON = candidate
		}
		res, cmdID, err := dispatchTypedStackKitOperation(ctx, sender, fmt.Sprintf("%s-%d", scopePrefix, index+1), attempt, release, nil)
		if err != nil {
			var failed *typedStackKitOperationError
			if isLegacySettlementOnlyRefusal(res) || (errors.As(err, &failed) && failed.CompareAndSwapConflict()) {
				continue
			}
			return nil, "", false, res, cmdID, err
		}
		hash := strings.TrimSpace(res.GetWorkspaceRevision())
		if !ValidRolloutRetryCurrentSpecHash(hash) {
			return nil, "", false, res, cmdID, &typedStackKitOperationError{
				Operation: StackKitLifecycleInit, CommandID: cmdID,
				Err: errors.New("legacy privileged route settlement returned no valid workspace revision"),
			}
		}
		return res, hash, true, nil, "", nil
	}
	return nil, "", false, nil, "", nil
}
