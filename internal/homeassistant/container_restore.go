package homeassistant

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
)

// RestoreRefusal names every reason a restore did not start or is not proven.
// Reasons are codes and names, never values from the copy.
type RestoreRefusal struct{ Reasons []string }

func (r *RestoreRefusal) Error() string {
	return "home Assistant Container restore refused: " + strings.Join(r.Reasons, ", ")
}
func refuse(reasons ...string) error { return &RestoreRefusal{Reasons: reasons} }

// RestoreProof is what the restored target itself showed. It covers the native
// state of one exact copy and is no permission to move.
type RestoreProof struct {
	TargetType       string         `json:"target_type"`
	TargetBindingRef string         `json:"target_binding_ref"`
	CoreVersion      string         `json:"core_version"`
	ArchiveSHA256    string         `json:"archive_sha256"`
	Compared         registryCounts `json:"compared"`
	Integrations     int            `json:"integrations"`
	Automations      int            `json:"automations"`
	// StatesMissing counts entities the source showed and the isolated target
	// does not. Devices and services are out of its reach, so this is expected.
	StatesMissing int `json:"states_missing"`
	// NotExercised are the parts outside the copy. Isolation keeps them away.
	NotExercised []RecoveryPart `json:"not_exercised"`
	// CopyState and TargetState compare the copy and the target with the source's
	// state right before the backup. RestoreProven needs both to be current.
	CopyState      *StateEvidence `json:"copy_state,omitempty"`
	TargetState    *StateEvidence `json:"target_state,omitempty"`
	RestoreProven  bool           `json:"restore_proven"`
	MoveAuthorized bool           `json:"move_authorized"`
	ComparedAt     time.Time      `json:"compared_at"`
}

// containerRestore is the retained intent of one restore operation.
type containerRestore struct {
	BackupOperationID string `json:"backup_operation_id"`
	// BackupApproval is the approval this restore began under, empty under the
	// grant of the owner file. An unfinished restore stays with it.
	BackupApproval    string         `json:"backup_approval"`
	TargetBindingRef  string         `json:"target_binding_ref"`
	TargetContainerID string         `json:"target_container_id"`
	ArchiveSHA256     string         `json:"archive_sha256"`
	Access            httpAccess     `json:"access"`
	NotExercised      []RecoveryPart `json:"not_exercised"`
	Complete          bool           `json:"complete"`
	Proof             *RestoreProof  `json:"restore,omitempty"`
}

