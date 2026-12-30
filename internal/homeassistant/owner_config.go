package homeassistant

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/stackkits/contracts/runtimeexecutor"
)

type LocalOwnerConfig struct {
	RecoveryBackupOperationID string                         `json:"recovery_backup_operation_id"`
	OwnerID                   string                         `json:"owner_id"`
	BackupStackID             string                         `json:"backup_stack_id"`
	DependencyAssessmentRef   string                         `json:"dependency_assessment_ref"`
	LifecycleGrants           Grants                         `json:"lifecycle_grants"`
	RecoveryBindingRef        string                         `json:"recovery_binding_ref"`
	TenantID                  string                         `json:"tenant_id"`
	StackID                   string                         `json:"stack_id"`
	RuntimeAgentID            string                         `json:"runtime_agent_id"`
	BindingRef                string                         `json:"binding_ref"`
	Origin                    string                         `json:"origin"`
	ManagementScope           string                         `json:"management_scope"`
	Target                    runtimeexecutor.RuntimeTarget  `json:"target"`
	Health                    []runtimeexecutor.HealthTarget `json:"health"`
	Core                      LocalAPIConfig                 `json:"core"`
	Supervisor                LocalAPIConfig                 `json:"supervisor"`
	Settings                  BaselineSettings               `json:"settings"`
	ConfigureGranted          bool                           `json:"configure_granted"`
	ExpectedEffect            *ExpectedEffectConfig          `json:"expected_effect,omitempty"`
	IndependentRecovery       *LocalRecoveryConfig           `json:"independent_recovery,omitempty"`
}

func LoadLocalOwnerBindings(ctx context.Context, db *sql.DB, path string) ([]OwnerBinding, error) {
	raw, err := readPrivateFile(path, 1024*1024)
	if err != nil {
		return nil, errors.New("private regular Home Assistant owner file required")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var configs []LocalOwnerConfig
	if err = decoder.Decode(&configs); err != nil {
		return nil, err
	}
	var trailing any
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return nil, errors.New("trailing owner configuration")
	}
	bindings := []OwnerBinding{}
	named := map[[3]string]bool{}
	for _, cfg := range configs {
		if cfg.TenantID == "" || cfg.StackID == "" || cfg.RuntimeAgentID == "" || cfg.BindingRef == "" || cfg.Target.InstanceRef == "" || cfg.Target.ExecutionChannelRef == "" {
			return nil, errors.New("exact enrolled Home Assistant owner required")
		}
		// Its owner disconnects an entry by this name, so it names one entry only
		// and never a stored attachment.
		name := [3]string{cfg.TenantID, cfg.StackID, cfg.BindingRef}
		if named[name] || strings.HasPrefix(cfg.BindingRef, storedBindingPrefix) || strings.HasPrefix(cfg.BindingRef, leaseBindingPrefix) {
			return nil, errors.New("home Assistant owner entry needs its own binding_ref: " + cfg.BindingRef)
		}
		named[name] = true
		if (cfg.Origin != "new" && cfg.Origin != "existing" && cfg.Origin != "imported") ||
			(cfg.ManagementScope != "observed" && cfg.ManagementScope != "managed") ||
			(cfg.Origin == "existing" && cfg.ManagementScope != "observed") ||
			(cfg.Origin == "new" && cfg.ManagementScope != "managed") {
			return nil, ErrUnauthorized
		}
		core, err := localCore(ctx, cfg.Core)
		if err != nil {
			return nil, err
		}
		instance := &InstanceBinding{Entry: []string{cfg.TenantID, cfg.StackID, cfg.BindingRef}, RecoveryBackupOperationID: cfg.RecoveryBackupOperationID, BindingRef: cfg.BindingRef, Origin: cfg.Origin, ManagementScope: cfg.ManagementScope, Core: core, Settings: cfg.Settings, ConfigureGranted: cfg.ConfigureGranted}
		if cfg.ExpectedEffect != nil {
			effect, err := cfg.ExpectedEffect.ExpectedEffect()
			if err != nil {
				return nil, err
			}
			instance.ExpectedEffect = effect
		}
		if cfg.IndependentRecovery != nil {
			if err = attachIndependentRecovery(db, cfg, instance); err != nil {
				return nil, err
			}
		}
		if cfg.Origin == "new" || cfg.ManagementScope == "managed" {
			if db == nil || auth.GetEncryptor() == nil {
				return nil, errors.New("durable baseline custody unavailable")
			}
			instance.Custody = &Journal{DB: db, Encryptor: auth.GetEncryptor(), TenantID: cfg.TenantID}
			instance.Supervisor, err = localSupervisor(ctx, cfg.Supervisor, cfg.LifecycleGrants)
			if err != nil {
				return nil, err
			}
			if cfg.LifecycleGrants.Backup || cfg.LifecycleGrants.Update || cfg.LifecycleGrants.Restore {
				if cfg.OwnerID == "" || cfg.BackupStackID != cfg.StackID || cfg.DependencyAssessmentRef == "" {
					return nil, ErrUnauthorized
				}
				instance.Archives, err = stackArchive(db, auth.GetEncryptor(), cfg.TenantID, cfg.BackupStackID)
				if err != nil {
					return nil, err
				}
				instance.DependencyAssessmentRef = cfg.DependencyAssessmentRef
			}
		}
		binding := OwnerBinding{OwnerID: cfg.OwnerID, RecoveryBindingRef: cfg.RecoveryBindingRef, TenantID: cfg.TenantID, StackID: cfg.StackID, RuntimeAgentID: cfg.RuntimeAgentID, Target: cfg.Target, Health: cfg.Health, Instance: instance}
		if _, inconsistent := bindingContainerIdentity(&binding); inconsistent {
			return nil, ErrUnauthorized
		}
		if instance.requiresObservedInstallation() {
			if db == nil {
				return nil, errors.New("durable inventory unavailable for Home Assistant installation proof")
			}
			bound := binding
			instance.verifyInstallationFn = func(ctx context.Context) (string, error) {
				return verifyBindingInstallation(ctx, db, &bound, bound.OwnerID, "")
			}
		}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}
