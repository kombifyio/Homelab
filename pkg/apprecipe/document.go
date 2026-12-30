package apprecipe

import (
	"encoding/json"
	"path"
	"slices"
	"strconv"
	"strings"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"
)

// documentBuilder writes the document of a draft whose parts all fit. It is
// the one place that chooses the document version: v1 for one container, v2
// when that one reaches the Internet, v3 for several, and v5 as soon as one of
// them cannot carry a part or the server makes a password itself.
type documentBuilder struct {
	name     string
	services []*composeService
	// routes are the web addresses, the main one first.
	routes   []webRoute
	settings []*setting
	values   []SecretValue
	outbound bool
}

// singleService names the container of a v5 document that has only one. A v1
// or v2 application that moves to v5 keeps its storage under this name.
const singleService = "app"

func (b documentBuilder) build() (json.RawMessage, []Secret, error) {
	document := map[string]any{"name": b.name}
	secrets := []Secret{}
	web, port := b.routes[0].service, b.routes[0].port
	switch {
	case b.needsV5():
		document["apiVersion"] = contract.APIVersionV5
		if b.outbound {
			document["outboundInternet"] = true
		}
		volumes := map[string]bool{}
		containers := make([]map[string]any, 0, len(b.services))
		for _, service := range b.services {
			container := map[string]any{"name": b.scope(service)}
			b.container(container, service, b.scope(service), &secrets)
			b.containerV5(container, service, volumes)
			containers = append(containers, container)
		}
		document["services"], document["routes"] = containers, b.addresses()
		if made := b.generated(secrets); len(made) != 0 {
			document["generatedSecrets"] = made
		}
	case len(b.services) == 1:
		document["apiVersion"] = contract.APIVersion
		if b.outbound {
			document["apiVersion"], document["outboundInternet"] = contract.APIVersionV2, true
		}
		document["httpPort"] = port
		b.container(document, b.services[0], "", &secrets)
		b.volume(document, b.services[0])
	default:
		document["apiVersion"] = contract.APIVersionV3
		containers := make([]map[string]any, 0, len(b.services))
		for _, service := range b.services {
			container := map[string]any{"name": service.name}
			if service == web {
				container["httpPort"] = port
			}
			b.container(container, service, service.name, &secrets)
			b.volume(container, service)
			containers = append(containers, container)
		}
		document["services"] = containers
	}
	raw, err := json.Marshal(document)
	return raw, secrets, err
}

func (b documentBuilder) needsV5() bool {
	return len(b.routes) > 1 || b.outbound && len(b.services) > 1 ||
		slices.ContainsFunc(b.services, func(s *composeService) bool {
			return len(s.command)+len(s.entrypoint)+len(s.files) != 0 || len(s.mounts) > 1
		}) ||
		slices.ContainsFunc(b.settings, func(item *setting) bool {
			return !item.dropped && strings.Contains(item.value, secretMarker) && kindOf(item.value, b.values) == SecretGenerated
		})
}

func (b documentBuilder) scope(service *composeService) string {
	if len(b.services) == 1 {
		return singleService
	}
	return service.name
}

// container writes what every version has.
func (b documentBuilder) container(fields map[string]any, service *composeService, scope string, secrets *[]Secret) {
	environment, references, made := map[string]string{}, map[string]string{}, map[string]string{}
	for _, item := range b.settings {
		if item.service != service || item.dropped {
			continue
		}
		if !strings.Contains(item.value, secretMarker) {
			environment[item.key] = item.value
			continue
		}
		slot, custody := item.key, "secret://own-"+b.name+"/"
		if scope != "" {
			slot, custody = contract.SecretSlotKey(scope, item.key), custody+scope+"/"
		}
		references[item.key] = custody + item.key
		kind := kindOf(item.value, b.values)
		if kind == SecretGenerated {
			made[item.key] = generatedText(item.value)
		}
		*secrets = append(*secrets, Secret{Service: scope, Key: item.key, Slot: slot, Kind: kind, Template: item.value})
	}
	fields["image"] = service.image
	if len(service.dependsOn) != 0 {
		fields["dependsOn"] = service.dependsOn
	}
	if len(environment) != 0 {
		fields["environment"] = environment
	}
	if len(references) != 0 {
		fields["secretRefs"] = references
	}
	if len(made) != 0 {
		fields["secretValues"] = made
	}
	if service.memoryMiB != 0 || service.cpus != 0 {
		fields["resources"] = contract.Resources{MemoryMiB: service.memoryMiB, CPUs: service.cpus}
	}
}

