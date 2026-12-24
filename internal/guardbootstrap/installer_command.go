package guardbootstrap

import (
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/privatechannel"
)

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
	const readToken = "set -o pipefail; IFS= read -r KOMBI_TOKEN || { echo 'the pairing capability was not provided' >&2; exit 1; }; export KOMBI_TOKEN; "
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
			"curl -fsSL --proto '=https' --max-redirs 0 --connect-timeout 10 --retry 3 --retry-connrefused --retry-delay 3 --insecure --pinnedpubkey %s %s | KOMBI_SERVER=%s KOMBI_PRIVATE_LAN_PIN=%s HOMELAB_AS_SERVICE=1 bash",
			shellQuote(lanPin), shellQuote(origin+"/install.sh"), shellQuote(origin), shellQuote(lanPin),
		)
	} else {
		origin, err := enrollmentOrigin(serverURL)
		if err != nil {
			return "", err
		}
		command = readToken + fmt.Sprintf(
			"curl -fsSL --retry 5 --retry-connrefused --retry-delay 10 %s | KOMBI_SERVER=%s bash",
			shellQuote(origin+"/install.sh"), shellQuote(origin),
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
