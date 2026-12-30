package homeassistant

import (
	"encoding/json"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// RecoveryPart is one thing the running installation needs that a native Core
// backup either does not contain or cannot prove to be usable elsewhere.
type RecoveryPart struct {
	ID string `json:"id"`
	// Status is "declared" when the owner named how it is covered, "undeclared"
	// when nobody did, and "physical" for hardware no copy can carry.
	Status      string `json:"status"`
	CoveredBy   string `json:"covered_by,omitempty"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

const (
	partDeclared   = "declared"
	partUndeclared = "undeclared"
	partPhysical   = "physical"
)

// externalDomains hold state outside the configuration directory under a name
// the owner recognizes. Zigbee, Bluetooth and the others are hardware.
var externalDomains = map[string]string{
	"mqtt": "mqtt_broker", "zwave_js": "zwave_js_server", "matter": "matter_server",
	"otbr": "thread_border_router", "deconz": "deconz_gateway", "homematicip_local": "homematic_gateway",
}
var physicalDomains = map[string]string{"zha": "zigbee_radio", "bluetooth": "bluetooth_adapter", "rfxtrx": "rf_transceiver", "enocean": "enocean_radio"}

// containedDomains keep everything they need in the configuration directory or
// only public services without an account. Every other domain counts as unassessed until the owner says
// how it is covered: guessing here would call an incomplete copy complete.
var containedDomains = domainSet(`analytics api assist_pipeline auth automation backup binary_sensor blueprint button calendar camera
climate command_line config configuration conversation counter cover date datetime default_config derivative device_automation
device_tracker diagnostics energy event fan file_upload filter frontend generic_hygrostat generic_thermostat go2rtc group hardware history
history_stats homeassistant homeassistant_alerts http humidifier image image_upload input_boolean input_button input_datetime input_number
input_select input_text integration intent intent_script labs lawn_mower light local_calendar local_todo lock logbook logger lovelace marketplace
media_player media_source min_max mobile_app mold_indicator my network notify number onboarding panel_custom persistent_notification person
random recorder remote repairs scene schedule script search season select sensor shopping_list siren statistics stream stt sun switch
switch_as_x system_health system_log tag template text thread threshold time time_date timer tod todo trace trend tts update uptime
usage_prediction utility_meter met radio_browser google_translate vacuum valve wake_word water_heater web_rtc webhook websocket_api workday zeroconf zone ssdp dhcp usb`)

func domainSet(names string) map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Fields(names) {
		out[name] = true
	}
	return out
}

type partCollector struct {
	contents *archiveContents
	parts    map[string]string
	blockers map[string]bool
	reached  map[string]*yamlNode
	steps    int
}

// configurationSteps bounds a configuration whose includes refer to each other.
const configurationSteps = 200_000

var domainName = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func (c *partCollector) part(id, status string) {
	if c.parts[id] != partPhysical {
		c.parts[id] = status
	}
}
func (c *partCollector) block(code string) { c.blockers[code] = true }

func (c *partCollector) domain(name string) {
	switch {
	case !domainName.MatchString(name):
		c.block("configuration_unreadable")
	case externalDomains[name] != "":
		c.part(externalDomains[name], partUndeclared)
	case physicalDomains[name] != "":
		c.part(physicalDomains[name], partPhysical)
	case !containedDomains[name]:
		c.part("integration:"+name, partUndeclared)
	}
}

type registryCounts struct {
	Entities int `json:"entities"`
	Devices  int `json:"devices"`
	Areas    int `json:"areas"`
	Floors   int `json:"floors"`
}

// registries requires the native state files and reads the external parts the
// configured integrations name. Entry contents are never returned.
func (c *partCollector) registries() registryCounts {
	var counts registryCounts
	var entries, devices, entities, areas, floors struct {
		Data struct {
			Entries  []struct{ Domain, Source string }
			Entities []json.RawMessage
			Areas    []json.RawMessage
			Floors   []json.RawMessage
			Devices  []struct{ Identifiers [][]any }
			Children []struct{ Identifiers [][]any } `json:"child_devices"`
		}
	}
	var auth struct {
		Data struct {
			Users []struct {
				IsOwner bool `json:"is_owner"`
			}
		}
	}
	for _, file := range []struct {
		name     string
		required bool
		into     any
	}{
		{"core.config_entries", true, &entries}, {"core.device_registry", true, &devices}, {"core.entity_registry", true, &entities},
		{"auth", true, &auth}, {"core.area_registry", false, &areas}, {"core.floor_registry", false, &floors},
	} {
		raw, ok := c.contents.storage[".storage/"+file.name]
		if (!ok && file.required) || (ok && json.Unmarshal(raw, file.into) != nil) {
			c.block("native_state_missing")
		}
	}
	owner := false
	for _, user := range auth.Data.Users {
		owner = owner || user.IsOwner
	}
	if !owner {
		c.block("native_owner_missing")
	}
	for _, entry := range entries.Data.Entries {
		if entry.Source == "ignore" {
			continue
		}
		c.domain(entry.Domain)
		if entry.Domain == "zha" && !c.contents.sqlite[c.locate("zigbee.db")] {
			c.block("zigbee_network_missing")
		}
	}
	for _, device := range append(devices.Data.Devices, devices.Data.Children...) {
		c.bridges(device.Identifiers)
	}
	counts.Entities, counts.Devices = len(entities.Data.Entities), len(devices.Data.Devices)+len(devices.Data.Children)
	counts.Areas, counts.Floors = len(areas.Data.Areas), len(floors.Data.Floors)
	return counts
}

// bridges finds Zigbee2MQTT, whose network key and pairings live in its own
// container behind the broker.
func (c *partCollector) bridges(identifiers [][]any) {
	for _, identifier := range identifiers {
		if len(identifier) < 2 || identifier[0] != "mqtt" {
			continue
		}
		if name, _ := identifier[1].(string); strings.HasPrefix(name, "zigbee2mqtt_") {
			c.part("zigbee2mqtt", partUndeclared)
		}
	}
}

// links reports files the configuration keeps elsewhere: Core archives the link,
// not what it points to.
func (c *partCollector) links() {
	for name, target := range c.contents.links {
		if !path.IsAbs(target) {
			target = path.Join("/config", path.Dir(name), target)
		}
		if _, inside := strings.CutPrefix(path.Clean(target), "/config/"); !inside {
			c.part("linked_path:/config/"+name, partUndeclared)
		}
	}
}

type yamlNode struct {
	node *yaml.Node
	file string
}

// parse returns the root of an archived YAML file.
func (c *partCollector) parse(file string) *yamlNode {
	file = c.locate(file)
	if root, ok := c.reached[file]; ok {
		return root
	}
	c.reached[file] = nil
	raw, ok := c.contents.yaml[file]
	if !ok {
		if slices.Contains(c.contents.skippedYAML, file) {
			c.block("configuration_unreadable")
		} else {
			c.block("referenced_file_missing")
		}
		return nil
	}
	var document yaml.Node
	if yaml.Unmarshal(raw, &document) != nil {
		c.block("configuration_unreadable")
		return nil
	}
	if len(document.Content) == 0 {
		return nil
	}
	c.reached[file] = &yamlNode{document.Content[0], file}
	return c.reached[file]
}

// locate follows links that stay inside the configuration directory, as a
// restored instance would. A link that leaves it is reported by links.
func (c *partCollector) locate(name string) string {
	for range 16 {
		link := ""
		for prefix := name; prefix != "."; prefix = path.Dir(prefix) {
			if _, ok := c.contents.links[prefix]; ok {
				link = prefix
			}
		}
		if link == "" {
			return name
		}
		target, inside := c.archivePath(link, c.contents.links[link])
		if !inside {
			return name
		}
		name = target + strings.TrimPrefix(name, link)
	}
	return name
}

// included lists what Core loads from a directory: YAML files at any depth,
// without hidden ones and without secrets.
func (c *partCollector) included(dir string) []string {
	var files []string
	dir = c.locate(dir) + "/"
	names := append(slices.Collect(maps.Keys(c.contents.yaml)), c.contents.skippedYAML...)
	for _, name := range append(names, slices.Collect(maps.Keys(c.contents.links))...) {
		rest, below := strings.CutPrefix(name, dir)
		if below && strings.HasSuffix(name, ".yaml") && path.Base(name) != secretsFile && !strings.HasPrefix(rest, ".") && !strings.Contains(rest, "/.") {
			files = append(files, name)
		}
	}
	slices.Sort(files)
	return files
}

const secretsFile = "secrets.yaml"

func (c *partCollector) archivePath(from, target string) (string, bool) {
	if !path.IsAbs(target) {
		target = path.Join("/config", path.Dir(from), target)
	}
	return strings.CutPrefix(path.Clean(target), "/config/")
}

// resolve follows Home Assistant's own include tags inside the archive.
func (c *partCollector) resolve(n yamlNode, depth int) []yamlNode {
	n = n.follow()
	if !strings.HasPrefix(n.node.Tag, "!include") {
		return []yamlNode{n}
	}
	if c.steps++; depth > 16 || c.steps > configurationSteps {
		c.block("configuration_unreadable")
		return nil
	}
	target, inside := c.archivePath(n.file, n.node.Value)
	if !inside {
		c.block("referenced_file_missing")
		return nil
	}
	files := []string{target}
	if n.node.Tag != "!include" {
		files = c.included(target)
	}
	var out []yamlNode
	for _, file := range files {
		if root := c.parse(file); root != nil {
			out = append(out, c.resolve(*root, depth+1)...)
		}
	}
	return out
}

func (n yamlNode) follow() yamlNode {
	for n.node.Kind == yaml.AliasNode {
		n.node = n.node.Alias
	}
	return n
}

// pairs reads a mapping with its "<<" merges; its own keys win over merged ones.
func pairs(n yamlNode) map[string]yamlNode { return mergedPairs(n, 0) }

func mergedPairs(n yamlNode, depth int) map[string]yamlNode {
	out := map[string]yamlNode{}
	n = n.follow()
	if n.node.Kind != yaml.MappingNode || depth > 16 {
		return out
	}
	for i := 0; i+1 < len(n.node.Content); i += 2 {
		if n.node.Content[i].Value != "<<" {
			out[n.node.Content[i].Value] = yamlNode{n.node.Content[i+1], n.file}
		}
	}
	for i := 0; i+1 < len(n.node.Content); i += 2 {
		if n.node.Content[i].Value != "<<" {
			continue
		}
		merged := yamlNode{n.node.Content[i+1], n.file}.follow()
		sources := []yamlNode{merged}
		if merged.node.Kind == yaml.SequenceNode {
			sources = nil
			for _, child := range merged.node.Content {
				sources = append(sources, yamlNode{child, n.file})
			}
		}
		for _, source := range sources {
			for key, value := range mergedPairs(source, depth+1) {
				if _, own := out[key]; !own {
					out[key] = value
				}
			}
		}
	}
	return out
}

// secret finds the value Core would use: beside the file first, then upwards.
func (c *partCollector) secret(n yamlNode) (yamlNode, bool) {
	for dir := path.Dir(n.file); ; dir = path.Dir(dir) {
		if _, ok := c.contents.yaml[c.locate(path.Join(dir, secretsFile))]; ok {
			if root := c.parse(path.Join(dir, secretsFile)); root != nil {
				if value, ok := pairs(*root)[n.node.Value]; ok {
					return value.follow(), true
				}
			}
		}
		if dir == "." {
			return yamlNode{}, false
		}
	}
}

// value resolves a scalar setting; known is false when it depends on something
// the archive does not hold.
func (c *partCollector) value(n yamlNode) (value string, known bool) {
	n = n.follow()
	if n.node.Kind != yaml.ScalarNode {
		return "", false
	}
	switch n.node.Tag {
	case "!secret":
		secret, ok := c.secret(n)
		if !ok || secret.node.Kind != yaml.ScalarNode || strings.HasPrefix(secret.node.Tag, "!") && !strings.HasPrefix(secret.node.Tag, "!!") {
			return "", false
		}
		return secret.node.Value, true
	case "!env_var":
		return "", false
	}
	return n.node.Value, true
}

// tags finds settings whose value lives outside the archive.
func (c *partCollector) tags(n yamlNode, depth int) {
	if depth > 64 {
		c.block("configuration_unreadable")
		return
	}
	switch n.node.Tag {
	case "!include", "!include_dir_list", "!include_dir_named", "!include_dir_merge_list", "!include_dir_merge_named":
		c.resolve(n, 0)
	case "!env_var":
		c.part("container_environment", partUndeclared)
	case "!secret":
		if _, ok := c.secret(n); !ok {
			c.block("referenced_secret_missing")
		}
	}
	for _, child := range n.node.Content {
		c.tags(yamlNode{child, n.file}, depth+1)
	}
}

// configuration walks what configuration.yaml actually loads.
func (c *partCollector) configuration(recorderLoaded bool) {
	database := "home-assistant_v2.db"
	root := c.parse("configuration.yaml")
	if root != nil {
		c.section(*root, &database, 0)
	}
	// Only what the configuration loads counts; other YAML may lie beside it.
	// Reading one file can reach further ones through nested includes.
	for checked := map[string]bool{}; len(checked) < len(c.reached); {
		for _, file := range slices.Sorted(maps.Keys(c.reached)) {
			if n := c.reached[file]; n != nil && !checked[file] {
				c.tags(*n, 0)
			}
			checked[file] = true
		}
	}
	c.httpSettings()
	if database != "" && recorderLoaded && (c.contents.ExcludesDB || !c.contents.sqlite[c.locate(database)]) {
		c.block("recorder_database_missing")
	}
}

// httpAccess is how the restored copy will serve its API.
type httpAccess struct {
	TLS  bool `json:"tls"`
	Port int  `json:"port"`
	// Refused is set when the settings bind to an address of the source or ask
	// the client for a certificate.
	Refused bool `json:"-"`
}

// httpSettings reads the confirmed settings Core starts with. A change still on
// trial is taken back by Core on its own, so the copy has no settled state yet.
func (c *partCollector) httpSettings() {
	var stored struct {
		Data struct {
			Stable *struct {
				Hosts           []string `json:"server_host"`
				Port            int      `json:"server_port"`
				Certificate     string   `json:"ssl_certificate"`
				Key             string   `json:"ssl_key"`
				PeerCertificate string   `json:"ssl_peer_certificate"`
			} `json:"stable"`
			Pending *struct {
				Error *string `json:"error"`
			} `json:"pending"`
			Migrated bool `json:"yaml_migration_done"`
		} `json:"data"`
	}
	raw, ok := c.contents.storage[".storage/http"]
	if !ok || json.Unmarshal(raw, &stored) != nil || stored.Data.Stable == nil || stored.Data.Stable.Port < 1 || stored.Data.Stable.Port > 65535 || !stored.Data.Migrated {
		c.block("http_settings_unsupported")
		return
	}
	if stored.Data.Pending != nil && stored.Data.Pending.Error == nil {
		c.block("http_settings_on_trial")
	}
	settings := stored.Data.Stable
	access := httpAccess{TLS: settings.Certificate != "", Port: settings.Port, Refused: settings.Certificate != "" && settings.PeerCertificate != ""}
	for _, host := range settings.Hosts {
		access.Refused = access.Refused || (host != "0.0.0.0" && host != "::")
	}
	c.contents.access = access
	for _, file := range []string{settings.Certificate, settings.Key, settings.PeerCertificate} {
		if file != "" {
			c.certificate(file)
		}
	}
}

func (c *partCollector) certificate(file string) {
	name, inside := c.archivePath("configuration.yaml", file)
	if !inside {
		c.part("tls_certificate", partUndeclared)
	} else if _, ok := c.contents.files[c.locate(name)]; !ok {
		c.block("tls_certificate_missing")
	}
}

func (c *partCollector) section(root yamlNode, database *string, depth int) {
	if c.steps++; depth > 4 || c.steps > configurationSteps {
		c.block("configuration_unreadable")
		return
	}
	if root.node.Kind != yaml.MappingNode {
		c.block("configuration_unreadable")
		return
	}
	for key, value := range pairs(root) {
		domain, _, _ := strings.Cut(key, " ")
		c.domain(domain)
		for _, n := range c.resolve(value, 0) {
			switch domain {
			case "homeassistant":
				c.packages(n, database, depth)
			case "recorder":
				c.recorder(n, database)
			case "http":
				// Core moved these settings to its storage and ignores what is left here.
			case "automation", "script", "scene":
				// These name triggers and services, not integrations.
			default:
				c.platforms(n)
			}
		}
	}
}

// packages load further top-level sections through homeassistant.packages.
func (c *partCollector) packages(n yamlNode, database *string, depth int) {
	declared, ok := pairs(n)["packages"]
	if !ok {
		return
	}
	named := declared.node.Tag == "!include_dir_named"
	for _, group := range c.resolve(declared, 0) {
		if named {
			c.section(group, database, depth+1)
			continue
		}
		for _, item := range pairs(group) {
			for _, content := range c.resolve(item, 0) {
				c.section(content, database, depth+1)
			}
		}
	}
}

func (c *partCollector) recorder(n yamlNode, database *string) {
	setting, ok := pairs(n)["db_url"]
	if !ok {
		return
	}
	url, known := c.value(setting)
	file, sqlite := strings.CutPrefix(url, "sqlite:///")
	if known && sqlite {
		file, _, _ = strings.Cut(file, "?")
		if name, inside := c.archivePath("configuration.yaml", file); inside {
			*database = name
			return
		}
	}
	*database = ""
	c.part("recorder_database", partUndeclared)
}

// platforms reads the older "sensor: - platform: name" form.
func (c *partCollector) platforms(n yamlNode) {
	items := []yamlNode{n}
	if n.node.Kind == yaml.SequenceNode {
		items = nil
		for _, child := range n.node.Content {
			items = append(items, c.resolve(yamlNode{child, n.file}, 0)...)
		}
	}
	for _, item := range items {
		if platform, ok := pairs(item)["platform"]; ok {
			// A name taken from a secret is not repeated in a result.
			platform = platform.follow()
			if platform.node.Kind != yaml.ScalarNode || platform.node.Tag != "!!str" {
				c.block("configuration_unreadable")
				continue
			}
			c.domain(platform.node.Value)
		}
	}
}
