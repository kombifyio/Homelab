package guardexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/drivehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// guardOperation answers one allowlisted operation.
type guardOperation func(s *Server, ctx context.Context, request Request, out *frameWriter) *Denial

// guardOperations is the allowlist: an operation without an entry is refused.
var guardOperations = map[string]guardOperation{
	OpStackKitExecute:        (*Server).serveStackKitExecute,
	OpStackKitCapabilities:   (*Server).serveCapabilities,
	OpInstalledUpdateSupport: (*Server).serveInstalledUpdateSupport,
	OpRuntimeDescribe:        (*Server).serveRuntimeDescribe,
	OpRuntimePreflight:       (*Server).serveRuntimePreflight,
	OpRuntimeInstall:         (*Server).serveRuntimeInstall,
	OpProbeDocker:            (*Server).serveProbeDocker,
	OpProbeFile:              (*Server).serveProbeFile,
	OpProbeDrive:             (*Server).serveProbeDrive,
	OpHostSecurityVerify:     (*Server).serveHostSecurityVerify,
	OpBackupStatus:           (*Server).serveBackupStatus,
	OpConnectorStatus:        (*Server).serveConnectorStatus,
	OpConnectorPair:          (*Server).serveConnectorPair,
	OpHouseholdList:          (*Server).serveHouseholdList,
	OpHomeObserve:            (*Server).serveHomeObserve,
	OpRecoveryResume:         (*Server).serveRecoveryResume,
	OpBackupInterrupted:      (*Server).serveBackupOperation,
	OpBackupResume:           (*Server).serveBackupOperation,
	OpPowerApplicationsStop:  (*Server).servePowerApplicationsStop,
	OpPowerStorageQuiesce:    (*Server).servePowerStorageQuiesce,
	OpTerminalUnitsConverge:  (*Server).serveTerminalUnitsConverge,
	OpPowerOff:               (*Server).servePowerOff,
	OpUpdatePreflight:        (*Server).serveUpdatePreflight,
	OpUpdateStage:            (*Server).serveUpdateStage,
	OpUpdateCommit:           (*Server).serveUpdateCommit,
	OpBindingPinsRotate:      (*Server).serveBindingPinsRotate,
	OpStatus:                 (*Server).serveStatus,
}

func (s *Server) dispatch(ctx context.Context, request Request, out *frameWriter) *Denial {
	serve, allowed := guardOperations[request.Op]
	if !allowed {
		return deny(CodeUnknownOperation, "operation %q is not on the allowlist", request.Op)
	}
	return serve(s, ctx, request, out)
}

func (s *Server) serveStackKitExecute(ctx context.Context, request Request, out *frameWriter) *Denial {
	return s.execute(ctx, request.Params, out)
}

func (s *Server) serveCapabilities(ctx context.Context, _ Request, out *frameWriter) *Denial {
	capabilities := s.Backend.Capabilities(ctx)
	for name, pinned := range map[string]func() bool{
		stackkitcommand.ReviewedConnectorCapability:  s.hasConnectorPins,
		stackkitcommand.HostRuntimePrepareCapability: s.hasHouseholdPin,
	} {
		if slices.Contains(capabilities, name) && !pinned() {
			capabilities = slices.DeleteFunc(slices.Clone(capabilities), func(have string) bool { return have == name })
		}
	}
	answer := CapabilitiesAnswer{Capabilities: capabilities}
	if observer, ok := s.Backend.(TerminalObserver); ok {
		observation := observer.TerminalObservation(ctx)
		answer.Terminal = &observation
		if observation.Available() {
			answer.Capabilities = append(slices.Clone(capabilities), TerminalContainerCapability)
		}
	}
	return out.result(answer)
}

func (s *Server) serveInstalledUpdateSupport(ctx context.Context, _ Request, out *frameWriter) *Denial {
	backend, ok := s.Backend.(interface {
		InstalledUpdateSupport(context.Context) (*stackkitcommand.InstalledUpdateSupport, error)
	})
	if !ok {
		return deny(CodeUnavailable, "installed update support unavailable")
	}
	result, err := backend.InstalledUpdateSupport(ctx)
	return resultOrFailure(out, result, err)
}

func (s *Server) serveRuntimeDescribe(ctx context.Context, _ Request, out *frameWriter) *Denial {
	description, err := s.Backend.RuntimeDescribe(ctx)
	if err != nil {
		return deny(CodeFailed, "%v", err)
	}
	return out.result(description)
}

