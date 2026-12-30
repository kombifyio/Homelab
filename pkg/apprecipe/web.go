package apprecipe

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"
)

// webPage finds the container and port people open: the caller's choice, the
// address the source declares, else the one container that is no database.
func (d *drafter) webPage(services []*composeService) error {
	web, port, err := d.chooseWeb(services)
	if err != nil {
		return err
	}
	if web == nil {
		d.findings.add(codeNoWebPage, "services")
		return nil
	}
	if d.options.WebPort != 0 {
		port = d.options.WebPort
	}
	if port == 0 {
		port = d.choosePort(web)
	}
	if tlsPort(port) || d.about.tls && slices.Contains(d.about.webPorts, port) {
		d.findings.add(codeTLSUpstream, part(web.name, "ports", strconv.Itoa(port)))
	}
	d.placeRoutes(services, web, port)
	for _, service := range services {
		for _, published := range service.published {
			if _, known := d.webPorts[published.port]; !known && service == web && !published.udp {
				d.webPorts[published.port] = HostnamePlaceholder
			}
			if !published.udp && slices.ContainsFunc(d.routes, func(route webRoute) bool { return route.service == service && route.port == published.port }) {
				continue
			}
			label := strconv.Itoa(published.port)
			if published.udp {
				label += "/udp"
			}
			d.findings.add(codeExtraPort, part(service.name, "ports", label))
		}
	}
	return nil
}

func (d *drafter) chooseWeb(services []*composeService) (*composeService, int, error) {
	if d.options.WebPort < 0 || d.options.WebPort > 65535 {
		return nil, 0, composeErrorf("web_port must be 1..65535")
	}
	if name := d.options.WebService; name != "" {
		web := serviceNamed(services, name)
		if web != nil && len(d.input.routes) != 0 && d.input.routes[0].Host == "" && d.input.routes[0].Service == name {
			return web, d.input.routes[0].Port, nil
		}
		if web != nil {
			return web, 0, nil
		}
		return nil, 0, composeErrorf("web_service names no container of the source")
	}
	for _, route := range d.input.routes {
		if web := serviceNamed(services, route.Service); web != nil && route.Host == "" && route.Path == "" {
			if d.input.mainGuessed {
				d.askWeb(web, slices.DeleteFunc(slices.Clone(services), func(service *composeService) bool {
					return !slices.ContainsFunc(d.input.routes, func(other Route) bool { return other.Service == service.name })
				}))
			}
			return web, route.Port, nil
		}
	}
	var candidates []*composeService
	for _, service := range services {
		if _, serves := backing(service.image); !serves {
			candidates = append(candidates, service)
		}
	}
	if len(candidates) == 0 {
		return nil, 0, nil
	}
	slices.SortStableFunc(candidates, func(a, b *composeService) int { return d.webScore(b) - d.webScore(a) })
	if len(candidates) > 1 && d.webScore(candidates[0]) == d.webScore(candidates[1]) {
		d.askWeb(candidates[0], candidates)
	}
	return candidates[0], 0, nil
}

func (d *drafter) askWeb(chosen *composeService, candidates []*composeService) {
	question := Question{ID: "web_service", Kind: QuestionChoice, Default: chosen.name,
		Text: "Several containers could hold the web page. Which one do people open?"}
	for _, candidate := range candidates {
		question.Options = append(question.Options, candidate.name)
	}
	d.questions = append(d.questions, question)
}

// webScore ranks the containers of a project: the one the application is
// known by, then one that opens a port.
func (d *drafter) webScore(service *composeService) int {
	score := 0
	if squashName(service.name) == squashName(d.about.key) {
		score += 4
	}
	if len(knownWebPorts(service.image)) != 0 {
		score += 2
	}
	if slices.ContainsFunc(service.published, func(p composePort) bool { return !p.udp }) {
		score += 2
	} else if len(service.exposed) != 0 {
		score++
	}
	return score
}

// choosePort finds the port the web page answers on and asks when the source
// and the catalog leave it open.
func (d *drafter) choosePort(web *composeService) int {
	published := []int{}
	for _, port := range web.published {
		if !port.udp && !slices.Contains(published, port.port) {
			published = append(published, port.port)
		}
	}
	known := knownWebPorts(web.image)
	if len(known) == 0 {
		known = d.about.webPorts
	}
	for _, port := range known {
		if slices.Contains(published, port) {
			return port
		}
	}
	offered := published
	if len(offered) == 0 {
		offered = web.exposed
	}
	if len(offered) == 1 {
		return offered[0]
	}
	if len(offered) == 0 && len(known) != 0 {
		return known[0]
	}
	question := Question{ID: "web_port", Kind: QuestionChoice, Service: web.name, Required: len(offered) == 0,
		Text: "On which port inside the container does the web page answer?"}
	if len(offered) == 0 {
		d.questions = append(d.questions, question)
		return 0
	}
	choice := offered[0]
	for _, usual := range []int{80, 8080, 3000, 8000, 5000} {
		if slices.Contains(offered, usual) {
			choice = usual
			break
		}
	}
	question.Default = strconv.Itoa(choice)
	for _, port := range offered {
		question.Options = append(question.Options, strconv.Itoa(port))
	}
	d.questions = append(d.questions, question)
	return choice
}

