package homeassistant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
)

var (
	// ErrCopyPageChanged refuses a cursor issued for a different offer.
	ErrCopyPageChanged = errors.New("the offered copies changed")
	copyIndexKey       = regexp.MustCompile(`^kombify-migration-[a-f0-9]{64}$`)

	// ErrCopyNotComplete says that no completed copy exists under this operation.
	ErrCopyNotComplete = errors.New("no completed copy exists for this operation")
	// ErrCopyInOwnStore says that the copies are in the store the person assigned.
	// Its access is theirs, so kombify hands out no link to it.
	ErrCopyInOwnStore = errors.New("the copy is in the person's own store")
	// ErrCopyMissing says that the store no longer holds the copy as recorded.
	ErrCopyMissing = backupstore.ErrArchiveMissing
	// ErrCopyAccessBusy says that another access to the kept copies is open.
	ErrCopyAccessBusy = backupstore.ErrReadAccessBusy
)

// CopyDownload is a short-lived, read-only link to one encrypted copy. Whoever
// holds the link can fetch it, so it is answered once and never kept.
type CopyDownload struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
	SHA256    string    `json:"sha256"`
	SizeBytes int64     `json:"size_bytes"`
	// ETag sent as If-Match lets the store itself refuse a replaced object.
	ETag string `json:"etag"`
}

// CopyDownload hands the person one completed copy out of the store kombify
// keeps for their stack. Only the person it was made for finds it, see
// operationKey. It only reads: it needs neither the source nor the emergency key
// nor an approval, and it changes and deletes no copy. The caller has confirmed
// who owns the homelab, or owned it when it ended, and that they ask in person.
// The store in use is read with its own access. A store that is only kept, that of
// an ended homelab or of a lost server, is read with one that provider makes for it.
func (b *InstanceBinding) CopyDownload(ctx context.Context, operationID string, owner CopyOwner, provider backupstore.ReadAccessProvider) (CopyDownload, error) {
	if b == nil || b.Recovery == nil || b.Custody == nil || operationID == "" {
		return CopyDownload{}, ErrUnauthorized
	}
	source, kept := b.Archives.(stackSource)
	if !kept {
		return CopyDownload{}, ErrCopyInOwnStore
	}
	key := b.backupKey(operationID)
	receipt, _, err := b.Custody.Lookup(ctx, key)
	if err != nil {
		return CopyDownload{}, err
	}
	if receipt["complete"] != true {
		return CopyDownload{}, ErrCopyNotComplete
	}
	archive, err := archiveReceipt(receipt)
	if err != nil {
		return CopyDownload{}, err
	}
	link, err := source.link(ctx, key, str(receipt, "archive_target"), archive, owner, provider)
	if err != nil {
		return CopyDownload{}, err
	}
	return CopyDownload{URL: link.URL, ExpiresAt: link.ExpiresAt, SHA256: archive.SHA256, SizeBytes: archive.Bytes, ETag: archive.ETag}, nil
}

// OwnCopy names one completed copy of the person who asks.
type OwnCopy struct {
	BackupOperationID string `json:"backup_operation_id"`
	// TakenAt is when the source was read for it.
	TakenAt     *time.Time `json:"taken_at,omitempty"`
	SizeBytes   int64      `json:"size_bytes"`
	SHA256      string     `json:"sha256"`
	CoreVersion string     `json:"core_version,omitempty"`
	// Copies in different stores can have different deadlines.
	CopiesUntil *time.Time `json:"copies_until,omitempty"`
}

// OwnCopies are the copies of one entry and the kind of store they are in.
type OwnCopies struct {
	Store string `json:"store"`
	// Offer changes with the person, the entry and the bound store.
	Offer  string    `json:"offer"`
	Copies []OwnCopy `json:"copies"`
	Next   string    `json:"next_cursor,omitempty"`
}

const listedCopies = 50

// copyPrefix starts the list of copies made for exactly this person, homelab and
// entry. A receipt cannot be listed itself: its key hides the operation ID.
func (b *InstanceBinding) copyPrefix() string {
	return b.operationKey("instance-copies", "") + "/"
}

