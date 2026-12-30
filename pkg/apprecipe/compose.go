package apprecipe

import (
	"math"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// composeService is what a draft reads of one Compose service.
type composeService struct {
	name        string
	image       string
	command     []string
	entrypoint  []string
	environment map[string]string
	mounts      []composeMount
	files       []composeFile
	published   []composePort
	exposed     []int
	dependsOn   []string
	aliases     []string
	memoryMiB   int
	cpus        float64
	runsOnce    bool
	built       bool
	// clearedEntrypoint: the source starts the container without the
	// entrypoint of its image.
	clearedEntrypoint bool
}

// composeMount is one folder the container keeps. volume names a declared
// volume; it is empty for a folder that belongs to this service alone.
type composeMount struct {
	volume, target string
	// delivered: the source puts configuration files into this folder.
	delivered bool
}

// composeFile is one configuration file delivered into the container.
type composeFile struct {
	target, content string
	// missing: the source names the file but does not contain it.
	missing bool
}

type composePort struct {
	port int
	udp  bool
}

// composeReader turns one Compose tree into services. Everything it does not
// carry becomes a finding.
type composeReader struct {
	input    sourceInput
	fill     *interpolator
	findings *findings
	// open are the variables that decide a part of the document and that nobody
	// answered.
	open map[string]bool
	// volumes maps a declared volume to what the source says about it.
	volumes map[string]any
	configs map[string]any
	// runsOnce are services another one waits for until they ended.
	runsOnce map[string]bool
}

// ignoredServiceKeys say nothing an own application needs: StackKits sets its
// own labels, restart, health, logging and hardening.
var ignoredServiceKeys = map[string]bool{
	"labels": true, "label_file": true, "healthcheck": true, "logging": true, "pull_policy": true, "platform": true,
	"stop_grace_period": true, "stop_signal": true, "init": true, "tty": true, "stdin_open": true, "attach": true,
	"annotations": true, "exclude_from_hc": true, "cap_drop": true, "read_only": true, "oom_score_adj": true,
	"cpu_shares": true, "cpu_quota": true, "cpu_period": true, "cpuset": true, "mem_reservation": true, "domainname": true,
}

// refusedServiceKeys are settings an own application never gets, whatever
// their value.
var refusedServiceKeys = map[string]string{
	"build": codeBuild, "extends": codeIncludes, "cap_add": codeCapability, "devices": codeDevice, "gpus": codeDevice,
	"device_cgroup_rules": codeDevice, "runtime": codeDevice, "sysctls": codeKernelSetting, "volumes_from": codeVolumesFrom,
	"secrets": codeSecretFile, "env_file": codeEnvironmentFile, "group_add": codeSharedNamespace,
	"cgroup_parent": codeSharedNamespace, "credential_spec": codeSecretFile, "use_api_socket": codeDockerSocket,
}

// changedServiceKeys are settings the document leaves out.
var changedServiceKeys = map[string]string{
	"user": codeUser, "tmpfs": codeTemporaryFolder, "shm_size": codeLimits, "ulimits": codeLimits, "pids_limit": codeLimits,
	"memswap_limit": codeLimits, "mem_swappiness": codeLimits, "oom_kill_disable": codeLimits,
	"dns": codeName, "dns_search": codeName, "dns_opt": codeName, "extra_hosts": codeHostAccess,
}

// namespaceKeys share a namespace of the server or of another container
// unless they only state the default.
var namespaceKeys = map[string]bool{"pid": true, "ipc": true, "uts": true, "cgroup": true, "userns_mode": true}

// readServices reads every service of the tree, ordered by name.
func (r *composeReader) readServices() []*composeService {
	for key := range r.input.tree {
		switch {
		case key == "services" || key == "volumes" || key == "configs" || key == "networks" || key == "version" || key == "name" || strings.HasPrefix(key, "x-"):
		case key == "include" || key == "extends":
			r.findings.add(codeIncludes, key)
		case key == "secrets": // reported at the service that reads one
		default:
			r.findings.add(codeUnsupportedKey, cleanPart(key))
		}
	}
	r.volumes, _ = r.fill.tree(r.input.tree["volumes"]).(map[string]any)
	r.configs, _ = r.fill.tree(r.input.tree["configs"]).(map[string]any)
	if networks, ok := r.fill.tree(r.input.tree["networks"]).(map[string]any); ok {
		r.readNetworks(networks)
	}
	declared, _ := r.input.tree["services"].(map[string]any)
	names := make([]string, 0, len(declared))
	for name := range declared {
		names = append(names, name)
	}
	sort.Strings(names)
	r.runsOnce = map[string]bool{}
	services := make([]*composeService, 0, len(names))
	for _, name := range names {
		fields, _ := declared[name].(map[string]any)
		if profiles, ok := fields["profiles"].([]any); ok && len(profiles) != 0 {
			r.findings.add(codeProfileService, part(name, "profiles"))
			continue
		}
		services = append(services, r.readService(name, fields))
	}
	for _, service := range services {
		if len(services) > 1 && service.runsOnce || r.runsOnce[service.name] {
			r.findings.add(codeOneShot, part(service.name))
		}
		service.dependsOn = slices.DeleteFunc(service.dependsOn, func(name string) bool {
			return !slices.ContainsFunc(services, func(other *composeService) bool { return other.name == name })
		})
	}
	return services
}

func (r *composeReader) readNetworks(networks map[string]any) {
	for name, value := range networks {
		fields, _ := value.(map[string]any)
		external, _ := fields["external"].(map[string]any)
		if truthy(fields["external"]) || external != nil {
			r.findings.add(codeExternalNetwork, "networks."+cleanPart(name))
		}
		driver := text(fields["driver"])
		switch {
		case name == "host" && fields["external"] != nil, text(fields["name"]) == "host", text(external["name"]) == "host":
			r.findings.add(codeHostNetwork, "networks."+cleanPart(name))
		case driver == "", driver == "bridge", driver == "overlay", driver == "default":
		default:
			r.findings.add(codeHostNetwork, "networks."+cleanPart(name))
		}
	}
}

func (r *composeReader) readService(name string, fields map[string]any) *composeService {
	service := &composeService{name: name, environment: map[string]string{}}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := fields[key]
		if key != "environment" && key != "command" && key != "entrypoint" {
			value = r.fill.tree(value) // those three are read with their variables
		}
		if value == nil || ignoredServiceKeys[key] || strings.HasPrefix(key, "x-") {
			continue
		}
		if code := refusedServiceKeys[key]; code != "" {
			service.built = service.built || key == "build"
			if !emptyValue(value) {
				r.findings.add(code, part(name, key))
			}
			continue
		}
		if code := changedServiceKeys[key]; code != "" {
			if !emptyValue(value) {
				r.findings.add(code, part(name, key))
			}
			continue
		}
		if namespaceKeys[key] {
			if mode := text(value); mode != "" && mode != "private" && mode != "shareable" {
				r.findings.add(codeSharedNamespace, part(name, key))
			}
			continue
		}
		r.readServiceKey(service, key, value)
	}
	return service
}

