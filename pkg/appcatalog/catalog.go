// Package appcatalog recognizes well-known self-hosted applications from what
// a host actually reports (image, container name, compose service, systemd
// unit) and decides which Application a discovered runtime unit belongs to.
//
// # Authority
//
// The catalog is a data-driven hint table, not a source of truth about what is
// running: it only labels something the agent already measured. A unit that
// matches no entry is never guessed; it is either its own application (a plain
// container) or part of the System bucket.
//
// # Shared use
//
// The Guard agent and the control plane call the same Group function, so a new
// agent reports the right application key and an already persisted row that
// carries the old `system` key is reclassified on read without an agent update.
//
// # Side effects
//
// Matching and grouping are pure. Only UpdateChecker performs network I/O.
package appcatalog

import (
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

const (
	// SystemKey is the bucket for infrastructure and unrecognized units.
	SystemKey = "system"
	// SystemDisplayName is the only name the System bucket ever carries.
	SystemDisplayName = "System Services"

	platformDocker  = "docker"
	platformSystemd = "systemd"

	categoryDatabase      = "database"
	platformProjectPrefix = "stackkit-"
	// remoteReachProject carries only the connector behind a home's address.
	// It belongs to the home itself and is no application a person could take over.
	remoteReachProject = "stackkit-remote-reach"
)

// Entry is one recognized application. The JSON shape is the `catalog` object
// of the service read model.
type Entry struct {
	ID          string                              `json:"id"`
	DisplayName string                              `json:"display_name"`
	Category    string                              `json:"category"`
	BrandDomain string                              `json:"brand_domain,omitempty"`
	IconURL     string                              `json:"icon_url"`
	WebPort     int                                 `json:"web_port,omitempty"`
	GuideURL    string                              `json:"guide_url,omitempty"`
	Clients     []stackkitrelease.ApplicationClient `json:"clients,omitempty"`
	Vendor      *stackkitrelease.ApplicationVendor  `json:"vendor,omitempty"`
	// HomepageURL is the project's own website, from the generated table.
	HomepageURL string `json:"homepage_url,omitempty"`
	// Embed is "allowed" when the pinned StackKits presentation lets kombify
	// dashboards frame the application; absent means blocked.
	Embed string `json:"embed,omitempty"`
	// Logo is the mirrored brand mark; nil means the client draws a monogram.
	Logo *Logo `json:"logo,omitempty"`
	// LogoRemoved marks an application whose logo kombify removed on request
	// (overrides.json): clients must not draw it from any other source either.
	LogoRemoved bool `json:"logo_removed,omitempty"`
	// Evidence is the recognition layer that named this unit (EvidenceLabel,
	// EvidenceImage, ...). Empty on an entry looked up by id.
	Evidence string `json:"evidence,omitempty"`
	// SpectrumTier classifies the entry along StackKits' 3-tier recognition
	// spectrum: first_class, known_catalog, or custom_app.
	SpectrumTier SpectrumTier `json:"spectrum_tier,omitempty"`
	// UseCaseSlug is the StackKits First-Class Use Case slug when SpectrumTier
	// is first_class (e.g. "smart-home", "vault", "files", "photos").
	UseCaseSlug string `json:"use_case_slug,omitempty"`
	// FirstClassPackage is the canonical StackKits package ID for a first_class app.
	FirstClassPackage string `json:"first_class_package,omitempty"`
	// AdoptionMode is the adoption path of the application by itself
	// ("adopt_in_place", "stack_it", "connect_existing" or "unsupported"). How
	// one installation runs can still rule it out.
	AdoptionMode string `json:"adoption_mode,omitempty"`
	// VendorName is the human-readable upstream vendor or project name.
	VendorName string `json:"vendor_name,omitempty"`
	// DocsURL is the upstream documentation or guide URL for the application.
	DocsURL string `json:"docs_url,omitempty"`
	// Summary and Links are what the owner says about an application of their
	// own (its profile). A catalog application has none: GuideURL, Clients and
	// Vendor describe it. An entry with Links names exactly these.
	Summary string      `json:"summary,omitempty"`
	Links   []EntryLink `json:"links,omitempty"`
	// Infra entries are plumbing (proxy, updater, agent) and stay in the System
	// bucket instead of becoming an Application.
	Infra bool `json:"-"`

	// images match the image repository, either whole ("grafana/grafana") or by
	// its last path segment ("grafana"). names match contiguous name tokens of a
	// container, compose service or systemd unit.
	images []string
	names  []string
	// altWebPorts are further web UI container ports tried after WebPort, for an
	// application whose older installs publish a different one.
	altWebPorts []int
	// webScheme is "https" when the web port is known to speak TLS.
	webScheme string
	// icon is the mirrored icon slug when it differs from the id.
	icon string
}

// EntryLink is one link an owner gave their own application, shown as text the
// person opens. Platform is set only on a client link.
type EntryLink struct {
	Kind     string `json:"kind"`
	Platform string `json:"platform,omitempty"`
	Label    string `json:"label"`
	URL      string `json:"url"`
}

// WebScheme is the scheme the default web port speaks: "https" only when the
// catalog knows it is TLS, else "http".
func (e *Entry) WebScheme() string {
	if e != nil && e.webScheme == "https" {
		return "https"
	}
	return "http"
}

// WebPorts lists the container ports the application's web UI is known on,
// preferred first: WebPort, then the older alternatives. Empty when the catalog
// knows no web port for it.
func (e *Entry) WebPorts() []int {
	if e == nil || e.WebPort <= 0 {
		return nil
	}
	return append([]int{e.WebPort}, e.altWebPorts...)
}

// entries is ordered by preference: on a tie in match specificity the earlier
// entry wins, so databases come last and a container called `immich-postgres`
// resolves to Immich, not PostgreSQL.
var entries = []Entry{
	{ID: "hermes", WebPort: 8787,
		images: []string{"nousresearch/hermes-agent", "hermes-agent", "hermes-webui"},
		names:  []string{"hermes-webui", "hermes-agent", "hermes"}},
	{ID: "open-webui", WebPort: 8080,
		images: []string{"open-webui/open-webui", "open-webui"}, names: []string{"open-webui"}},
	{ID: "ollama", WebPort: 11434,
		images: []string{"ollama/ollama", "ollama"}, names: []string{"ollama"}},
	{ID: "home-assistant", WebPort: 8123,
		images: []string{"home-assistant/home-assistant", "homeassistant/home-assistant", "home-assistant"},
		names:  []string{"home-assistant", "homeassistant"}},
	{ID: "nextcloud", WebPort: 80,
		images: []string{"nextcloud", "nextcloud/all-in-one"}, names: []string{"nextcloud"}},
	{ID: "immich", WebPort: 2283,
		images: []string{"immich-app/immich-server", "immich-server", "immich-machine-learning"},
		names:  []string{"immich-server", "immich"}},
	{ID: "jellyfin", WebPort: 8096,
		images: []string{"jellyfin/jellyfin", "jellyfin"}, names: []string{"jellyfin"}},
	{ID: "plex", DisplayName: "Plex", Category: "media", BrandDomain: "plex.tv", WebPort: 32400,
		images: []string{"plexinc/pms-docker", "plex"}, names: []string{"plex", "plexmediaserver"}},
	{ID: "vaultwarden", WebPort: 80,
		images: []string{"vaultwarden/server", "vaultwarden"}, names: []string{"vaultwarden"}},
	{ID: "n8n", DisplayName: "n8n", Category: "productivity", BrandDomain: "n8n.io", WebPort: 5678,
		images: []string{"n8nio/n8n", "n8n"}, names: []string{"n8n"}},
	{ID: "grafana", DisplayName: "Grafana", Category: "monitoring", BrandDomain: "grafana.com", WebPort: 3000,
		images: []string{"grafana/grafana", "grafana-oss", "grafana-enterprise"}, names: []string{"grafana", "grafana-server"}},
	{ID: "prometheus", DisplayName: "Prometheus", Category: "monitoring", BrandDomain: "prometheus.io", WebPort: 9090,
		images: []string{"prom/prometheus", "prometheus"}, names: []string{"prometheus"}},
	{ID: "uptime-kuma", DisplayName: "Uptime Kuma", Category: "monitoring", BrandDomain: "uptime.kuma.pet", WebPort: 3001,
		images: []string{"louislam/uptime-kuma", "uptime-kuma"}, names: []string{"uptime-kuma", "uptimekuma"}},
	// Portainer CE 2.x serves its UI over HTTPS on 9443 and its default install
	// publishes only 8000 (Edge tunnel) and 9443; HTTP 9000 is legacy opt-in:
	// https://docs.portainer.io/start/install-ce/server/docker/linux
	// An older install publishes 8000 and 9000 only, so 9000 is tried next; that
	// keeps the Edge tunnel port 8000 from being taken for the UI.
	{ID: "portainer", DisplayName: "Portainer", Category: "dev", BrandDomain: "portainer.io", WebPort: 9443, altWebPorts: []int{9000},
		images: []string{"portainer/portainer-ce", "portainer/portainer-ee", "portainer"}, names: []string{"portainer"}},
	{ID: "pi-hole", DisplayName: "Pi-hole", Category: "network", BrandDomain: "pi-hole.net", WebPort: 80,
		images: []string{"pihole/pihole", "pihole"}, names: []string{"pihole", "pi-hole"}},
	{ID: "adguard-home", DisplayName: "AdGuard Home", Category: "network", BrandDomain: "adguard.com", WebPort: 3000,
		images: []string{"adguard/adguardhome", "adguardhome"}, names: []string{"adguardhome", "adguard-home", "adguard"}},
	{ID: "paperless-ngx", WebPort: 8000,
		images: []string{"paperless-ngx/paperless-ngx", "paperless-ngx"}, names: []string{"paperless-ngx", "paperless"}},
	{ID: "gitea", WebPort: 3000,
		images: []string{"gitea/gitea", "gitea"}, names: []string{"gitea"}},
	{ID: "forgejo", WebPort: 3000,
		images: []string{"forgejo/forgejo", "forgejo"}, names: []string{"forgejo"}},
	{ID: "syncthing", DisplayName: "Syncthing", Category: "files", BrandDomain: "syncthing.net", WebPort: 8384,
		images: []string{"syncthing/syncthing", "syncthing"}, names: []string{"syncthing"}},
	{ID: "nginx-proxy-manager", DisplayName: "Nginx Proxy Manager", Category: "network", BrandDomain: "nginxproxymanager.com", WebPort: 81,
		images: []string{"jc21/nginx-proxy-manager", "nginx-proxy-manager"}, names: []string{"nginx-proxy-manager"}},
	{ID: "code-server", DisplayName: "code-server", Category: "dev", BrandDomain: "coder.com", WebPort: 8080,
		images: []string{"codercom/code-server", "coder/code-server", "code-server"}, names: []string{"code-server"}},
	{ID: "librechat", DisplayName: "LibreChat", Category: "ai", BrandDomain: "librechat.ai", WebPort: 3080,
		images: []string{"danny-avila/librechat", "danny-avila/librechat-dev", "librechat/librechat", "librechat"},
		names:  []string{"librechat"}},
	{ID: "pocket-id", DisplayName: "Pocket ID", Category: "security", BrandDomain: "pocket-id.org", WebPort: 1411,
		images: []string{"pocket-id/pocket-id", "stonith404/pocket-id", "pocket-id"}, names: []string{"pocket-id", "pocketid"}},
	{ID: "homepage", DisplayName: "Homepage", Category: "dashboard", BrandDomain: "gethomepage.dev", WebPort: 3000,
		images: []string{"gethomepage/homepage", "benphelps/homepage"}, names: []string{"homepage"}},
	{ID: "minio", DisplayName: "MinIO", Category: "files", BrandDomain: "min.io", WebPort: 9001,
		images: []string{"minio/minio", "minio"}, names: []string{"minio"}},

	// Infrastructure: recognized so it stays in the System bucket.
	{ID: "traefik", DisplayName: "Traefik", Category: "infra", BrandDomain: "traefik.io", Infra: true,
		images: []string{"traefik"}, names: []string{"traefik"}},
	{ID: "caddy", DisplayName: "Caddy", Category: "infra", BrandDomain: "caddyserver.com", Infra: true,
		images: []string{"caddy"}, names: []string{"caddy"}},
	{ID: "dozzle", DisplayName: "Dozzle", Category: "infra", Infra: true,
		images: []string{"amir20/dozzle", "dozzle"}, names: []string{"dozzle"}},
	{ID: "watchtower", DisplayName: "Watchtower", Category: "infra", Infra: true,
		images: []string{"containrrr/watchtower", "nickfedor/watchtower", "watchtower"}, names: []string{"watchtower"}},
	{ID: "cups", DisplayName: "CUPS", Category: "infra", Infra: true,
		images: []string{"cups"}, names: []string{"cups", "cupsd"}},
	{ID: "cloudflared", DisplayName: "Cloudflare Tunnel", Category: "infra", Infra: true,
		images: []string{"cloudflare/cloudflared", "cloudflared"}, names: []string{"cloudflared"}},
	{ID: "tailscale", DisplayName: "Tailscale", Category: "infra", Infra: true,
		images: []string{"tailscale/tailscale", "tailscale"}, names: []string{"tailscale", "tailscaled"}},
	{ID: "kombify-agent", DisplayName: "Kombify Agent", Category: "infra", Infra: true,
		names: []string{"homelab-agent", "kombify-guard", "kombify-agent"}},
	{ID: "portainer-agent", DisplayName: "Portainer Agent", Category: "infra", Infra: true,
		images: []string{"portainer/agent"}, names: []string{"portainer-agent"}},
	{ID: "cadvisor", DisplayName: "cAdvisor", Category: "infra", Infra: true,
		images: []string{"cadvisor"}, names: []string{"cadvisor"}},
	{ID: "node-exporter", DisplayName: "Node Exporter", Category: "infra", Infra: true,
		images: []string{"prom/node-exporter", "node-exporter"}, names: []string{"node-exporter"}},
	{ID: "tinyauth", DisplayName: "Tinyauth", Category: "infra", BrandDomain: "tinyauth.app", Infra: true,
		images: []string{"steveiliop56/tinyauth", "tinyauth"}, names: []string{"tinyauth"}},
	{ID: "crowdsec", DisplayName: "CrowdSec", Category: "infra", BrandDomain: "crowdsec.net", Infra: true,
		images: []string{"crowdsecurity/crowdsec", "crowdsec"}, names: []string{"crowdsec"}},
	{ID: "whoami", DisplayName: "whoami", Category: "infra", Infra: true,
		images: []string{"traefik/whoami", "whoami"}, names: []string{"whoami"}},
	{ID: "step-ca", DisplayName: "step-ca", Category: "infra", BrandDomain: "smallstep.com", Infra: true,
		images: []string{"smallstep/step-ca", "step-ca"}, names: []string{"step-ca"}},
	{ID: "lldap", DisplayName: "LLDAP", Category: "infra", BrandDomain: "lldap.dev", Infra: true,
		images: []string{"lldap/lldap", "nitnelave/lldap", "lldap"}, names: []string{"lldap"}},
	{ID: "unbound", DisplayName: "Unbound", Category: "infra", BrandDomain: "nlnetlabs.nl", Infra: true,
		images: []string{"mvance/unbound", "klutchell/unbound", "unbound"}, names: []string{"unbound"}},
	{ID: "kombify-hub", DisplayName: "kombify Hub", Category: "infra", BrandDomain: "kombify.io", Infra: true,
		names: []string{"stackkit-hub", "node-hub", "kombify-hub", "kombify-point"}},
	{ID: "docker-socket-proxy", DisplayName: "Docker Socket Proxy", Category: "infra", Infra: true,
		images: []string{"tecnativa/docker-socket-proxy", "docker-socket-proxy"}, names: []string{"docker-socket-proxy"}},

	// Databases last: see the ordering note on entries.
	{ID: "postgres", DisplayName: "PostgreSQL", Category: "database", BrandDomain: "postgresql.org",
		images: []string{"postgres", "postgresql", "pgvector/pgvector", "postgis/postgis"}, names: []string{"postgres", "postgresql"}},
	{ID: "mariadb", DisplayName: "MariaDB", Category: "database", BrandDomain: "mariadb.org",
		images: []string{"mariadb"}, names: []string{"mariadb"}},
	{ID: "mysql", DisplayName: "MySQL", Category: "database", BrandDomain: "mysql.com",
		images: []string{"mysql", "mysql/mysql-server"}, names: []string{"mysql"}},
	{ID: "redis", DisplayName: "Redis", Category: "database", BrandDomain: "redis.io",
		images: []string{"redis", "redis/redis-stack"}, names: []string{"redis"}},
}

// Subject is what one discovered runtime unit reports about itself.
type Subject struct {
	// Name is the container name or systemd unit file name.
	Name string
	// Image is the container image reference; empty for a systemd unit.
	Image string
	// Platform is "docker" or "systemd". Empty is derived from Image.
	Platform       string
	ComposeProject string
	ComposeService string
	// Labels are the container's allow-listed recognition labels
	// (RecognitionLabels): layer 1, read before the image.
	Labels map[string]string
	// Fingerprint is the application id the Guard proved over HTTP on the
	// unit's own published port: layer 4 of Match.
	Fingerprint string
}

// Grouping is the application a unit belongs to.
type Grouping struct {
	Key         string
	DisplayName string
	// Entry is the catalog recognition of the unit itself, independent of which
	// bucket it landed in (a recognized container inside a compose project keeps
	// its catalog entry as a component label).
	Entry *Entry
}

// Group applies steps 2 to 5 of the application grouping rule. Step 1, an
// explicit non-system application key, is the caller's.
//
//  2. a compose project is the operator's own application boundary, except a
//     StackKit platform project, which bundles many applications;
//  3. a catalog match becomes that catalog application (infra stays in System);
//  4. any other docker container is its own application keyed by its name;
//  5. everything else (unrecognized systemd units, infra) is the System bucket.
func Group(subject Subject) Grouping {
	entry := Match(subject)
	project := strings.TrimSpace(subject.ComposeProject)
	if project != "" && IsPlatformProject(project) {
		return groupPlatformComponent(subject, entry)
	}
	if project != "" {
		// A compose project named after an application (hermes-webui,
		// librechat-k4es) is that catalog application as a whole: its database
		// and sidecars join the same card, and a unit of the same application
		// outside the project lands there too instead of standing next to it
		// under its folder name.
		if named := Match(Subject{Name: project}); named != nil && !named.Infra && named.Category != categoryDatabase {
			return Grouping{Key: named.ID, DisplayName: named.DisplayName, Entry: entry}
		}
		return Grouping{Key: strings.ToLower(project), DisplayName: project, Entry: entry}
	}
	if entry != nil {
		if entry.Infra {
			return Grouping{Key: SystemKey, DisplayName: SystemDisplayName, Entry: entry}
		}
		return Grouping{Key: entry.ID, DisplayName: entry.DisplayName, Entry: entry}
	}
	if isDocker(subject) {
		if key := ContainerKey(subject.Name); key != "" {
			// The name the operator gave it on their own dashboard reads better
			// than a container name, but the key stays the container's.
			display := firstNonEmpty(LabelDisplayName(subject.Labels), strings.TrimPrefix(strings.TrimSpace(subject.Name), "/"))
			return Grouping{Key: key, DisplayName: display}
		}
	}
	return Grouping{Key: SystemKey, DisplayName: SystemDisplayName}
}

// IsPlatformProject reports whether a compose project is one a StackKit rolls
// out for its platform (stackkit-cloud-core, stackkit-basement-core, ...).
// Such a project carries the proxy, identity and every selected application
// at once, so its name is never an application name.
func IsPlatformProject(project string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(project)), platformProjectPrefix)
}

