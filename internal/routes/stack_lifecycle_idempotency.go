package routes

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kombifyio/homelab/internal/providercatalog"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	jobruntime "github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const (
	managedRuntimeIdempotencyHeader          = "Idempotency-Key"
	managedRuntimeIdempotencyScope           = "homelab/add-managed-runtime/v2"
	managedRuntimeIdempotencyIdentityVersion = "homelab/add-managed-runtime-identity/v2"
	managedRuntimeClientIntentVersion        = "homelab/add-managed-runtime-client-intent/v2"
	managedRuntimeEffectiveIntentVersion     = "homelab/add-managed-runtime-effective-intent/v2"
	managedRuntimeEffectiveReceiptVersion    = "homelab/add-managed-runtime-effective-receipt/v2"
	managedRuntimeCompletionSealKeyVersion   = "homelab/add-managed-runtime-completion-seal-key/v2"
	managedRuntimeCompletionReceiptVersion   = "homelab/add-managed-runtime-completion-receipt/v2"
	managedRuntimeCapacityDenialVersion      = "homelab/add-managed-runtime-capacity-denial/v1"
	managedRuntimeOperationName              = "add-managed-runtime"
)

var (
	errManagedRuntimeIdempotencyKeyInvalid = errors.New("managed runtime idempotency key is invalid")
	errManagedRuntimeIdempotencyConflict   = errors.New("managed runtime idempotency conflict")
	errManagedRuntimeReplayCorrupt         = errors.New("managed runtime replay state is incomplete")
)

// managedRuntimeClientIntent contains only normalized caller-selected fields.
// In particular, empty fields remain empty: mutable stack defaults must never
// be re-read to decide whether a previously persisted request is a replay.
type managedRuntimeClientIntent struct {
	ProviderPackage   string   `json:"provider_package,omitempty"`
	Version           string   `json:"version"`
	RuntimeSlotKey    string   `json:"runtime_slot_key"`
	ProviderID        string   `json:"provider_id"`
	ProviderRegion    string   `json:"provider_region,omitempty"`
	NodeRole          string   `json:"node_role"`
	RuntimeOfferingID string   `json:"runtime_offering_id,omitempty"`
	StackKit          string   `json:"stackkit,omitempty"`
	Services          []string `json:"services"`
}

// managedRuntimeEffectiveIntent is the secret-free, immutable snapshot sent
// to the native manager. Replays use this snapshot rather than current stack
// defaults, which may legitimately have changed after the first request.
type managedRuntimeEffectiveIntent struct {
	ProviderPackage       string   `json:"provider_package,omitempty"`
	Version               string   `json:"version"`
	TenantID              string   `json:"tenant_id"`
	OwnerSubjectID        string   `json:"owner_subject_id"`
	StackID               string   `json:"stack_id"`
	StackName             string   `json:"stack_name"`
	RuntimeSlotKey        string   `json:"runtime_slot_key"`
	RuntimeSlotGeneration uint64   `json:"runtime_slot_generation"`
	ProviderID            string   `json:"provider_id"`
	ProviderRegion        string   `json:"provider_region,omitempty"`
	NodeRole              string   `json:"node_role"`
	RuntimeOfferingID     string   `json:"runtime_offering_id"`
	StackKit              string   `json:"stackkit"`
	Services              []string `json:"services"`
}

type managedRuntimeIdempotency struct {
	JobID             string
	IdentityDigest    string
	ClientDigest      string
	completionSealKey [sha256.Size]byte
}

type managedRuntimeCapacityDenial struct {
	Version     string `json:"version"`
	ReasonCode  string `json:"reason_code"`
	ProviderID  string `json:"provider_id"`
	Limit       int    `json:"limit"`
	Held        int    `json:"held"`
	ReceiptHMAC string `json:"receipt_hmac_sha256"`
}

func readManagedRuntimeIdempotencyKey(request *http.Request) (string, error) {
	if request == nil {
		return "", errManagedRuntimeIdempotencyKeyInvalid
	}
	values := request.Header.Values(managedRuntimeIdempotencyHeader)
	if len(values) != 1 {
		return "", errManagedRuntimeIdempotencyKeyInvalid
	}
	return validateManagedRuntimeIdempotencyKey(values[0])
}

