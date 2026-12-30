package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// What StackKits keeps about the home's own kombify.me address, relative to the
// workspace. The Guard reads only the fields named here; the registration key
// in the first file is never decoded.
const (
	homeAddressRegistration = ".stackkit/custody/kombify-me/registration.json"
	homeAddressConnector    = ".stackkit/custody/remote-reach/state.json"

	homeAddressZone        = ".kombify.me"
	homeAddressOutputLimit = 64 << 10
	homeAddressStepLimit   = 90 * time.Second
	// StackKits waits up to two minutes for the connector it starts.
	homeAddressOpenLimit     = 3 * time.Minute
	homeAddressProbeLimit    = 10 * time.Second
	homeAddressRemoteRouter  = "stackkit-basement-core-router-remote-1"
	homeAddressRemoteNetwork = "stackkit-remote-connector"
	homeAddressConnectorName = "stackkit-remote-reach-connector"
)

// runHomeAddress runs one step of the home's own kombify.me address. args are
// the prepared arguments of the step; every other argv is fixed here. "open" is
// answered only for an address whose way in this step or an earlier one proved
// safe; whatever ends half way is closed again.
func runHomeAddress(ctx context.Context, binary, workDir string, args []string, command *agentpb.StackKitCommand) (stackkitcommand.HomeAddress, error) {
	step := homeAddressStep{binary: binary, workDir: workDir, args: args, language: command.MailLanguage,
		observes: !stackkitcommand.IsMutatingCommand(command)}
	before, err := readHomeAddress(ctx, workDir)
	if err != nil {
		return stackkitcommand.HomeAddress{}, err
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS:
		if before.State != stackkitcommand.HomeAddressOpen && before.State != stackkitcommand.HomeAddressConfirmed && homeAddressWayInOpen(ctx, workDir) {
			before.Reason = stackkitcommand.HomeAddressReasonNotClosed
			return before, nil
		}
		if before.State != stackkitcommand.HomeAddressWaiting {
			// Nothing was asked for, or the address belongs to the home already:
			// only an open request has to ask kombify.me.
			return before, nil
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST:
		if before.Domain != "" {
			if strings.EqualFold(before.Email, command.OwnerEmail) || homeAddressInUse(workDir, before.Domain) {
				// The address belongs to this home already.
				return before, nil
			}
			// It was confirmed with another person's e-mail address and no home
			// uses it, so it is given back before a new one is asked for.
			if after, done, err := step.giveBack(ctx, before); err != nil || !done {
				return after, err
			}
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN:
		return step.open(ctx, before)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW:
		if before.State != stackkitcommand.HomeAddressOpen && homeAddressWayInOpen(ctx, workDir) {
			// No confirmed address, but its connector may run all the same.
			_ = step.run(ctx, "reach", "disable")
			if homeAddressWayInOpen(ctx, workDir) {
				before.Reason = stackkitcommand.HomeAddressReasonNotClosed
				return before, nil
			}
		}
		if before.State == stackkitcommand.HomeAddressNone {
			return before, nil
		}
		if !command.HomeRemoval && before.Domain != "" && homeAddressInUse(workDir, before.Domain) {
			before.Reason = stackkitcommand.HomeAddressReasonInUse
			return before, nil
		}
		after, _, err := step.giveBack(ctx, before)
		return after, err
	default:
		return stackkitcommand.HomeAddress{}, fmt.Errorf("unsupported home address step %s", command.Operation)
	}
	return step.answer(ctx, step.runPrepared(ctx, homeAddressStepLimit))
}

// readHomeAddress reads what this home holds: nothing, an open request, the
// address, or the address with a running way in.
func readHomeAddress(ctx context.Context, workDir string) (stackkitcommand.HomeAddress, error) {
	answer := stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressNone}
	var registration struct {
		Status   string `json:"status"`
		Base     string `json:"base"`
		Email    string `json:"email"`
		KeyLabel string `json:"keyLabel"`
	}
	if err := readHomeRecord(workDir, homeAddressRegistration, &registration); errors.Is(err, os.ErrNotExist) {
		return answer, nil
	} else if err != nil {
		return answer, fmt.Errorf("read the home's address registration: %w", err)
	}
	if email := registration.Email; stackkitcommand.ValidOwnerEmail(email) {
		answer.Email = email
	}
	answer.KeyLabel = registration.KeyLabel
	domain := registration.Base + homeAddressZone
	if registration.Status != "active" || !stackkitcommand.ValidHomeAddressDomain(domain) {
		answer.State = stackkitcommand.HomeAddressWaiting
		return answer, nil
	}
	answer.State, answer.Domain = stackkitcommand.HomeAddressConfirmed, domain
	if homeAddressWayInOpen(ctx, workDir) {
		answer.State = stackkitcommand.HomeAddressOpen
	}
	return answer, nil
}

// homeAddressWayInOpen reports whether the way in to this home's own address
// may be open. StackKits writes its record last, so without one the connector
// itself is looked for, and what cannot be told counts as open.
func homeAddressWayInOpen(ctx context.Context, workDir string) bool {
	var connector struct {
		Mode string `json:"mode"`
	}
	err := readHomeRecord(workDir, homeAddressConnector, &connector)
	if err == nil {
		// Another mode is the Owner's own domain, which this address is not.
		return connector.Mode == "kombify-me"
	}
	if !errors.Is(err, os.ErrNotExist) {
		return true
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}
	if containerruntime.EngineMayBeAsked(ctx) != nil {
		// What a stopped engine holds is not known; unknown counts as in use.
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, homeAddressProbeLimit)
	defer cancel()
	output, err := exec.CommandContext(ctx, "docker", "ps", "--all", "--quiet", "--filter", "name=^/"+homeAddressConnectorName+"$").Output()
	return err != nil || strings.TrimSpace(string(output)) != ""
}

// homeAddressInUse reports whether the home on this server was set up with
// domain. The home's own list decides; without it, its description does. What
// cannot be read counts as in use.
func homeAddressInUse(workDir, domain string) bool {
	var access struct {
		Domain string `json:"domain"`
	}
	err := readHomeRecord(workDir, nodehome.AccessManifest, &access)
	if err == nil {
		return strings.EqualFold(access.Domain, domain)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return true
	}
	spec, err := nodehome.ReadFile(workDir, nodehome.AppliedSpecPath(workDir), nodehome.MaxRecordBytes)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	return err != nil || strings.Contains(strings.ToLower(string(spec)), strings.ToLower(domain))
}

// What StackKits puts in front of the listener that becomes public: every
// request on it asks the Access Gate first, whatever container it is for.
const (
	homeAddressRemoteEntry  = "--entrypoints.remote.http.middlewares="
	homeAddressRemoteGate   = "stackkit-access-gate-remote@docker"
	homeAddressRemoteLabel  = "io.stackkit.remote-listener=true"
	homeAddressRefusalCode  = "access_gate_denied"
	homeAddressAdminPage    = "/settings/admin/users"
	homeAddressProofTries   = 3
	homeAddressProofPause   = 5 * time.Second
	homeAddressProofLimit   = 90 * time.Second
	homeAddressAnswerLimit  = 16 << 10
	homeAddressRoutesLimit  = 200
	homeAddressHTTPRouter   = "traefik.http.routers."
	homeAddressListenerPort = "8000"
	// The home's own core: the sign-in, the Hub and the Access Gate.
	homeAddressCoreProject  = "stackkit-basement-core"
	homeAddressGateService  = "stackkit-server"
	homeAddressLoginService = "pocketid"
	homeAddressHubService   = "hub"
	homeAddressGateRoutes   = "STACKKIT_ACCESS_GATE_ROUTES="
	homeAddressGateSchema   = "stackkit.access-gate-routes/v1"
	homeAddressLocalOnly    = "local-only"
	homeAddressPublished    = "public"
	homeAddressSignIn       = "sign-in"
	homeAddressApplication  = "user"
	// homeAddressPersonAndDevice: the signed-in person on an enrolled device.
	homeAddressPersonAndDevice = "human+device"
	// homeAddressAgent: the Owner's own agents, only at homeAddressAgentPath of
	// the home's own page.
	homeAddressAgent     = "agent"
	homeAddressAgentPath = "/mcp"
	// homeAddressWorkerPath is where the gate itself answers everybody, for an
	// application that takes its sign-in from the gate: with a script that only
	// removes that application's old service worker from the browser.
	homeAddressWorkerPath = "/sw.js"
)

var (
	// The listener's only entries and the only source of its routes, exactly as
	// StackKits renders them.
	homeAddressRemoteArguments = []string{
		"--entrypoints.traefik.address=127.0.0.1:8080", "--entrypoints.remote.address=:" + homeAddressListenerPort,
		"--providers.docker.endpoint=tcp://socket-proxy:2375", "--providers.docker.exposedbydefault=false", "--providers.docker.constraints=label(`io.stackkit.remote-listener`,`true`)",
	}
	homeAddressContainerID = regexp.MustCompile(`^[a-f0-9]{64}$`)
	homeAddressHostRule    = regexp.MustCompile("^Host\\(`([a-z0-9.-]+)`\\)$")
	// homeAddressAppHostRule is the one rule that serves more than one name: the
	// personal server addresses StackKits gives phone apps, "app-" and 26 random
	// letters directly under the home's own domain. The gate gives each of them
	// out to one person and device and refuses every other name of that form.
	homeAddressAppHostRule = regexp.MustCompile("^HostRegexp\\(`\\^app-\\[a-z2-7\\]\\{26\\}((?:\\\\\\.[a-z0-9-]+)+)\\\\z`\\)$")
	homeAddressPathRule    = regexp.MustCompile("Path(?:Prefix)?\\(`(/[^`]*)`\\)")
	// homeAddressStrangerPaths are asked of a route that takes every path.
	homeAddressStrangerPaths = []string{"/", "/login", "/api/"}
)

// homeAddressReady tells whether the home may be public at domain: "" or the
// reason why not. An answer that is only missing is asked for again; anything
// that lets a stranger further than the sign-in ends it at once.
func homeAddressReady(ctx context.Context, workDir, domain string) string {
	ctx, cancel := context.WithTimeout(ctx, homeAddressProofLimit)
	defer cancel()
	for try := 1; ; try++ {
		reason, final := homeAddressProof(ctx, workDir, domain)
		if reason == "" || final || try == homeAddressProofTries {
			return reason
		}
		select {
		case <-ctx.Done():
			return reason
		case <-time.After(homeAddressProofPause):
		}
	}
}

// homeAddressProof asks the very listener that becomes public, as a stranger
// without any credential. Which names it serves is read from the containers it
// takes its routes from, and what each of them is from the table the running
// Access Gate decides by, never from a list of this program.
func homeAddressProof(ctx context.Context, workDir, domain string) (reason string, final bool) {
	const notReady = stackkitcommand.HomeAddressReasonSignInNotReady
	var access struct {
		Domain          string `json:"domain"`
		SignInOriginURL string `json:"signInOriginUrl"`
	}
	if err := readHomeRecord(workDir, nodehome.AccessManifest, &access); err != nil {
		return stackkitcommand.HomeAddressReasonNoHome, true
	}
	if !strings.EqualFold(access.Domain, domain) {
		return stackkitcommand.HomeAddressReasonOtherAddress, true
	}
	origin, err := url.Parse(access.SignInOriginURL)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" {
		return notReady, false
	}
	signIn, hub := strings.ToLower(origin.Hostname()), "base."+domain
	// The sign-in answers at its own address and at its name in the home.
	core := map[string]string{signIn: homeAddressLoginService, "id." + domain: homeAddressLoginService, hub: homeAddressHubService}
	listener, err := homeAddressListener(ctx)
	if err != nil {
		return stackkitcommand.HomeAddressReasonNoHome, false
	}
	routes, known, err := homeAddressRoutes(ctx)
	if err != nil {
		return notReady, false
	}
	private := map[string]bool{}
	for _, entry := range known {
		if entry.Exposure == homeAddressLocalOnly {
			continue
		}
		// The gate lets a stranger through to a sign-in, so only the home's own
		// sign-in may be one. Everything else, administration included, asks for
		// the signed-in person and an enrolled device; that is tried below.
		if entry.Privilege == homeAddressSignIn && core[entry.Host] == "" {
			return notReady, true
		}
		// What is more than an application asks for the person and the device
		// both. The one exception is the home's own address for the Owner's
		// agents; that it refuses a stranger is tried below.
		agents := entry.Authentication == homeAddressAgent && entry.Host == hub && entry.Path == homeAddressAgentPath
		if entry.Privilege != homeAddressSignIn && entry.Privilege != homeAddressApplication && entry.Authentication != homeAddressPersonAndDevice && !agents {
			return notReady, true
		}
		if entry.Exposure != homeAddressPublished {
			private[entry.Host] = true
		}
	}
	served := false
	for _, route := range routes {
		if owner := core[route.host]; owner != "" {
			// Only the sign-in and the home's own page answer at these names; the
			// gate itself serves its part of both.
			if route.service != owner && route.service != homeAddressGateService {
				return notReady, true
			}
			served = served || route.host == signIn && route.service == homeAddressLoginService
			if route.service != homeAddressHubService {
				continue
			}
		} else if !strings.HasSuffix(route.host, "."+domain) {
			return notReady, true
		}
		if !private[route.host] && slices.ContainsFunc(known, func(entry homeAddressGateRoute) bool {
			return entry.Host == route.host && entry.Exposure == homeAddressPublished
		}) {
			// The Owner published this one application to everybody, and nothing
			// else answers at its name.
			continue
		}
		// A name the table does not have, an application of the Owner's own, is
		// asked like every other: the gate knows it or refuses it.
		for _, path := range route.paths {
			answer, err := homeAddressAsk(ctx, listener, route.host, path)
			if err != nil {
				return notReady, false
			}
			switch {
			case answer.refused():
			case route.service == homeAddressGateService && path == homeAddressWorkerPath && answer.script:
			case answer.absent() && route.waiting:
				// The router serves no container that is not healthy, so nobody
				// gets anywhere at this name; it does not keep the home closed.
			case answer.absent():
				return notReady, false
			default:
				return notReady, true
			}
		}
	}
	if !served {
		return notReady, false
	}
	// The page that asks a stranger to sign in, and nothing behind it.
	page, err := homeAddressAsk(ctx, listener, signIn, "/")
	if err != nil || page.status != http.StatusOK {
		return notReady, false
	}
	for _, closed := range []struct{ host, path string }{{signIn, homeAddressAdminPage}, {"id." + domain, homeAddressAdminPage}, {hub, homeAddressAgentPath}} {
		answer, err := homeAddressAsk(ctx, listener, closed.host, closed.path)
		if err != nil {
			return notReady, false
		}
		if !answer.refused() {
			return notReady, true
		}
	}
	// The home's own page shows a stranger nothing but how to connect a device.
	front, err := homeAddressAsk(ctx, listener, hub, "/")
	if err != nil {
		return notReady, false
	}
	if front.status < http.StatusBadRequest {
		return notReady, true
	}
	return "", true
}