// groupPlatformComponent places one unit of a StackKit platform project: a
// recognized application is that application, infrastructure and a bare
// database are System, and any other compose service is its own application
// named after the service.
func groupPlatformComponent(subject Subject, entry *Entry) Grouping {
	if strings.EqualFold(strings.TrimSpace(subject.ComposeProject), remoteReachProject) {
		return Grouping{Key: SystemKey, DisplayName: SystemDisplayName, Entry: entry}
	}
	if entry != nil {
		if entry.Infra || entry.Category == categoryDatabase {
			return Grouping{Key: SystemKey, DisplayName: SystemDisplayName, Entry: entry}
		}
		return Grouping{Key: entry.ID, DisplayName: entry.DisplayName, Entry: entry}
	}
	service := strings.TrimSpace(subject.ComposeService)
	if key := ContainerKey(service); key != "" {
		return Grouping{Key: key, DisplayName: service}
	}
	return Grouping{Key: SystemKey, DisplayName: SystemDisplayName}
}

func isDocker(subject Subject) bool {
	switch strings.ToLower(strings.TrimSpace(subject.Platform)) {
	case platformDocker:
		return true
	case platformSystemd:
		return false
	}
	return strings.TrimSpace(subject.Image) != ""
}

// ContainerKey normalizes a container name into a stable application key.
// Equivalent to lowercasing, collapsing [^a-z0-9._-]+ runs to "-", and
// trimming leading/trailing "-._".
func ContainerKey(name string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "/"))
	if s == "" {
		return ""
	}
	hasNonASCII := false
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			hasNonASCII = true
			clean = false
			break
		}
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			clean = false
		}
	}
	if clean {
		return strings.Trim(s, "-._")
	}
	if hasNonASCII {
		s = strings.ToLower(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	inUnsafe := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
			inUnsafe = false
		} else if !inUnsafe {
			b.WriteByte('-')
			inUnsafe = true
		}
	}
	return strings.Trim(b.String(), "-._")
}

