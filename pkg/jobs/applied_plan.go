package jobs

// AppliedPlanHashResultField names, in a stack's runtime summary and in the
// result that proved it, the plan the home's server reported as applied. A
// governed action names this plan and the server compares it before it acts.
// It is not RuntimeListenerPlanHashResultField: that one is the plan Homelab
// compiled itself to reserve the host ports, and its hash is another one.
const AppliedPlanHashResultField = "node_applied_plan_hash"

// AppliedPlanHash is the resolved plan a successful StackKits operation proved
// as the one applied on the node: from its Apply, from the Verify that read the
// applied state, or from the verified target of an update or a change set. An
// empty hash means the result proves none.
func AppliedPlanHash(result map[string]interface{}) string {
	candidates := []string{}
	for _, evidence := range []map[string]interface{}{
		result, mapFromInterface(result["verification"]), mapFromInterface(result[advancedChangeSetVerificationField]),
	} {
		candidates = append(candidates, stringFromInterface(sanitizedStackKitApplySummary(evidence)["planHash"]))
	}
	// A Modern rollout that resumes after Home's Apply runs only the Cloud's,
	// under the same plan.
	cloud := mapFromInterface(mapFromInterface(result[metadataKeyStackKitOutputs])[ModernCloudApplyOutputField])
	candidates = append(candidates, stringFromInterface(cloud["planHash"]))
	if target := mapFromInterface(findUpgradeTransaction(result["command_result"], 0)["target"]); boolFromInterface(target["verified"]) {
		candidates = append(candidates, stringFromInterface(target["planHash"]))
	}
	for _, hash := range candidates {
		if resolvedPlanHashPattern.MatchString(hash) {
			return hash
		}
	}
	return ""
}

// ObservedApply is the Apply a completed typed operation read back from the
// running node: the state after a change set, or what an online Verify proved.
// Its workloads include the apps that were added after the rollout. Nil means
// the result reports none. It reads the result alone, because the job history
// of a stack carries no request.
func ObservedApply(result map[string]interface{}) map[string]interface{} {
	if !boolFromInterface(result["success"]) {
		return nil
	}
	evidence := mapFromInterface(result[advancedChangeSetVerificationField])
	if len(evidence) == 0 && stringFromInterface(result["operation"]) == StackKitLifecycleVerify && !appliedStateVerifyOffline(result) {
		evidence = result
	}
	apply := sanitizedStackKitApplySummary(evidence)
	if workloads, listed := apply["appliedWorkloads"].([]interface{}); !listed || len(workloads) == 0 {
		return nil
	}
	return apply
}

// ProvesHomeRuns reports a lifecycle operation that ends only when StackKits
// checked the whole home on the running node. Its success is stronger than an
// earlier failure of the same home.
func ProvesHomeRuns(payload map[string]interface{}) bool {
	if boolFromInterface(payload["dry_run"]) || boolFromInterface(payload["offline"]) {
		return false
	}
	switch stringFromInterface(payload["operation"]) {
	case StackKitLifecycleApply, StackKitLifecycleVerify, StackKitLifecycleUpgrade,
		StackKitLifecycleDriftReconcile, StackKitLifecycleAdvancedChangeSet:
		return true
	default:
		return false
	}
}
