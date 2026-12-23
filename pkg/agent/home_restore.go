package agent

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/stackkits/pkg/hostdelivery"
)

// homeRestoreKeyDir keeps the one-time key of a restore. /run is memory and is
// empty after a reboot. The Guard executor runs every command in a process of
// its own, so the key cannot stay in a process between the two commands.
var homeRestoreKeyDir = "/run/homelab-home-restore"

type homeRestoreKey struct {
	Challenge string    `json:"challenge"`
	Private   []byte    `json:"private"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func homeRestoreKeyFile() string { return filepath.Join(homeRestoreKeyDir, "key.json") }

// makeHomeRestoreRecipient makes the one-time key a restore is sealed to and
// answers with its public half. A newer key replaces an older one, so at most
// one can open a delivery.
func makeHomeRestoreRecipient(command *agentpb.StackKitCommand, now time.Time) ([]byte, error) {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, errors.New("make the one-time key of the restore")
	}
	expires := now.UTC().Add(stackkitcommand.HomeRestoreKeyLifetime)
	raw, err := json.Marshal(homeRestoreKey{Challenge: command.RecipientChallenge, Private: private.Bytes(), ExpiresAt: expires})
	if err != nil {
		return nil, errors.New("encode the one-time key of the restore")
	}
	defer clear(raw)
	if err := os.RemoveAll(homeRestoreKeyDir); err != nil {
		return nil, fmt.Errorf("remove the former key of a restore: %w", err)
	}
	if err := os.Mkdir(homeRestoreKeyDir, 0o700); err != nil {
		return nil, fmt.Errorf("keep the one-time key of the restore: %w", err)
	}
	if err := os.WriteFile(homeRestoreKeyFile(), raw, 0o600); err != nil {
		_ = os.RemoveAll(homeRestoreKeyDir)
		return nil, fmt.Errorf("keep the one-time key of the restore: %w", err)
	}
	return json.Marshal(struct {
		SchemaVersion string                               `json:"schemaVersion"`
		Command       string                               `json:"command"`
		Status        string                               `json:"status"`
		Data          stackkitcommand.HomeRestoreRecipient `json:"data"`
	}{stackKitCommandResultVersion, stackkitcommand.ResultCommandName(command.Operation), "success", stackkitcommand.HomeRestoreRecipient{
		RecipientKey: base64.RawStdEncoding.EncodeToString(private.PublicKey().Bytes()), Challenge: command.RecipientChallenge, ExpiresAt: expires,
	}})
}

// openHomeRestore opens the sealed access to the store of a lost home. The
// key is gone before the envelope is opened: whatever happens next, a second
// delivery needs a new key.
func openHomeRestore(command *agentpb.StackKitCommand, now time.Time) ([]byte, error) {
	raw, err := os.ReadFile(homeRestoreKeyFile())
	if removeErr := os.RemoveAll(homeRestoreKeyDir); removeErr != nil {
		clear(raw)
		return nil, fmt.Errorf("remove the one-time key of the restore: %w", removeErr)
	}
	defer clear(raw)
	if err != nil {
		return nil, errors.New("this server holds no key for the restore; start the restore again")
	}
	var key homeRestoreKey
	if json.Unmarshal(raw, &key) != nil || key.Challenge != command.RecipientChallenge || !now.Before(key.ExpiresAt) {
		clear(key.Private)
		return nil, errors.New("the key for the restore is not valid any more; start the restore again")
	}
	defer clear(key.Private)
	bound, material, err := hostdelivery.Open(key.Private, command.SealedDelivery, now)
	if err != nil {
		return nil, fmt.Errorf("open the delivery for the restore: %w", err)
	}
	if bound.TenantRef != command.DeliveryTenantRef || !strings.HasPrefix(bound.DeliveryRef, stackkitcommand.HomeRestoreDeliveryPrefix) || bound.Operation != hostdelivery.OperationBackupTargetImport ||
		bound.OperationID != command.RecipientChallenge || bound.SiteRef != command.LocalSiteRef || bound.NodeRef != command.LocalNodeRef {
		clear(material)
		return nil, errors.New("the delivery for the restore is meant for another server or command")
	}
	return material, nil
}