// handCatalogIndex holds O(1) lookup maps built once from the static entries
// slice, preserving exact earlier-entry tie-breaking order.
type handCatalogIndex struct {
	byID            map[string]*Entry
	byImage         map[string]*Entry
	byExactNameSlug map[string]*Entry
	byFirstToken    map[string][]handNamePattern
}

type handNamePattern struct {
	entryIndex int
	tokens     []string
}

var loadHandCatalogIndex = sync.OnceValue(func() *handCatalogIndex {
	idx := &handCatalogIndex{
		byID:            make(map[string]*Entry, len(entries)),
		byImage:         make(map[string]*Entry, len(entries)*2),
		byExactNameSlug: make(map[string]*Entry, len(entries)*2),
		byFirstToken:    make(map[string][]handNamePattern, len(entries)*2),
	}
	for i := range entries {
		entry := &entries[i]
		if _, exists := idx.byID[entry.ID]; !exists {
			idx.byID[entry.ID] = entry
		}
		for _, img := range entry.images {
			if _, exists := idx.byImage[img]; !exists {
				idx.byImage[img] = entry
			}
		}
		for _, name := range entry.names {
			if slug := slugify(name); slug != "" {
				if _, exists := idx.byExactNameSlug[slug]; !exists {
					idx.byExactNameSlug[slug] = entry
				}
			}
			if tokens := tokenize(name); len(tokens) > 0 {
				idx.byFirstToken[tokens[0]] = append(idx.byFirstToken[tokens[0]], handNamePattern{
					entryIndex: i,
					tokens:     tokens,
				})
			}
		}
	}
	return idx
})