func (r *composeReader) readServiceKey(service *composeService, key string, value any) {
	name := service.name
	switch key {
	case "image":
		service.image = r.settled(value)
	case "command":
		service.command = r.arguments(service, key, value)
	case "entrypoint":
		service.entrypoint = r.arguments(service, key, value)
		service.clearedEntrypoint = strings.Join(service.entrypoint, "") == ""
	case "environment":
		r.readEnvironment(service, value)
	case "volumes":
		for _, item := range list(value) {
			r.readVolume(service, item)
		}
	case "configs":
		for _, item := range list(value) {
			r.readConfig(service, item)
		}
	case "ports":
		for _, item := range list(value) {
			service.published = append(service.published, r.readPorts(service, item)...)
		}
	case "expose":
		for _, item := range list(value) {
			service.exposed = append(service.exposed, portRange(strings.TrimSuffix(r.settled(item), "/tcp"))...)
		}
	case "depends_on":
		r.readDependencies(service, value)
	case "links":
		for _, item := range list(value) {
			target, alias, _ := strings.Cut(text(item), ":")
			service.dependsOn = append(service.dependsOn, target)
			if alias != "" && alias != target {
				r.findings.add(codeServiceName, part(name, key))
			}
		}
	case "container_name", "hostname":
		service.aliases = append(service.aliases, r.settled(value))
	case "networks":
		r.readServiceNetworks(service, value)
	case "network_mode":
		if mode := text(value); mode != "bridge" && mode != "default" {
			code := codeSharedNamespace
			if mode == "host" {
				code = codeHostNetwork
			}
			r.findings.add(code, part(name, key))
		}
	case "restart":
		service.runsOnce = text(value) == "no" || text(value) == "false"
	case "privileged":
		if truthy(value) {
			r.findings.add(codePrivileged, part(name, key))
		}
	case "security_opt":
		for _, item := range list(value) {
			if option := strings.ReplaceAll(text(item), "=", ":"); option != "no-new-privileges:true" && option != "no-new-privileges" {
				r.findings.add(codeSecurityOption, part(name, key))
			}
		}
	case "mem_limit":
		service.memoryMiB = r.memory(service, value)
	case "cpus":
		service.cpus, _ = strconv.ParseFloat(r.settled(value), 64)
	case "deploy":
		r.readDeploy(service, value)
	case "scale":
		if count, err := strconv.Atoi(r.settled(value)); err == nil && count > 1 {
			r.findings.add(codeReplicas, part(name, key))
		}
	default:
		r.findings.add(codeUnsupportedKey, part(name, key))
	}
}

