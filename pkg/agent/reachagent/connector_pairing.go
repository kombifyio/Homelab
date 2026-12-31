package reachagent

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/guardreach"
)

// A new server asks kombify itself to be paired: often while its owner sets it
// up, rarely afterwards.
const (
	connectorAskSoon    = 30 * time.Second
	connectorAskSoonFor = 10 * time.Minute
	connectorAskLater   = 10 * time.Minute
	// A server told to use the text may become one the owner can approve: the
	// Gateway learns of a server it listed earlier within a day.
	connectorAskAgain = 6 * time.Hour
	// Whoever was told to ask less often starts here and doubles each time.
	connectorAskSlower = time.Minute
)

var errOtherServer = errors.New("the host is enrolled for another server")

// ConnectorPairer is the root half of this host. It keeps the connector's key
// and credential; this Guard sees the public key and the state.
type ConnectorPairer interface {
	ConnectorPair(context.Context, guardexec.ConnectorPairParams) (guardexec.ConnectorPairing, error)
}

// followConnectorPairing takes the control plane's word for whether this server
// may ask at all, signed for the root half. It decides nothing else: the
// Gateway pairs the server only after its owner approved it there.
func (a *Agent) followConnectorPairing(ctx context.Context, task *guardreach.ConnectorPairingTask) {
	if a.cfg.Connector == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.connectorTask = task; task != nil && !a.connectorAsking {
		a.connectorAsking = true
		go a.askForConnectorPairing(ctx)
	}
}

func (a *Agent) askForConnectorPairing(ctx context.Context) {
	started, slower := a.cfg.Now(), time.Duration(0)
	for {
		a.mu.Lock()
		task := a.connectorTask
		a.mu.Unlock()
		wait := connectorAskLater
		if a.cfg.Now().Sub(started) < connectorAskSoonFor {
			wait = connectorAskSoon
		}
		if task != nil {
			answer, err := a.askConnectorOnce(ctx, *task)
			limited := err == nil && answer.State == guardexec.ConnectorPairFailed && answer.Reason == guardexec.ConnectorPairRateLimited
			switch {
			case limited:
				slower = min(max(2*slower, connectorAskSlower), connectorAskLater)
				// Servers behind one address must not come back together.
				wait = max(wait, slower+rand.N(slower/2)) // #nosec G404 -- spreads requests, protects nothing.
				a.log.Info("connector_pairing_asks_less_often", "retry_in", wait.Round(time.Second).String())
			case err != nil:
				a.log.Warn("connector_pairing_not_asked", "code", connectorProblem(err))
			case answer.State == guardexec.ConnectorPairFailed:
				a.log.Warn("connector_pairing_not_asked", "code", answer.Reason)
			case answer.State == guardexec.ConnectorPairPaired:
				a.log.Info("connector_paired")
				return
			case answer.State == guardexec.ConnectorPairTextRequired:
				a.log.Info("connector_pairing_needs_text")
				// Servers told so together must not come back together.
				wait = connectorAskAgain + rand.N(connectorAskAgain/4) // #nosec G404 -- spreads requests, protects nothing.
			}
			if !limited {
				slower = 0
			}
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// connectorProblem names a problem by its code; the executor's own log has the
// words.
func connectorProblem(err error) string {
	var refused *guardexec.Error
	switch {
	case errors.As(err, &refused):
		return refused.Code
	case errors.Is(err, errOtherServer):
		return "other_server"
	}
	return "executor_unavailable"
}

func (a *Agent) askConnectorOnce(ctx context.Context, task guardreach.ConnectorPairingTask) (guardexec.ConnectorPairing, error) {
	answer, err := a.cfg.Connector.ConnectorPair(ctx, guardexec.ConnectorPairParams{Grant: task.Grant})
	if err != nil || answer.State != guardexec.ConnectorPairKey {
		return answer, err
	}
	if answer.ServerID != a.cfg.ServerID {
		return guardexec.ConnectorPairing{}, errOtherServer
	}
	proof, err := a.cfg.Manager.MintConnectorProof(guardidentity.ConnectorProofInput{
		Issuer: a.cfg.WorkerID, Subject: a.cfg.ServerID, TenantID: task.TenantID, ConnectorKey: answer.ConnectorKey, Now: a.cfg.Now(),
	})
	if err != nil {
		return guardexec.ConnectorPairing{}, err
	}
	return a.cfg.Connector.ConnectorPair(ctx, guardexec.ConnectorPairParams{Grant: task.Grant, GuardProof: proof})
}
