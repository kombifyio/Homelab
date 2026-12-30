package homeassistant

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
)

// LocalRecoveryConfig is a person's grant to back up an existing Home Assistant
// Container they keep running themselves. It is not an adoption: it carries no
// power, transfer, restore, update or configuration authority.
type LocalRecoveryConfig struct {
	BackupGranted bool   `json:"backup_granted"`
	BackupAgent   string `json:"backup_agent"`
	// EmergencyKeyFile is the person's own key. kombify reads it for a backup or
	// a check and stores it nowhere, so the copy opens without kombify and the
	// copy's store never holds the key.
	EmergencyKeyFile string `json:"emergency_key_file"`
	// BackupTargetFile assigns the person's own private object store to this
	// backup alone. Without it the stack's store is used.
	BackupTargetFile string `json:"backup_target_file,omitempty"`
	// SourceDocker is only inspected. Without it nobody can say which container
	// a copy comes from, so nothing is backed up.
	SourceDocker *DockerSourceGrant `json:"source_docker,omitempty"`
	ExternalData []ExternalData     `json:"external_data,omitempty"`
	// RestoreTarget is a permission of its own for one separate lab Container.
	RestoreTarget *RestoreTargetGrant `json:"restore_target,omitempty"`
}

// ExternalData is the owner's statement how one external part is covered. It is
// reported as declared, never as verified.
type ExternalData struct {
	ID          string `json:"id"`
	CoveredBy   string `json:"covered_by"`
	EvidenceRef string `json:"evidence_ref"`
}

const (
	coveredBySeparateBackup = "separate_backup"
	coveredByStaysAvailable = "stays_available"
	coveredByNotNeeded      = "not_needed"
	minEmergencyKey         = 20
)

func validExternalData(items []ExternalData) error {
	seen := map[string]bool{}
	for _, item := range items {
		if item.ID == "" || seen[item.ID] || strings.TrimSpace(item.EvidenceRef) == "" || len(item.EvidenceRef) > 512 ||
			(item.CoveredBy != coveredBySeparateBackup && item.CoveredBy != coveredByStaysAvailable && item.CoveredBy != coveredByNotNeeded) {
			return errors.New("each external part needs one id, how it is covered and its evidence")
		}
		seen[item.ID] = true
	}
	return nil
}

// IndependentRecovery holds the backup grant of one observed Container. The
// container is reachable only through its read-only inventory.
type IndependentRecovery struct {
	// Entry is whose this is: tenant, homelab, owner and binding of the owner file.
	Entry        [4]string
	Source       *CoreBackup
	Container    ContainerInventory
	EmergencyKey func() (string, error)
	ExternalData []ExternalData
	Target       *RestoreTarget
	// ContainerID is the source's, empty when the owner file does not name it.
	ContainerID string
	// Store says whose store takes the copies: the person's own or the stack's.
	Store string
	// Approval answers under which approval and proved installation this may be used now.
	Approval func(context.Context, ArchiveStore) (string, string, error)
	// Retained asks for the same decision but not for a living source. It is
	// good for reading a finished copy, never for a backup or a restore.
	Retained func(context.Context, ArchiveStore) error
}

// recoveryGrantStandsAlone refuses to mix the backup grant with any authority
// over the source: whoever may copy it may not thereby operate or move it.
func recoveryGrantStandsAlone(cfg LocalOwnerConfig) bool {
	r := cfg.IndependentRecovery
	observed := cfg.Origin == "existing" && cfg.ManagementScope == "observed" && cfg.OwnerID != "" && cfg.BackupStackID == cfg.StackID
	operates := cfg.ConfigureGranted || cfg.LifecycleGrants != (Grants{}) || cfg.RecoveryBindingRef != ""
	return observed && !operates && r.BackupGranted && r.BackupAgent != "" && !strings.HasPrefix(r.BackupAgent, "hassio.")
}