// homeAddressListener is the address of the home's public listener on the
// connector network, which only the reach connector shares with it. It is
// given only while every request on that listener passes the Access Gate.
func homeAddressListener(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, homeAddressProbeLimit)
	defer cancel()
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return "", err
	}
	output, err := exec.CommandContext(ctx, "docker", "inspect", "--type", "container", "--format", "{{json .}}", homeAddressRemoteRouter).Output()
	if err != nil {
		return "", err
	}
	var router struct {
		Config struct {
			Cmd []string
			Env []string
		}
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string
			}
		}
	}
	if err := json.Unmarshal(output, &router); err != nil {
		return "", err
	}
	gated, rendered := 0, map[string]int{}
	for _, argument := range router.Config.Cmd {
		argument = strings.ToLower(argument)
		switch {
		case strings.HasPrefix(argument, homeAddressRemoteEntry):
			first, _, _ := strings.Cut(strings.TrimPrefix(argument, homeAddressRemoteEntry), ",")
			if first != homeAddressRemoteGate {
				return "", errors.New("the public listener does not ask the access gate first")
			}
			gated++
		case slices.Contains(homeAddressRemoteArguments, argument):
			rendered[argument]++
		case strings.HasPrefix(argument, "--entrypoints.") && strings.Contains(argument, ".address="),
			strings.HasPrefix(argument, "--providers."),
			strings.HasPrefix(argument, "--configfile"), strings.HasPrefix(argument, "--api"), strings.HasPrefix(argument, "--experimental"):
			return "", errors.New("the public listener has another way in or takes routes from elsewhere")
		}
	}
	for _, argument := range homeAddressRemoteArguments {
		if rendered[argument] != 1 {
			gated = 0
		}
	}
	if gated != 1 {
		return "", errors.New("the public listener is not the one StackKits renders")
	}
	// Its settings could come from the environment or a file as well.
	for _, variable := range router.Config.Env {
		if strings.HasPrefix(strings.ToUpper(variable), "TRAEFIK_") {
			return "", errors.New("the public listener takes settings from its environment")
		}
	}
	ip := net.ParseIP(router.NetworkSettings.Networks[homeAddressRemoteNetwork].IPAddress)
	if ip == nil || !ip.IsPrivate() {
		return "", errors.New("the public listener has no address on the connector network")
	}
	return net.JoinHostPort(ip.String(), homeAddressListenerPort), nil
}