func (s *Server) serveRuntimePreflight(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params RuntimeInstallParams
	if denial := s.mutationParams(request.Params, &params); denial != nil {
		return denial
	}
	if params.BundleFile != "" {
		return deny(CodeInvalidRequest, "runtime preflight accepts evidence only")
	}
	if params.CandidateIntent != nil || params.CandidateAdmission != nil {
		if denial := s.verifyCandidateInstall(params); denial != nil {
			return denial
		}
	}
	backend, ok := s.Backend.(interface {
		RuntimePreflight(context.Context, RuntimeInstallParams) (RuntimeAdmission, error)
	})
	if !ok {
		return deny(CodeUnavailable, "runtime preflight is unavailable")
	}
	decision, err := backend.RuntimePreflight(ctx, params)
	return resultOrFailure(out, decision, err)
}

func (s *Server) serveRuntimeInstall(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params RuntimeInstallParams
	if denial := s.mutationParams(request.Params, &params); denial != nil {
		return denial
	}
	if params.CandidateIntent != nil || params.CandidateAdmission != nil {
		if denial := s.admitCandidateInstall(params); denial != nil {
			return denial
		}
	}
	evidence, err := s.Backend.RuntimeInstall(ctx, params)
	return resultOrFailure(out, evidence, err)
}

func (s *Server) serveProbeDocker(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params ProbeDockerParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	switch params.Kind {
	case DockerProbeVersion, DockerProbeContainers, DockerProbeStats, DockerProbeStarts, DockerProbeTerminal, DockerProbeRuntime:
	default:
		return deny(CodeNotAllowed, "unknown container probe %q", params.Kind)
	}
	data, err := s.Backend.ProbeDocker(ctx, params.Kind)
	return resultOrFailure(out, map[string][]byte{"output": data}, err)
}

func (s *Server) serveProbeFile(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params ProbeFileParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	data, err := s.Backend.ProbeFile(ctx, params.Path)
	return resultOrFailure(out, map[string][]byte{"content": data}, err)
}

func (s *Server) serveProbeDrive(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params ProbeDriveParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	if err := drivehealth.ValidateProbe(params.Kind, params.DevicePath, params.DeviceType); err != nil {
		return deny(CodeNotAllowed, "the drive probe is not admitted")
	}
	backend, ok := s.Backend.(DriveProbeBackend)
	if !ok {
		return deny(CodeUnavailable, "drive telemetry is unavailable on this executor")
	}
	data, err := backend.ProbeDrive(ctx, params.Kind, params.DevicePath, params.DeviceType)
	// Tool/permission failures are observation results. Preserve bounded JSON
	// output when the tool also reports partial telemetry or hardware warnings.
	return out.result(driveProbeResponse{Output: data, Reason: drivehealth.ErrorReason(err)})
}

func (s *Server) serveHostSecurityVerify(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "hostsecurity.verify takes no parameters")
	}
	observation, err := s.Backend.HostSecurityVerify(ctx)
	return resultOrFailure(out, observation, err)
}

func (s *Server) serveBackupStatus(ctx context.Context, request Request, out *frameWriter) *Denial {
	// A Guard that did not restart yet asks without parameters.
	var params BackupStatusParams
	if len(request.Params) > 0 {
		if err := decodeStrict(request.Params, &params); err != nil {
			return deny(CodeInvalidRequest, "%v", err)
		}
	}
	observation, err := s.Backend.BackupStatus(ctx, params)
	return resultOrFailure(out, observation, err)
}

func (s *Server) serveConnectorStatus(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "%s takes no parameters", OpConnectorStatus)
	}
	backend, ok := s.Backend.(interface {
		ConnectorStatus(context.Context) (Observation, error)
	})
	if !ok {
		return deny(CodeUnavailable, "the connector observation is unavailable on this executor")
	}
	observation, err := backend.ConnectorStatus(ctx)
	return resultOrFailure(out, observation, err)
}

func (s *Server) serveHouseholdList(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "household.list takes no parameters")
	}
	observation, err := s.Backend.HouseholdList(ctx)
	return resultOrFailure(out, observation, err)
}

func (s *Server) serveHomeObserve(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "%s takes no parameters", OpHomeObserve)
	}
	return out.result(agentpkg.ObserveStackKitHome(ctx))
}

func (s *Server) serveRecoveryResume(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "%s takes no parameters", OpRecoveryResume)
	}
	// Admitted on a host in Guard recovery too: it only lets people sign
	// in again.
	backend, ok := s.Backend.(interface {
		ResumeIdentityRuntime(context.Context) (Observation, error)
	})
	if !ok {
		return deny(CodeUnavailable, "the recovery cleanup is unavailable on this executor")
	}
	observation, err := backend.ResumeIdentityRuntime(ctx)
	return resultOrFailure(out, observation, err)
}