// Lookup returns a catalog entry by id.
func Lookup(id string) *Entry {
	id = strings.ToLower(strings.TrimSpace(id))
	if entry, ok := loadHandCatalogIndex().byID[id]; ok {
		return copyEntry(entry)
	}
	return releasedCatalogEntry(id)
}

// Match recognizes a unit in layers and records which one named it:
//
//  1. the container's own recognition labels (gethomepage, Glance, OCI);
//  2. the image repository: the hand entries first, then the generated table;
//  3. the unit, compose service or systemd name: the released catalog id, the
//     hand name patterns, then a generated application id;
//  4. the application the Guard proved over HTTP on the unit's own port. It is
//     proof where a name is a hint, so it overrules a name, except that of
//     plumbing: a proxy answers with the application behind it.
//
// The most specific pattern wins within a layer; the earlier entry wins a tie.
func Match(subject Subject) *Entry {
	if entry := labelRecognition(subject.Labels); entry != nil {
		return withEvidence(entry, EvidenceLabel)
	}
	if repo := ParseImage(subject.Image).Repo; repo != "" {
		if entry := bestImageMatch(repo); entry != nil {
			return withEvidence(entry, EvidenceImage)
		}
		if entry := synonymByImage(repo); entry != nil {
			return withEvidence(entry, EvidenceImage)
		}
		if entry := generatedByImage(repo); entry != nil {
			return withEvidence(entry, EvidenceImage)
		}
	}
	named := matchByName(subject)
	if subject.Fingerprint != "" && (named == nil || !named.Infra) {
		if entry := lookupKnown(subject.Fingerprint, true); entry != nil {
			return withEvidence(entry, EvidenceHTTPFingerprint)
		}
	}
	return named
}

