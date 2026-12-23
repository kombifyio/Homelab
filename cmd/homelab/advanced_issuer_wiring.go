package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/executioncustody"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
)

// advancedCapabilityIssuer opens the installation's Advanced issuer. Without
// it every managed rollout fails closed at the trust-import step, because a
// Homelab rollout without Advanced Mode is a defect; the boot continues so
// the rest of the control plane stays available.
func advancedCapabilityIssuer(ctx context.Context, cfg *config.Config, boot *v2Boot, log *logger.Logger) jobs.AdvancedIssuer {
	if boot == nil || boot.db == nil {
		return nil
	}
	mode, err := advancedIssuerCustodyMode()
	if err != nil {
		if log != nil {
			log.Error("advanced_issuer_unavailable", "error", err)
		}
		return nil
	}
	// A deployment beside this one may delegate to native Execution; it never
	// opens local installation signing custody, regardless of a leftover URL.
	if config.SecondaryChannel() && mode != advancedIssuerCustodyRemote {
		if log != nil {
			log.Info("advanced_issuer_not_served", "reason", "secondary_release_channel")
		}
		return nil
	}
	if mode == advancedIssuerCustodyApplication {
		// A self-hosted installation serves and signs through its one database
		// login; its preparation grants that login the key. For a hosted runtime
		// this is the bridge until its purpose bindings exist (ix4h.1).
		issuer, err := advancedissuer.Open(ctx, boot.db, auth.GetEncryptor())
		if err != nil {
			if log != nil {
				log.Error("advanced_issuer_unavailable", "error", err)
			}
			return nil
		}
		if log != nil && !hostedRuntime(cfg) {
			log.Info("advanced_issuer_ready", "issuer_id", issuer.IssuerID(), "key_id", issuer.KeyID(), "custody", "application")
		} else if log != nil {
			log.Warn("advanced_issuer_application_custody", "issuer_id", issuer.IssuerID(), "key_id", issuer.KeyID(),
				"reason", "no signing custody binding; set "+envAdvancedIssuerCustody+"=bound after governed preparation")
		}
		return issuer
	}
	if mode == advancedIssuerCustodyRemote {
		if config.SecondaryChannel() {
			// A deployment beside this one depends on no other host (D-2026-10-30-04).
			if log != nil {
				log.Warn("advanced_issuer_unavailable", "reason", "early_access_has_no_execution_host")
			}
			return nil
		}
		issuer, err := executioncustody.OpenRemote(ctx)
		if err != nil {
			if log != nil {
				log.Error("advanced_issuer_unavailable", "error", err)
			}
			return nil
		}
		if log != nil {
			log.Info("advanced_issuer_ready", "issuer_id", issuer.IssuerID(), "key_id", issuer.KeyID(), "custody", "execution-process")
		}
		return issuer
	}
	issuer, custody, err := advancedissuer.OpenBound(ctx, boot.db, auth.GetEncryptor())
	if err != nil {
		if log != nil {
			log.Error("advanced_issuer_unavailable", "error", err)
		}
		return nil
	}
	boot.advancedIssuerCustody = custody
	if log != nil {
		log.Info("advanced_issuer_ready", "issuer_id", issuer.IssuerID(), "key_id", issuer.KeyID())
	}
	return issuer
}

// envAdvancedIssuerCustody selects where the installation signing key lives:
// "bound" requires the separately prepared signing login, "application" keeps
// the key in the application pool. Unset selects bound only when the signing
// binding is configured, so environments without governed preparation keep
// the application custody they already run with.
const envAdvancedIssuerCustody = "HOMELAB_ADVANCED_ISSUER_CUSTODY"

const (
	advancedIssuerCustodyBound       = "bound"
	advancedIssuerCustodyApplication = "application"
	advancedIssuerCustodyRemote      = "remote"
)

func advancedIssuerCustodyMode() (string, error) {
	switch mode := strings.TrimSpace(os.Getenv(envAdvancedIssuerCustody)); mode {
	case advancedIssuerCustodyBound, advancedIssuerCustodyApplication, advancedIssuerCustodyRemote:
		return mode, nil
	case "":
		if strings.TrimSpace(os.Getenv(executioncustody.EnvRemoteURL)) != "" {
			return advancedIssuerCustodyRemote, nil
		}
		if strings.TrimSpace(os.Getenv(advancedissuer.EnvKeyCustodyDatabaseURL)) != "" {
			return advancedIssuerCustodyBound, nil
		}
		return advancedIssuerCustodyApplication, nil
	default:
		return "", fmt.Errorf("%s must be bound, application or remote", envAdvancedIssuerCustody)
	}
}

// applicationHoldsIssuerKey reports whether a self-hosted installation signs
// through its one application login, the default without a signing binding.
func applicationHoldsIssuerKey() (bool, error) {
	mode, err := advancedIssuerCustodyMode()
	return mode == advancedIssuerCustodyApplication, err
}

func checkAdvancedIssuerProcessCustody() error {
	mode, err := advancedIssuerCustodyMode()
	if err != nil {
		return err
	}
	if os.Getenv("HOMELAB_MANAGED_TEST_ASSIGNMENT") != "" && mode != advancedIssuerCustodyRemote {
		return fmt.Errorf("managed Test Core requires delegated Advanced issuance in a separate Execution process")
	}
	if mode == advancedIssuerCustodyRemote {
		if strings.TrimSpace(os.Getenv("HOMELAB_WALLET_SOURCE")) != "kombify" {
			return fmt.Errorf("delegated Execution requires the canonical Wallet; legacy wallet custody remains in application mode")
		}
		return executioncustody.CheckRemoteCustody()
	}
	return nil
}
