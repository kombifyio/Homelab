package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"google.golang.org/protobuf/proto"
	"reflect"
	"regexp"
	"unicode/utf8"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const HomeGraphAdoptionOperationName = "application.home-graph.adopt"
const HomeGraphAdoptionRequestSchema = "stackkit.home-graph-adoption-request/v2"
const HomeGraphAdoptionResultSchema = "stackkit.home-graph-adoption-result/v1"

var adoptionDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func validGraphReceipt(installation, receipt string) bool {
	return validGraphInstallation(installation) &&
		(receipt == "" || (installation != UnboundHomeGraph && adoptionDigest.MatchString(receipt)))
}

type HomeGraphAdoptionDecision struct {
	ConflictID string `json:"conflictId"`
	Side       string `json:"side"`
	// HAID names the exact counterpart of an ambiguous object.
	HAID string `json:"haId,omitempty"`
}

type HomeGraphAdoptionRequest struct {
	AdoptionDigest string                      `json:"adoptionDigest,omitempty"`
	Installation   string                      `json:"installation"`
	SchemaVersion  string                      `json:"schemaVersion"`
	Mode           string                      `json:"mode"`
	Graph          json.RawMessage             `json:"graph"`
	PlanDigest     string                      `json:"planDigest,omitempty"`
	DecideAll      string                      `json:"decideAll,omitempty"`
	Decisions      []HomeGraphAdoptionDecision `json:"decisions,omitempty"`
}

func DecodeHomeGraphAdoptionRequest(raw []byte) (HomeGraphAdoptionRequest, HomeGraphHeader, error) {
	var r HomeGraphAdoptionRequest
	var h HomeGraphHeader
	if len(raw) == 0 || len(raw) > MaxHomeGraphSyncBytes || decodeConnectorJSON(raw, &r) != nil || r.SchemaVersion != HomeGraphAdoptionRequestSchema || !validGraphReceipt(r.Installation, r.AdoptionDigest) {
		return r, h, fmt.Errorf("invalid adoption request")
	}
	h, err := DecodeHomeGraphDocument(r.Graph)
	if err != nil {
		return r, h, err
	}
	switch r.Mode {
	case "inventory", "network":
		if r.PlanDigest != "" || r.DecideAll != "" || len(r.Decisions) != 0 {
			return r, h, fmt.Errorf("inventory carries no decisions")
		}
	case "apply":
		if !adoptionDigest.MatchString(r.PlanDigest) || (r.DecideAll != "" && r.DecideAll != "kombify" && r.DecideAll != "home_assistant") || len(r.Decisions) > 4096 {
			return r, h, fmt.Errorf("invalid adoption decisions")
		}
		seen := map[string]bool{}
		for _, d := range r.Decisions {
			if d.ConflictID == "" || len(d.ConflictID) > 512 || seen[d.ConflictID] || (d.Side != "kombify" && d.Side != "home_assistant") || (d.HAID != "" && (d.Side != "home_assistant" || len(d.HAID) > 255)) {
				return r, h, fmt.Errorf("invalid adoption decision")
			}
			seen[d.ConflictID] = true
		}
	default:
		return r, h, fmt.Errorf("invalid adoption mode")
	}
	return r, h, nil
}

func IsHomeGraphAdoptionOperation(op agentpb.StackKitOperation) bool {
	return op == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_ADOPT
}

func validateHomeGraphAdoptionCommand(c *agentpb.StackKitCommand) error {
	if _, _, err := DecodeHomeGraphAdoptionRequest(c.HomeGraphAdoptionRequest); err != nil {
		return err
	}
	// Reuse the connector/workspace guard with a validated sync envelope. The
	// adoption document has its own closed decoder above and its own wire field.
	r, _, _ := DecodeHomeGraphAdoptionRequest(c.HomeGraphAdoptionRequest)
	clone := proto.Clone(c).(*agentpb.StackKitCommand)
	clone.HomeGraphSyncRequest, _ = EncodeHomeGraphSyncRequest(r.Graph, nil, false, nil, r.Installation, r.AdoptionDigest)
	if c.OwnerApproved || len(c.HomeGraphSyncRequest) != 0 {
		return fmt.Errorf("adoption carries only its confirmed plan")
	}
	return validateHomeGraphSyncCommand(clone)
}

