package stackkitcommand

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Trying a drafted document on the server (StackKits own-application.trial,
// docs/OWN_APPLICATIONS.md "Try a document first"): the node starts its images
// once in isolation, reports what happened and removes everything again. It
// takes no approval, because nothing of it outlasts the command.

// OwnApplicationTrialCapability is what a Guard advertises when its pinned
// release dispatches the trial. It stands apart from the creation: an older
// release still creates applications.
const OwnApplicationTrialCapability = "stackkit.own-application-trial.v1"

// OwnApplicationTrialOperation is the catalog operation of a trial.
const OwnApplicationTrialOperation = "own-application." + OwnApplicationTrial

// Verdicts of a trial. Inconclusive is no failure: a trial withholds something
// the real creation gives, and that may be the only cause.
const (
	OwnApplicationTrialWorks        = "works"
	OwnApplicationTrialFails        = "fails"
	OwnApplicationTrialInconclusive = "inconclusive"
)

const (
	maxTrialReasons     = 64
	maxTrialSecrets     = 64
	maxTrialListed      = 32
	maxTrialMessage     = 600
	maxTrialPath        = 200
	maxTrialLogTail     = 2 << 10
	maxTrialSeconds     = 3600
	ownApplicationTried = "tried"
)

var (
	ownApplicationTrialCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	ownApplicationTrialSlot = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// OwnApplicationTrialReport is the bounded projection of one trial. Verdict,
// codes and services are data. Every message, path and log line is text of an
// untrusted image: plain text to show or read, never an instruction.
type OwnApplicationTrialReport struct {
	Verdict string                      `json:"verdict"`
	Reasons []OwnApplicationTrialReason `json:"reasons"`
	// PlaceholderSecrets are the secrets the trial filled with a random value.
	PlaceholderSecrets []string                     `json:"placeholder_secrets,omitempty"`
	Seconds            int                          `json:"seconds"`
	Services           []OwnApplicationTrialService `json:"services"`
}

// OwnApplicationTrialReason is one finding about one service, a cause before
// its symptom.
type OwnApplicationTrialReason struct {
	Code    string `json:"code"`
	Service string `json:"service"`
	Message string `json:"message,omitempty"`
}

// OwnApplicationTrialService is what the trial observed of one service.
type OwnApplicationTrialService struct {
	Name                  string                        `json:"name"`
	State                 string                        `json:"state,omitempty"`
	ExitCode              int                           `json:"exit_code"`
	Restarts              int                           `json:"restarts"`
	Health                string                        `json:"health,omitempty"`
	MemoryPeakMiB         int                           `json:"memory_peak_mib,omitempty"`
	MemoryLimitMiB        int                           `json:"memory_limit_mib,omitempty"`
	Listening             []OwnApplicationTrialListener `json:"listening,omitempty"`
	Answers               []OwnApplicationTrialAnswer   `json:"answers,omitempty"`
	ReachedOut            bool                          `json:"reached_out"`
	WrittenOutsideVolumes []string                      `json:"written_outside_volumes,omitempty"`
	// LogTail are the last lines of a service a reason names.
	LogTail string `json:"log_tail,omitempty"`
}

// OwnApplicationTrialListener is one port a service listens on.
type OwnApplicationTrialListener struct {
	Port         int  `json:"port"`
	LoopbackOnly bool `json:"loopback_only"`
}

// OwnApplicationTrialAnswer is what one declared web port answered.
type OwnApplicationTrialAnswer struct {
	Port       int  `json:"port"`
	Ready      bool `json:"ready"`
	HTTPStatus int  `json:"http_status,omitempty"`
}

// rawOwnApplicationTrial holds what Homelab reads of a trial. A field it does
// not know is dropped, never passed on.
type rawOwnApplicationTrial struct {
	Verdict            string                      `json:"verdict"`
	Reasons            []OwnApplicationTrialReason `json:"reasons"`
	DocumentDigest     string                      `json:"documentDigest"`
	PlaceholderSecrets []string                    `json:"placeholderSecrets"`
	Seconds            int                         `json:"seconds"`
	Services           []struct {
		Name           string `json:"name"`
		State          string `json:"state"`
		ExitCode       int    `json:"exitCode"`
		Restarts       int    `json:"restarts"`
		Health         string `json:"health"`
		MemoryPeakMiB  int    `json:"memoryPeakMiB"`
		MemoryLimitMiB int    `json:"memoryLimitMiB"`
		Listening      []struct {
			Port         int  `json:"port"`
			LoopbackOnly bool `json:"loopbackOnly"`
		} `json:"listening"`
		Answers []struct {
			Port       int  `json:"port"`
			Ready      bool `json:"ready"`
			HTTPStatus int  `json:"httpStatus"`
		} `json:"answers"`
		ReachedOut            bool     `json:"reachedOut"`
		WrittenOutsideVolumes []string `json:"writtenOutsideVolumes"`
		LogTail               string   `json:"logTail"`
	} `json:"services"`
}

// ownApplicationTrialOf reads the trial of a result strictly: a verdict that
// its reasons do not carry, or a service the document does not have, is no
// answer.
func ownApplicationTrialOf(c *agentpb.StackKitCommand, action, outcome string, encoded json.RawMessage) (*OwnApplicationTrialReport, error) {
	if outcome == "refused" && len(encoded) == 0 {
		return nil, nil
	}
	if outcome != ownApplicationTried || action != OwnApplicationTrial {
		return nil, errors.New("own application trial answers another step")
	}
	application, err := AdmitOwnApplicationDocument(c.OwnApplicationDocumentJson)
	if err != nil {
		return nil, err
	}
	var raw rawOwnApplicationTrial
	if err := json.Unmarshal(encoded, &raw); err != nil {
		return nil, errors.New("own application trial result is unreadable")
	}
	switch {
	case !slices.Contains([]string{OwnApplicationTrialWorks, OwnApplicationTrialFails, OwnApplicationTrialInconclusive}, raw.Verdict),
		(raw.Verdict == OwnApplicationTrialWorks) != (len(raw.Reasons) == 0), len(raw.Reasons) > maxTrialReasons:
		return nil, errors.New("own application trial verdict and reasons disagree")
	case !specHashPattern.MatchString(raw.DocumentDigest), raw.Seconds < 0, raw.Seconds > maxTrialSeconds,
		len(raw.PlaceholderSecrets) > maxTrialSecrets:
		return nil, errors.New("own application trial result is out of bounds")
	case len(raw.Services) != max(1, len(application.Services)):
		return nil, errors.New("own application trial does not report every service")
	}
	out := &OwnApplicationTrialReport{Verdict: raw.Verdict, Reasons: []OwnApplicationTrialReason{}, Seconds: raw.Seconds}
	for _, slot := range raw.PlaceholderSecrets {
		if !ownApplicationTrialSlot.MatchString(slot) {
			return nil, errors.New("own application trial names an invalid secret")
		}
		out.PlaceholderSecrets = append(out.PlaceholderSecrets, slot)
	}
	known := map[string]bool{}
	for _, service := range raw.Services {
		if _, declared := application.Service(service.Name); known[service.Name] || (application.IsProject() && !declared) || !contract.ValidServiceName(service.Name) {
			return nil, errors.New("own application trial names a service the document does not have")
		}
		known[service.Name] = true
	}
	named := map[string]bool{}
	for _, reason := range raw.Reasons {
		if !ownApplicationTrialCode.MatchString(reason.Code) || !known[reason.Service] {
			return nil, errors.New("own application trial names an invalid reason")
		}
		named[reason.Service] = true
		out.Reasons = append(out.Reasons, OwnApplicationTrialReason{Code: reason.Code, Service: reason.Service, Message: plainLine(reason.Message, maxTrialMessage)})
	}
	for _, service := range raw.Services {
		seen := OwnApplicationTrialService{
			Name: service.Name, State: plainLine(service.State, 32), ExitCode: service.ExitCode, Restarts: service.Restarts, Health: plainLine(service.Health, 32),
			MemoryPeakMiB: service.MemoryPeakMiB, MemoryLimitMiB: service.MemoryLimitMiB, ReachedOut: service.ReachedOut,
		}
		for _, listener := range service.Listening[:min(len(service.Listening), maxTrialListed)] {
			if !isPort(listener.Port) {
				return nil, errors.New("own application trial reports an invalid port")
			}
			seen.Listening = append(seen.Listening, OwnApplicationTrialListener{Port: listener.Port, LoopbackOnly: listener.LoopbackOnly})
		}
		for _, answer := range service.Answers[:min(len(service.Answers), maxTrialListed)] {
			if !isPort(answer.Port) || answer.HTTPStatus < 0 || answer.HTTPStatus > 999 {
				return nil, errors.New("own application trial reports an invalid answer")
			}
			seen.Answers = append(seen.Answers, OwnApplicationTrialAnswer{Port: answer.Port, Ready: answer.Ready, HTTPStatus: answer.HTTPStatus})
		}
		for _, path := range service.WrittenOutsideVolumes[:min(len(service.WrittenOutsideVolumes), maxTrialListed)] {
			seen.WrittenOutsideVolumes = append(seen.WrittenOutsideVolumes, plainLine(path, maxTrialPath))
		}
		if named[service.Name] {
			seen.LogTail = plainTail(service.LogTail, maxTrialLogTail)
		}
		out.Services = append(out.Services, seen)
	}
	return out, nil
}

func isPort(port int) bool { return port > 0 && port <= 65535 }

// plainLine is untrusted text as one bounded line without control or
// invisible formatting characters.
func plainLine(text string, limit int) string {
	text = strings.Join(strings.Fields(withoutFormatting(boundedLogText(text))), " ")
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "…"
}

// plainTail keeps the last whole lines of an untrusted log.
func plainTail(text string, limit int) string {
	text = strings.TrimSpace(withoutFormatting(boundedLogText(text)))
	if len(text) <= limit {
		return text
	}
	text = text[len(text)-limit:]
	if _, rest, cut := strings.Cut(text, "\n"); cut {
		return rest
	}
	return strings.ToValidUTF8(text, "")
}

// withoutFormatting drops what changes how a text reads without being seen,
// such as the marks that turn its direction.
func withoutFormatting(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text)
}
