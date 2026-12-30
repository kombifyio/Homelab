package stackkitrelease

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// The marker is emitted by the executable's binary-capabilities command. It
// is read from the same bytes whose digest is checked against the exact pin.
const verifyPlanManifest = `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.verify.expected-plan-hash.v1"]}:end-stackkit.binary-capabilities`

// rilPrimitiveManifest declares that each executor-bound StackKits command
// refuses a different --expected-ril-primitive-hash for its own primitive.
const rilPrimitiveManifest = `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.ril-primitive-hash.v2"]}:end-stackkit.binary-capabilities`

// The service entry point can resolve to either controller on the node.
// Neither the release version nor a matching primitive hash proves that
// both paths honor a stop recorded after the server last saw inventory.
const serviceOwnerStopManifest = `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.service.restart-respects-stop.v1"]}:end-stackkit.binary-capabilities`
const adoptedOwnerStopManifest = `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.adoption.restart-respects-stop.v1"]}:end-stackkit.binary-capabilities`

// Candidate result v2 applies the full compiler to unbound imports and reports
// compiler provenance for safely refreshing an unqueued import.
const candidateValidationManifest = `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.resolve.candidate-result.v2"]}:end-stackkit.binary-capabilities`

// The owner proves a login of their own with a command on the server. Only an
// executable that knows this command may be named to them.
const confirmAccessManifest = `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.host.confirm-access.v1"]}:end-stackkit.binary-capabilities`

// One marker per executor-bound primitive carries its catalog contract hash.
var rilPrimitiveHashPattern = regexp.MustCompile(`stackkit\.ril-primitive-contract/v2:([a-z0-9][a-z0-9-]{0,63}):(sha256:[a-f0-9]{64}):end-stackkit\.ril-primitive-contract`)

const rilPrimitiveHashMarkerMaxLength = len("stackkit.ril-primitive-contract/v2:") + 64 + len(":sha256:") + 64 + len(":end-stackkit.ril-primitive-contract")

type capabilityScanner struct {
	tail         []byte
	matches      int
	rilMatches   int
	serviceStops int
	adoptedStops int
	candidates   int
	ownAccess    int
	rilCounts    map[string]int
	rilHashes    map[string]string
}

func (s *capabilityScanner) Write(p []byte) (int, error) {
	n := len(p)
	data := append(s.tail, p...)
	countNew := func(marker []byte) int {
		count := 0
		for start := 0; start < len(data); {
			i := bytes.Index(data[start:], marker)
			if i < 0 {
				break
			}
			i += start
			if i+len(marker) > len(s.tail) {
				count++
			}
			start = i + 1
		}
		return count
	}
	s.matches += countNew([]byte(verifyPlanManifest))
	s.rilMatches += countNew([]byte(rilPrimitiveManifest))
	s.serviceStops += countNew([]byte(serviceOwnerStopManifest))
	s.adoptedStops += countNew([]byte(adoptedOwnerStopManifest))
	s.candidates += countNew([]byte(candidateValidationManifest))
	s.ownAccess += countNew([]byte(confirmAccessManifest))
	for _, loc := range rilPrimitiveHashPattern.FindAllSubmatchIndex(data, -1) {
		if loc[1] > len(s.tail) {
			if s.rilCounts == nil {
				s.rilCounts, s.rilHashes = map[string]int{}, map[string]string{}
			}
			id := string(data[loc[2]:loc[3]])
			s.rilCounts[id]++
			s.rilHashes[id] = string(data[loc[4]:loc[5]])
		}
	}
	keep := max(len(verifyPlanManifest), len(rilPrimitiveManifest), len(serviceOwnerStopManifest),
		len(adoptedOwnerStopManifest), len(candidateValidationManifest), len(confirmAccessManifest), rilPrimitiveHashMarkerMaxLength) - 1
	if len(data) > keep {
		data = data[len(data)-keep:]
	}
	s.tail = append(s.tail[:0], data...)
	return n, nil
}

// qualifiedRILHashes returns id -> contract hash only when the capability is
// declared exactly once and every primitive marker occurs exactly once; any
// ambiguity qualifies none.
func (s *capabilityScanner) qualifiedRILHashes() map[string]string {
	if s.rilMatches != 1 || len(s.rilCounts) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.rilCounts))
	for id, count := range s.rilCounts {
		if count != 1 {
			return nil
		}
		out[id] = s.rilHashes[id]
	}
	return out
}

func (s *capabilityScanner) fileDigest(sum []byte, size int64) fileDigest {
	return fileDigest{
		sha256: hex.EncodeToString(sum), size: size, verifyExpectedPlan: s.matches == 1,
		restartOwnerStop:    s.serviceStops == 1 && s.adoptedStops == 1,
		candidateValidation: s.candidates == 1,
		confirmAccess:       s.ownAccess == 1,
		rilPrimitiveHashes:  s.qualifiedRILHashes(),
	}
}

// VerifyExpectedPlanSupported is true only when authenticated executable bytes
// from this resolved release carry the source-bound capability declaration.
func (release Release) VerifyExpectedPlanSupported() bool { return release.verifyExpectedPlan }

// CandidateValidationSupported reports whether the pinned executable implements
// the complete candidate validation contract.
func (release Release) CandidateValidationSupported() bool { return release.candidateValidation }

// ConfirmAccessSupported reports whether the authenticated executable knows the
// command with which the owner proves a login of their own.
func (release Release) ConfirmAccessSupported() bool { return release.confirmAccess }

// ManagedRestartSupported is deliberately stricter than explicit service
// control. Only the authenticated executable supplies these declarations.
func (release Release) ManagedRestartSupported() bool {
	hash, ok := strings.CutPrefix(release.RILPrimitiveHash("restart-service"), "sha256:")
	return ok && sha256Pattern.MatchString(hash) && release.verifyExpectedPlan && release.restartOwnerStop
}

// RILPrimitiveHash is the contract hash the authenticated executable declares
// for one executor-bound primitive, or "" unless it is qualified.
func (release Release) RILPrimitiveHash(id string) string {
	if _, ok := primitives.Lookup(id); !ok {
		return ""
	}
	return release.rilPrimitiveHashes[id]
}

// RILPrimitiveSupported reports whether the authenticated executable carries
// a qualified contract hash for exactly this executor-bound primitive.
func (release Release) RILPrimitiveSupported(id string) bool {
	return release.RILPrimitiveHash(id) != ""
}

// verifyCapabilitiesBinary accepts only bytes matching the authenticated Guard
// release identity; absent image data never grants the capability.
func verifyCapabilitiesBinary(path, signedDigest string) (fileDigest, error) {
	binary, err := digestRegularFile(path, maxExecutableBytes)
	if os.IsNotExist(err) {
		return fileDigest{}, nil
	}
	if err != nil {
		return fileDigest{}, fmt.Errorf("verify capability binary: %w", err)
	}
	if binary.sha256 != signedDigest {
		return fileDigest{}, fmt.Errorf("capability binary differs from signed managed runtime")
	}
	return binary, nil
}