// homeAddressRoutes lists what the public listener serves, from the labels of
// the running containers it takes its routes from, and the gate's own table. A
// route without an exact name, or past the HTTP gate, is an error.
func homeAddressRoutes(ctx context.Context) ([]homeAddressRoute, []homeAddressGateRoute, error) {
	ctx, cancel := context.WithTimeout(ctx, homeAddressProbeLimit)
	defer cancel()
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return nil, nil, err
	}
	output, err := exec.CommandContext(ctx, "docker", "ps", "--quiet", "--no-trunc", "--filter", "label="+homeAddressRemoteLabel).Output()
	if err != nil {
		return nil, nil, err
	}
	var routes []homeAddressRoute
	var known []homeAddressGateRoute
	for _, id := range strings.Fields(string(output)) {
		if !homeAddressContainerID.MatchString(id) {
			return nil, nil, errors.New("docker named no container")
		}
		output, err := exec.CommandContext(ctx, "docker", "inspect", "--type", "container", "--format", "{{json .}}", id).Output() // #nosec G204 -- fixed executable and a validated ID
		if err != nil {
			return nil, nil, err
		}
		var container struct {
			Config struct {
				Labels map[string]string
				Env    []string
			}
			State struct {
				Health *struct{ Status string }
			}
		}
		if err := json.Unmarshal(output, &container); err != nil {
			return nil, nil, err
		}
		service := ""
		if container.Config.Labels["com.docker.compose.project"] == homeAddressCoreProject {
			service = container.Config.Labels["com.docker.compose.service"]
		}
		found, err := homeAddressLabelRoutes(container.Config.Labels, service)
		if err != nil {
			return nil, nil, err
		}
		if health := container.State.Health; health != nil && (health.Status == "starting" || health.Status == "unhealthy") {
			for i := range found {
				found[i].waiting = true
			}
		}
		routes = append(routes, found...)
		if service == homeAddressGateService {
			if known, err = homeAddressGateTable(container.Config.Env); err != nil {
				return nil, nil, err
			}
		}
	}
	if len(routes) == 0 || len(routes) > homeAddressRoutesLimit || len(known) == 0 {
		return nil, nil, errors.New("the public listener serves no known set of names")
	}
	return routes, known, nil
}

