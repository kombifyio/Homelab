package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// HomeAddressCommandTimeout bounds one step of the home's own kombify.me
// address. Opening it proves the sign-in, starts a container whose image a
// fresh server pulls, and closes it again when that ends half way.
const HomeAddressCommandTimeout = 7 * time.Minute

// ErrHomeAddressUnavailable is returned while no typed command channel is
// configured; the routes then stay unregistered.
var ErrHomeAddressUnavailable = errors.New("the home's own address is unavailable")

// HomeAddressDispatcher sends the steps of a home's own kombify.me address to
// its server through the typed StackKit command channel. The hub refuses an
// agent that does not advertise stackkit.home-address.v1.
type HomeAddressDispatcher struct {
	sender          StackKitCommandSender
	releaseResolver func() (*stackkitrelease.Release, error)
	// jobID is set for the steps of a job. It names each of its changes, so that
	// a change is sent once however often the job comes back to it.
	jobID string
}

// NewHomeAddressDispatcher returns nil without a sender.
func NewHomeAddressDispatcher(sender StackKitCommandSender) *HomeAddressDispatcher {
	if sender == nil {
		return nil
	}
	return &HomeAddressDispatcher{sender: sender, releaseResolver: configuredTargetStackKitRelease}
}

// Request asks kombify.me for an address for the home and sends the
// confirmation mail; again it sends the mail again, and another e-mail address
// takes the place of the first. language is the mail's, or "" for English.
func (d *HomeAddressDispatcher) Request(ctx context.Context, target HostOperationTarget, email, name, language string) (stackkitcommand.HomeAddress, error) {
	return d.run(ctx, target, &agentpb.StackKitCommand{
		Operation:     agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST,
		OwnerApproved: true, OwnerEmail: email, StackName: name, MailLanguage: language,
	})
}

// Status reads whether the mail was confirmed. It never sends one.
func (d *HomeAddressDispatcher) Status(ctx context.Context, target HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	return d.run(ctx, target, &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS})
}

// Open makes the home reachable from the internet at its address.
func (d *HomeAddressDispatcher) Open(ctx context.Context, target HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	return d.run(ctx, target, &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN, OwnerApproved: true})
}

// Withdraw closes the way in and gives the address back. The server refuses it
// for the address its home was set up with.
func (d *HomeAddressDispatcher) Withdraw(ctx context.Context, target HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	return d.run(ctx, target, &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW, OwnerApproved: true})
}

// WithdrawForRemoval does the same for a home that is being removed.
func (d *HomeAddressDispatcher) WithdrawForRemoval(ctx context.Context, target HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	return d.run(ctx, target, &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW, OwnerApproved: true, HomeRemoval: true})
}

func (d *HomeAddressDispatcher) run(ctx context.Context, target HostOperationTarget, command *agentpb.StackKitCommand) (stackkitcommand.HomeAddress, error) {
	if d == nil || d.sender == nil {
		return stackkitcommand.HomeAddress{}, ErrHomeAddressUnavailable
	}
	release, err := d.releaseResolver()
	if err != nil {
		return stackkitcommand.HomeAddress{}, fmt.Errorf("resolve pinned StackKits release: %w", err)
	}
	if release == nil {
		return stackkitcommand.HomeAddress{}, errors.New("pinned published StackKits release is not configured")
	}
	if d.jobID != "" && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS {
		// A change may have been sent before, by this process too. Its record is
		// read first and its answer taken; an unclear one is not sent again.
		command.CommandId = homeAddressCommandID(d.jobID, target.AgentID, command.Operation)
		ctx = contextWithEarlierCommands(ctx)
	} else {
		if command.CommandId, err = newHostOperationCommandID(); err != nil {
			return stackkitcommand.HomeAddress{}, err
		}
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS {
			ctx = contextWithNewRead(ctx)
		}
	}
	command.TimeoutSeconds = int32(HomeAddressCommandTimeout / time.Second)
	command.Release = grpcserver.StackKitReleasePinFor(*release)
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return stackkitcommand.HomeAddress{}, err
	}
	result, err := sendStackKitCommandBoundedWithGraceForTenant(ctx, d.sender, target.TenantID, target.AgentID, command, hostOperationGrace)
	if err != nil {
		return stackkitcommand.HomeAddress{}, err
	}
	if err := stackkitcommand.ValidateResult(result, command); err != nil {
		return stackkitcommand.HomeAddress{}, err
	}
	return stackkitcommand.ParseHomeAddress(command, result)
}

// homeAddressCommandID names one change of a job on one server.
func homeAddressCommandID(jobID, agentID string, operation agentpb.StackKitOperation) string {
	sum := sha256.Sum256([]byte(jobID + "\x00" + agentID + "\x00" + operation.String()))
	return "homeaddr-" + hex.EncodeToString(sum[:16])
}

// HomeAddressName makes the DNS label an address is built from out of the name
// a person gave the homelab. A name without a usable letter becomes "home".
func HomeAddressName(name string) string {
	var label strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if spelled, ok := homeAddressLetters[r]; ok {
			label.WriteString(spelled)
			continue
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			label.WriteRune(r)
			continue
		}
		if text := label.String(); text != "" && !strings.HasSuffix(text, "-") {
			label.WriteByte('-')
		}
	}
	short := label.String()
	if len(short) > homeAddressNameLimit {
		short = short[:homeAddressNameLimit]
	}
	if short = strings.Trim(short, "-"); short == "" {
		return "home"
	}
	return short
}

const homeAddressNameLimit = 32

var homeAddressLetters = map[rune]string{
	'ä': "ae", 'ö': "oe", 'ü': "ue", 'ß': "ss", 'é': "e", 'è': "e", 'ê': "e", 'à': "a", 'â': "a", 'á': "a",
	'ç': "c", 'í': "i", 'î': "i", 'ñ': "n", 'ó': "o", 'ô': "o", 'ú': "u", 'û': "u",
}

// StackDomainBase reads network.domain.base of a stored stack's setup.
func StackDomainBase(config map[string]any) string {
	spec := mapFromInterface(config[payloadKeyStackSpecV2])
	domain := mapFromInterface(mapFromInterface(spec["network"])["domain"])
	return strings.TrimSpace(stringFromInterface(domain["base"]))
}