func attachIndependentRecovery(db *sql.DB, cfg LocalOwnerConfig, instance *InstanceBinding) error {
	r := cfg.IndependentRecovery
	if !recoveryGrantStandsAlone(cfg) {
		return ErrUnauthorized
	}
	if err := validExternalData(r.ExternalData); err != nil {
		return err
	}
	if db == nil || auth.GetEncryptor() == nil {
		return errors.New("durable backup custody unavailable")
	}
	if r.EmergencyKeyFile == "" {
		return errors.New("private regular Home Assistant emergency key file required")
	}
	// Read per operation: the person may keep the key off this machine between
	// backups, and its absence must not stop the server.
	key := func() (string, error) { return localEmergencyKey(r.EmergencyKeyFile) }
	archives, err := stackArchive(db, auth.GetEncryptor(), cfg.TenantID, cfg.BackupStackID)
	if err != nil {
		return err
	}
	store := "stack"
	if r.BackupTargetFile != "" {
		store, archives = "assigned", assignedArchive(r.BackupTargetFile)
	}
	recovery := &IndependentRecovery{Entry: [4]string{cfg.TenantID, cfg.StackID, cfg.OwnerID, cfg.BindingRef}, Source: &CoreBackup{Client: instance.Core, AgentID: r.BackupAgent, BackupGranted: true}, EmergencyKey: key, ExternalData: r.ExternalData, Store: store}
	var docker *DockerSource
	if r.SourceDocker != nil {
		if docker, err = NewDockerSource(*r.SourceDocker); err != nil {
			return err
		}
		recovery.Container, recovery.ContainerID = docker, r.SourceDocker.ContainerID
	}
	if r.RestoreTarget != nil {
		// Without the source's own inventory nobody could tell the two apart.
		if r.SourceDocker == nil || r.SourceDocker.ContainerID == r.RestoreTarget.Docker.ContainerID {
			return ErrUnauthorized
		}
		target, err := newRestoreTarget(*r.RestoreTarget, docker)
		if err != nil {
			return err
		}
		recovery.Target = target
	}
	instance.Custody = &Journal{DB: db, Encryptor: auth.GetEncryptor(), TenantID: cfg.TenantID}
	instance.Archives, instance.Recovery = archives, recovery
	instance.Entry = []string{cfg.TenantID, cfg.StackID, cfg.OwnerID, cfg.BindingRef}
	return nil
}

func localEmergencyKey(path string) (string, error) {
	raw, err := readPrivateFile(path, 1024)
	if err != nil {
		return "", errors.New("private regular Home Assistant emergency key file required")
	}
	key := strings.TrimSpace(string(raw))
	if len(key) < minEmergencyKey || strings.ContainsAny(key, " \t\r\n") {
		return "", errors.New("the emergency key needs at least 20 characters without spaces")
	}
	return key, nil
}

// ownerKeyCustody keeps the operation journal but takes the key from the person
// instead of creating and storing one.
type ownerKeyCustody struct {
	OperationCustody
	key func() (string, error)
}

func (c ownerKeyCustody) RecoveryKey(context.Context, string) (string, error)     { return c.key() }
func (c ownerKeyCustody) ReadRecoveryKey(context.Context, string) (string, error) { return c.key() }

func (b *InstanceBinding) recoveryReady() bool {
	r := b.Recovery
	return b.BindingRef != "" && len(b.Entry) > 0 && b.Origin == "existing" && b.ManagementScope == "observed" && b.Core != nil && b.Custody != nil && b.Archives != nil &&
		r.Source.BackupAllowed() && r.EmergencyKey != nil && r.Approval != nil && r.Retained != nil
}