func validateManagedRuntimeIdempotencyKey(value string) (string, error) {
	// A comma can be introduced when an intermediary combines duplicate
	// headers. Rejecting it keeps "exactly one value" true end to end.
	if value == "" || len(value) > 256 || strings.TrimSpace(value) != value ||
		strings.Contains(value, ",") || !utf8.ValidString(value) {
		return "", errManagedRuntimeIdempotencyKeyInvalid
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return "", errManagedRuntimeIdempotencyKeyInvalid
		}
	}
	return value, nil
}

func newManagedRuntimeIdempotency(
	tenantID, stackID, key string,
	request managedRuntimeServerRequest,
	generationValues ...uint64,
) (managedRuntimeIdempotency, error) {
	// The header remains mandatory as a transport retry correlation, but the
	// durable job identity is the product slot. Losing a browser key after a
	// 202 therefore cannot create a second server for the same slot.
	_ = key
	runtimeSlotKey := strings.ToLower(strings.TrimSpace(request.RuntimeSlotKey))
	if runtimeSlotKey == "" {
		runtimeSlotKey = jobruntime.PrimaryManagedRuntimeSlotKey
	}
	generation := uint64(1)
	if len(generationValues) > 0 {
		generation = generationValues[0]
	}
	if generation == 0 {
		return managedRuntimeIdempotency{}, fmt.Errorf("managed runtime slot generation is required")
	}
	generationKey := fmt.Sprintf("%d", generation)
	canonical := managedRuntimeClientIntent{
		ProviderPackage:   request.recreateProviderPackage,
		Version:           managedRuntimeClientIntentVersion,
		RuntimeSlotKey:    runtimeSlotKey,
		ProviderID:        request.ProviderID,
		ProviderRegion:    canonicalManagedRuntimeRequestRegion(request),
		NodeRole:          managedRuntimeNodeRole(request.NodeRole),
		RuntimeOfferingID: strings.TrimSpace(request.RuntimeOfferingID),
		StackKit:          canonicalOptionalManagedRuntimeStackKit(request.StackKit),
		Services:          sortedManagedRuntimeServices(request.Services),
	}
	clientDigest, err := managedRuntimeJSONDigest(managedRuntimeClientIntentVersion, canonical)
	if err != nil {
		return managedRuntimeIdempotency{}, err
	}
	identity := managedRuntimeLengthEncodedDigest(
		managedRuntimeIdempotencyIdentityVersion,
		strings.TrimSpace(tenantID),
		strings.TrimSpace(stackID),
		managedRuntimeOperationName,
		canonical.RuntimeSlotKey,
		generationKey,
	)
	completionSealKey := managedRuntimeLengthEncodedDigest(
		managedRuntimeCompletionSealKeyVersion,
		strings.TrimSpace(tenantID),
		strings.TrimSpace(stackID),
		managedRuntimeOperationName,
		canonical.RuntimeSlotKey,
		generationKey,
	)
	return managedRuntimeIdempotency{
		JobID:             "add-server-" + hex.EncodeToString(identity[:16]),
		IdentityDigest:    "sha256:" + hex.EncodeToString(identity[:]),
		ClientDigest:      clientDigest,
		completionSealKey: completionSealKey,
	}, nil
}

func newManagedRuntimeEffectiveIntent(tenantID, ownerID string, stack managedRuntimeStackRef, request managedRuntimeServerRequest) managedRuntimeEffectiveIntent {
	providerRegion := managedRuntimeProviderRegion(request.ProviderID, request, stack)
	offeringID := firstNonEmptyString(
		request.RuntimeOfferingID,
		stack.field("runtime_offering_id"),
		string(monthlyruntime.DefaultOfferingID()),
	)
	runtimeSlotKey := strings.ToLower(strings.TrimSpace(request.RuntimeSlotKey))
	if runtimeSlotKey == "" {
		runtimeSlotKey = jobruntime.PrimaryManagedRuntimeSlotKey
	}
	return managedRuntimeEffectiveIntent{
		ProviderPackage:       request.recreateProviderPackage,
		Version:               managedRuntimeEffectiveIntentVersion,
		TenantID:              strings.TrimSpace(tenantID),
		OwnerSubjectID:        strings.TrimSpace(ownerID),
		StackID:               strings.TrimSpace(stack.ID),
		StackName:             firstNonEmptyString(stack.Name, stack.ID),
		RuntimeSlotKey:        runtimeSlotKey,
		RuntimeSlotGeneration: 1,
		ProviderID:            request.ProviderID,
		ProviderRegion:        providerRegion,
		NodeRole:              managedRuntimeNodeRole(request.NodeRole),
		RuntimeOfferingID:     offeringID,
		StackKit: normalizeLifecycleStackKit(
			firstNonEmptyString(request.StackKit, stack.field("stackkit_catalog_ref"), registryCloudKit),
			registryCloudKit,
		),
		Services: sortedManagedRuntimeServices(request.Services),
	}
}

