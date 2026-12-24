package routes

import (
	"path"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const serviceControlKey = "declared_control_service_key"
const serviceSupersededBy = "superseded_by_service_id"
const serviceControlID = "declared_control_service_id"
const serviceControlLocks = "declared_control_lock_service_ids"

// An application StackKits declares is reported twice when its container has
// another key than the application: once as its address and once as its
// container. The container's row speaks for both. It names the address row in
// serviceAddressID, and that row names it in servicePartOf: lists leave the
// address row out, and it stays readable and controllable under its own ID.
const serviceAddressID = "address_service_id"
const servicePartOf = "part_of_service_id"

// Runtime components keep their own identities. Their application is the
// verified StackKits control group, whose published capability set and key
// remain the only authority for commands against those components.
func projectDeclaredServiceControls(rows []controlplane.ServiceRuntime, servers map[string]*controlplane.ServerRuntime) []controlplane.ServiceRuntime {
	result := append([]controlplane.ServiceRuntime(nil), rows...)
	controls := map[string]int{}
	for i := range result {
		row := &result[i]
		if server := servers[row.ServerID]; server != nil {
			row.ServerID = server.ID
		}
		metadata := make(map[string]any, len(row.Metadata)+2)
		for key, value := range row.Metadata {
			metadata[key] = value
		}
		row.Metadata = metadata
		delete(row.Metadata, serviceControlKey)
		delete(row.Metadata, serviceSupersededBy)
		delete(row.Metadata, serviceControlID)
		delete(row.Metadata, serviceControlLocks)
		delete(row.Metadata, serviceAddressID)
		delete(row.Metadata, servicePartOf)
		if row.Source != serviceregistry.SourceStackKitsInventory || len(row.Capabilities) == 0 {
			continue
		}
		key := declaredControlIdentity(*row, row.ServiceKey)
		if _, exists := controls[key]; exists {
			controls[key] = -1
		} else {
			controls[key] = i
		}
	}
	groups := map[int][]int{}
	for i := range result {
		row := &result[i]
		application := stringFromAnyMap(row.Metadata, "application_key")
		identity := stringMapFromAny(row.Metadata["runtime_identity"])
		if row.Source != serviceregistry.SourceStackKitsInventory || len(row.Capabilities) != 0 || application == "" || application == "system" || identity["container_name"] == "" {
			continue
		}
		controlIndex, found := controls[declaredControlIdentity(*row, application)]
		if !found || controlIndex < 0 {
			continue
		}
		control := result[controlIndex]
		if metadataInt64(row.Metadata, "inventory_revision") <= 0 || metadataInt64(row.Metadata, "inventory_revision") != metadataInt64(control.Metadata, "inventory_revision") {
			continue
		}
		row.Metadata[serviceControlKey] = control.ServiceKey
		row.Metadata[serviceControlID] = control.ID
		if len(row.Capabilities) == 0 {
			row.Capabilities = append([]string(nil), control.Capabilities...)
		}
		groups[controlIndex] = append(groups[controlIndex], i)
	}
	for controlIndex, components := range groups {
		group := append([]int{controlIndex}, components...)
		lockedIDs := []string{}
		for _, i := range group {
			if result[i].MutationLock.Locked() {
				lockedIDs = append(lockedIDs, result[i].ID)
			}
		}
		if len(lockedIDs) == 0 {
			continue
		}
		sort.Strings(lockedIDs)
		for _, i := range group {
			result[i].Metadata[serviceControlLocks] = lockedIDs
			capabilities := []string{}
			for _, action := range result[i].Capabilities {
				if action == "logs" {
					capabilities = append(capabilities, action)
				}
			}
			result[i].Capabilities = capabilities
		}
	}
	for controlIndex, components := range groups {
		joinApplicationAddress(result, controlIndex, components)
	}
	for i := range result {
		row := &result[i]
		if row.Source != serviceregistry.SourceObserved || stringFromAnyMap(row.Access, "reason_code") != "discovery_service_absent" {
			continue
		}
		counterpart := ""
		for j := range result {
			candidate := result[j]
			if candidate.Source != serviceregistry.SourceStackKitsInventory || candidate.TenantID != row.TenantID || candidate.StackID != row.StackID || candidate.ServerID != row.ServerID {
				continue
			}
			if !sameMeasuredRuntime(*row, candidate) {
				continue
			}
			if counterpart != "" {
				counterpart = ""
				break
			}
			counterpart = candidate.ID
		}
		if counterpart != "" {
			row.Metadata[serviceSupersededBy] = counterpart
			row.Capabilities = []string{}
		}
	}
	return result
}

// joinApplicationAddress gives the container that is the application its
// address. StackKits names exactly that container like the application itself
// (architectureV2RuntimeDisplayName) and every other one after its part, as the
// Guard already joins the two when they share a key. The container's own
// measurement wins; an address that does not answer still says so.
func joinApplicationAddress(rows []controlplane.ServiceRuntime, controlIndex int, components []int) {
	address := &rows[controlIndex]
	var container *controlplane.ServiceRuntime
	for _, i := range components {
		if address.Name == "" || rows[i].Name != address.Name {
			continue
		}
		if container != nil {
			return
		}
		container = &rows[i]
	}
	if container == nil {
		return
	}
	container.Metadata[serviceAddressID], address.Metadata[servicePartOf] = address.ID, container.ID
	container.Access, container.DesiredState = address.Access, address.DesiredState
	for _, key := range []string{"port", "evidence_ref"} {
		if value, ok := address.Metadata[key]; ok {
			container.Metadata[key] = value
		}
	}
	failing := address.HealthState == string(serviceregistry.HealthUnhealthy)
	if container.ObservedState == string(serviceregistry.ObservedRunning) &&
		(container.HealthState == string(serviceregistry.HealthUnknown) || (failing && container.HealthState == string(serviceregistry.HealthHealthy))) {
		container.HealthState, container.Metadata["health"] = address.HealthState, address.Metadata["health"]
	}
}

// joinInventoryApplications is the part of rows an inventory read lists: each
// application once, with its address and its measured state. all are the
// services of the read's scope, because the two rows of one application may
// stand on different pages.
func joinInventoryApplications(rows, all []controlplane.ServiceRuntime) []controlplane.ServiceRuntime {
	joined := map[string]controlplane.ServiceRuntime{}
	for _, row := range projectDeclaredServiceControls(all, nil) {
		if stringFromAnyMap(row.Metadata, serviceAddressID) != "" || stringFromAnyMap(row.Metadata, servicePartOf) != "" {
			joined[row.ID] = row
		}
	}
	result := make([]controlplane.ServiceRuntime, 0, len(rows))
	for _, row := range rows {
		if projected, ok := joined[row.ID]; ok {
			row = projected
		}
		if stringFromAnyMap(row.Metadata, servicePartOf) == "" {
			result = append(result, row)
		}
	}
	return result
}

// serviceLeftOutOfLists reports a row another row speaks for.
func serviceLeftOutOfLists(row controlplane.ServiceRuntime) bool {
	return stringFromAnyMap(row.Metadata, serviceSupersededBy) != "" || stringFromAnyMap(row.Metadata, servicePartOf) != ""
}

func declaredControlIdentity(row controlplane.ServiceRuntime, key string) string {
	return row.TenantID + "\x00" + row.StackID + "\x00" + row.ServerID + "\x00" + key
}

func sameMeasuredRuntime(history, current controlplane.ServiceRuntime) bool {
	oldIdentity := stringMapFromAny(history.Metadata["runtime_identity"])
	identity := stringMapFromAny(current.Metadata["runtime_identity"])
	if identity["container_name"] == "" || strings.TrimPrefix(history.Name, "/") != identity["container_name"] || current.ObservedAt == nil || metadataInt64(current.Metadata, "inventory_revision") <= 0 || metadataInt64(current.Metadata, "inventory_revision") != metadataInt64(history.Metadata, "inventory_revision") {
		return false
	}
	if identity["kind"] != "docker_compose_service" || oldIdentity["kind"] != identity["kind"] || identity["project"] == "" || oldIdentity["project"] != identity["project"] || identity["service"] == "" || oldIdentity["service"] != identity["service"] {
		return false
	}
	oldFile, file := path.Clean(strings.ReplaceAll(oldIdentity["file"], "\\", "/")), path.Clean(strings.ReplaceAll(identity["file"], "\\", "/"))
	return file != "." && oldFile != "." && (oldFile == file || strings.HasSuffix(oldFile, "/"+file))
}

func serviceActionControlKey(service *controlplane.ServiceRuntime) string {
	return firstNonEmptyString(stringFromAnyMap(service.Metadata, serviceControlKey), service.ServiceKey)
}

func serviceGroupLockSources(service controlplane.ServiceRuntime) []string {
	ids, _ := service.Metadata[serviceControlLocks].([]string)
	return ids
}