func (r containerRestore) receipt() (map[string]any, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// RestoreContainer puts a retained copy of an existing Container onto the one
// granted lab Container and compares the result with the copy. The caller
// repeats the operation while pending; Core receives the restore once. The
// source is only read.
func (b *InstanceBinding) RestoreContainer(ctx context.Context, operationID, backupOperationID, targetBindingRef string) (map[string]any, error) {
	if b == nil || b.Recovery == nil || !b.recoveryReady() || b.Recovery.Container == nil || b.Recovery.Target == nil ||
		operationID == "" || backupOperationID == "" || targetBindingRef != b.Recovery.Target.BindingRef {
		return nil, ErrUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	// Asked first: a retained result, too, is only for the owner of today.
	approval, _, still, err := b.Recovery.approved(ctx, archives)
	if err != nil {
		return nil, err
	}
	run, done, err := b.containerRestoreRun(ctx, operationID, backupOperationID, approval)
	if err != nil || done != nil {
		return done, err
	}
	run.archives, run.still = archives, still
	if err = sameStore(run.archives, run.backup); err != nil {
		return nil, err
	}
	if err = run.isolated(ctx); err != nil {
		return nil, err
	}
	_, dispatched, err := b.Custody.Lookup(ctx, run.dispatchKey())
	if err != nil {
		return nil, err
	}
	if dispatched {
		return run.prove(ctx)
	}
	return run.dispatch(ctx)
}

// containerRestoreRun starts or resumes one operation. A completed one is only
// repeated from its receipt.
func (b *InstanceBinding) containerRestoreRun(ctx context.Context, operationID, backupOperationID, approval string) (*containerRestoreRun, map[string]any, error) {
	backup, found, err := b.Custody.Lookup(ctx, b.backupKey(backupOperationID))
	if err != nil {
		return nil, nil, err
	}
	if !found {
		if err = b.unused(ctx, "instance-backup", backupOperationID); err != nil {
			return nil, nil, err
		}
	}
	if !found || backup["complete"] != true {
		return nil, nil, refuse("backup_not_complete")
	}
	archive, err := archiveReceipt(backup)
	if err != nil {
		return nil, nil, err
	}
	target := b.Recovery.Target
	run := &containerRestoreRun{b: b, backup: backup, archive: archive, key: b.operationKey("instance-restore", operationID),
		state: containerRestore{BackupOperationID: backupOperationID, BackupApproval: approval, TargetBindingRef: target.BindingRef, TargetContainerID: target.ContainerID, ArchiveSHA256: archive.SHA256}}
	retained, _, err := b.Custody.Lookup(ctx, run.key)
	if err != nil || len(retained) == 0 {
		return run, nil, err
	}
	done, err := run.resume(retained)
	if err != nil {
		return nil, nil, err
	}
	if done {
		if proof := run.state.Proof; proof != nil && proof.TargetState == nil {
			// Completed before values were compared: it proves presence only.
			proof.RestoreProven = false
			retained, err = run.state.receipt()
		}
		return run, retained, err
	}
	return run, nil, nil
}

type containerRestoreRun struct {
	b      *InstanceBinding
	backup map[string]any
	// archives is bound once per call, before its first effect.
	archives ArchiveStore
	// still confirms the approval this call began under.
	still   func(context.Context) error
	archive backupstore.ArchiveReceipt
	key     string
	state   containerRestore
	target  TargetContainer
}

func (r *containerRestoreRun) dispatchKey() string { return r.key + ":restore" }

// resume continues only the exact same operation.
func (r *containerRestoreRun) resume(retained map[string]any) (bool, error) {
	raw, err := json.Marshal(retained)
	if err != nil {
		return false, err
	}
	var state containerRestore
	if err = json.Unmarshal(raw, &state); err != nil {
		return false, err
	}
	if state.BackupOperationID != r.state.BackupOperationID || state.TargetBindingRef != r.state.TargetBindingRef ||
		state.TargetContainerID != r.state.TargetContainerID || state.ArchiveSHA256 != r.state.ArchiveSHA256 {
		return false, ErrUnauthorized
	}
	if !state.Complete && state.BackupApproval != r.state.BackupApproval {
		return false, ErrBackupApprovalChanged
	}
	r.state = state
	return state.Complete, nil
}

func (r *containerRestoreRun) isolated(ctx context.Context) error {
	source, err := r.b.Recovery.Container.Parts(ctx)
	if err != nil {
		return refuse("container_not_identified")
	}
	if r.target, err = r.b.Recovery.Target.Container.Isolation(ctx, source); err != nil {
		return err
	}
	if len(r.target.Reasons) > 0 {
		return refuse(r.target.Reasons...)
	}
	return nil
}

func (r *containerRestoreRun) dispatch(ctx context.Context) (map[string]any, error) {
	recovery := r.b.Recovery
	password, err := recovery.EmergencyKey()
	if err != nil {
		return nil, refuse("emergency_key_unavailable")
	}
	assessment, contents, err := checkContainerArchive(ctx, r.archive, password, recordIn(r.backup), r.b.Core, r.archives, recovery.Container, recovery.ExternalData)
	if errors.Is(err, ErrUnavailable) {
		// The original may still run where this server cannot see it.
		return nil, refuse("source_unavailable")
	}
	if err != nil {
		return nil, err
	}
	if !assessment.IsolatedRestoreReady {
		return nil, refuse(assessment.reasons()...)
	}
	if reasons := r.unsuitable(ctx, assessment, contents); len(reasons) > 0 {
		return nil, refuse(reasons...)
	}
	client, err := recovery.Target.Connect(ctx, r.target.Address)
	if err != nil {
		return nil, targetAccess(err)
	}
	defer client.Close()
	core := &CoreBackup{Client: client, AgentID: coreLocalAgent, BackupGranted: true, RestoreGranted: true}
	ready, err := r.targetReady(ctx, core, contents.CoreVersion)
	if err != nil {
		return nil, err
	}
	if !ready {
		return pending(), nil
	}
	// Reading the copy back may have taken long; the target is written next.
	if err = r.still(ctx); err != nil {
		return nil, err
	}
	r.state.Access, r.state.NotExercised = contents.access, assessment.Parts
	if _, _, err = r.b.Custody.Claim(ctx, r.key); err != nil {
		return nil, err
	}
	if _, err = r.save(ctx); errors.Is(err, errReceiptComplete) {
		return pending(), nil
	} else if err != nil {
		return nil, err
	}
	return r.overwrite(ctx, core, password)
}

func (r *containerRestoreRun) save(ctx context.Context) (map[string]any, error) {
	receipt, err := r.state.receipt()
	if err != nil {
		return nil, err
	}
	return receipt, r.b.Custody.Save(ctx, r.key, receipt)
}

// overwrite is the only step that changes the target.
func (r *containerRestoreRun) overwrite(ctx context.Context, core *CoreBackup, password string) (map[string]any, error) {
	slug := str(r.backup, "slug")
	if err := r.place(ctx, core, slug); err != nil {
		return nil, err
	}
	// The upload may take minutes. Look again right before Core clears the target.
	// The client stays with the address it was admitted for: at another one the
	// granted container would no longer be what it reaches.
	admitted := r.target.Address
	if err := r.isolated(ctx); err != nil {
		return nil, err
	}
	if r.target.Address != admitted {
		return nil, refuse("target_address_differs")
	}
	if err := r.still(ctx); err != nil {
		return nil, err
	}
	fresh, _, err := r.b.Custody.Claim(ctx, r.dispatchKey())
	if err != nil {
		return nil, err
	}
	if !fresh {
		return pending(), nil
	}
	if err = core.submitRestore(ctx, slug, password); errors.Is(err, errCoreCommandRefused) {
		return nil, refuse("target_refused_restore")
	}
	// Core restarts instead of answering, so a lost reply is the normal case. The
	// next call observes the target; nothing is sent twice.
	return pending(), nil
}

// unsuitable compares the copy with what the target offers before any write.
func (r *containerRestoreRun) unsuitable(ctx context.Context, assessment RecoveryAssessment, contents *archiveContents) []string {
	reasons := []string{}
	for _, part := range assessment.Parts {
		volume, ok := strings.CutPrefix(part.ID, "volume:")
		if ok && part.CoveredBy == coveredBySeparateBackup && !r.b.Recovery.Target.Container.HasDirectory(ctx, volume) {
			reasons = append(reasons, "target_volume_missing:"+volume)
		}
	}
	if contents.access.Refused || (contents.access.TLS && r.b.Core.endpoint.Scheme != "https") {
		reasons = append(reasons, "http_settings_not_servable_on_target")
	}
	if !contents.knowsToken(r.b.Core.token) {
		reasons = append(reasons, "source_access_not_in_copy")
	}
	return reasons
}

// targetReady requires a separate Core of the copy's exact version that does not
// know the source's account. That makes the account working later proof that this
// restore, not an earlier one, replaced the target.
func (r *containerRestoreRun) targetReady(ctx context.Context, core *CoreBackup, version string) (bool, error) {
	observed, err := core.Observe(ctx)
	if err != nil {
		return false, targetAccess(err)
	}
	if observed.CoreVersion != version {
		return false, refuse("target_version_differs")
	}
	known := *core.Client
	known.token = r.b.Core.token
	switch _, err = known.Observe(ctx); {
	case err == nil:
		return false, refuse("target_not_fresh")
	case !errors.Is(err, ErrUnauthorized):
		return false, targetAccess(err)
	}
	status, err := core.restoreStatus(ctx)
	if err != nil {
		return false, targetAccess(err)
	}
	return status.State == "idle", nil
}

func targetAccess(err error) error {
	var refusal *RestoreRefusal
	switch {
	case errors.As(err, &refusal):
		return err
	case errors.Is(err, ErrUnauthorized):
		return refuse("target_access_denied")
	default:
		return refuse("target_unavailable")
	}
}

// place uploads the still encrypted copy and reads it back. Core keeps the copy's
// own ID, so an interrupted upload is found again or repeated without harm.
func (r *containerRestoreRun) place(ctx context.Context, core *CoreBackup, slug string) error {
	present, err := core.hasBackup(ctx, slug)
	if err != nil {
		return targetAccess(err)
	}
	if !present {
		reader, openErr := r.archives.Open(ctx, r.archive)
		if openErr != nil {
			return openErr
		}
		defer reader.Close()
		if err = core.uploadBackup(ctx, reader); err != nil {
			return err
		}
	}
	stored, err := core.DownloadFullBackup(ctx, slug)
	if err != nil {
		return err
	}
	defer stored.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, io.LimitReader(stored, r.archive.Bytes+1)); err != nil {
		return errors.New("copy on restore target unavailable")
	}
	if hex.EncodeToString(hash.Sum(nil)) != r.archive.SHA256 {
		return refuse("target_copy_differs")
	}
	return nil
}

// prove uses the account the copy brought along; the target's former one is gone.
func (r *containerRestoreRun) prove(ctx context.Context) (map[string]any, error) {
	client := restoredClient(r.b.Core, r.target.Address, r.state.Access)
	defer client.Close()
	running, err := client.running(ctx)
	if err != nil {
		return r.notRestored(ctx, err)
	}
	if running.RecoveryMode {
		return nil, refuse("restored_in_recovery_mode")
	}
	if running.SafeMode {
		return nil, refuse("restored_in_safe_mode")
	}
	if running.State != "RUNNING" {
		return pending(), nil
	}
	password, err := r.b.Recovery.EmergencyKey()
	if err != nil {
		return nil, refuse("emergency_key_unavailable")
	}
	contents, blocker, err := openRetainedCopy(ctx, r.archive, password, r.archives)
	if err != nil {
		return nil, err
	}
	if blocker != "" {
		return nil, refuse(blocker)
	}
	if running.Version != contents.CoreVersion {
		return nil, refuse("restored_version_differs")
	}
	proof, err := r.compare(ctx, client, contents, sealer(password))
	if errors.Is(err, ErrUnauthorized) {
		return nil, refuse("restored_access_denied")
	}
	if err != nil {
		return nil, err
	}
	r.state.Proof = proof
	if !proof.RestoreProven {
		// Not final: repeating the operation looks at the target again.
		return r.state.receipt()
	}
	r.state.Complete = true
	receipt, err := r.save(ctx)
	if errors.Is(err, errReceiptComplete) {
		return pending(), nil
	}
	return receipt, err
}

type runningCore struct {
	Version      string `json:"version"`
	State        string `json:"state"`
	RecoveryMode bool   `json:"recovery_mode"`
	SafeMode     bool   `json:"safe_mode"`
}

func (c *Client) running(ctx context.Context) (runningCore, error) {
	var out runningCore
	return out, c.json(ctx, http.MethodGet, "/api/config", nil, &out)
}

// notRestored says why the copy does not answer as expected. Only an unreachable
// or still starting target stays pending. A refusal does not end the operation:
// the next call observes again, and nothing is dispatched twice.
func (r *containerRestoreRun) notRestored(ctx context.Context, restored error) (map[string]any, error) {
	if errors.Is(restored, errCertificate) {
		return nil, refuse("restored_certificate_rejected")
	}
	if !errors.Is(restored, ErrUnauthorized) && !errors.Is(restored, ErrUnavailable) {
		return nil, refuse("restored_answer_unexpected")
	}
	client, err := r.b.Recovery.Target.Connect(ctx, r.target.Address)
	if err != nil {
		return nil, targetAccess(err)
	}
	defer client.Close()
	// Only the restored settings serve another scheme or port. A denial there is
	// Core's final word on the copied account; the former address is gone.
	moved := r.state.Access.TLS || client.origin != "http://"+net.JoinHostPort(r.target.Address.String(), strconv.Itoa(r.state.Access.Port))
	if moved && errors.Is(restored, ErrUnauthorized) {
		return nil, refuse("restored_access_denied")
	}
	// Core drops HTTP settings it cannot apply and starts in recovery mode with
	// its defaults, but already with the copy's accounts.
	copied := *client
	copied.token = r.b.Core.token
	running, atDefault := copied.running(ctx)
	if atDefault == nil && running.RecoveryMode {
		return nil, refuse("restored_in_recovery_mode")
	}
	core := &CoreBackup{Client: client, AgentID: coreLocalAgent, BackupGranted: true}
	status, err := core.restoreStatus(ctx)
	switch {
	case errors.Is(err, ErrUnauthorized) && (errors.Is(restored, ErrUnauthorized) || errors.Is(atDefault, ErrUnauthorized)):
		return nil, refuse("restored_access_denied")
	case err != nil || status.State != "idle":
		return pending(), nil
	case status.LastAction.Manager != "restore_backup":
		return nil, refuse("restore_not_observed")
	case status.LastAction.State == "failed":
		return nil, refuse("restore_failed")
	}
	return pending(), nil
}

func (r *containerRestoreRun) compare(ctx context.Context, client *Client, contents *archiveContents, key sealer) (*RestoreProof, error) {
	want, err := contents.identities()
	if err != nil {
		return nil, refuse("native_state_missing")
	}
	got, err := client.identities(ctx)
	if err != nil {
		return nil, err
	}
	reasons := []string{}
	for _, kind := range identityKinds {
		missing, different := 0, 0
		for id, value := range want[kind] {
			if found, ok := got[kind][id]; !ok {
				missing++
			} else if found != value {
				different++
			}
		}
		if missing > 0 {
			reasons = append(reasons, fmt.Sprintf("%s_missing:%d", kind, missing))
		}
		if different > 0 {
			reasons = append(reasons, fmt.Sprintf("%s_differ:%d", kind, different))
		}
	}
	states, err := client.states(ctx)
	if err != nil {
		return nil, err
	}
	shown, err := r.compareStates(states)
	if err != nil {
		return nil, err
	}
	if shown.automationsMissing > 0 {
		reasons = append(reasons, fmt.Sprintf("automations_missing:%d", shown.automationsMissing))
	}
	if len(reasons) > 0 {
		return nil, refuse(reasons...)
	}
	record := recordIn(r.backup)
	copied, restored := record.copied(key, contents), record.restored(key, got, states)
	return &RestoreProof{TargetType: "container", TargetBindingRef: r.state.TargetBindingRef, CoreVersion: contents.CoreVersion, ArchiveSHA256: r.archive.SHA256,
		Compared:     registryCounts{Entities: len(want["entities"]), Devices: len(want["devices"]), Areas: len(want["areas"]), Floors: len(want["floors"])},
		Integrations: len(want["integrations"]), Automations: shown.automations, StatesMissing: shown.statesMissing, NotExercised: r.state.NotExercised,
		CopyState: copied, TargetState: restored, RestoreProven: copied.Current && restored.Current, ComparedAt: time.Now().UTC()}, nil
}

type shownStates struct{ automations, automationsMissing, statesMissing int }

// compareStates uses what the source showed when the copy was made. Automations
// and scripts run inside Core and have to be there even without any device.
func (r *containerRestoreRun) compareStates(states []shownState) (shownStates, error) {
	var out shownStates
	raw, err := json.Marshal(r.backup["entity_ids"])
	var source []string
	if err != nil || json.Unmarshal(raw, &source) != nil || source == nil {
		return out, errors.New("source entity identity inventory missing")
	}
	present := map[string]bool{}
	for _, state := range states {
		present[state.ID] = true
	}
	for _, id := range source {
		own := strings.HasPrefix(id, "automation.") || strings.HasPrefix(id, "script.")
		switch {
		case own && present[id]:
			out.automations++
		case own:
			out.automationsMissing++
		case !present[id]:
			out.statesMissing++
		}
	}
	return out, nil
}

// restoredClient addresses the inspected target the way the copy's own HTTP
// settings say. A certificate still has to be valid for the source's name.
func restoredClient(source *Client, address netip.Addr, access httpAccess) *Client {
	pinned := net.JoinHostPort(address.String(), strconv.Itoa(access.Port))
	v := ValidatedEndpoint{Endpoint: &url.URL{Scheme: "http", Host: pinned}, Origin: "http://" + pinned, WSOrigin: "ws://" + pinned, Address: pinned}
	if access.TLS {
		v.Endpoint = &url.URL{Scheme: "https", Host: net.JoinHostPort(source.endpoint.Hostname(), strconv.Itoa(access.Port))}
		v.Origin, v.WSOrigin = "https://"+pinned, "wss://"+pinned
	}
	return newPinnedClient(v, source.token)
}

// nativeIdentities maps each kind to its permanent IDs and what belongs to them:
// an entity's entity_id, which automations and dashboards refer to, the area of
// a device, the name of a room or the rights of an account.
type nativeIdentities map[string]map[string]string

var identityKinds = []string{"integrations", "devices", "entities", "areas", "floors", "accounts"}

// nativeEntry is one entry as Core stores or lists it. Lists use the kind's own
// ID name, the storage mostly plain id.
type nativeEntry struct {
	ID         string   `json:"id"`
	EntryID    string   `json:"entry_id"`
	EntityID   string   `json:"entity_id"`
	AreaID     string   `json:"area_id"`
	FloorID    string   `json:"floor_id"`
	Name       string   `json:"name"`
	Platform   string   `json:"platform"`
	DisabledBy string   `json:"disabled_by"`
	Owner      bool     `json:"is_owner"`
	Active     bool     `json:"is_active"`
	LocalOnly  bool     `json:"local_only"`
	Groups     []string `json:"group_ids"`
}

func (i nativeEntry) identity(kind string) (id, value string) {
	var parts []string
	switch kind {
	case "integrations":
		id, parts = i.EntryID, []string{i.DisabledBy}
	case "devices":
		id, parts = i.ID, []string{i.AreaID, i.DisabledBy}
	case "entities":
		id, parts = i.ID, []string{i.EntityID, i.Platform, i.AreaID, i.DisabledBy}
		if i.EntityID == "" {
			return "", ""
		}
	case "areas":
		if id = i.AreaID; id == "" {
			id = i.ID
		}
		parts = []string{i.Name, i.FloorID}
	case "floors":
		id, parts = i.FloorID, []string{i.Name}
	case "accounts":
		groups := slices.Clone(i.Groups)
		slices.Sort(groups)
		id, parts = i.ID, append([]string{i.Name, strconv.FormatBool(i.Owner), strconv.FormatBool(i.Active), strconv.FormatBool(i.LocalOnly)}, groups...)
	}
	return id, strings.Join(parts, "\x00")
}

func identitiesFrom(kind string, items []nativeEntry) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range items {
		id, value := item.identity(kind)
		if id == "" {
			return nil, errors.New("native registry entry without identity")
		}
		out[id] = value
	}
	return out, nil
}