// matchByName is layer 3 of Match.
func matchByName(subject Subject) *Entry {
	candidates := [2]string{subject.Name, subject.ComposeService}
	var tokenized [2][]string
	for idx, raw := range candidates {
		candidate := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".service")
		if candidate == "" {
			continue
		}
		if released := Lookup(candidate); released != nil {
			return withEvidence(released, EvidenceReleasedCatalog)
		}
		if entry := synonymByName(candidate); entry != nil {
			return withEvidence(entry, EvidenceName)
		}
		tokens := tokenize(candidate)
		tokenized[idx] = tokens
		if entry := bestNameMatch(tokens); entry != nil {
			return withEvidence(entry, EvidenceName)
		}
	}
	for idx, raw := range candidates {
		tokens := tokenized[idx]
		if len(tokens) == 0 && raw != "" {
			tokens = tokenize(strings.TrimSuffix(strings.ToLower(raw), ".service"))
		}
		if len(tokens) == 0 {
			continue
		}
		if entry := generatedByName(tokens); entry != nil {
			return withEvidence(entry, EvidenceName)
		}
	}
	if project := strings.TrimSpace(subject.ComposeProject); project != "" && !IsPlatformProject(project) {
		if entry := synonymByComposeProject(project); entry != nil {
			return withEvidence(entry, EvidenceName)
		}
	}
	return nil
}