// BeforeFirstProjection permits an owner to inspect a first installation
// without writing a graph or scheduling a sync. The node rechecks the full
// preview on apply. Once Homelab has a projection, both steps must compare
// it again, including when a projection appeared while the job was queued.
func (r HomeGraphAdoptionRequest) BeforeFirstProjection(h HomeGraphHeader) bool {
	if r.Installation != UnboundHomeGraph || r.AdoptionDigest != "" {
		return false
	}
	switch r.Mode {
	case "inventory":
		return true
	case "apply":
		return adoptionDigest.MatchString(r.PlanDigest)
	case "network":
		return h.Revision == 0 && h.LeadingSystem == "kombify" && len(h.Floors)+len(h.Rooms)+len(h.Devices)+len(h.Assignments) == 0
	}
	return false
}

type HomeNetworkDevice struct {
	HAID   string `json:"haId"`
	Name   string `json:"name"`
	Class  string `json:"class"`
	RoomID string `json:"roomId,omitempty"`
}

var homeNetworkDeviceID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type HomeGraphAdoptionResult struct {
	NetworkDevices    []HomeNetworkDevice `json:"networkDevices,omitempty"`
	SchemaVersion     string              `json:"schemaVersion"`
	Mode              string              `json:"mode"`
	Status            string              `json:"status"`
	Revision          int64               `json:"revision"`
	LeadingSystem     string              `json:"leadingSystem"`
	FirstRun          bool                `json:"firstRun"`
	PlanDigest        string              `json:"planDigest"`
	Matched           []json.RawMessage   `json:"matched"`
	OnlyKombify       []json.RawMessage   `json:"onlyKombify"`
	OnlyHomeAssistant []json.RawMessage   `json:"onlyHomeAssistant"`
	Conflicts         []json.RawMessage   `json:"conflicts"`
	Truncated         bool                `json:"truncated"`
	Graph             json.RawMessage     `json:"graph"`
	Operations        int                 `json:"operations"`
	Links             HomeGraphLinks      `json:"links"`
	Drift             []HomeGraphDrift    `json:"drift"`
	Backup            json.RawMessage     `json:"backup"`
	Inventory         HomeGraphInventory  `json:"inventory"`
	SyncedAt          string              `json:"syncedAt"`
}