// hostNames maps the names other containers use for a service to the name it
// has in the document.
type hostNames map[string]string

// nameServices gives every container a name the document contract admits.
func nameServices(services []*composeService, found *findings) hostNames {
	hosts, taken := hostNames{}, map[string]bool{}
	for _, service := range services {
		if contract.ValidServiceName(service.name) {
			taken[service.name] = true
		}
	}
	renamed := map[string]string{}
	for _, service := range services {
		if contract.ValidServiceName(service.name) {
			continue
		}
		name := slug(service.name)
		if name[0] >= '0' && name[0] <= '9' {
			name = "app-" + name
		}
		if len(name) > 40 {
			name = strings.Trim(name[:40], "-")
		}
		if service.name == "" || taken[name] || !contract.ValidServiceName(name) {
			found.add(codeServiceName, part(service.name))
			continue
		}
		taken[name] = true
		renamed[service.name], hosts[service.name] = name, name
	}
	for _, service := range services {
		if name := renamed[service.name]; name != "" {
			service.name = name
		}
		for index, dependency := range service.dependsOn {
			if name := renamed[dependency]; name != "" {
				service.dependsOn[index] = name
			}
		}
		for _, alias := range service.aliases {
			if alias != "" && alias != service.name && !taken[alias] && len(openVariables(alias)) == 0 {
				hosts[alias] = service.name
			}
		}
	}
	return hosts
}

// rewriteTexts puts the document's names where a file or a start command
// addresses a container.
func (h hostNames) rewriteTexts(services []*composeService) {
	if len(h) == 0 {
		return
	}
	for _, service := range services {
		for index := range service.files {
			service.files[index].content = h.inText(service.files[index].content)
		}
		for _, arguments := range [][]string{service.entrypoint, service.command} {
			for index := range arguments {
				arguments[index] = h.inText(arguments[index])
			}
		}
	}
}

func (h hostNames) inText(text string) string {
	for _, alias := range sortedNames(h) {
		if h[alias] == alias || !strings.Contains(text, alias) {
			continue
		}
		host := regexp.QuoteMeta(alias)
		if strings.ContainsAny(alias, "_-") {
			anywhere := regexp.MustCompile(`(^|[^A-Za-z0-9_./-]|//)` + host + `($|[^A-Za-z0-9_.-])`)
			text = anywhere.ReplaceAllString(text, "${1}"+h[alias]+"${2}")
			continue
		}
		// A plain word such as "web" can mean anything outside an address.
		inAddress := regexp.MustCompile(`(//(?:[^\s/@"']*@)?|@)` + host + `($|[^A-Za-z0-9_.-])|(^|[^A-Za-z0-9_./-])` + host + `(:[0-9]{2,5})`)
		text = inAddress.ReplaceAllString(text, "${1}${3}"+h[alias]+"${2}${4}")
	}
	return text
}

// rewrite puts the document's names where a setting addresses a container.
func (h hostNames) rewrite(settings []*setting) {
	for _, item := range settings {
		for _, alias := range sortedNames(h) {
			item.value = replaceHost(item.key, item.value, alias, h[alias])
		}
	}
}

// replaceHost replaces a host name where the value uses it as an address: as
// the whole value, or between the characters that surround a host.
func replaceHost(key, value, host, name string) string {
	if value == host {
		if strings.Contains(host, "_") || strings.Contains(host, "-") || strings.Contains(strings.ToUpper(key), "HOST") {
			return name
		}
		return value
	}
	var out strings.Builder
	for start := 0; ; {
		index := strings.Index(value[start:], host)
		if index < 0 {
			out.WriteString(value[start:])
			return out.String()
		}
		index += start
		end := index + len(host)
		before := index == 0 || strings.HasSuffix(value[:index], "//") || strings.ContainsRune("@, =;", rune(value[index-1]))
		after := end == len(value) || strings.ContainsRune(":/, ;?", rune(value[end]))
		out.WriteString(value[start:index])
		if before && after && (index != 0 || end != len(value) && value[end] == ':') {
			out.WriteString(name)
		} else {
			out.WriteString(host)
		}
		start = end
	}
}
