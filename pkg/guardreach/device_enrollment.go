package guardreach

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// Leave room in the DNS label for the five characters in "-base".
var enrollmentPrefix = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,56}[a-z0-9])?$`)

type enrollmentSpec struct {
	Identity struct {
		OwnerKey string          `json:"signInOwnerKey"`
		Override json.RawMessage `json:"signInDomainOverride"`
	} `json:"identity"`
	Network struct {
		Domain struct {
			Base   string `json:"base"`
			Prefix string `json:"subdomainPrefix"`
		} `json:"domain"`
	} `json:"network"`
}

// KeyBoundEnrollment resolves a Hub and Owner fingerprint from the same
// committed deployment. The sign-in site names the Owner key, not the Hub.
// A local Hub is allowed here. This does not register it with Gateway.
func KeyBoundEnrollment(config map[string]any, origin, address string) (hub, fingerprint string, ok bool) {
	// Skip catalog reads for incomplete responses and ordinary sign-in sites.
	if !strings.HasSuffix(origin, signInDomainSuffix) || address == "" {
		return "", "", false
	}
	current, err := json.Marshal(config["stack_spec_v2"])
	if err != nil {
		return "", "", false
	}
	keyed, err := controlplane.CommittedSignInSpec(config)
	if err != nil || len(keyed) == 0 || !currentSignInDocument(config, current, keyed) {
		return "", "", false
	}
	var saved, spec enrollmentSpec
	if json.Unmarshal(current, &saved) != nil || json.Unmarshal(keyed, &spec) != nil ||
		len(saved.Identity.Override) != 0 || len(spec.Identity.Override) != 0 ||
		(saved.Identity.OwnerKey != "" && saved.Identity.OwnerKey != spec.Identity.OwnerKey) {
		return "", "", false
	}
	site, fingerprint, valid := ownerSignInIdentity(spec.Identity.OwnerKey)
	if !valid || origin != "https://"+site {
		return "", "", false
	}
	domain := spec.Network.Domain
	if domain.Base != saved.Network.Domain.Base || !signInOriginHostPattern.MatchString(domain.Base) {
		return "", "", false
	}
	// The hosted rollout saves kombify.me and allocates its flat prefix
	// later. All other layouts carry their complete service zone up front.
	if domain.Base == "kombify.me" {
		if !enrollmentPrefix.MatchString(domain.Prefix) || (saved.Network.Domain.Prefix != "" && saved.Network.Domain.Prefix != domain.Prefix) {
			return "", "", false
		}
	} else if domain.Prefix != "" || saved.Network.Domain.Prefix != "" ||
		(IsLocalOnlyDomain(domain.Base) && domain.Base != "lab.home") ||
		(isManagedSignInOrAddressDomain(domain.Base) && !strings.HasSuffix(domain.Base, ".kombify.me")) {
		return "", "", false
	}
	host := "base." + domain.Base
	if domain.Prefix != "" {
		host = domain.Prefix + "-" + host
	}
	if len(host) > signInOriginHostMaxLen || !signInOriginHostPattern.MatchString(host) {
		return "", "", false
	}
	hub = "https://" + host
	if address != hub+"#okf="+fingerprint {
		return "", "", false
	}
	return hub, fingerprint, true
}

// The live answer must match the key in the current document itself or a
// native representation explicitly bound to it. Never reuse the key
// from an unrelated historical setup, even when it belonged to this stack.
func currentSignInDocument(config map[string]any, current, keyed []byte) bool {
	sourceDigest, err := controlplane.CommittedStackSpecDigest(current)
	if err != nil {
		return false
	}
	keyedDigest, err := controlplane.CommittedStackSpecDigest(keyed)
	if err != nil {
		return false
	}
	if sourceDigest == keyedDigest {
		return true
	}
	versions, err := controlplane.CommittedStackSpecCanonicals(config, current)
	return err == nil && slices.ContainsFunc(versions, func(v []byte) bool { return bytes.Equal(v, keyed) })
}
