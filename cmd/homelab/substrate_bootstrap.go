package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/substrate"
)

const (
	defaultSubstrateUser           = "kombify-substrate@pve"
	defaultSubstrateTokenID        = "guard"
	defaultSubstrateRole           = "KombifySubstrate"
	defaultSubstrateTokenFile      = "/etc/homelab/proxmox-token"
	defaultSubstrateMinGuestID     = 9000
	defaultSubstrateMaxGuestID     = 9099
	defaultSubstrateStagingStorage = "local"
	maxBootstrapGuestRangeSize     = 256
)

// substrateRolePrivileges is the minimal Proxmox privilege set required by
// internal/substrate without cluster admin, shell console or permission-edit rights.
const substrateRolePrivileges = "Datastore.AllocateSpace,Datastore.AllocateTemplate,Datastore.Audit,SDN.Use,Sys.Audit,VM.Allocate,VM.Audit,VM.Config.CPU,VM.Config.Cloudinit,VM.Config.Disk,VM.Config.HWType,VM.Config.Memory,VM.Config.Network,VM.Config.Options,VM.Monitor,VM.PowerMgmt"

var (
	pveSimpleIdentRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	pveUserRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}@pve$`)
)

type substrateBootstrapSummary struct {
	Status         string   `json:"status"`
	Node           string   `json:"node"`
	ConfigPath     string   `json:"config_path"`
	TokenFile      string   `json:"token_file"`
	MinGuestID     int      `json:"min_guest_id"`
	MaxGuestID     int      `json:"max_guest_id"`
	StagingStorage string   `json:"staging_storage,omitempty"`
	DiskStorages   []string `json:"disk_storages,omitempty"`
}

func validateBootstrapInputs(nodeName, pveUser, tokenID, role, stagingStorage string, minID, maxID int) error {
	if !pveSimpleIdentRE.MatchString(nodeName) {
		return errors.New("substrate bootstrap: invalid Proxmox node name")
	}
	if !pveUserRE.MatchString(pveUser) || !strings.HasPrefix(strings.ToLower(pveUser), "kombify-") {
		return errors.New("substrate bootstrap: user must be a dedicated kombify-*@pve account")
	}
	if !pveSimpleIdentRE.MatchString(tokenID) {
		return errors.New("substrate bootstrap: invalid Proxmox token id")
	}
	if !pveSimpleIdentRE.MatchString(role) || !strings.HasPrefix(role, "Kombify") {
		return errors.New("substrate bootstrap: role must be a dedicated Kombify* role")
	}
	if stagingStorage != "" && !pveSimpleIdentRE.MatchString(stagingStorage) {
		return errors.New("substrate bootstrap: invalid staging storage id")
	}
	if minID < 100 || maxID > 999999999 || minID > maxID {
		return errors.New("substrate bootstrap: guest id range must satisfy 100 <= min-guest-id <= max-guest-id <= 999999999")
	}
	if maxID-minID+1 > maxBootstrapGuestRangeSize {
		return fmt.Errorf("substrate bootstrap: guest id range exceeds maximum of %d reserved IDs", maxBootstrapGuestRangeSize)
	}
	return nil
}

func runSubstrateBootstrap(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("substrate bootstrap", flag.ContinueOnError)
	configPath := flags.String("config", "/var/lib/kombify/substrate.json", "node-local configuration file")
	node := flags.String("node", "", "Proxmox node name (auto-detected when omitted)")
	tokenFile := flags.String("token-file", defaultSubstrateTokenFile, "node-local scoped API token file (0600)")
	certificateFile := flags.String("certificate-file", "/etc/pve/local/pve-ssl.pem", "locally trusted API leaf certificate")
	pveUser := flags.String("user", defaultSubstrateUser, "dedicated scoped Proxmox API user (kombify-*@pve)")
	tokenID := flags.String("token-id", defaultSubstrateTokenID, "Proxmox API token id")
	role := flags.String("role", defaultSubstrateRole, "dedicated Proxmox role name (Kombify*)")
	minID := flags.Int("min-guest-id", defaultSubstrateMinGuestID, "first id in the reserved guest range")
	maxID := flags.Int("max-guest-id", defaultSubstrateMaxGuestID, "last id in the reserved guest range")
	stagingStorage := flags.String("staging-storage", defaultSubstrateStagingStorage, "local dir storage for verified image imports and cloud-init snippets")
	prepareStorage := flags.Bool("prepare-storage", true, "ensure staging dir storage enables import, snippets and vztmpl without removing existing content")
	force := flags.Bool("force", false, "overwrite an existing substrate configuration file and rotate token if missing")
	if err := flags.Parse(args); err != nil {
		return err
	}

	// If configuration already exists and --force is not set, fail fast rather
	// than mutating Proxmox roles/tokens only to hit EEXIST on config write.
	if !*force {
		if info, statErr := os.Lstat(*configPath); statErr == nil {
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("substrate bootstrap: existing config path must be a regular non-symlink file")
			}
			existing, err := substrate.LoadConfig(*configPath)
			if err != nil {
				return fmt.Errorf("existing substrate config is invalid (inspect or rerun with --force): %w", err)
			}
			client, err := substrate.NewClient(existing)
			if err != nil {
				return fmt.Errorf("existing substrate config failed client init (inspect or rerun with --force): %w", err)
			}
			inv, err := client.Inventory(ctx)
			if err != nil {
				return fmt.Errorf("existing substrate config failed Proxmox API verification (inspect or rerun with --force): %w", err)
			}
			if *prepareStorage {
				if *stagingStorage != "" && !pveSimpleIdentRE.MatchString(*stagingStorage) {
					return errors.New("substrate bootstrap: invalid staging storage id")
				}
				if err := ensureSubstrateStagingStorage(ctx, inv, *stagingStorage); err != nil {
					return err
				}
				if refreshed, refErr := client.Inventory(ctx); refErr == nil {
					inv = refreshed
				}
			}
			return emitBootstrapSummary("already_configured", existing, *configPath, inv)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
	}

	nodeName := strings.TrimSpace(*node)
	if nodeName == "" {
		detected, err := detectProxmoxNodeName()
		if err != nil {
			return err
		}
		nodeName = detected
	}
	if err := validateBootstrapInputs(nodeName, *pveUser, *tokenID, *role, *stagingStorage, *minID, *maxID); err != nil {
		return err
	}

	if err := ensureProxmoxRoleUser(ctx, *pveUser, *role); err != nil {
		return err
	}
	fullTokenID, err := ensureProxmoxTokenFile(ctx, *pveUser, *tokenID, *tokenFile, *force)
	if err != nil {
		return err
	}
	if err := ensureProxmoxScopedACLs(ctx, nodeName, *pveUser, fullTokenID, *role, *minID, *maxID); err != nil {
		return err
	}

	digest, err := readCertificateSHA256(*certificateFile)
	if err != nil {
		return err
	}
	cfg := substrate.Config{
		Endpoint:          "https://127.0.0.1:8006",
		Node:              nodeName,
		TokenFile:         *tokenFile,
		CertificateSHA256: digest,
		MinGuestID:        *minID,
		MaxGuestID:        *maxID,
	}
	client, err := substrate.NewClient(cfg)
	if err != nil {
		return err
	}
	inv, err := client.Inventory(ctx)
	if err != nil {
		return fmt.Errorf("verify bootstrapped substrate token: %w", err)
	}
	if *prepareStorage {
		if err := ensureSubstrateStagingStorage(ctx, inv, *stagingStorage); err != nil {
			return err
		}
		if refreshed, refErr := client.Inventory(ctx); refErr == nil {
			inv = refreshed
		}
	}
	if err := writeSubstrateConfigFile(*configPath, cfg, *force); err != nil {
		return err
	}
	return emitBootstrapSummary("bootstrapped", cfg, *configPath, inv)
}

func readCertificateSHA256(certificateFile string) (string, error) {
	encoded, err := os.ReadFile(certificateFile) // #nosec G703 -- certificate path is the operator CLI flag of the substrate command
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(encoded)
	if block == nil {
		return "", errors.New("API certificate is not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(digest[:]), nil
}

func detectProxmoxNodeName() (string, error) {
	if target, err := os.Readlink("/etc/pve/local"); err == nil {
		base := filepath.Base(filepath.Clean(target))
		if pveSimpleIdentRE.MatchString(base) && base != "local" {
			return base, nil
		}
	}
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("detect Proxmox node name: %w", err)
	}
	short := strings.SplitN(strings.TrimSpace(host), ".", 2)[0]
	if !pveSimpleIdentRE.MatchString(short) {
		return "", errors.New("substrate bootstrap: unable to determine Proxmox node name; pass --node")
	}
	return short, nil
}

func runPVECommand(ctx context.Context, binary string, quietStdout bool, args ...string) ([]byte, error) {
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("%s not found on PATH (run on a Proxmox VE host): %w", binary, err)
	}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- fixed Proxmox admin binary with validated arguments
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" && !quietStdout {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return stdout.Bytes(), fmt.Errorf("%s %s: %w (%s)", binary, strings.Join(args, " "), err, detail)
		}
		return stdout.Bytes(), fmt.Errorf("%s %s: %w", binary, strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func ensureProxmoxRoleUser(ctx context.Context, user, role string) error {
	if _, err := runPVECommand(ctx, "pveum", false, "role", "add", role, "-privs", substrateRolePrivileges); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return err
		}
		if _, modErr := runPVECommand(ctx, "pveum", false, "role", "modify", role, "-privs", substrateRolePrivileges); modErr != nil {
			return modErr
		}
	}
	if _, err := runPVECommand(ctx, "pveum", false, "user", "add", user, "--comment", "kombify substrate Guard"); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return err
		}
	}
	return nil
}

// ensureProxmoxScopedACLs binds the minimal role strictly to the selected node,
// storage/SDN paths and each reserved VM ID in [minID, maxID] for both the
// dedicated user and its privilege-separated API token (privsep=1). Customer
// VMs outside the reserved ID range receive no grant.
func ensureProxmoxScopedACLs(ctx context.Context, nodeName, user, fullTokenID, role string, minID, maxID int) error {
	paths := make([]string, 0, 3+(maxID-minID+1))
	paths = append(paths, "/nodes/"+nodeName, "/storage", "/sdn")
	for id := minID; id <= maxID; id++ {
		paths = append(paths, "/vms/"+strconv.Itoa(id))
	}
	for _, aclPath := range paths {
		if _, err := runPVECommand(ctx, "pveum", false, "acl", "modify", aclPath, "--users", user, "--tokens", fullTokenID, "--roles", role); err != nil {
			return err
		}
	}
	return nil
}

func ensureProxmoxTokenFile(ctx context.Context, user, tokenID, tokenFile string, rotate bool) (string, error) {
	expectedFullID := user + "!" + tokenID
	if !rotate {
		if info, err := os.Lstat(tokenFile); err == nil {
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return "", errors.New("substrate bootstrap: token file must be a regular non-symlink file")
			}
			if data, readErr := os.ReadFile(tokenFile); readErr == nil && strings.TrimSpace(string(data)) != "" { // #nosec G703 -- token path is validated operator CLI flag
				if info.Mode().Perm()&0077 != 0 {
					if chmodErr := os.Chmod(tokenFile, 0600); chmodErr != nil { // #nosec G703 -- hardening existing token file permissions to 0600
						return "", chmodErr
					}
				}
				return expectedFullID, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	out, err := runPVECommand(ctx, "pveum", true, "user", "token", "add", user, tokenID, "--privsep", "1", "--output-format", "json")
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "already exists") {
		if _, rmErr := runPVECommand(ctx, "pveum", false, "user", "token", "remove", user, tokenID); rmErr != nil {
			return "", rmErr
		}
		out, err = runPVECommand(ctx, "pveum", true, "user", "token", "add", user, tokenID, "--privsep", "1", "--output-format", "json")
	}
	if err != nil {
		return "", err
	}
	var parsed struct {
		FullTokenID string `json:"full-tokenid"`
		Value       string `json:"value"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil || strings.TrimSpace(parsed.Value) == "" {
		return "", errors.New("substrate bootstrap: failed to parse Proxmox API token output")
	}
	fullID := strings.TrimSpace(parsed.FullTokenID)
	if fullID == "" {
		fullID = expectedFullID
	}
	if err := writeAtomicSecretFile(tokenFile, []byte(fullID+"="+strings.TrimSpace(parsed.Value)+"\n")); err != nil {
		return "", err
	}
	return fullID, nil
}