func (a *archiveContents) identities() (nativeIdentities, error) {
	out := nativeIdentities{}
	for _, file := range []struct {
		kind, name string
		lists      []string
	}{
		{"integrations", "core.config_entries", []string{"entries"}},
		{"devices", "core.device_registry", []string{"devices", "child_devices"}},
		{"entities", "core.entity_registry", []string{"entities"}},
		{"areas", "core.area_registry", []string{"areas"}},
		{"floors", "core.floor_registry", []string{"floors"}},
		{"accounts", "auth", []string{"users"}},
	} {
		out[file.kind] = map[string]string{}
		raw, ok := a.storage[".storage/"+file.name]
		if !ok {
			continue
		}
		var stored struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, err
		}
		var items []nativeEntry
		for _, list := range file.lists {
			if stored.Data[list] == nil {
				continue
			}
			var part []nativeEntry
			if err := json.Unmarshal(stored.Data[list], &part); err != nil {
				return nil, err
			}
			items = append(items, part...)
		}
		found, err := identitiesFrom(file.kind, items)
		if err != nil {
			return nil, err
		}
		out[file.kind] = found
	}
	return out, nil
}

// registryReadLimit fits the registries of large homes.
const registryReadLimit = 64 * 1024 * 1024

var identityCommands = map[string]string{
	"integrations": "config_entries/get", "devices": "config/device_registry/list", "entities": "config/entity_registry/list",
	"areas": "config/area_registry/list", "floors": "config/floor_registry/list", "accounts": "config/auth/list",
}