// homeAddressRule reads a router rule: one or more exact names, each joined to
// its path conditions with "and". A rule that could match any other name is not
// exact. The personal server addresses of phone apps stand for all of their
// form: hosts then holds one that nobody was given, which the gate must refuse.
func homeAddressRule(rule string) (hosts, paths []string, exact bool) {
	rule = strings.TrimSpace(rule)
	if inner, wrapped := homeAddressUnwrap(rule); wrapped {
		return homeAddressRule(inner)
	}
	if choices := homeAddressSplit(rule, "||"); len(choices) > 1 {
		for _, choice := range choices {
			names, under, ok := homeAddressRule(choice)
			if !ok {
				return nil, nil, false
			}
			hosts, paths = append(hosts, names...), append(paths, under...)
			if len(under) == 0 {
				paths = append(paths, homeAddressStrangerPaths...)
			}
		}
		return hosts, paths, true
	}
	conditions := homeAddressSplit(rule, "&&")
	if len(conditions) == 1 {
		if name := homeAddressHostRule.FindStringSubmatch(rule); name != nil {
			return []string{name[1]}, nil, true
		}
		if parent := homeAddressAppHostRule.FindStringSubmatch(rule); parent != nil {
			return []string{homeAddressUnknownAppHost(strings.ReplaceAll(parent[1], `\.`, "."))}, nil, true
		}
		return nil, nil, false
	}
	for _, condition := range conditions {
		if names, _, ok := homeAddressRule(condition); ok {
			if len(hosts) != 0 {
				return nil, nil, false
			}
			hosts = names
			continue
		}
		if strings.Contains(condition, "Host") {
			return nil, nil, false
		}
		if strings.HasPrefix(strings.TrimSpace(condition), "!") {
			// The rest of the name: its front page is asked.
			paths = append(paths, "/")
			continue
		}
		for _, path := range homeAddressPathRule.FindAllStringSubmatch(condition, -1) {
			paths = append(paths, path[1])
		}
	}
	return hosts, paths, len(hosts) != 0
}

