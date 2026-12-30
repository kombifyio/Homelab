package apprecipe

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// webRoute is one web address of a draft. suffix ends the name of a further
// one, own-<name>-<suffix>; the main address, always the first, has none.
type webRoute struct {
	service *composeService
	port    int
	suffix  string
}

// maxSuffixLength keeps own-<name>-<suffix> one DNS label for every name.
const maxSuffixLength = 18

var (
	suffixPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	// suffixFiller are words a source uses to name any address.
	suffixFiller = []string{"domain", "url", "host", "hostname", "fqdn", "main"}
	// otherProtocolPorts never answer over HTTP: mail, message queues,
	// databases, shells and TURN.
	otherProtocolPorts = []int{21, 22, 25, 53, 110, 143, 465, 587, 993, 995, 1883, 2525, 3306, 3478, 5349, 5432, 5671, 5672, 6379, 8883, 9092, 27017}
	furtherHostPattern = regexp.MustCompile(regexp.QuoteMeta(furtherHostMarker) + `([a-z0-9-]+)` + regexp.QuoteMeta(markerSuffix))
	plainAddress       = regexp.MustCompile(`\b(http|ws)://(\{\{homelab:hostname(?::[a-z0-9-]+)?\}\})`)
	// A setting called a URL takes one: two templates give only the name there.
	urlSetting    = regexp.MustCompile(`(?:^|_)(?:URL|URI|ORIGIN)$`)
	bareAddress   = regexp.MustCompile(`^\{\{homelab:hostname(?::[a-z0-9-]+)?\}\}/?$`)
	validHostname = regexp.MustCompile(`^[a-z0-9.-]{1,253}$`)
)

func tlsPort(port int) bool { return port == 443 || port == 8443 || port == 9443 }

func serviceNamed(services []*composeService, name string) *composeService {
	for _, service := range services {
		if service.name == name {
			return service
		}
	}
	return nil
}

// chooseMainAddress makes the container the caller chose the main address. The
// address that was the main one becomes a further one of its own name.
func (d *drafter) chooseMainAddress() {
	chosen := d.options.WebService
	if chosen == "" || len(d.input.routes) == 0 || d.input.routes[0].Service == chosen && d.input.routes[0].Host == "" {
		return
	}
	routes := slices.Clone(d.input.routes)
	index := slices.IndexFunc(routes, func(route Route) bool { return route.Service == chosen && route.Path == "" && route.Host != "" })
	if index < 0 {
		d.input.routes = slices.DeleteFunc(routes, func(route Route) bool { return route.Host == "" })
		return
	}
	now, before := routes[index].Host, slug(routes[0].Service)+"-"+strconv.Itoa(routes[0].Port)
	rename := strings.NewReplacer(HostnamePlaceholder, HostnameMarker(before), HostnameMarker(now), HostnamePlaceholder)
	for at := range routes {
		switch routes[at].Host {
		case "":
			routes[at].Host = before
		case now:
			routes[at].Host = ""
		}
	}
	slices.SortStableFunc(routes, func(a, b Route) int { return min(len(a.Host), 1) - min(len(b.Host), 1) })
	d.input.routes = routes
	renamed := func(values map[string]string) map[string]string {
		out := make(map[string]string, len(values))
		for name, value := range values {
			out[name] = rename.Replace(value)
		}
		return out
	}
	d.input.variables, d.input.files = renamed(d.input.variables), renamed(d.input.files)
}

// placeRoutes gives every address the source declares its container and name.
func (d *drafter) placeRoutes(services []*composeService, web *composeService, port int) {
	d.routes = []webRoute{{service: web, port: port}}
	placed := map[string]webRoute{"": d.routes[0]}
	d.webPorts[port] = HostnamePlaceholder
	for _, route := range d.input.routes {
		service := serviceNamed(services, route.Service)
		if service == nil {
			continue
		}
		where := part(service.name, "address")
		if known, again := placed[route.Host]; again {
			if known.service != service || route.Path != "" && route.Port != 0 && route.Port != known.port {
				d.findings.add(codePathRoute, where)
			}
			continue
		}
		further := webRoute{service: service, port: route.Port}
		if further.port == 0 {
			further.port = onlyPort(service)
		}
		switch {
		case further.port == 0:
			d.findings.add(codeAddressPort, where)
			continue
		case tlsPort(further.port) || slices.Contains(otherProtocolPorts, further.port):
			d.findings.add(codeExtraPort, part(service.name, "ports", strconv.Itoa(further.port)))
			continue
		}
		further.suffix = d.addressSuffix(route, further.port)
		d.routes, placed[route.Host] = append(d.routes, further), further
		d.findings.add(codeFurtherAddress, where)
		if _, main := d.webPorts[further.port]; !main {
			d.webPorts[further.port] = HostnameMarker(further.suffix)
		}
	}
	name := func(value, where string) string {
		return furtherHostPattern.ReplaceAllStringFunc(value, func(marker string) string {
			known, ok := placed[furtherHostPattern.FindStringSubmatch(marker)[1]]
			if !ok {
				d.findings.add(codeAddressUnclear, where)
				return marker
			}
			return HostnameMarker(known.suffix)
		})
	}
	for _, service := range services {
		for _, key := range sortedNames(service.environment) {
			if !coolifyAddress.MatchString(key) {
				service.environment[key] = name(service.environment[key], part(service.name, "environment", key))
			}
		}
		for index := range service.files {
			service.files[index].content = overTLS(name(service.files[index].content, part(service.name, "files", service.files[index].target)))
		}
		for _, arguments := range [][]string{service.entrypoint, service.command} {
			for index := range arguments {
				arguments[index] = overTLS(name(arguments[index], part(service.name, "command")))
			}
		}
	}
}