// serveBackupOperation answers OpBackupInterrupted and OpBackupResume.
func (s *Server) serveBackupOperation(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params BackupOperationParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	// Admitted on a host in Guard recovery too: it only starts again what
	// an interrupted backup or application release stopped.
	backend, ok := s.Backend.(interface {
		InterruptedBackups(context.Context, string) (BackupInterruption, error)
		ResumeBackup(context.Context, string) (BackupInterruption, error)
	})
	if !ok {
		return deny(CodeUnavailable, "interrupted backups are not observable on this executor")
	}
	read := backend.InterruptedBackups
	if request.Op == OpBackupResume {
		read = backend.ResumeBackup
	}
	result, err := read(ctx, params.OperationID)
	return resultOrFailure(out, result, err)
}

func (s *Server) servePowerApplicationsStop(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params PowerApplicationsParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	backend, ok := s.Backend.(PowerBackend)
	if !ok {
		return deny(CodeUnavailable, "power protection is not enabled on this executor")
	}
	result, err := backend.PowerApplicationsStop(ctx, params.Services)
	return resultOrFailure(out, result, err)
}

func (s *Server) servePowerStorageQuiesce(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params PowerStorageParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	backend, ok := s.Backend.(PowerBackend)
	if !ok {
		return deny(CodeUnavailable, "power protection is not enabled on this executor")
	}
	result, err := backend.PowerStorageQuiesce(ctx, params.Units)
	return resultOrFailure(out, result, err)
}

func (s *Server) serveTerminalUnitsConverge(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "%s takes no parameters", OpTerminalUnitsConverge)
	}
	backend, ok := s.Backend.(TerminalUnitsBackend)
	if !ok {
		return deny(CodeUnknownOperation, "this executor does not converge terminal units")
	}
	result, err := backend.ConvergeTerminalUnits(ctx)
	return resultOrFailure(out, result, err)
}

func (s *Server) servePowerOff(ctx context.Context, request Request, out *frameWriter) *Denial {
	if len(request.Params) > 0 {
		return deny(CodeInvalidRequest, "power.off takes no parameters")
	}
	backend, ok := s.Backend.(PowerBackend)
	if !ok {
		return deny(CodeUnavailable, "power protection is not enabled on this executor")
	}
	if err := backend.PowerOff(ctx); err != nil {
		return deny(CodeFailed, "%v", err)
	}
	return out.result(map[string]string{"outcome": "requested"})
}

func (s *Server) serveUpdatePreflight(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params UpdatePreflightParams
	if denial := s.mutationParams(request.Params, &params); denial != nil {
		return denial
	}
	// Without a signed release the preflight names nothing: it asks only
	// whether this executor admits unsigned builds at all.
	unsigned := params.ManifestFile == "" && params.ManifestBundleFile == "" && params.SHA256 == ""
	if decoded, err := hex.DecodeString(params.SHA256); !unsigned && (err != nil || len(decoded) != sha256.Size ||
		params.ManifestFile == "" || params.ManifestBundleFile == "") {
		return deny(CodeInvalidRequest, "update preflight needs the signed manifest and the served artifact digest")
	}
	return resultOrFailure(out, struct{}{}, s.Backend.UpdatePreflight(ctx, params))
}

func (s *Server) serveUpdateStage(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params StageParams
	if denial := s.mutationParams(request.Params, &params); denial != nil {
		return denial
	}
	staged, err := s.Backend.UpdateStage(ctx, params)
	return resultOrFailure(out, staged, err)
}

func (s *Server) serveUpdateCommit(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params CommitParams
	if denial := s.mutationParams(request.Params, &params); denial != nil {
		return denial
	}
	committed, err := s.Backend.UpdateCommit(ctx, params)
	return resultOrFailure(out, committed, err)
}

func (s *Server) serveBindingPinsRotate(_ context.Context, request Request, out *frameWriter) *Denial {
	return s.rotatePins(request.Params, out)
}

func (s *Server) serveStatus(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params StatusParams
	if len(request.Params) > 0 {
		if err := decodeStrict(request.Params, &params); err != nil {
			return deny(CodeInvalidRequest, "%v", err)
		}
	}
	status := s.Backend.Status(ctx, params.SyncOperations)
	status.BindingPin = s.bindingPinState()
	return out.result(status)
}