func withEvidence(entry *Entry, evidence string) *Entry {
	entry.Evidence = evidence
	// A name is a hint: a foreign image called "wiki" is not the StackKits
	// application of that name. Only an in-place application stays protected.
	if (evidence == EvidenceName || evidence == EvidenceReleasedCatalog) && entry.AdoptionMode != AdoptionModeInPlace {
		entry.AdoptionMode = AdoptionModeStackIt
	}
	return entry
}

func bestImageMatch(repo string) *Entry {
	repo = strings.TrimPrefix(repo, "library/")
	if repo == "" {
		return nil
	}
	byImage := loadHandCatalogIndex().byImage
	// Check repo and every "/"-bounded suffix from longest to shortest;
	// the first match has the maximum length and byImage preserves earliest
	// entry order for equal patterns.
	for candidate := repo; ; {
		if entry, ok := byImage[candidate]; ok {
			return copyEntry(entry)
		}
		slash := strings.IndexByte(candidate, '/')
		if slash < 0 {
			break
		}
		candidate = candidate[slash+1:]
	}
	return nil
}

func bestNameMatch(name []string) *Entry {
	if len(name) == 0 {
		return nil
	}
	byFirst := loadHandCatalogIndex().byFirstToken
	bestIdx := -1
	bestScore := 0
	for pos, tok := range name {
		// Skip duplicate tokens so each pattern list is scanned once.
		dup := false
		for prev := 0; prev < pos; prev++ {
			if name[prev] == tok {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		patterns := byFirst[tok]
		for _, p := range patterns {
			if len(p.tokens) < bestScore || (len(p.tokens) == bestScore && bestIdx >= 0 && p.entryIndex >= bestIdx) {
				continue
			}
			if containsTokens(name[pos:], p.tokens) {
				bestIdx, bestScore = p.entryIndex, len(p.tokens)
			}
		}
	}
	if bestIdx < 0 {
		return nil
	}
	return copyEntry(&entries[bestIdx])
}

func copyEntry(entry *Entry) *Entry {
	if entry == nil {
		return nil
	}
	cloned := *entry
	if displayName, category, brandDomain, ok := releasedCatalogIdentity(entry.ID); ok {
		cloned.DisplayName = displayName
		cloned.Category = category
		cloned.BrandDomain = brandDomain
	} else if generated := loadGeneratedTable().apps[entry.ID]; cloned.DisplayName == "" && generated != nil {
		cloned.DisplayName = firstNonEmpty(generated.Name, cloned.ID)
		cloned.Category = firstNonEmpty(generated.Category, defaultCategory)
	} else if cloned.DisplayName == "" {
		// Recognition is measured discovery, not released installation support.
		cloned.DisplayName = cloned.ID
		cloned.Category = "unknown"
	}
	attachReleasedApplicationPresentation(&cloned)
	attachPresentation(&cloned)
	attachSpectrum(&cloned)
	return &cloned
}

// tokenize lowercases name and splits it into its runs of [a-z0-9]. Every
// other byte separates tokens: after strings.ToLower a non-ASCII rune is
// encoded only in bytes >= 0x80, so scanning bytes yields exactly the tokens a
// `[^a-z0-9]+` split does, without running a regexp per catalog pattern.
func tokenize(name string) []string {
	lowered := strings.ToLower(name)
	tokens := []string{}
	start := -1
	for index := 0; index < len(lowered); index++ {
		if char := lowered[index]; (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			if start < 0 {
				start = index
			}
			continue
		}
		if start >= 0 {
			tokens = append(tokens, lowered[start:index])
			start = -1
		}
	}
	if start >= 0 {
		tokens = append(tokens, lowered[start:])
	}
	return tokens
}

// containsTokens reports whether pattern occurs as a contiguous run in name.
func containsTokens(name, pattern []string) bool {
	if len(pattern) == 0 || len(pattern) > len(name) {
		return false
	}
	for start := 0; start+len(pattern) <= len(name); start++ {
		matched := true
		for offset, token := range pattern {
			if name[start+offset] != token {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