// recoveryBackup makes the native encrypted copy of an existing Container and
// opens the retained copy away from the source. Repeating the operation makes no
// second backup but checks the retained copy again, also when the source is gone.
func (b *InstanceBinding) recoveryBackup(ctx context.Context, operationID string) (map[string]any, error) {
	r := b.Recovery
	if !b.recoveryReady() || operationID == "" {
		return nil, ErrUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	approval, installation, still, err := r.approved(ctx, archives)
	var refusal *BackupNotApproved
	if errors.As(err, &refusal) && refusal.Reason == BackupSourceUnclear {
		return b.retainedCopy(ctx, operationID, archives, "container_not_identified", err)
	}
	if err != nil {
		return nil, err
	}
	provenance := archiveProvenance{installation: installation}
	if managed, ok := archives.(*backupstore.HomeAssistantArchive); ok {
		provenance.storeGeneration = managed.GenerationBinding(r.Entry[2])
	}
	if _, kept := b.Archives.(stackSource); kept {
		if !installationID.MatchString(provenance.installation) || !validCopyDigest(provenance.storeGeneration) {
			return nil, ErrUnauthorized
		}
	}
	// Everything that can refuse does so before the operation is claimed: a
	// claimed operation without a dispatch would stay pending for good.
	if _, err = r.Source.Observe(ctx); errors.Is(err, ErrUnavailable) {
		return b.retainedCopy(ctx, operationID, archives, "source_unavailable", ErrSourceUnavailable)
	} else if err != nil {
		return nil, err
	}
	password, err := r.EmergencyKey()
	if err != nil {
		return nil, err
	}
	if err = b.unused(ctx, "instance-backup", operationID); err != nil {
		return nil, err
	}
	source, err := b.Core.stateBefore(ctx, b.Custody, b.backupKey(operationID))
	if err != nil {
		return nil, err
	}
	if err = still(ctx); err != nil {
		return nil, err
	}
	key := func() (string, error) { return password, nil }
	out, err := createNativeArchive(ctx, b.backupKey(operationID), r.Source, b.Core, source, ownerKeyCustody{b.Custody, key}, approvedStore{archives, still}, "", approval, provenance)
	if err != nil || out["pending"] == true {
		return out, sourceError(err)
	}
	if err = b.rememberCopy(ctx, operationID); err != nil {
		return nil, err
	}
	assessment, err := assessContainerArchive(ctx, out, b.backupKey(operationID), ownerKeyCustody{b.Custody, key}, b.Core, archives, r.Container, r.ExternalData)
	if err != nil {
		return nil, sourceError(err)
	}
	return assessment.answer(out), nil
}

// retainedCopy opens a finished copy without its source. It only reads, compares
// nothing with the original and releases no restore: the original may still run
// elsewhere. Without a finished copy the operation stays refused.
func (b *InstanceBinding) retainedCopy(ctx context.Context, operationID string, archives ArchiveStore, missing string, refused error) (map[string]any, error) {
	r := b.Recovery
	if err := r.Retained(ctx, archives); err != nil {
		return nil, err
	}
	receipt, found, err := b.Custody.Lookup(ctx, b.backupKey(operationID))
	if err != nil {
		return nil, err
	}
	if !found || receipt["complete"] != true {
		return nil, refused
	}
	archive, err := retainedIn(archives, receipt)
	if err != nil {
		return nil, err
	}
	password, err := r.EmergencyKey()
	if err != nil {
		return nil, err
	}
	assessment, c, err := openContainerArchive(ctx, archive, password, archives)
	if err != nil {
		return nil, err
	}
	assessment.CheckedOffline = true
	assessment.Blockers = append(assessment.Blockers, missing)
	if c != nil {
		// Whether the recorder ran is unknown, so its database has to be there.
		c.configuration(true)
		c.running(ctx, nil, "")
		assessment.finish(*c, r.ExternalData)
	}
	return assessment.answer(answered(receipt)), nil
}

// RecoveryAssessment says whether a retained copy may be tried on a separate,
// isolated Container. It is neither a proven restore nor permission to move.
type RecoveryAssessment struct {
	TargetType         string `json:"target_type"`
	MinimumCoreVersion string `json:"minimum_core_version,omitempty"`
	ArchiveSHA256      string `json:"archive_sha256"`
	OpenedWithKey      bool   `json:"opened_with_key"`
	// CheckedOffline means the source was not there: the copy was opened, but
	// nothing says that it matches the original.
	CheckedOffline bool           `json:"checked_offline"`
	Contents       registryCounts `json:"contents"`
	Parts          []RecoveryPart `json:"parts"`
	Blockers       []string       `json:"blockers"`
	// SourceState says whether the copy holds what the source last showed. A copy
	// that does not may still be tried, but never proves a restore.
	SourceState          *StateEvidence `json:"source_state,omitempty"`
	IsolatedRestoreReady bool           `json:"isolated_restore_ready"`
	RestoreProven        bool           `json:"restore_proven"`
	MoveAuthorized       bool           `json:"move_authorized"`
}

// answer adds the assessment to the receipt of its copy.
func (a RecoveryAssessment) answer(receipt map[string]any) map[string]any {
	out := maps.Clone(receipt)
	out["recovery_key_ref"] = "owner-held-emergency-key"
	out["external_dependencies_accounted"] = a.IsolatedRestoreReady
	out["recovery"] = a
	return out
}

func (a RecoveryAssessment) reasons() []string {
	out := slices.Clone(a.Blockers)
	for _, part := range a.Parts {
		if part.Status == partUndeclared {
			out = append(out, part.ID)
		}
	}
	return out
}

// assessContainerArchive reads the retained copy back from its store, never the
// source's own file, and opens it with the separately held key.
func assessContainerArchive(ctx context.Context, receipt map[string]any, key string, custody OperationCustody, core *Client, archives ArchiveStore, container ContainerInventory, declared []ExternalData) (RecoveryAssessment, error) {
	archive, err := archiveReceipt(receipt)
	if err != nil {
		return RecoveryAssessment{}, err
	}
	password, err := custody.ReadRecoveryKey(ctx, key)
	if err != nil {
		return RecoveryAssessment{}, err
	}
	// The answer of a backup leaves the record out, so read what was retained.
	retained, _, err := custody.Lookup(ctx, key)
	if err != nil {
		return RecoveryAssessment{}, err
	}
	out, _, err := checkContainerArchive(ctx, archive, password, recordIn(retained), core, archives, container, declared)
	return out, err
}

func checkContainerArchive(ctx context.Context, archive backupstore.ArchiveReceipt, password string, record *sourceRecord, core *Client, archives ArchiveStore, container ContainerInventory, declared []ExternalData) (RecoveryAssessment, *archiveContents, error) {
	observed, err := core.Observe(ctx)
	if err != nil {
		return RecoveryAssessment{}, nil, err
	}
	out, c, err := openContainerArchive(ctx, archive, password, archives)
	if err != nil || c == nil {
		return out, nil, err
	}
	out.SourceState = record.copied(sealer(password), c.contents)
	c.configuration(slices.Contains(observed.Components, "recorder"))
	c.running(ctx, container, c.contents.CoreVersion)
	out.finish(*c, declared)
	return out, c.contents, nil
}

// openContainerArchive reads what the copy says about itself. Without a
// collector the copy did not open and the assessment names the blocker.
func openContainerArchive(ctx context.Context, archive backupstore.ArchiveReceipt, password string, archives ArchiveStore) (RecoveryAssessment, *partCollector, error) {
	out := RecoveryAssessment{TargetType: "container", ArchiveSHA256: archive.SHA256, Parts: []RecoveryPart{}, Blockers: []string{}}
	contents, blocker, err := openRetainedCopy(ctx, archive, password, archives)
	if err != nil {
		return RecoveryAssessment{}, nil, err
	}
	if blocker != "" {
		out.Blockers = append(out.Blockers, blocker)
		return out, nil, nil
	}
	out.OpenedWithKey, out.MinimumCoreVersion = true, contents.CoreVersion
	c := &partCollector{contents: contents, parts: map[string]string{}, blockers: map[string]bool{}, reached: map[string]*yamlNode{}}
	out.Contents = c.registries()
	c.links()
	return out, c, nil
}

// openRetainedCopy names a blocker when the copy itself does not open.
func openRetainedCopy(ctx context.Context, archive backupstore.ArchiveReceipt, password string, archives ArchiveStore) (*archiveContents, string, error) {
	reader, err := archives.Open(ctx, archive)
	if err != nil {
		return nil, "", err
	}
	defer reader.Close()
	hash := sha256.New()
	stream := io.TeeReader(io.LimitReader(reader, archive.Bytes+1), hash)
	contents, readErr := readContainerArchive(stream, password)
	if _, err = io.Copy(io.Discard, stream); err != nil {
		return nil, "", errors.New("retained archive unavailable")
	}
	if hex.EncodeToString(hash.Sum(nil)) != archive.SHA256 {
		return nil, "", errors.New("retained archive content does not match source digest")
	}
	switch {
	case errors.Is(readErr, errArchiveKey):
		return nil, "emergency_key_does_not_open_archive", nil
	case errors.Is(readErr, errArchiveFormat):
		return nil, "archive_format_unsupported", nil
	case readErr != nil:
		return nil, "archive_damaged", nil
	}
	return contents, "", nil
}

// running adds what only the container itself knows.
func (c *partCollector) running(ctx context.Context, container ContainerInventory, version string) {
	if container == nil {
		c.part("container_volumes", partUndeclared)
		return
	}
	parts, err := container.Parts(ctx)
	if err != nil {
		c.block("container_not_identified")
		return
	}
	if parts.ReleaseVersion != "" && parts.ReleaseVersion != version {
		c.block("container_version_differs")
	}
	if parts.HostDevices {
		c.part("host_devices", partPhysical)
	}
	for _, volume := range parts.Volumes {
		c.part("volume:"+volume, partUndeclared)
	}
}

func (a *RecoveryAssessment) finish(c partCollector, declared []ExternalData) {
	covered := map[string]ExternalData{}
	for _, item := range declared {
		covered[item.ID] = item
	}
	complete := true
	for _, id := range slices.Sorted(maps.Keys(c.parts)) {
		part := RecoveryPart{ID: id, Status: c.parts[id]}
		if item, ok := covered[id]; ok && part.Status == partUndeclared {
			part.Status, part.CoveredBy, part.EvidenceRef = partDeclared, item.CoveredBy, item.EvidenceRef
		}
		complete = complete && part.Status != partUndeclared
		a.Parts = append(a.Parts, part)
	}
	a.Blockers = append(a.Blockers, slices.Sorted(maps.Keys(c.blockers))...)
	a.IsolatedRestoreReady = complete && len(a.Blockers) == 0
}

// declaredDependencies keeps the owner's written assessment as the statement for
// HAOS, whose archives this package does not open yet.
func declaredDependencies(out map[string]any, err error) (map[string]any, error) {
	if err != nil || out["pending"] == true {
		return out, err
	}
	out["external_dependencies_accounted"] = str(out, "dependency_assessment_ref") != ""
	return out, nil
}