// rememberCopy lists a completed copy and, for managed stack stores with full
// confirmed provenance, durably records the immutable entry reference needed
// for hosted read-only copy resolution without a local enrollment file.
// Repeating the backup repeats this, so a call that ended in between is made up for.
func (b *InstanceBinding) rememberCopy(ctx context.Context, operationID string) error {
	receipt, _, err := b.Custody.Lookup(ctx, b.backupKey(operationID))
	if err != nil || receipt["complete"] != true {
		return err
	}
	archive, err := archiveReceipt(receipt)
	if err != nil {
		return err
	}
	info, _ := receipt["backup_info"].(map[string]any)
	target := str(receipt, "archive_target")
	installation := str(receipt, copyInstallationField)
	generation := str(receipt, copyGenerationField)
	item := map[string]any{"backup_operation_id": operationID, "archive_target": target, "size_bytes": archive.Bytes, "sha256": archive.SHA256, "core_version": str(info, "homeassistant"), "complete": true}
	if installationID.MatchString(installation) {
		item[copyInstallationField] = installation
	}
	if validCopyDigest(generation) {
		item[copyGenerationField] = generation
	}
	if made := recordIn(receipt); made != nil {
		item["taken_at"] = made.TakenAt
	}
	key := b.copyPrefix() + operationName(operationID)
	if _, listed, err := b.Custody.Claim(ctx, key); err != nil {
		return err
	} else if listed["complete"] != true {
		if err = b.Custody.Save(ctx, key, item); err != nil && !errors.Is(err, errReceiptComplete) {
			return err
		}
	}
	return b.rememberCopyEntry(ctx, target, installation, generation)
}

// copiesAfter reads where the next page starts. A cursor counts only for the
// offer it was made for and never selects a person, a homelab or a store.
func copiesAfter(offer, cursor string) (string, error) {
	if cursor == "" {
		return "", nil
	}
	of, key, found := strings.Cut(cursor, ".")
	if !found || of != offer || !copyIndexKey.MatchString(key) {
		return "", ErrCopyPageChanged
	}
	return key, nil
}

// OwnCopies lists completed copies still available to the person. Both the
// current and former stores follow the same deadlines as CopyDownload. No
// access is issued and neither the store nor the source is contacted here.
func (b *InstanceBinding) OwnCopies(ctx context.Context, owner CopyOwner, provider backupstore.ReadAccessProvider, cursor string) (OwnCopies, error) {
	if b == nil || b.Recovery == nil || b.Custody == nil {
		return OwnCopies{}, ErrUnauthorized
	}
	out := OwnCopies{Store: b.Recovery.Store, Copies: []OwnCopy{}}
	var target string
	var err error
	if !owner.Ended {
		if target, err = b.copyTarget(ctx); err != nil {
			return OwnCopies{}, err
		}
	}
	out.Offer = operationName(b.copyPrefix() + target)
	after, err := copiesAfter(out.Offer, cursor)
	if err != nil {
		return OwnCopies{}, err
	}
	var targets map[string]time.Time
	var allowed []string
	if source, managed := b.Archives.(stackSource); managed {
		targets, err = source.custody.CopyTargets(ctx, source.tenant, source.stack, owner.ID, target, provider != nil)
		if err != nil || len(targets) == 0 {
			return out, err
		}
		allowed = slices.Sorted(maps.Keys(targets))
	} else if owner.Ended || out.Store != "assigned" {
		return out, nil
	}
	rows, err := b.Custody.ListCopies(ctx, b.copyPrefix(), after, allowed, listedCopies+1)
	if err != nil {
		return OwnCopies{}, err
	}
	if len(rows) > listedCopies {
		rows = rows[:listedCopies]
		out.Next = out.Offer + "." + operationName(str(rows[listedCopies-1], "backup_operation_id"))
	}
	for _, row := range rows {
		if row["complete"] != true {
			continue
		}
		raw, err := json.Marshal(row)
		if err != nil {
			return OwnCopies{}, err
		}
		var item OwnCopy
		if err = json.Unmarshal(raw, &item); err != nil {
			return OwnCopies{}, err
		}
		if targets != nil {
			// The target stays in the private index. Listing up to 50 copies
			// needs no separate database transaction for each receipt.
			until, found := targets[str(row, "archive_target")]
			if !found {
				continue
			}
			if !until.IsZero() {
				if !time.Now().Before(until) {
					continue
				}
				item.CopiesUntil = &until
			}
		}
		out.Copies = append(out.Copies, item)
	}
	return out, nil
}

// CopyOwner is who may read the copies of one entry.
type CopyOwner struct {
	ID string
	// Ended: the homelab was removed and this was its last owner.
	Ended bool
}