func (b documentBuilder) volume(fields map[string]any, service *composeService) {
	if len(service.mounts) == 1 {
		fields["volume"] = contract.Volume{MountPath: service.mounts[0].target}
	}
}

func (b documentBuilder) containerV5(fields map[string]any, service *composeService, volumes map[string]bool) {
	if len(service.entrypoint) != 0 {
		fields["entrypoint"] = service.entrypoint
	}
	if len(service.command) != 0 {
		fields["command"] = service.command
	}
	if len(service.mounts) != 0 {
		fields["volumes"] = namedVolumes(b.scope(service), service.mounts, volumes)
	}
	files := make([]contract.ConfigFile, 0, len(service.files))
	for _, file := range service.files {
		files = append(files, contract.ConfigFile{Path: file.target, Content: file.content})
	}
	if len(files) != 0 {
		fields["configFiles"] = files
	}
}

// addresses writes the routes. Homelab completes their hostnames: the main
// address stays unnamed, a further one gives its first label.
func (b documentBuilder) addresses() []map[string]any {
	routes := make([]map[string]any, 0, len(b.routes))
	ordered := slices.Clone(b.routes)
	slices.SortFunc(ordered, func(one, other webRoute) int { return strings.Compare(one.suffix, other.suffix) })
	for _, route := range ordered {
		fields := map[string]any{"service": b.scope(route.service), "port": route.port}
		if route.suffix != "" {
			fields["hostname"] = "own-" + b.name + "-" + route.suffix
		}
		routes = append(routes, fields)
	}
	return routes
}

// generated lists the values the server makes, each one a variable takes.
func (b documentBuilder) generated(secrets []Secret) []contract.GeneratedSecret {
	var made []contract.GeneratedSecret
	for _, value := range b.values {
		if value.Kind == SecretGenerated && slices.ContainsFunc(secrets, func(secret Secret) bool {
			return secret.Kind == SecretGenerated && strings.Contains(secret.Template, SecretMarker(value.Name))
		}) {
			made = append(made, value.generated())
		}
	}
	return made
}

// generatedText is a slot template as a document names it.
func generatedText(template string) string {
	return secretUsePattern.ReplaceAllString(template, "{{generated:${1}}}")
}

// namedVolumes names each folder of a container: data for a single one, else
// its own name in the container. taken holds the storage names of the project,
// which StackKits forms as <service>-<volume>.
func namedVolumes(service string, mounts []composeMount, taken map[string]bool) []contract.NamedVolume {
	volumes := make([]contract.NamedVolume, 0, len(mounts))
	for _, mount := range mounts {
		names := []string{"data"}
		if len(mounts) > 1 {
			names = []string{path.Base(mount.target), mount.target}
		}
		name := ""
		for try := 0; ; try++ {
			if name = strings.Trim(slug(names[min(try, len(names)-1)]), "-"); name[0] < 'a' {
				name = "v" + name
			}
			if name = strings.Trim(name[:min(len(name), 36)], "-"); try >= len(names) {
				name += "-" + strconv.Itoa(try)
			}
			if !taken[service+"-"+name] {
				break
			}
		}
		taken[service+"-"+name] = true
		volumes = append(volumes, contract.NamedVolume{Name: name, MountPath: mount.target})
	}
	return volumes
}
