package guardexec

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// States of a server that asks to be paired without a pairing text, as
// `stackkit connector request` answers them.
const (
	ConnectorPairKey          = "key"
	ConnectorPairWaiting      = "waiting"
	ConnectorPairTextRequired = "text_required"
	ConnectorPairPaired       = "paired"
	ConnectorPairFailed       = "failed"

	// ConnectorPairRateLimited is the reason of a server that asks too often.
	ConnectorPairRateLimited = "rate_limited"
)

// ConnectorPairParams carries the control plane's signed word that this server
// may ask, and the Guard's word for the connector key, or none while the daemon
// still asks for that key.
type ConnectorPairParams struct {
	Grant      *guardbinding.ConnectorPairingGrant `json:"grant,omitempty"`
	GuardProof string                              `json:"guard_proof,omitempty"`
}

// ConnectorPairing is where the pairing stands: no account and no credential.
type ConnectorPairing struct {
	State string `json:"state"`
	// Reason is one of StackKits' own codes for a failed question.
	Reason       string `json:"reason,omitempty"`
	ServerID     string `json:"serverId"`
	ConnectorKey string `json:"connectorKey,omitempty"`
}

var guardProofShape = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

// ConnectorPair asks kombify once whether the owner approved this server, with
// a fixed argument vector. The daemon chooses neither the server nor the
// address: the CLI reads the server from root's own copy of the enrollment.
func (o *Observer) ConnectorPair(ctx context.Context, params ConnectorPairParams) (ConnectorPairing, error) {
	args := []string{"--no-log", "connector", "request"}
	if params.GuardProof != "" {
		if len(params.GuardProof) > 4096 || !guardProofShape.MatchString(params.GuardProof) {
			return ConnectorPairing{}, deny(CodeInvalidRequest, "the Guard proof is malformed")
		}
		args = append(args, "--guard-proof="+params.GuardProof)
	}
	observation, err := o.observe(ctx, agentpkg.ReadOnlyRun{Args: args, Timeout: 2 * time.Minute})
	if err != nil {
		return ConnectorPairing{}, err
	}
	if !observation.Supported {
		return ConnectorPairing{}, deny(CodeUnavailable, "no StackKits runtime is installed")
	}
	if observation.ExitCode != 0 {
		// Its words stay on this host: `stackkit connector request` shows them.
		return ConnectorPairing{}, deny(CodeFailed, "stackkit connector request ended with %d", observation.ExitCode)
	}
	var answer struct {
		Data ConnectorPairing `json:"data"`
	}
	if json.Unmarshal(observation.Stdout, &answer) != nil || answer.Data.State == "" {
		return ConnectorPairing{}, errors.New("the connector's answer cannot be read")
	}
	return answer.Data, nil
}

// ConnectorPair runs the request on this host.
func (h *Host) ConnectorPair(ctx context.Context, params ConnectorPairParams) (ConnectorPairing, error) {
	return h.observer.ConnectorPair(ctx, params)
}

// ConnectorPair asks the executor.
func (r *Remote) ConnectorPair(ctx context.Context, params ConnectorPairParams) (ConnectorPairing, error) {
	var answer ConnectorPairing
	err := r.Client.CallInto(ctx, OpConnectorPair, params, &answer)
	return answer, err
}

func (s *Server) serveConnectorPair(ctx context.Context, request Request, out *frameWriter) *Denial {
	var params ConnectorPairParams
	if denial := s.mutationParams(request.Params, &params); denial != nil {
		return denial
	}
	// The daemon is not trusted: without a signed, current statement for this
	// very Guard nothing is started, created or sent.
	if denial := s.checkConnectorPairingGrant(params.Grant); denial != nil {
		return denial
	}
	backend, ok := s.Backend.(interface {
		ConnectorPair(context.Context, ConnectorPairParams) (ConnectorPairing, error)
	})
	if !ok {
		return deny(CodeUnavailable, "pairing the connector is unavailable on this executor")
	}
	answer, err := backend.ConnectorPair(ctx, params)
	return resultOrFailure(out, answer, err)
}

func (s *Server) checkConnectorPairingGrant(grant *guardbinding.ConnectorPairingGrant) *Denial {
	if grant == nil || s.Pins == nil || s.GuardIdentity == nil || s.KeepEnrollment == nil {
		return deny(CodeNotAllowed, "pairing the connector by this server's key is not switched on")
	}
	id, err := s.GuardIdentity()
	if err != nil {
		return deny(CodeUnavailable, "this host needs server and worker identity from a root-approved Guard pairing")
	}
	pins, err := s.Pins()
	if err != nil {
		return deny(CodeUnavailable, "the executor cannot read its pinned binding keys")
	}
	if denial := grant.Verify(pins, id, s.now()); denial != nil {
		return deny(CodeNotAllowed, "%s", denial.Message)
	}
	if err := s.KeepEnrollment(id, grant.Enrollment); err != nil {
		return deny(CodeUnavailable, "this host cannot record its enrollment")
	}
	return nil
}