// settled is a filled value the document cannot leave open: an unanswered
// variable in it becomes a required question.
func (r *composeReader) settled(value any) string {
	filled := text(value)
	for _, name := range openVariables(filled) {
		r.open[name] = true
	}
	return strings.TrimSpace(filled)
}

// arguments reads a command or entrypoint. An open variable in one becomes a
// required question.
func (r *composeReader) arguments(service *composeService, key string, value any) []string {
	var arguments []string
	if items, ok := value.([]any); ok {
		for _, item := range items {
			arguments = append(arguments, r.fill.fill(text(item)))
		}
	} else {
		sure := false
		if arguments, sure = splitCommand(r.fill.fill(text(value))); !sure {
			r.findings.add(codeStartUnclear, part(service.name, key))
		}
	}
	for _, argument := range arguments {
		r.settled(argument)
	}
	if strings.Join(arguments, "") == "" {
		return nil // the same as none for a command
	}
	return arguments
}

func (r *composeReader) readEnvironment(service *composeService, value any) {
	set := func(key string, raw any) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		if raw == nil {
			service.environment[key] = lookupVariable(key, r.input.variables)
			return
		}
		service.environment[key] = r.fill.fill(text(raw))
	}
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			set(key, item)
		}
	case []any:
		for _, item := range typed {
			key, content, assigned := strings.Cut(text(item), "=")
			if assigned {
				set(key, content)
			} else {
				set(key, nil)
			}
		}
	}
}

func (r *composeReader) readDependencies(service *composeService, value any) {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			service.dependsOn = append(service.dependsOn, text(item))
		}
	case map[string]any:
		for name, options := range typed {
			service.dependsOn = append(service.dependsOn, name)
			if fields, ok := options.(map[string]any); ok && text(fields["condition"]) == "service_completed_successfully" {
				r.runsOnce[name] = true
			}
		}
	}
	sort.Strings(service.dependsOn)
	service.dependsOn = slices.Compact(service.dependsOn)
}

