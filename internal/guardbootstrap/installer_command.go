package guardbootstrap

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/privatechannel"
)

// ErrInvalidBinaryPins means the supplied HOMELAB_BINARY_SHA256 pin string
// does not match the canonical arch=<64-hex-sha256> list format.
var ErrInvalidBinaryPins = errors.New("guardbootstrap: binary SHA-256 pins are invalid")

var binaryPinsPattern = regexp.MustCompile(`^[a-z0-9]+=[0-9a-f]{64}(,[a-z0-9]+=[0-9a-f]{64})*$`)

// ValidateBinaryPins verifies an optional HOMELAB_BINARY_SHA256 value
// ("amd64=<sha256>,arm64=<sha256>"). An empty value is allowed when no signed
// release pins apply; any non-empty value must strictly match the canonical
// format so untrusted characters can never reach a remote shell command.
func ValidateBinaryPins(pins string) (string, error) {
	pins = strings.TrimSpace(pins)
	if pins == "" {
		return "", nil
	}
	if !binaryPinsPattern.MatchString(pins) {
		return "", ErrInvalidBinaryPins
	}
	return pins, nil
}

// RenderInstallerCommand returns the remote enrollment command the control
// plane runs over SSH: curl the control plane's install.sh and run it with the
// pairing capability in KOMBI_TOKEN. The capability is not part of the command:
// the command reads it from standard input, which the SSH session feeds, so it
// never appears in the argument list of the remote shell or of sudo (where any
// local user could read it from /proc/<pid>/cmdline). The result is safe to
// execute over SSH on a Linux target.
//
// lanPin is the certificate pin of the private-LAN bridge of a Homelab that
// runs on a computer at home. With it the origin must be that bridge, and curl
// and the installer trust exactly the pinned key, as in the command a person
// pastes (tunnel.RegistryURLResolver.GenerateInstallCommand). It is empty for
// every other control plane.
func RenderInstallerCommand(serverURL, lanPin string) (string, error) {
	return RenderInstallerCommandWithPins(serverURL, lanPin, "")
}

// RenderInstallerCommandWithPins behaves like RenderInstallerCommand and also
// pins HOMELAB_BINARY_SHA256 when binaryPins is non-empty so install.sh
// refuses any Guard binary whose SHA-256 does not match the verified release.
func RenderInstallerCommandWithPins(serverURL, lanPin, binaryPins string) (string, error) {
	const readToken = "set -o pipefail; IFS= read -r KOMBI_TOKEN || { echo 'the pairing capability was not provided' >&2; exit 1; }; export KOMBI_TOKEN; "
	var err error
	binaryPins, err = ValidateBinaryPins(binaryPins)
	if err != nil {
		return "", err
	}
	pinEnv := ""
	if binaryPins != "" {
		pinEnv = " HOMELAB_BINARY_SHA256=" + shellQuote(binaryPins)
	}
	var command string
	if lanPin = strings.TrimSpace(lanPin); lanPin != "" {
		origin, err := privatechannel.NormalizeLANOrigin(serverURL)
		if err != nil {
			return "", err
		}
		if _, err := privatechannel.ParsePin(lanPin); err != nil {
			return "", err
		}
		command = readToken + fmt.Sprintf(
			"curl -fsSL --proto '=https' --max-redirs 0 --connect-timeout 10 --retry 3 --retry-connrefused --retry-delay 3 --insecure --pinnedpubkey %s %s | KOMBI_SERVER=%s KOMBI_PRIVATE_LAN_PIN=%s%s HOMELAB_AS_SERVICE=1 bash",
			shellQuote(lanPin), shellQuote(origin+"/install.sh"), shellQuote(origin), shellQuote(lanPin), pinEnv,
		)
	} else {
		origin, err := enrollmentOrigin(serverURL)
		if err != nil {
			return "", err
		}
		command = readToken + fmt.Sprintf(
			"curl -fsSL --retry 5 --retry-connrefused --retry-delay 10 %s | KOMBI_SERVER=%s%s bash",
			shellQuote(origin+"/install.sh"), shellQuote(origin), pinEnv,
		)
	}
	if strings.ContainsAny(command, "\"\\\n\r") {
		return "", ErrUnrenderablePayload
	}
	return command, nil
}

// InstallerStdin is what the SSH session sends to the command of
// RenderInstallerCommand: the validated pairing capability and a newline.
func InstallerStdin(pairingToken string) (string, error) {
	token := strings.TrimSpace(pairingToken)
	parsed, parseErr := pairingtoken.Parse(token)
	if parseErr != nil || parsed.Legacy || parsed.TenantID == "" {
		return "", ErrInvalidPairingToken
	}
	return token + "\n", nil
}

// RenderReachCheck returns the read-only command that shows whether a server
// reaches the private-LAN bridge of this Homelab. It downloads the installer
// to nowhere and runs nothing.
func RenderReachCheck(serverURL, lanPin string) (string, error) {
	origin, err := privatechannel.NormalizeLANOrigin(serverURL)
	if err != nil {
		return "", err
	}
	if _, err := privatechannel.ParsePin(lanPin); err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"curl -fsS --proto '=https' --max-redirs 0 --connect-timeout 5 --max-time 8 -o /dev/null --insecure --pinnedpubkey %s %s",
		shellQuote(strings.TrimSpace(lanPin)), shellQuote(origin+"/install.sh"),
	), nil
}

func enrollmentOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ErrInsecureServerURL
	}
	if origin, err := normalizeOrigin(raw); err == nil {
		return origin, nil
	}
	if origin := config.SanitizeOrigin(raw); origin != "" {
		return strings.TrimSuffix(origin, "/"), nil
	}
	return "", ErrInsecureServerURL
}