func ParseHomeGraphAdoptionResult(c *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HomeGraphAdoptionResult, error) {
	var out HomeGraphAdoptionResult
	if c == nil || result == nil || !result.Success || !IsHomeGraphAdoptionOperation(c.Operation) {
		return out, fmt.Errorf("invalid adoption result")
	}
	req, h, err := DecodeHomeGraphAdoptionRequest(c.HomeGraphAdoptionRequest)
	if err != nil {
		return out, err
	}
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if len(result.CommandResultJson) > 2<<20 || json.Unmarshal(result.CommandResultJson, &envelope) != nil || envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(c.Operation) || envelope.Status != "success" || decodeConnectorJSON(envelope.Data, &out) != nil {
		return out, fmt.Errorf("invalid adoption result envelope")
	}
	if out.SchemaVersion != HomeGraphAdoptionResultSchema || out.Mode != req.Mode || out.Revision != h.Revision || out.LeadingSystem != h.LeadingSystem || !adoptionDigest.MatchString(out.PlanDigest) || len(out.Conflicts) > 1024 || len(out.Matched) > 1024 || len(out.OnlyKombify) > 1024 || len(out.OnlyHomeAssistant) > 1024 || out.Operations < 0 {
		return out, fmt.Errorf("adoption result answers a different request")
	}
	if !out.Inventory.validInstallation() || (out.Mode == "apply" && out.Inventory.Installation == "") {
		return out, fmt.Errorf("adoption result installation is not closed")
	}
	if len(out.NetworkDevices) > 256 || (req.Mode != "network" && len(out.NetworkDevices) > 0) {
		return out, fmt.Errorf("unexpected network inventory")
	}
	if req.Mode == "network" {
		if GraphInstallation(string(out.Inventory.Installation)) != req.Installation {
			return out, fmt.Errorf("network lookup answered for a different installation")
		}
		if string(out.Backup) != "null" || len(out.Matched)+len(out.OnlyHomeAssistant)+len(out.OnlyKombify)+len(out.Conflicts)+len(out.Drift)+len(out.Links.Devices)+len(out.Links.Areas)+len(out.Links.Floors)+len(out.Inventory.Areas)+len(out.Inventory.Floors) != 0 || out.Inventory.UnmappedDevices != 0 {
			return out, fmt.Errorf("network inventory contains adoption data")
		}
		seen := map[string]bool{}
		for _, d := range out.NetworkDevices {
			if seen[d.HAID] || !homeNetworkDeviceID.MatchString(d.HAID) || d.Name == "" || utf8.RuneCountInString(d.Name) > 80 || !homeGraphText(d.Name, 320) || (d.RoomID != "" && !homeGraphRoomID.MatchString(d.RoomID)) || (d.Class != "sensor" && d.Class != "speaker" && d.Class != "actuator") {
				return out, fmt.Errorf("invalid network inventory entry")
			}
			seen[d.HAID] = true
		}
	}
	if req.Mode == "inventory" || req.Mode == "network" {
		if out.Status != "planned" || out.Operations != 0 || (len(out.Graph) != 0 && string(out.Graph) != "null") {
			return out, fmt.Errorf("inventory must be observation only")
		}
	} else {
		merged, err := DecodeHomeGraphDocument(out.Graph)
		if err != nil || out.Truncated || merged.SpaceID != h.SpaceID || merged.Revision != h.Revision || merged.LeadingSystem != h.LeadingSystem || out.PlanDigest != req.PlanDigest || len(out.Backup) == 0 || string(out.Backup) == "null" || (h.LeadingSystem == "kombify" && out.Status != "applied") || (h.LeadingSystem == "home_assistant" && out.Status != "mirrored") {
			return out, fmt.Errorf("adoption apply result is incomplete")
		}
	}
	return out, nil
}

// The proposed leader may differ from the stored graph. Inventory and
// confirmation must use the same proposed leader, bound in the plan digest.
// Every other graph value must still be current.
func SameHomeGraphContent(a, b json.RawMessage) bool {
	var left, right map[string]json.RawMessage
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	delete(left, "leading_system")
	delete(right, "leading_system")
	l, _ := json.Marshal(left)
	r, _ := json.Marshal(right)
	var lv, rv any
	_ = json.Unmarshal(l, &lv)
	_ = json.Unmarshal(r, &rv)
	return reflect.DeepEqual(lv, rv)
}

func HomeGraphAdoptionRefusal(result *agentpb.StackKitResult) string {
	if result == nil {
		return ""
	}
	var e struct {
		Data struct {
			SchemaVersion string `json:"schemaVersion"`
			ReasonCode    string `json:"reasonCode"`
		} `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &e) != nil || e.Data.SchemaVersion != "stackkit.actionable-error/v1" {
		return ""
	}
	switch e.Data.ReasonCode {
	case "home_graph_connector_unavailable", "home_graph_request_invalid", "home_graph_apply_failed", "home_graph_adoption_stale", "home_graph_backup_failed", "home_graph_backup_pending", "home_graph_adoption_pending", "home_graph_installation_unproven", "home_graph_installation_changed":
		return e.Data.ReasonCode
	}
	return ""
}