func (c *Client) entries(ctx context.Context, kind string) ([]nativeEntry, error) {
	var items []nativeEntry
	err := c.command(ctx, map[string]any{"type": identityCommands[kind]}, &items, registryReadLimit)
	return items, err
}

func (c *Client) identities(ctx context.Context) (nativeIdentities, error) {
	out := nativeIdentities{}
	for _, kind := range identityKinds {
		items, err := c.entries(ctx, kind)
		if err != nil {
			return nil, err
		}
		if out[kind], err = identitiesFrom(kind, items); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// knowsToken says whether the copy contains the account this server reads the
// source with, still valid and active. A token names its login in the issuer.
func (a *archiveContents) knowsToken(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Issuer  string `json:"iss"`
		Expires int64  `json:"exp"`
	}
	var auth struct {
		Data struct {
			Logins []struct {
				ID     string `json:"id"`
				UserID string `json:"user_id"`
			} `json:"refresh_tokens"`
			Users []struct {
				ID     string `json:"id"`
				Active bool   `json:"is_active"`
			} `json:"users"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Issuer == "" || claims.Expires <= time.Now().Unix() || json.Unmarshal(a.storage[".storage/auth"], &auth) != nil {
		return false
	}
	for _, login := range auth.Data.Logins {
		if login.ID != claims.Issuer {
			continue
		}
		for _, user := range auth.Data.Users {
			if user.ID == login.UserID {
				return user.Active
			}
		}
	}
	return false
}