// overTLS: the homelab serves every address over TLS on its usual port.
func overTLS(value string) string {
	return plainAddress.ReplaceAllString(value, "${1}s://${2}")
}

// addressSuffix names a further address after what the source calls it, else
// after its container, else by its port.
func (d *drafter) addressSuffix(route Route, port int) string {
	for _, name := range []string{route.Host, route.Service} {
		if suffix := suffixOf(name, d.about.key); suffix != "" && !d.suffixTaken(suffix) {
			return suffix
		}
	}
	suffix := "port-" + strconv.Itoa(port)
	for number := 2; d.suffixTaken(suffix); number++ {
		suffix = "port-" + strconv.Itoa(port) + "-" + strconv.Itoa(number)
	}
	return suffix
}

func (d *drafter) suffixTaken(suffix string) bool {
	return slices.ContainsFunc(d.routes, func(route webRoute) bool { return route.suffix == suffix })
}

// suffixOf shortens a name to one that can end a hostname of the application
// key, or gives none.
func suffixOf(name, key string) string {
	if name == "" {
		return ""
	}
	name = slug(name)
	if name == slug(key) {
		return ""
	}
	words := slices.DeleteFunc(strings.Split(strings.TrimPrefix(name, slug(key)+"-"), "-"), func(word string) bool {
		return slices.Contains(suffixFiller, word)
	})
	suffix := ""
	for _, word := range words {
		if len(suffix)+1+len(word) > maxSuffixLength {
			break
		}
		suffix = strings.Trim(suffix+"-"+word, "-")
	}
	// The router keeps names that end in these two for itself.
	if last := suffix[strings.LastIndex(suffix, "-")+1:]; !suffixPattern.MatchString(suffix) || last == "gate" || last == "remote" {
		return ""
	}
	return suffix
}

// onlyPort is the port a container answers on when the source or the catalog
// leaves no choice, else 0.
func onlyPort(service *composeService) int {
	if known := knownWebPorts(service.image); len(known) != 0 {
		return known[0]
	}
	ports := slices.Clone(service.exposed)
	for _, published := range service.published {
		if !published.udp {
			ports = append(ports, published.port)
		}
	}
	slices.Sort(ports)
	if ports = slices.Compact(ports); len(ports) == 1 {
		return ports[0]
	}
	return 0
}

// CompleteAddresses gives a document without a hostname its addresses:
// own-<name>.<domain>, and in a document with routes the same for the route
// that names none and the domain for one that gives only its first label.
// Routes that cannot be read stay as they are, for the contract to refuse.
func CompleteAddresses(fields map[string]json.RawMessage, name, domain string) {
	label := "own-" + name
	fields["hostname"], _ = json.Marshal(label + "." + domain)
	var routes []map[string]json.RawMessage
	if json.Unmarshal(fields["routes"], &routes) != nil || len(routes) == 0 {
		return
	}
	for _, route := range routes {
		var hostname string
		if route == nil || route["hostname"] != nil && json.Unmarshal(route["hostname"], &hostname) != nil {
			return
		}
		if hostname == "" {
			hostname = label
		}
		if !strings.Contains(hostname, ".") {
			route["hostname"], _ = json.Marshal(hostname + "." + domain)
		}
	}
	if completed, err := json.Marshal(routes); err == nil {
		fields["routes"] = completed
	}
}

// FillHostnames puts the addresses of the application where a recipe document
// leaves them open: hostname, the one Homelab gives the application, for
// {{homelab:hostname}}, and the address of the route own-<name>-<suffix> for
// {{homelab:hostname:<suffix>}}. A placeholder of no declared route stays.
func FillHostnames(document []byte, hostname string) []byte {
	if !validHostname.MatchString(hostname) {
		return document
	}
	label, domain, _ := strings.Cut(hostname, ".")
	var declared struct {
		Routes []struct {
			Hostname string `json:"hostname"`
		} `json:"routes"`
	}
	_ = json.Unmarshal(document, &declared)
	filled := strings.ReplaceAll(string(document), HostnamePlaceholder, hostname)
	for _, route := range declared.Routes {
		first, _, _ := strings.Cut(route.Hostname, ".")
		if suffix, further := strings.CutPrefix(first, label+"-"); further && suffixPattern.MatchString(suffix) {
			filled = strings.ReplaceAll(filled, furtherHostMarker+suffix+markerSuffix, first+"."+domain)
		}
	}
	return []byte(filled)
}

// HasPlaceholder reports a document that still holds a placeholder of a recipe.
func HasPlaceholder(document string) bool { return strings.Contains(document, markerPrefix) }

// coolifyRoutes reads the addresses of a Compose text written for Coolify: the
// services its SERVICE_URL and SERVICE_FQDN variables name, with their port.
func coolifyRoutes(tree map[string]any, main string) []Route {
	services, _ := tree["services"].(map[string]any)
	var routes []Route
	for _, name := range sortedNames(scanVariables(tree)) {
		match := coolifyAddress.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		service := coolifyService(services, match[1])
		if service == "" {
			continue
		}
		port, _ := strconv.Atoi(match[2])
		route := Route{Service: service, Port: port}
		if service != main {
			route.Host = slug(service)
		}
		if at := slices.IndexFunc(routes, func(known Route) bool { return known.Host == route.Host }); at < 0 {
			routes = append(routes, route)
		} else if routes[at].Port == 0 {
			routes[at].Port = port
		} else if port != 0 && port != routes[at].Port {
			route.Host = slug(service) + "-" + match[2]
			routes = append(routes, route)
		}
	}
	slices.SortStableFunc(routes, func(a, b Route) int { return min(len(a.Host), 1) - min(len(b.Host), 1) })
	return routes
}
