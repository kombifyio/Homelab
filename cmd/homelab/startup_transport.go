package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/artifactdelivery"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/tunnel"
)

func bootTunnelResolver(cfg *config.Config, log *logger.Logger) *tunnel.RegistryURLResolver {
	tunnelCfg := tunnel.DefaultConfig()
	tunnelCfg.OperatorAddress = cfg.DeploymentMode.IsSelfHosted() && !cfg.IsLocal()
	if customURL := os.Getenv("HOMELAB_REGISTRY_URL"); customURL != "" {
		tunnelCfg.Mode = tunnel.NetworkModeCustom
		tunnelCfg.CustomURL = customURL
	} else if mode := os.Getenv("HOMELAB_NETWORK_MODE"); mode != "" {
		tunnelCfg.Mode = tunnel.NetworkMode(mode)
	}
	return tunnel.NewRegistryURLResolver(tunnelCfg, log)
}

func bootAgentGRPC(cfg *config.Config, boot *v2Boot, log *logger.Logger) (*grpcBoot, error) {
	state := &grpcBoot{addr: v2FirstEnv("HOMELAB_GRPC_ADDR")}
	if state.addr == "" {
		state.addr = ":5263"
	}
	certFile := os.Getenv("HOMELAB_TLS_CERT")
	keyFile := os.Getenv("HOMELAB_TLS_KEY")
	caFile := os.Getenv("HOMELAB_TLS_CA")

	// When no operator-supplied TLS files are set, try the self-managed agent
	// CA: production activates only with a deployment-supplied persistent CA; dev
	// opts in via HOMELAB_AGENT_CA_SELF_MANAGED. This turns kombify Guard
	// mTLS on without hand-provisioned certificates.
	var selfManagedCM *auth.CertManager
	if certFile == "" && keyFile == "" && caFile == "" {
		cm, enabled, caErr := agentCAFromEnv(cfg, homelabPBDataDirFromEnv())
		if caErr != nil {
			return state, fmt.Errorf("agent self-managed CA: %w", caErr)
		}
		if enabled {
			commonName, sans := grpcServerCommonNameAndSANs()
			tlsDir := filepath.Join(homelabPBDataDirFromEnv(), "agent-grpc-tls")
			cf, kf, af, wErr := writeSelfManagedServerTLS(cm, commonName, sans, tlsDir)
			if wErr != nil {
				return state, fmt.Errorf("agent self-managed TLS: %w", wErr)
			}
			certFile, keyFile, caFile = cf, kf, af
			selfManagedCM = cm
			log.Info("agent_grpc_self_managed_ca",
				"message", "agent gRPC using self-managed CA",
				"server_cn", commonName,
				"sans", strings.Join(sans, ","),
			)
		}
	}

	if err := agentMTLSConfigOK(cfg, certFile, keyFile, caFile); err != nil {
		return state, err
	}
	if !shouldStartAgentGRPC(cfg, certFile, keyFile, caFile) {
		log.Warn("agent_grpc_disabled_mtls_missing",
			"message", "agent gRPC disabled in production because no mTLS certificates are configured (set HOMELAB_TLS_* files or the self-managed CA via HOMELAB_AGENT_CA_CERT/KEY)",
			"required_env", "HOMELAB_TLS_CERT, HOMELAB_TLS_KEY, HOMELAB_TLS_CA or HOMELAB_AGENT_CA_CERT, HOMELAB_AGENT_CA_KEY",
		)
		return state, nil
	}

	requireMTLS := shouldRequireAgentMTLS(cfg, certFile, keyFile, caFile)
	grpcSrv, err := grpcserver.New(grpcserver.Config{
		ListenAddr:            state.addr,
		CertFile:              certFile,
		KeyFile:               keyFile,
		CAFile:                caFile,
		RequireMTLS:           requireMTLS,
		QueueMaxSize:          cfg.Server.GRPCQueueMaxSize,
		QueueOverflowStrategy: cfg.Server.GRPCQueueOverflowStrategy,
		QueueWarningThreshold: cfg.Server.GRPCQueueWarningThreshold,
		RuntimeLogPath:        cfg.Server.RuntimeLogPath,
		RuntimeLogMaxEntries:  cfg.Server.RuntimeLogMaxEntries,
		RequestContext:        boot.systemContext,
	}, log)
	if err != nil {
		if requireMTLS {
			return state, fmt.Errorf("create gRPC server with required mTLS: %w", err)
		}
		fmt.Printf("⚠️  gRPC server creation failed: %v (agents will not be able to connect)\n", err)
		return state, nil
	}
	state.server = grpcSrv
	if selfManagedCM != nil {
		// Wire the CA so Register enforces revocation and cert validation
		// against the self-managed CA.
		grpcSrv.SetCertManager(selfManagedCM)
	}
	enrollmentStoreWired := wireAgentEnrollmentStore(grpcSrv, boot, log)
	state.identityIssuer = editionAgentIdentityIssuer(cfg.Edition, grpcSrv, selfManagedCM, enrollmentStoreWired)
	if state.identityIssuer == nil && selfManagedCM != nil && cfg.Edition != config.EditionSelfHostOSS {
		log.Warn("agent_grpc_identity_issuance_disabled_hosted", "edition", string(cfg.Edition))
	}
	return state, nil
}

