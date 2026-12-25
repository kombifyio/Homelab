package jobs

// Field names that lifecycle job payloads, results and receipts share. The
// writer and the reader of a stored document use the same name, so a renamed
// field cannot leave one of them behind.
const (
	schemaVersionField      = monitoringSchemaField
	kitDeploymentIDField    = monitoringDeploymentField
	agentIDField            = monitoringAgentField
	jobIDField              = monitoringJobField
	operationField          = advancedOperationField
	reasonCodeField         = advancedReasonCodeField
	ownerIDField            = "owner_id"
	ownerRefField           = "owner_ref"
	nodeIDField             = "node_id"
	nodeRefField            = "node_ref"
	specPathField           = "spec_path"
	workloadRefField        = "workload_ref"
	restoreResultIDField    = "restore_result_id"
	requestDigestField      = "request_digest"
	successField            = "success"
	outcomeField            = "outcome"
	resultField             = "result"
	verifiedAtField         = "verified_at"
	releaseField            = "release"
	versionField            = "version"
	archiveSHA256Field      = "archive_sha256"
	releaseIndexSHA256Field = "release_index_sha256"
)

const (
	lifecycleResultSchema = monitoringLifecycleResultSchema
	paperworkUseCase      = "paperwork"
)
