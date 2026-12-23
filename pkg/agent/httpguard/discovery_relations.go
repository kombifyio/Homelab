package httpguard

import (
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Per-service relation observation (platform-a0lwcb.2.4).
//
// The Homelab Wiki report may tell the Wiki that a list holds a service's
// whole set, and the Wiki then ends every member the list omits. Only the
// Guard reads the host, so only the Guard can say that it read a relation
// whole. It says so per relation and per service, and only when one read
// returned the relation entirely: no parse error, no truncation, no runtime
// mode that hides the relation from the read. Anything else reports the
// members it read with ObservedComplete false, which keeps the Wiki set
// partial and never ends a member.
//
// Observed today, from the single `docker ps` line already read for discovery:
//   - exposes_port: the host ports Docker published for a running container
//     on Docker's built-in bridge network (or no network). Complete only when
//     the container exposes no port it does not publish: on any other network
//     (a user network may be macvlan or ipvlan, which `docker ps` cannot
//     tell) or with an exposed-only port, the container listens on ports the
//     host list does not show.
//   - depends_on: the Compose services named in the container's
//     com.docker.compose.depends_on label, within its Compose project.
//     ObservedComplete there says only that the label was read whole: it is
//     Compose start order within one project, not every dependency of the
//     service, so the control plane never declares it a whole Wiki set.
//
// Reverse-proxy routes, served domains and systemd dependencies are not read
// by any Guard probe, so no relation is reported for them.

const (
	// RelationExposesPort lists the host ports a container publishes, as
	// decimal strings.
	RelationExposesPort = "exposes_port"
	// RelationDependsOn lists the Compose services, within the container's
	// own Compose project, that the container's Compose definition depends on.
	RelationDependsOn = "depends_on"

	// maxObservedRelationMembers bounds one relation. A larger set is
	// reported cut and therefore not complete.
	maxObservedRelationMembers = 32

	composeDependsOnLabel = "com.docker.compose.depends_on"
	composeProjectLabel   = "com.docker.compose.project"
)

// ObservedRelation is one relation of one service as the Guard read it.
// ObservedComplete is true only when Members is the relation's whole set
// as of this read; false means only that the read was partial, never that
// a member is gone.
type ObservedRelation struct {
	Members          []string `json:"members"`
	ObservedComplete bool     `json:"observed_complete"`
}

// composeServiceName is a Compose service name (compose-spec: [a-zA-Z0-9._-]).
var composeServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// composeDependencyConditions are the Compose depends_on conditions.
var composeDependencyConditions = map[string]bool{
	"service_started": true, "service_healthy": true, "service_completed_successfully": true,
}

// ObserveContainerRelations reads the relations of one container from the
// fields of its `docker ps --format {{json .}}` line: State, Networks, the
// Ports summary and the parsed label map. It is exported because it is the
// producer half of the Wiki inventory wire the control plane decodes.
func ObserveContainerRelations(state, networks, ports string, labels map[string]string) map[string]ObservedRelation {
	exposes := observePublishedPorts(state, networks, ports)
	if proxyRouted(labels) {
		// A reverse proxy routes to it by its labels: it is reachable on the
		// proxy's ports, which this container's port list never shows.
		exposes.ObservedComplete = false
	}
	relations := map[string]ObservedRelation{RelationExposesPort: exposes}
	if dependsOn, ok := observeComposeDependsOn(labels); ok {
		relations[RelationDependsOn] = dependsOn
	}
	return relations
}

// observePublishedPorts lists every host port published in a Ports summary
// such as "0.0.0.0:8080->80/tcp, [::]:8080->80/tcp, 53/udp,
// 127.0.0.1:7000-7001->7000-7001/tcp". It is complete only for a running
// container on a network namespace of its own (Docker lists no ports for a
// stopped container or one on the host's or another container's namespace,
// so an empty summary there says nothing) and when every entry parsed.
func observePublishedPorts(state, networks, summary string) ObservedRelation {
	complete := strings.EqualFold(strings.TrimSpace(state), "running") && builtinNetworkOnly(networks)
	seen := map[int]bool{}
	for _, entry := range strings.Split(summary, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		hostPorts, published, ok := parsePortSummaryEntry(entry)
		if !ok || !published {
			// Unparsed, or a port the container listens on that the host
			// does not publish.
			complete = false
		}
		for _, port := range hostPorts {
			seen[port] = true
		}
	}
	sorted := slices.Sorted(func(yield func(int) bool) {
		for port := range seen {
			if !yield(port) {
				return
			}
		}
	})
	if len(sorted) > maxObservedRelationMembers {
		sorted, complete = sorted[:maxObservedRelationMembers], false
	}
	members := make([]string, 0, len(sorted))
	for _, port := range sorted {
		members = append(members, strconv.Itoa(port))
	}
	return ObservedRelation{Members: members, ObservedComplete: complete}
}

// builtinNetworkOnly reports whether a container's `docker ps` Networks
// field names only Docker's built-in "bridge" network or "none". Their
// drivers are fixed, so published ports are the only host ports. A
// user-defined network may use macvlan or ipvlan, whose containers listen on
// their own LAN address without publishing, and `docker ps` names no driver;
// the host network and another container's namespace (an empty field) also
// listen unpublished.
func builtinNetworkOnly(networks string) bool {
	switch strings.TrimSpace(networks) {
	case "bridge", "none":
		return true
	}
	return false
}

// parsePortSummaryEntry reads the host ports of one Ports summary entry.
// published is false for an exposed-only entry ("5432/tcp"). ok is false for
// any shape that does not parse, including a bind that is not an IP address.
func parsePortSummaryEntry(entry string) (ports []int, published, ok bool) {
	left, right, published := strings.Cut(entry, "->")
	if !published {
		_, ok := parsePortProtocol(entry)
		return nil, false, ok
	}
	if _, ok := parsePortProtocol(right); !ok {
		return nil, true, false
	}
	colon := strings.LastIndex(left, ":")
	if colon < 0 {
		return nil, true, false
	}
	if bind := strings.TrimSuffix(strings.TrimPrefix(left[:colon], "["), "]"); bind != "" && net.ParseIP(bind) == nil {
		return nil, true, false
	}
	low, high, ok := parsePortRange(left[colon+1:])
	if !ok || high-low >= maxObservedRelationMembers {
		return nil, true, false
	}
	ports = make([]int, 0, high-low+1)
	for port := low; port <= high; port++ {
		ports = append(ports, port)
	}
	return ports, true, true
}

// parsePortProtocol reads "80/tcp", "53/udp", "9000-9001/sctp".
func parsePortProtocol(value string) (int, bool) {
	ports, protocol, ok := strings.Cut(strings.TrimSpace(value), "/")
	if !ok || (protocol != "tcp" && protocol != "udp" && protocol != "sctp") {
		return 0, false
	}
	low, _, ok := parsePortRange(ports)
	return low, ok
}

func parsePortRange(value string) (int, int, bool) {
	lowText, highText, isRange := strings.Cut(value, "-")
	low, err := strconv.Atoi(lowText)
	if err != nil || low < 1 || low > 65535 {
		return 0, 0, false
	}
	if !isRange {
		return low, low, true
	}
	high, err := strconv.Atoi(highText)
	if err != nil || high < low || high > 65535 {
		return 0, 0, false
	}
	return low, high, true
}

// observeComposeDependsOn reads the Compose depends_on label, e.g.
// "db:service_healthy:false,redis:service_started:true". It reports nothing
// for a container outside a Compose project and an incomplete empty relation
// when the label is absent (a Compose release that does not record it says
// nothing about dependencies) or any entry does not parse.
func observeComposeDependsOn(labels map[string]string) (ObservedRelation, bool) {
	if strings.TrimSpace(labels[composeProjectLabel]) == "" {
		return ObservedRelation{}, false
	}
	raw, recorded := labels[composeDependsOnLabel]
	if !recorded {
		return ObservedRelation{Members: []string{}}, true
	}
	complete := true
	var members []string
	for _, entry := range strings.Split(raw, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		parts := strings.Split(entry, ":")
		if len(parts) < 2 || len(parts) > 3 || !composeServiceName.MatchString(parts[0]) || !composeDependencyConditions[parts[1]] ||
			(len(parts) == 3 && parts[2] != "true" && parts[2] != "false") {
			complete = false
			continue
		}
		members = append(members, parts[0])
	}
	slices.Sort(members)
	members = slices.Compact(members)
	if len(members) > maxObservedRelationMembers {
		members, complete = members[:maxObservedRelationMembers], false
	}
	if members == nil {
		members = []string{}
	}
	return ObservedRelation{Members: members, ObservedComplete: complete}, true
}

// partialRelations keeps the members read and withdraws every completeness
// claim, for a service that one read does not describe whole.
func partialRelations(relations map[string]ObservedRelation) map[string]ObservedRelation {
	if relations == nil {
		return nil
	}
	partial := make(map[string]ObservedRelation, len(relations))
	for key, relation := range relations {
		relation.Members = slices.Clone(relation.Members)
		relation.ObservedComplete = false
		partial[key] = relation
	}
	return partial
}

// proxyRouted reports whether a container's labels route a reverse proxy
// (Traefik or Caddy label configuration) to it.
func proxyRouted(labels map[string]string) bool {
	for key := range labels {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "traefik.") || lower == "caddy" || strings.HasPrefix(lower, "caddy.") || strings.HasPrefix(lower, "caddy_") {
			return true
		}
	}
	return false
}
