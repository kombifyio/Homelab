package homeassistant

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
)

// ErrNoArchiveStore refuses a call without a usable place for the copy, before
// that call claimed, wrote or sent anything.
var ErrNoArchiveStore = errors.New("no backup store is available for this Home Assistant")

// ErrArchiveStoreChanged refuses to continue an operation in another store than
// the one it began with.
var ErrArchiveStoreChanged = errors.New("this operation belongs to another backup store")

// ArchiveSource names where copies go. It cannot store anything itself: a call
// binds the store once, before its first effect, and keeps it to the end. A
// stack's store comes with a rollout, is renewed and can end, and a person may
// correct their own target, all while the server runs. A missing one refuses the
// call, not the start of the whole server.
type ArchiveSource interface {
	Bind(context.Context) (ArchiveStore, error)
}

type archiveSource func(context.Context) (ArchiveStore, error)

func (s archiveSource) Bind(ctx context.Context) (ArchiveStore, error) { return s(ctx) }

// boundArchive hands the store of a running call on to the steps it calls.
func boundArchive(store ArchiveStore) ArchiveSource {
	return archiveSource(func(context.Context) (ArchiveStore, error) { return store, nil })
}

// stackArchive uses the store kombify keeps for the stack.
func stackArchive(db *sql.DB, encryptor *auth.SecretEncryptor, tenant, stack string) (ArchiveSource, error) {
	if tenant == "" || stack == "" {
		return nil, errors.New("the backup store needs its tenant and stack")
	}
	custody, err := backupstore.NewPostgresCustodyStore(db, encryptor)
	if err != nil {
		return nil, err
	}
	return stackSource{custody: custody, tenant: tenant, stack: stack}, nil
}

type stackSource struct {
	custody       *backupstore.PostgresCustodyStore
	tenant, stack string
}

func (s stackSource) Bind(ctx context.Context) (ArchiveStore, error) {
	store, _, err := s.open(ctx)
	return store, err
}

func (s stackSource) open(ctx context.Context) (ArchiveStore, backupstore.Credentials, error) {
	store, credentials, err := s.custody.OpenHomeAssistantArchive(ctx, s.tenant, s.stack)
	if errors.Is(err, backupstore.ErrCustodyNotFound) {
		return nil, credentials, ErrNoArchiveStore
	}
	if err != nil {
		return nil, credentials, err
	}
	archive, err := usableArchive(store, nil)
	return archive, credentials, err
}

// assignedArchive uses only the target the person assigned. It never falls back
// to the stack's store or to a local directory.
func assignedArchive(path string) ArchiveSource {
	return archiveSource(func(ctx context.Context) (ArchiveStore, error) {
		raw, err := readPrivateFile(path, 8192)
		if err != nil {
			return nil, ErrNoArchiveStore
		}
		var target backupstore.AssignedTarget
		var trailing any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&target) != nil || !errors.Is(decoder.Decode(&trailing), io.EOF) {
			return nil, ErrNoArchiveStore
		}
		return usableArchive(backupstore.NewAssignedHomeAssistantArchive(ctx, target))
	})
}

func usableArchive(store *backupstore.HomeAssistantArchive, err error) (ArchiveStore, error) {
	if err != nil {
		return nil, ErrNoArchiveStore
	}
	return store, nil
}

// sameStore holds an operation to the store its receipt names. A receipt from
// before stores were recorded names none; its copy is still found by content.
func sameStore(store ArchiveStore, receipt map[string]any) error {
	if began := str(receipt, "archive_target"); began != "" && began != store.Target() {
		return ErrArchiveStoreChanged
	}
	return nil
}
