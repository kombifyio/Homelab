package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// HomeAddressResultField holds what became of the home's own kombify.me address
// in a setup's or a removal's result: state, reason_code and address.
const HomeAddressResultField = "home_address"

// HomeAddressEmailConfigKey holds the e-mail address a home's own kombify.me
// address was confirmed with, in the configuration of the homelab it founded.
const HomeAddressEmailConfigKey = "home_address_email"

// OwnHomeAddressResultField names, in a removal, the kombify.me address the
// home was founded with and registered itself.
const OwnHomeAddressResultField = "own_home_address"

// OwnHomeAddress is the kombify.me address a homelab's configuration was
// founded with, or "" when it has none of its own: no address, an own domain,
// or one the Homelab holds with its platform identity. The home enrolled its
// own by mail or under the person's kombify account.
func OwnHomeAddress(config map[string]any) string {
	domain := StackDomainBase(config)
	confirmed := stringFromMap(config, HomeAddressEmailConfigKey)
	_, enrolled := meenrollment.FromStackConfig(config)
	if !stackkitcommand.ValidHomeAddressDomain(domain) || !enrolled && !stackkitcommand.ValidOwnerEmail(strings.TrimSpace(confirmed)) {
		return ""
	}
	return domain
}

// ownHomeAddressOfRemoval is that address for the home a job removes.
func ownHomeAddressOfRemoval(job *Job) string {
	address, _ := job.Snapshot().Result[OwnHomeAddressResultField].(string)
	return address
}

func homeAddressResult(answer stackkitcommand.HomeAddress, err error) map[string]interface{} {
	if err != nil {
		return map[string]interface{}{"state": "unknown", "reason_code": "home_address_unavailable"}
	}
	return map[string]interface{}{"state": answer.State, "reason_code": answer.Reason, "address": answer.Domain}
}

// homeAddressDispatcherFor sends the steps under the release this job works with.
func homeAddressDispatcherFor(sender StackKitCommandSender, release stackkitrelease.Release) *HomeAddressDispatcher {
	return &HomeAddressDispatcher{sender: sender, releaseResolver: func() (*stackkitrelease.Release, error) { return &release, nil }}
}

// openHomeAddress makes a home that was set up with its own kombify.me address
// reachable there, once everything in it is applied and verified. The server
// refuses it until the sign-in in front of every app is proven, and closes a
// home that was open before when that proof fails now. It never fails the setup: the home is
// ready at home either way, the result says what is missing, and the owner can
// try again from the page.
func (r *deployRollout) openHomeAddress(ctx context.Context) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.cfg.OwnHomeAddress == nil || r.managedRuntime || r.actionReq.HomelabEnrollment == nil {
		return
	}
	address, err := r.cfg.OwnHomeAddress(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		logger.Default().Warn("home_address_not_open", "job_id", r.job.ID, "error", err)
	}
	if address == "" {
		return
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil || release == nil {
		return
	}
	r.q.UpdateProgress(r.job.ID, 94, "Opening the home's address...")
	target := HostOperationTarget{TenantID: r.actionReq.TenantID, AgentID: strings.TrimSpace(r.actionReq.HomelabEnrollment.RuntimeAgentID)}
	answer, err := homeAddressDispatcherFor(r.cfg.StackKitCommander, *release).Open(ctx, target)
	if r.runtimeProof == nil {
		r.runtimeProof = map[string]interface{}{}
	}
	r.runtimeProof[HomeAddressResultField] = homeAddressResult(answer, err)
	if err != nil || answer.State != stackkitcommand.HomeAddressOpen || answer.Reason != "" {
		logger.Default().Warn("home_address_not_open", "job_id", r.job.ID, "reason_code", answer.Reason, "error", err)
	}
}

// withdrawHomeAddresses closes the way in to a home that is removed and gives
// its own kombify.me address back, before anything in the home goes. A server
// that may still be open to the internet stops the removal: the person would be
// told that the home is gone while strangers reach what is left of it. The job
// can be started again. An address that is closed but could not be given back is
// recorded and does not keep the home.
//
// A home that was founded with its own address is always asked. For any other
// one, a server that cannot answer such a question never opened one.
func withdrawHomeAddresses(ctx context.Context, cfg *ProvisionConfig, job *Job, servers []LocalStackKitTeardownServerAuthority, tenantID string, release stackkitrelease.Release) error {
	own := ownHomeAddressOfRemoval(job) != ""
	if !own && kombifyme.InstallZoneRegistrationAvailable() {
		return nil
	}
	dispatcher := homeAddressDispatcherFor(cfg.StackKitCommander, release)
	for _, server := range servers {
		stepCtx, cancel := context.WithTimeout(ctx, HomeAddressCommandTimeout+time.Minute)
		answer, err := dispatcher.WithdrawForRemoval(stepCtx, HostOperationTarget{TenantID: tenantID, AgentID: server.AgentID})
		cancel()
		var missing *agentcontrol.MissingCapabilityError
		if !own && errors.As(err, &missing) || err == nil && answer.State == stackkitcommand.HomeAddressNone && answer.Reason == "" {
			continue
		}
		job.mutateResult(func(result map[string]interface{}) { result[HomeAddressResultField] = homeAddressResult(answer, err) })
		logger.Default().Warn("home_address_not_withdrawn", "job_id", job.ID, "server_id", server.ServerID, "reason_code", answer.Reason, "error", err)
		if err != nil {
			return fmt.Errorf("the home's public address on server %s could not be closed: %w", server.ServerID, err)
		}
		if answer.State == stackkitcommand.HomeAddressOpen || answer.Reason == stackkitcommand.HomeAddressReasonNotClosed {
			return fmt.Errorf("the home's public address on server %s is still open (%s)", server.ServerID, answer.Reason)
		}
	}
	return nil
}

// recordHomeAddressOfGoneServers says that the public address of a home was not
// closed on a server the owner confirmed gone: nothing can be asked of it, and
// it is reachable there again if somebody switches it on.
func recordHomeAddressOfGoneServers(job *Job) {
	address := ownHomeAddressOfRemoval(job)
	if address == "" || kombifyme.InstallZoneRegistrationAvailable() {
		// In kombify Cloud kombify Me already ended the address and its tunnel
		// (AddressRelease).
		return
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[HomeAddressResultField] = map[string]interface{}{"state": "unknown", "reason_code": "server_gone", "address": address}
	})
	logger.Default().Warn("home_address_not_withdrawn", "job_id", job.ID, "reason_code", "server_gone")
}
