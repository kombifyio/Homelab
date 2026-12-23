package controlplane

// automaticUpdateResultProjection preserves the authority-owned receipt across
// generic job writers. Its arguments are fixed SQL expressions chosen by the
// caller, never request data. Only the claim settlement transaction may first
// write a verified automatic result; ordinary snapshots may still report holds.
func automaticUpdateResultProjection(jobType, payload, previous, proposed string) string {
	automatic := "(" + jobType + " = 'stackkit_lifecycle' AND " + payload + "->'automatic_policy_authorized' = 'true'::jsonb)"
	old := "COALESCE(" + previous + ", '{}'::jsonb)"
	next := "COALESCE(" + proposed + ", '{}'::jsonb)"
	receipt := "(" + old + "->'application_update_outcome')"
	confirmed := "(jsonb_typeof(" + receipt + ") = 'object' AND " + receipt + "->>'result' IN ('updated','rolled_back') AND jsonb_typeof(" + receipt + "->'verified_runtime') = 'object')"
	// Retain the previous outcome exactly, including its runtime proof. New
	// generic writes cannot introduce a verified runtime or assert success.
	incoming := "(" + next + "->'application_update_outcome')"
	// Only an ordinary, unverified object can come from the queue. Drop
	// malformed values without discarding unrelated fields in this snapshot.
	safe := "(CASE WHEN jsonb_typeof(" + incoming + ") = 'object' AND " +
		"COALESCE(" + incoming + "->>'result','') NOT IN ('updated','rolled_back') AND NOT (" + incoming + " ? 'verified_runtime')" +
		" THEN " + next + " ELSE " + next + " - 'application_update_outcome' END)"
	// The reservation owns the service identity used by the scoped job reader.
	// An unrelated late snapshot must never associate a receipt with another service.
	service := "CASE WHEN " + old + " ? 'service_action_receipt' THEN jsonb_build_object('service_action_receipt'," + old + "->'service_action_receipt') ELSE '{}'::jsonb END"
	verified := "CASE WHEN " + confirmed + " THEN jsonb_build_object('application_update_outcome', " + receipt + ") ELSE '{}'::jsonb END"
	return "(CASE WHEN " + automatic + " THEN (" + safe + " || " + service + " || " + verified + ") ELSE " + next + " END)"
}
