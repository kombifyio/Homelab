package httpguard

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type accessManifest struct {
	SchemaVersion   string                         `json:"schemaVersion"`
	StackKit        string                         `json:"stackkit"`
	StackKitVersion string                         `json:"stackkitVersion"`
	Version         string                         `json:"version"`
	Mode            string                         `json:"mode"`
	Domain          string                         `json:"domain"`
	SignInOriginURL string                         `json:"signInOriginUrl"`
	ClientTrust     *accessManifestClientTrust     `json:"clientTrust"`
	Services        []accessManifestService        `json:"services"`
	RuntimeServices []accessManifestRuntimeService `json:"runtime_services"`
}

type accessManifestClientTrust struct {
	CAFingerprint   string `json:"caFingerprint"`
	ResolverAddress string `json:"resolverAddress"`
}

// homeNames is nil for a home that opens under public names and certificates.
func (m accessManifest) homeNames() *HomeNames {
	if m.ClientTrust == nil {
		return nil
	}
	fingerprint, ok := strings.CutPrefix(strings.TrimSpace(m.ClientTrust.CAFingerprint), "SHA256:")
	address := strings.TrimSpace(m.ClientTrust.ResolverAddress)
	if !ok || address == "" {
		return nil
	}
	return &HomeNames{Address: address, CASHA256: strings.ToLower(strings.ReplaceAll(fingerprint, ":", ""))}
}

type accessManifestService struct {
	Key            string   `json:"key"`
	Name           string   `json:"name"`
	DisplayName    string   `json:"displayName"`
	URL            string   `json:"url"`
	DesiredState   string   `json:"desiredState"`
	AllowedActions []string `json:"allowedActions"`
	EvidenceRef    string   `json:"evidenceRef"`
}

type accessManifestRuntimeService struct {
	ServiceKey             string                        `json:"service_key"`
	ApplicationKey         string                        `json:"application_key"`
	DisplayName            string                        `json:"display_name"`
	Role                   string                        `json:"role"`
	Lifecycle              string                        `json:"lifecycle"`
	OperationalImpact      string                        `json:"operational_impact"`
	RuntimeIdentity        accessManifestRuntimeIdentity `json:"runtime_identity"`
	InternalAddress        string                        `json:"internal_address"`
	ApplicationDisplayName string                        `json:"-"`
}

type accessManifestRuntimeIdentity struct {
	Kind       string `json:"kind"`
	Adapter    string `json:"adapter"`
	RuntimeRef string `json:"runtime_ref"`
	Project    string `json:"project"`
	File       string `json:"file"`
	Deployment string `json:"deployment"`
	Service    string `json:"service"`
	Unit       string `json:"unit"`
}

func readFirstAccessManifest(paths []string, read func(string) ([]byte, error)) (accessManifest, error) {
	if read == nil {
		read = os.ReadFile
	}
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		data, err := read(filepath.Clean(path))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return accessManifest{}, fmt.Errorf("read access manifest: %w", err)
		}
		var manifest accessManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return accessManifest{}, fmt.Errorf("parse access manifest: %w", err)
		}
		switch strings.TrimSpace(manifest.SchemaVersion) {
		case "", "stackkit.access-manifest/v2", "stackkit.access-manifest/v3":
		default:
			return accessManifest{}, fmt.Errorf("parse access manifest: unsupported schema version %q", manifest.SchemaVersion)
		}
		return manifest, nil
	}
	return accessManifest{}, os.ErrNotExist
}

// ownName reports whether hostname is one of this home: its domain, a name under
// it or the address it signs people in at.
func (m accessManifest) ownName(hostname string) bool {
	name := func(value string) string {
		return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	}
	hostname = name(hostname)
	if domain := name(m.Domain); domain != "" && (hostname == domain || strings.HasSuffix(hostname, "."+domain)) {
		return true
	}
	signIn, err := url.Parse(strings.TrimSpace(m.SignInOriginURL))
	return err == nil && signIn.Hostname() != "" && hostname == name(signIn.Hostname())
}

// personURL is the address a person opens service at. A passkey works only at
// the address the home signs people in at, so its Pocket ID opens there and not
// at its other name in the home.
func (m accessManifest) personURL(service accessManifestService, probed *url.URL) string {
	signIn, err := url.Parse(strings.TrimSpace(m.SignInOriginURL))
	if err == nil && signIn.Scheme == "https" && signIn.Host != "" && signIn.User == nil &&
		strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(firstNonEmpty(service.Key, service.Name))) == "pocketid" {
		return signIn.String()
	}
	return probed.String()
}

// DefaultAccessManifestFiles lists where StackKits writes the access manifest.
// The privileged executor reads exactly these files for an unprivileged Guard.
func DefaultAccessManifestFiles() []string { return defaultAccessManifestFiles() }

func defaultAccessManifestFiles() []string {
	paths := []string{
		"/opt/stackkit/.stackkit/access.json",
		"/root/my-homelab/.stackkit/access.json",
		"/var/lib/stackkit/.stackkit/access.json",
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, "my-homelab", ".stackkit", "access.json"))
	}
	return paths
}