func (r *composeReader) readServiceNetworks(service *composeService, value any) {
	networks, _ := value.(map[string]any)
	for _, options := range networks {
		fields, _ := options.(map[string]any)
		for _, alias := range list(fields["aliases"]) {
			service.aliases = append(service.aliases, r.settled(alias))
		}
	}
	sort.Strings(service.aliases)
}

func (r *composeReader) readDeploy(service *composeService, value any) {
	fields, _ := value.(map[string]any)
	if count, err := strconv.Atoi(r.settled(fields["replicas"])); err == nil && count > 1 {
		r.findings.add(codeReplicas, part(service.name, "deploy"))
	}
	resources, _ := fields["resources"].(map[string]any)
	limits, _ := resources["limits"].(map[string]any)
	if limits["memory"] != nil {
		service.memoryMiB = r.memory(service, limits["memory"])
	}
	if limits["cpus"] != nil {
		service.cpus, _ = strconv.ParseFloat(r.settled(limits["cpus"]), 64)
	}
	reservations, _ := resources["reservations"].(map[string]any)
	if !emptyValue(reservations["devices"]) {
		r.findings.add(codeDevice, part(service.name, "deploy"))
	}
}

var memoryPattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([bkmgBKMG]?)(?:i?[bB])?$`)

// memory reads a Compose byte value in MiB.
func (r *composeReader) memory(service *composeService, value any) int {
	match := memoryPattern.FindStringSubmatch(r.settled(value))
	if match == nil {
		return 0
	}
	amount, _ := strconv.ParseFloat(match[1], 64)
	unit := map[string]float64{"": 1, "b": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30}[strings.ToLower(match[2])]
	mib := math.Ceil(amount * unit / (1 << 20))
	if mib < 1 || mib > 1<<20 {
		return 0
	}
	return int(mib)
}

// readPorts reads one published port. Only the container side matters.
func (r *composeReader) readPorts(service *composeService, value any) []composePort {
	target, protocol := "", ""
	if fields, ok := value.(map[string]any); ok {
		target, protocol = r.settled(fields["target"]), r.settled(fields["protocol"])
	} else {
		target, protocol, _ = strings.Cut(text(value), "/")
		// An open variable on the server's side changes nothing here.
		masked := markerPattern.ReplaceAllString(target, "?")
		if target = masked[strings.LastIndex(masked, ":")+1:]; strings.Contains(target, "?") {
			r.settled(value)
			return nil
		}
	}
	var ports []composePort
	for _, port := range portRange(target) {
		ports = append(ports, composePort{port: port, udp: strings.EqualFold(protocol, "udp")})
	}
	if len(ports) == 0 {
		r.findings.add(codeExtraPort, part(service.name, "ports"))
	}
	return ports
}

// portRange reads "80" or the ends of "8000-8010".
func portRange(value string) []int {
	first, last, ranged := strings.Cut(strings.TrimSpace(value), "-")
	if !ranged {
		last = first
	}
	from, errFrom := strconv.Atoi(first)
	to, errTo := strconv.Atoi(last)
	if errFrom != nil || errTo != nil || from < 1 || to > 65535 || to < from {
		return nil
	}
	if from == to {
		return []int{from}
	}
	return []int{from, to}
}

// Paths that hand out the server itself.
var (
	socketPattern = regexp.MustCompile(`(?:^|/)(?:docker|podman|containerd|crio)(?:-raw)?\.sock$|^(?:/var)?/run/(?:docker|podman|containerd)(?:/|$)`)
	systemRoots   = []string{"/proc", "/sys", "/dev", "/boot", "/etc", "/usr", "/lib", "/run", "/var/run", "/var/log", "/var/lib/docker"}
	hostTimeFiles = map[string]bool{"/etc/localtime": true, "/etc/timezone": true, "/usr/share/zoneinfo": true}
)

// readVolume reads one entry of volumes in its short or long form.
func (r *composeReader) readVolume(service *composeService, value any) {
	source, target, kind, content, folder := "", "", "", any(nil), false
	fields, long := value.(map[string]any)
	readOnly := truthy(fields["read_only"])
	if long {
		source, target, kind = r.settled(fields["source"]), r.settled(fields["target"]), text(fields["type"])
		content, folder = fields["content"], truthy(fields["is_directory"]) || truthy(fields["isDirectory"])
	} else {
		written := r.settled(value)
		if len(openVariables(written)) != 0 {
			return // asked for; the document waits for the answer
		}
		var options string
		source, target, options = splitVolume(written)
		readOnly = slices.Contains(strings.Split(options, ","), "ro")
	}
	where := part(service.name, "volumes", target)
	if kind == "tmpfs" {
		r.findings.add(codeTemporaryFolder, where)
		return
	}
	if kind != "" && kind != "volume" && kind != "bind" {
		r.findings.add(codeUnsupportedKey, where)
		return
	}
	if len(openVariables(source+target)) != 0 {
		return
	}
	target = cleanTarget(target)
	switch {
	case socketPattern.MatchString(source) || socketPattern.MatchString(target):
		r.findings.add(codeDockerSocket, where)
	case hostTimeFiles[path.Clean(source)]:
		r.findings.add(codeHostTime, where)
	case content != nil:
		service.files = append(service.files, composeFile{target: target, content: text(content)})
	case source == "":
		service.mounts = append(service.mounts, composeMount{target: target})
	case strings.HasPrefix(source, "/"):
		r.readHostPath(source, where)
	case strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~") || strings.Contains(source, "/"):
		r.readProjectPath(service, source, target, where, folder, readOnly)
	default:
		r.readNamedVolume(service, source, target, where)
	}
}

// splitVolume splits "source:target[:options]"; a single path is a target.
func splitVolume(value string) (source, target, options string) {
	parts := strings.Split(value, ":")
	switch len(parts) {
	case 1:
		return "", parts[0], ""
	case 2:
		if !strings.HasPrefix(parts[1], "/") && strings.HasPrefix(parts[0], "/") {
			return "", parts[0], parts[1] // "/data:ro"
		}
		return parts[0], parts[1], ""
	}
	return strings.Join(parts[:len(parts)-2], ":"), parts[len(parts)-2], parts[len(parts)-1]
}

func cleanTarget(target string) string {
	if target == "" {
		return ""
	}
	return path.Clean(target)
}

func (r *composeReader) readHostPath(source, where string) {
	clean := path.Clean(source)
	for _, root := range systemRoots {
		if clean == "/" || clean == root || strings.HasPrefix(clean, root+"/") {
			r.findings.add(codeHostSystemPath, where)
			return
		}
	}
	r.findings.add(codeHostPath, where)
}

// dataFile names a single file an application writes its data into.
var dataFile = regexp.MustCompile(`\.(?:db|sqlite3?|log|lock|pid)$`)

// projectPath is a path beside the Compose file; false leaves its folder.
func projectPath(source string) (string, bool) {
	relative := path.Clean(source)
	if below, delivered := strings.CutPrefix(relative, "../files"); delivered && (below == "" || below[0] == '/') {
		relative = "files" + below // where Dokploy puts the files of a template
	}
	return relative, !strings.HasPrefix(relative, "~") && relative != ".." && !strings.HasPrefix(relative, "../")
}

// readProjectPath reads a path beside the Compose file: a delivered file the
// source ships, a file it only names, or a folder that starts empty.
func (r *composeReader) readProjectPath(service *composeService, source, target, where string, folder, readOnly bool) {
	relative, inside := projectPath(source)
	if !inside {
		r.findings.add(codeHostPath, where)
		return
	}
	single := path.Ext(path.Base(target)) != "" || path.Ext(path.Base(relative)) != ""
	delivered := false
	for _, name := range sortedNames(r.input.files) {
		content := r.input.files[name]
		if name == relative && (content != "" || single) {
			r.deliver(service, where, target, content)
			return
		} else if below, ok := strings.CutPrefix(name, relative+"/"); ok {
			r.deliver(service, part(service.name, "volumes", path.Join(target, below)), path.Join(target, below), content)
			delivered = true
		}
	}
	switch {
	case delivered && (readOnly || systemMount(target)):
	case delivered:
		service.mounts = append(service.mounts, composeMount{volume: "./" + relative, target: target, delivered: true})
	case !folder && single && dataFile.MatchString(target):
		r.findings.add(codeDataFile, where)
	case !folder && single:
		service.files = append(service.files, composeFile{target: target, missing: true})
	default:
		r.findings.add(codeEmptyStorage, where)
		service.mounts = append(service.mounts, composeMount{volume: "./" + relative, target: target})
	}
}

// deliver keeps one file the source contains.
func (r *composeReader) deliver(service *composeService, where, target, content string) {
	switch {
	case strings.TrimSpace(content) == "" && dataFile.MatchString(target):
		r.findings.add(codeDataFile, where)
	case path.Base(target) == ".gitkeep": // only keeps an empty folder in a repository
	default:
		service.files = append(service.files, composeFile{target: target, content: content})
	}
}

func (r *composeReader) readNamedVolume(service *composeService, source, target, where string) {
	if options, ok := r.volumes[source].(map[string]any); ok {
		if truthy(options["external"]) || isMapping(options["external"]) {
			r.findings.add(codeExternalStorage, where)
		}
		if driver := text(options["driver"]); (driver != "" && driver != "local") || !emptyValue(options["driver_opts"]) {
			r.findings.add(codeNetworkStorage, where)
			return
		}
	}
	service.mounts = append(service.mounts, composeMount{volume: source, target: target})
}

func (r *composeReader) readConfig(service *composeService, value any) {
	source, target := text(value), ""
	if fields, ok := value.(map[string]any); ok {
		source, target = text(fields["source"]), r.settled(fields["target"])
	}
	if target == "" {
		target = "/" + source
	}
	config, _ := r.configs[source].(map[string]any)
	where := part(service.name, "configs", target)
	content, contained := config["content"]
	switch file, variable := text(config["file"]), text(config["environment"]); {
	case contained:
		r.deliver(service, where, cleanTarget(target), text(content))
	case variable != "":
		r.deliver(service, where, cleanTarget(target), lookupVariable(variable, r.input.variables))
	case strings.HasPrefix(file, "/") || strings.HasPrefix(file, "~"):
		r.readHostPath(file, where)
	default:
		relative, _ := projectPath(file)
		if shipped, ok := r.input.files[relative]; ok && file != "" {
			r.deliver(service, where, cleanTarget(target), shipped)
			return
		}
		service.files = append(service.files, composeFile{target: cleanTarget(target), missing: true})
	}
}

// part names a place in the source without its values.
func part(service string, rest ...string) string {
	parts := []string{"services", cleanPart(service)}
	for _, item := range rest {
		if item = cleanPart(item); item != "" {
			parts = append(parts, item)
		}
	}
	return strings.Join(parts, ".")
}

var partPattern = regexp.MustCompile(`[^A-Za-z0-9_./:-]+`)

func cleanPart(value string) string {
	value = partPattern.ReplaceAllString(markerPattern.ReplaceAllString(value, "?"), "?")
	if len(value) > 120 {
		value = value[:120]
	}
	return value
}

func text(value any) string {
	written, _ := value.(string)
	return written
}

func list(value any) []any {
	switch typed := value.(type) {
	case []any:
		return typed
	case nil:
		return nil
	}
	return []any{value}
}

func isMapping(value any) bool { _, ok := value.(map[string]any); return ok }

func truthy(value any) bool {
	switch strings.ToLower(text(value)) {
	case "true", "yes", "on", "1":
		return true
	}
	return false
}

func emptyValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return typed == "" || strings.EqualFold(typed, "false")
	case []any:
		return len(typed) == 0
	case map[string]any:
		return len(typed) == 0
	}
	return false
}