// homeAddressAnswer is what a stranger gets: the status and, when the Access
// Gate itself refused, its reason. script is a page that is only a script.
type homeAddressAnswer struct {
	status int
	reason string
	script bool
}

func (a homeAddressAnswer) refused() bool {
	return a.reason != "" && a.status >= http.StatusBadRequest && a.status < http.StatusInternalServerError
}

// absent is an answer nobody behind the gate gave: the router has no route yet,
// or the gate or what it stands before is not up.
func (a homeAddressAnswer) absent() bool {
	return a.reason == "" && (a.status == http.StatusNotFound || a.status >= http.StatusInternalServerError)
}

// homeAddressAsk opens one page of host as a stranger would, without any
// cookie or credential, and follows no redirect.
func homeAddressAsk(ctx context.Context, listener, host, path string) (homeAddressAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, homeAddressProbeLimit)
	defer cancel()
	target := url.URL{Scheme: "http", Host: listener, Path: path}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return homeAddressAnswer{}, err
	}
	request.Host = host
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return homeAddressAnswer{}, err
	}
	defer func() { _ = response.Body.Close() }()
	answer := homeAddressAnswer{status: response.StatusCode,
		script: response.StatusCode == http.StatusOK && strings.HasPrefix(response.Header.Get("Content-Type"), "text/javascript")}
	var refusal struct {
		Code   string `json:"error_code"`
		Reason string `json:"reason_code"`
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, homeAddressAnswerLimit))
	if err == nil && json.Unmarshal(content, &refusal) == nil && refusal.Code == homeAddressRefusalCode {
		answer.reason = refusal.Reason
	}
	return answer, nil
}