func managedRuntimeEffectiveIntentDigest(intent managedRuntimeEffectiveIntent) (string, error) {
	return managedRuntimeJSONDigest(managedRuntimeEffectiveIntentVersion, intent)
}

func writeManagedRuntimeIdempotencyError(e *httpx.Event, stackID, jobID string, err error) error {
	details := map[string]any{
		"stack_id":                        stackID,
		managedRuntimeDetailsRetryableKey: false,
	}
	if jobID != "" {
		details[managedRuntimeDetailsJobIDKey] = jobID
	}
	if errors.Is(err, errManagedRuntimeIdempotencyConflict) {
		details[managedRuntimeDetailsReasonCodeKey] = "idempotency_conflict"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Idempotency-Key was already used for a different Add-Server request", details)
	}
	details[managedRuntimeDetailsReasonCodeKey] = "idempotency_state_invalid"
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		"Managed runtime replay state is incomplete and requires reconciliation", details)
}

// ionosDatacenter is the region under the name only IONOS servers carry.
func (i managedRuntimeEffectiveIntent) ionosDatacenter() string {
	if i.ProviderID != providercatalog.ProviderIONOS {
		return ""
	}
	return i.ProviderRegion
}

// canonicalManagedRuntimeRequestRegion is empty for the default location of a
// provider other than IONOS, as in every request before the location choice.
func canonicalManagedRuntimeRequestRegion(request managedRuntimeServerRequest) string {
	if request.ProviderID != providercatalog.ProviderIONOS {
		// normalizeManagedRuntimeServerRequest refused every region that is not valid.
		region, _ := monthlyruntime.CanonicalOrderRegion(request.ProviderID, request.ProviderRegion)
		return region
	}
	return strings.TrimSpace(firstNonEmptyString(request.IONOSDatacenter, request.ProviderRegion))
}

func canonicalOptionalManagedRuntimeStackKit(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return normalizeLifecycleStackKit(value, registryCloudKit)
}

func sortedManagedRuntimeServices(values []string) []string {
	services := normalizedServiceKeys(values)
	sort.Strings(services)
	if services == nil {
		return []string{}
	}
	return services
}

func managedRuntimeStructMap(value any) (map[string]any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err = json.Unmarshal(encoded, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func managedRuntimeJSONDigest(domain string, value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode managed runtime idempotency intent: %w", err)
	}
	digest := managedRuntimeLengthEncodedDigest(domain, string(encoded))
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func managedRuntimeLengthEncodedDigest(domain string, fields ...string) [sha256.Size]byte {
	hash := sha256.New()
	writeManagedRuntimeDigestField(hash, domain)
	for _, field := range fields {
		writeManagedRuntimeDigestField(hash, field)
	}
	var result [sha256.Size]byte
	copy(result[:], hash.Sum(nil))
	return result
}

func managedRuntimeHMACDigest(key []byte, domain string, fields ...string) string {
	mac := hmac.New(sha256.New, key)
	writeManagedRuntimeDigestField(mac, domain)
	for _, field := range fields {
		writeManagedRuntimeDigestField(mac, field)
	}
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
}

func managedRuntimeHMACEqual(left, right string) bool {
	const prefix = "hmac-sha256:"
	if !strings.HasPrefix(left, prefix) || !strings.HasPrefix(right, prefix) {
		return false
	}
	leftBytes, leftErr := hex.DecodeString(strings.TrimPrefix(left, prefix))
	rightBytes, rightErr := hex.DecodeString(strings.TrimPrefix(right, prefix))
	return leftErr == nil && rightErr == nil && len(leftBytes) == sha256.Size && len(rightBytes) == sha256.Size &&
		hmac.Equal(leftBytes, rightBytes)
}

type managedRuntimeDigestWriter interface {
	Write([]byte) (int, error)
}

func writeManagedRuntimeDigestField(writer managedRuntimeDigestWriter, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = writer.Write(length[:])
	_, _ = writer.Write([]byte(value))
}