func wireAgentEnrollmentStore(grpcSrv *grpcserver.Server, boot *v2Boot, log *logger.Logger) bool {
	if grpcSrv == nil || boot == nil || boot.db == nil {
		return false
	}
	grpcSrv.SetEnrollmentStore(grpcserver.NewPostgresAgentEnrollmentStore(boot.db))
	if boot.defaultTenant != "" {
		grpcSrv.SetDefaultTenant(boot.defaultTenant)
	}
	log.Info("agent_enrollment_store_wired", "backend", "postgres", "default_tenant", boot.defaultTenant)
	return true
}

// configuredAgentIdentityIssuer exposes the optional gRPC certificate issuer
// only when the same server has both a signing CA and its durable enrollment
// store. SaaS commonly runs the HTTPS Guard while a separately configured gRPC
// listener has transport certificates but no agent-signing CA. Passing that
// partially configured server to worker registration makes the optional mTLS
// bundle fail the otherwise valid HTTPS enrollment.
// editionAgentIdentityIssuer returns the gRPC agent identity issuer for an
// edition. Hosted Guards authenticate only through the host-key path: a gRPC
// client certificate is not bound to that key and its hub carries the older
// stackkit command class, so a copied certificate would bypass the Guard
// binding and journal (Guard finding F-14). Only a self-hosted edition issues
// one, and only with complete minting authority.
func editionAgentIdentityIssuer(
	edition config.Edition,
	grpcSrv *grpcserver.Server,
	certManager *auth.CertManager,
	enrollmentStoreWired bool,
) routes.WorkerAgentIdentityIssuer {
	if edition != config.EditionSelfHostOSS {
		return nil
	}
	return configuredAgentIdentityIssuer(grpcSrv, certManager, enrollmentStoreWired)
}

func configuredAgentIdentityIssuer(
	grpcSrv *grpcserver.Server,
	certManager *auth.CertManager,
	enrollmentStoreWired bool,
) routes.WorkerAgentIdentityIssuer {
	if grpcSrv == nil || certManager == nil || !enrollmentStoreWired {
		return nil
	}
	return grpcSrv
}

// bootTransferRelay wires the single-use encrypted ciphertext transfer relay.
// On Render (Render Download Prohibition, CI-CD-PLATFORM-STANDARD.md), local
// in-process relay is never activated and HOMELAB_TRANSFER_RELAY_BASE_URL never
// defaults to HOMELAB_PUBLIC_ORIGIN: the relay stays inactive until an external
// non-Render relay (such as https://api.kombify.io/v1/internal/transfer-relay)
// and dedicated Homelab->Gateway service auth are configured. Off Render
// (local/self-hosted), empty HOMELAB_TRANSFER_RELAY_BASE_URL keeps defaulting
// to HOMELAB_PUBLIC_ORIGIN for the in-process relay.
func bootTransferRelay(log *logger.Logger) *routes.TransferRelayStore {
	explicitURL := strings.TrimSpace(os.Getenv("HOMELAB_TRANSFER_RELAY_BASE_URL"))
	publicOrigin := config.PublicOriginFromEnv()
	dedicatedSecret := strings.TrimSpace(os.Getenv(guardReachSecretEnv))

	if artifactdelivery.OnRender() {
		if explicitURL == "" {
			if log != nil {
				log.Warn(
					"transfer_relay_disabled",
					"reason", "render_downloads_forbidden_external_relay_unconfigured",
					"hint", "set HOMELAB_TRANSFER_RELAY_BASE_URL to a non-Render relay such as https://api.kombify.io/v1/internal/transfer-relay",
				)
			}
			return nil
		}
		if routes.TransferRelayPointsToRender(explicitURL, publicOrigin) {
			if log != nil {
				log.Warn(
					"transfer_relay_disabled",
					"reason", "render_downloads_forbidden_self_origin",
				)
			}
			return nil
		}
		relay := routes.NewTransferRelayStore(routes.TransferRelayConfig{
			BaseURL:       explicitURL,
			Remote:        true,
			ServiceSecret: dedicatedSecret,
		})
		if relay == nil && log != nil {
			log.Warn(
				"transfer_relay_disabled",
				"reason", "remote_relay_configuration_or_service_auth_invalid",
			)
		}
		return relay
	}

	if explicitURL != "" && routes.IsRemoteTransferRelayURL(explicitURL) {
		relay := routes.NewTransferRelayStore(routes.TransferRelayConfig{
			BaseURL:       explicitURL,
			Remote:        true,
			ServiceSecret: dedicatedSecret,
		})
		if relay == nil && log != nil {
			log.Warn(
				"transfer_relay_disabled",
				"reason", "remote_relay_configuration_or_service_auth_invalid",
			)
		}
		return relay
	}

	baseURL := explicitURL
	if baseURL == "" {
		baseURL = publicOrigin
	}
	if baseURL == "" {
		return nil
	}
	return routes.NewTransferRelayStore(routes.TransferRelayConfig{BaseURL: baseURL})
}
