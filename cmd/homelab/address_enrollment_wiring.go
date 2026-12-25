package main

import (
	"os"

	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/workerauth"
)

// addressEnrollment gives homes on a person's own server their kombify.me
// address. It needs kombify Cloud, where the person's account confirms the
// address, and the Wallet, which delivers the registration to the server. Nil
// otherwise: such a home then needs a domain or stays at home.
func addressEnrollment(deps routeDeps) *meenrollment.Service {
	if !deps.startup.cfg.DeploymentMode.IsSaaS() || !kombifyme.InstallZonesEnabled() || !deps.wallet.Enabled() {
		return nil
	}
	if _, ok, err := kombifywallet.HostAuthorityFromEnv(os.Getenv); err != nil || !ok {
		return nil
	}
	cli, err := specv2.NewCLIValidatorFromEnv()
	if err != nil || cli == nil {
		deps.log.Warn("address_enrollment_unavailable", "error", err)
		return nil
	}
	return meenrollment.New(workerauth.SecretFromEnv(), cli.Binary)
}