// writeAtomicSecretFile writes a mode-0600 file via a private temporary file in
// the destination directory and atomic rename, avoiding both pre-existing loose
// permissions and symlink races.
func writeAtomicSecretFile(destPath string, content []byte) error {
	if info, err := os.Lstat(destPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("substrate bootstrap: destination path must not be a symlink or directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0700); err != nil { // #nosec G703 -- operator CLI flag directory created mode 0700
		return err
	}
	tmp, err := os.CreateTemp(dir, ".kombify-secret-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, destPath)
}

func mergeStorageContent(existing string, required []string) (string, bool) {
	seen := map[string]bool{}
	var items []string
	for _, part := range strings.Split(existing, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			items = append(items, trimmed)
		}
	}
	changed := false
	for _, req := range required {
		if !seen[req] {
			seen[req] = true
			items = append(items, req)
			changed = true
		}
	}
	sort.Strings(items)
	return strings.Join(items, ","), changed
}

func ensureSubstrateStagingStorage(ctx context.Context, inv substrate.Inventory, preferred string) error {
	var target *substrate.Storage
	for i := range inv.Storage {
		s := inv.Storage[i]
		if s.Active != 1 || (s.Type != "" && s.Type != "dir") {
			continue
		}
		if preferred != "" && s.ID == preferred {
			copy := s
			target = &copy
			break
		}
		if preferred == "" && target == nil {
			copy := s
			target = &copy
		}
	}
	if target == nil {
		if preferred != "" {
			return fmt.Errorf("substrate bootstrap: active local dir staging storage %q not found (pass --staging-storage or --prepare-storage=false)", preferred)
		}
		return errors.New("substrate bootstrap: no active local dir staging storage found (pass --staging-storage or --prepare-storage=false)")
	}
	if !pveSimpleIdentRE.MatchString(target.ID) {
		return errors.New("substrate bootstrap: unsafe staging storage identifier")
	}
	merged, changed := mergeStorageContent(target.Content, []string{"import", "snippets", "vztmpl"})
	if !changed {
		return nil
	}
	_, err := runPVECommand(ctx, "pvesm", false, "set", target.ID, "--content", merged)
	return err
}

func writeSubstrateConfigFile(configPath string, cfg substrate.Config, force bool) error {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if force {
		return writeAtomicSecretFile(configPath, encoded)
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil { // #nosec G703 -- operator CLI flag directory created mode 0700
		return err
	}
	file, err := os.OpenFile(configPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // #nosec G703 -- operator CLI flag created exclusively mode 0600
	if err != nil {
		return err
	}
	if _, err = file.Write(encoded); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func emitBootstrapSummary(status string, cfg substrate.Config, configPath string, inv substrate.Inventory) error {
	summary := substrateBootstrapSummary{
		Status:     status,
		Node:       cfg.Node,
		ConfigPath: configPath,
		TokenFile:  cfg.TokenFile,
		MinGuestID: cfg.MinGuestID,
		MaxGuestID: cfg.MaxGuestID,
	}
	for _, s := range inv.Storage {
		if s.Active != 1 {
			continue
		}
		content := "," + s.Content + ","
		if strings.Contains(content, ",images,") {
			summary.DiskStorages = append(summary.DiskStorages, s.ID)
		}
		if (s.Type == "" || s.Type == "dir") && strings.Contains(content, ",import,") && strings.Contains(content, ",snippets,") {
			if summary.StagingStorage == "" || s.ID == "local" {
				summary.StagingStorage = s.ID
			}
		}
	}
	sort.Strings(summary.DiskStorages)
	return json.NewEncoder(os.Stdout).Encode(summary)
}