// CopyOwner answers the owner of today, or the last one of a removed homelab:
// its row keeps the owner it had, and nobody can take it over. That is good for
// reading a copy only. For everything else a removed homelab has no owner.
func (s *EnrollmentStore) CopyOwner(ctx context.Context, b *OwnerBinding) (CopyOwner, error) {
	owner := CopyOwner{ID: b.OwnerID}
	tx, err := s.tenantTransaction(ctx, b.TenantID)
	if err != nil {
		return CopyOwner{}, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT deleted_at IS NOT NULL FROM stacks WHERE tenant_id=$1 AND id=$2 AND owner_subject_id=$3`, b.TenantID, b.StackID, b.OwnerID).Scan(&owner.Ended)
	if errors.Is(err, sql.ErrNoRows) || err == nil && b.OwnerID == "" {
		err = ErrUnauthorized
	}
	return owner, err
}

func (s stackSource) link(ctx context.Context, key, target string, archive backupstore.ArchiveReceipt, owner CopyOwner, provider backupstore.ReadAccessProvider) (backupstore.SignedDownload, error) {
	return s.linkForGeneration(ctx, key, target, "", archive, owner, provider)
}

func (s stackSource) linkForGeneration(ctx context.Context, key, target, generation string, archive backupstore.ArchiveReceipt, owner CopyOwner, provider backupstore.ReadAccessProvider) (backupstore.SignedDownload, error) {
	refusal := ErrNoArchiveStore
	if !owner.Ended {
		store, credentials, err := s.open(ctx)
		if err == nil && store.Target() == target {
			if generation != "" {
				managed, ok := store.(*backupstore.HomeAssistantArchive)
				if ok && managed.GenerationBinding(owner.ID) == generation {
					targets, err := s.custody.CopyTargetsByGeneration(ctx, s.tenant, s.stack, owner.ID, target, generation, false)
					if err != nil {
						return backupstore.SignedDownload{}, err
					}
					if st, ok := targets[generation]; ok && st.Target == target {
						link, err := backupstore.SignHomeAssistantArchive(ctx, credentials, key, archive, st.Until)
						if err == nil {
							err = s.custody.CheckCopyLinkForGeneration(ctx, s.tenant, s.stack, owner.ID, target, generation, link, false)
						}
						if errors.Is(err, backupstore.ErrNotRetained) {
							err = ErrNoArchiveStore
						}
						if err != nil {
							return backupstore.SignedDownload{}, err
						}
						return link, nil
					}
				} else {
					refusal = ErrArchiveStoreChanged
				}
			} else {
				targets, err := s.custody.CopyTargets(ctx, s.tenant, s.stack, owner.ID, target, false)
				if err != nil {
					return backupstore.SignedDownload{}, err
				}
				if until, ok := targets[target]; ok {
					link, err := backupstore.SignHomeAssistantArchive(ctx, credentials, key, archive, until)
					if err == nil {
						err = s.custody.CheckCopyLink(ctx, s.tenant, s.stack, owner.ID, target, link, false)
					}
					if errors.Is(err, backupstore.ErrNotRetained) {
						err = ErrNoArchiveStore
					}
					if err != nil {
						return backupstore.SignedDownload{}, err
					}
					return link, nil
				}
			}
		}
		if err != nil && !errors.Is(err, ErrNoArchiveStore) {
			return backupstore.SignedDownload{}, err
		}
		if err == nil && store.Target() != target {
			refusal = ErrArchiveStoreChanged
		}
	}
	if provider == nil {
		return backupstore.SignedDownload{}, refusal
	}
	link, err := backupstore.SignRetainedArchive(ctx, s.custody, provider, backupstore.RetainedCopy{
		TenantID: s.tenant, StackID: s.stack, OwnerID: owner.ID, Target: target, Generation: generation, OperationID: key, Receipt: archive})
	if errors.Is(err, backupstore.ErrNotRetained) {
		err = refusal
	}
	return link, err
}

// RetainedCopies is an entry of a removed homelab whose copies are still kept.
type RetainedCopies struct {
	StackID     string    `json:"stack_id"`
	StackName   string    `json:"stack_name"`
	BindingRef  string    `json:"binding_ref"`
	CopiesUntil time.Time `json:"copies_until"`
}

// RetainedCopies lists the entries of the person's removed homelabs for which
// CopyDownload still answers. They are no connections: nothing else works there.
func (s *EnrollmentStore) RetainedCopies(ctx context.Context, tenant, owner string) ([]RetainedCopies, error) {
	tx, err := s.tenantTransaction(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := []RetainedCopies{}
	for i := range s.Files {
		b := &s.Files[i]
		if owner == "" || b.TenantID != tenant || b.OwnerID != owner || b.Instance == nil || b.Instance.Recovery == nil {
			continue
		}
		if _, kept := b.Instance.Archives.(stackSource); !kept {
			continue
		}
		until, err := backupstore.RetainedUntil(ctx, tx, tenant, b.StackID, owner)
		if err != nil {
			return nil, err
		}
		if until.IsZero() {
			continue
		}
		item := RetainedCopies{StackID: b.StackID, BindingRef: b.Instance.BindingRef, CopiesUntil: until.UTC()}
		if err = tx.QueryRowContext(ctx, `SELECT name FROM stacks WHERE tenant_id=$1 AND id=$2`, tenant, b.StackID).Scan(&item.StackName); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}
