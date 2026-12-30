package apprecipe

import (
	"net"
	"regexp"
	"slices"
	"strings"
)

// Internet access of a draft. An own application reaches only its own
// containers unless its document says otherwise, and the review shows that. The
// draft proposes it when something known speaks for it: the application is
// listed below, or a setting the document keeps names an outside service. It
// always asks, and the question says what the proposal rests on.

// onlinePurposes are applications of the catalog whose main purpose, as their
// own documentation describes it, needs the Internet from the server. What
// works without it, such as sending e-mail, is no reason to be listed.
var onlinePurposes = map[string]onlinePurpose{
	"imports_recipes":       {"it imports recipes from websites", []string{"mealie", "tandoor-recipes", "kitchenowl"}},
	"reads_feeds":           {"it reads feeds and pages from websites", []string{"freshrss", "miniflux", "commafeed", "rss-bridge", "rsshub", "glance"}},
	"saves_pages":           {"it saves the web pages people keep in it", []string{"archivebox", "hoarder", "karakeep", "linkace", "linkding", "linkwarden", "readeck", "shiori", "wallabag"}},
	"asks_search_engines":   {"it searches other search engines", []string{"searxng", "whoogle"}},
	"shows_other_website":   {"it shows the pages of another website", []string{"poke", "redlib"}},
	"opens_websites":        {"it opens websites on the server", []string{"changedetection", "chromium", "crawl4ai", "firefox", "flaresolverr", "tor-browser", "web-check"}},
	"downloads_media":       {"it finds and downloads media online", []string{"alltube", "bazarr", "deluge", "jellyseerr", "lidarr", "metube", "overseerr", "pinchflat", "podfetch", "prowlarr", "qbittorrent", "radarr", "rutorrent", "sonarr", "transmission", "tubesync", "yt-dlp-webui"}},
	"looks_up_media":        {"it looks up titles, covers and descriptions of media online", []string{"audiobookshelf", "booklore", "emby", "jellyfin", "movary", "plex", "ryot", "yamtrack"}},
	"connects_services":     {"its workflows connect to outside services", []string{"activepieces", "automatisch", "huginn", "kestra", "n8n", "node-red", "windmill"}},
	"loads_integrations":    {"it loads its integrations and plugins online", []string{"esphome", "home-assistant", "homebridge", "scrypted"}},
	"installs_apps":         {"it installs its apps, plugins and updates online", []string{"nextcloud", "wordpress", "wordpress-with-openlitespeed"}},
	"loads_photo_models":    {"it loads its models for search and face recognition online", []string{"immich"}},
	"loads_language_models": {"it loads its language models online", []string{"libretranslate"}},
	"asks_model_providers":  {"it talks to the providers of language models", []string{"anythingllm", "dify", "flowise", "langflow", "librechat", "litellm", "lobe-chat", "open-webui"}},
	"checks_websites":       {"it checks whether websites and services answer", []string{"gatus", "uptime-kuma"}},
	"loads_prices":          {"it loads market prices", []string{"ghostfolio", "wealthfolio"}},
	"serves_connection":     {"it measures or updates the Internet connection itself", []string{"cloudflare-ddns", "cloudflared", "speedtest-tracker"}},
	"connects_whatsapp":     {"it connects to WhatsApp", []string{"evolutionapi", "go-whatsapp-web-multidevice", "openwa", "wuzapi"}},
	"sends_notifications":   {"it sends notifications through outside services", []string{"apprise-api", "diun"}},
	"copies_repositories":   {"it copies repositories from GitHub", []string{"gitea-mirror", "github-runner"}},
}

type onlinePurpose struct {
	because      string
	applications []string
}

// Reasons an Internet question names beside the codes of onlinePurposes.
const (
	reasonServiceSet      = "outside_service_set"
	reasonServicePossible = "outside_service_possible"
	reasonNothingKnown    = "nothing_known"
	reasonProvenOnline    = "proven_with_internet"
)

func purposeOf(id string) string {
	for code, purpose := range onlinePurposes {
		if slices.Contains(purpose.applications, id) {
			return code
		}
	}
	return ""
}

var (
	// connectionKey names a setting whose address the application itself calls,
	// unlike the link to a manual or an imprint.
	connectionKey = regexp.MustCompile(`(?:^|_)(?:API|ENDPOINT|REGISTRY|UPSTREAM|PROVIDER|SMTP|IMAP|OPENAI|ANTHROPIC|OLLAMA|S3)(?:_|$)|(?:_HOST|_SERVER)$`)
	// addressHost reads the host of an address or of a bare host name.
	addressHost = regexp.MustCompile(`^(?:[a-z][a-z0-9+.-]*://(?:[^\s/@]*@)?)?([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.([A-Za-z]{2,24}))(?::[0-9]{1,5})?(?:/\S*)?$`)
	// accountKey names what an account at an outside service needs, unlike its
	// port or encryption.
	accountKey = regexp.MustCompile(`(?:^|_)(?:HOST|SERVER|URL|URI|ENDPOINT|KEY|TOKEN|SECRET|PASS|PASSWORD|USER|USERNAME|ID)$`)
	// innerDomains never lead to the Internet; example ones to nobody.
	innerDomains = []string{"local", "localhost", "internal", "lan", "home", "arpa", "corp", "test", "invalid", "example", "docker"}
)

// namesOutsideService reports a setting that points the application to a
// public host.
func namesOutsideService(item *setting) bool {
	match := addressHost.FindStringSubmatch(item.value)
	return match != nil && !item.dropped && connectionKey.MatchString(strings.ToUpper(item.key)) &&
		net.ParseIP(match[1]) == nil && !slices.Contains(innerDomains, strings.ToLower(match[2])) && !placeholderHost.MatchString(match[1])
}

// chooseOutbound decides whether the document opens the Internet and asks for
// it with the reason.
func (d *drafter) chooseOutbound(settings []*setting) bool {
	var named, possible []string
	for _, item := range settings {
		if item.carried {
			continue
		}
		if namesOutsideService(item) {
			named = append(named, item.key)
		} else if key := strings.ToUpper(item.key); thirdPartyKey.MatchString(key) && accountKey.MatchString(key) {
			possible = append(possible, item.key)
		}
	}
	purpose := purposeOf(d.about.id)
	outbound := purpose != "" || len(named) != 0
	reason, keys, text := reasonNothingKnown, []string(nil), "Nothing known about the application says that it needs the Internet."
	switch {
	case purpose != "":
		reason, text = purpose, "Access is recommended because "+onlinePurposes[purpose].because+"."
	case len(named) != 0:
		reason, keys = reasonServiceSet, settingNames(named)
		text = "Access is recommended because the source sets the application up for an outside service: " + listed(keys) + "."
	case len(possible) != 0:
		reason, keys = reasonServicePossible, settingNames(possible)
		text = "The application runs without it. It needs the Internet once one of these settings is used with an outside service: " + listed(keys) + "."
	}
	if d.options.OutboundInternet != nil {
		outbound = *d.options.OutboundInternet
	}
	d.questions = append(d.questions, outboundQuestion(outbound, reason, keys, text))
	return outbound
}

// outboundQuestion asks for Internet access. chosen is what the document says.
func outboundQuestion(chosen bool, reason string, keys []string, text string) Question {
	question := Question{ID: "outbound_internet", Kind: QuestionChoice, Default: "false", Options: []string{"false", "true"}, Reason: reason, ReasonKeys: keys,
		Text: "May the application reach the Internet? " + text + " Without it, the application only reaches its own containers."}
	if chosen {
		question.Default = "true"
	}
	return question
}

// settingNames lists settings by name, each once.
func settingNames(keys []string) []string {
	slices.Sort(keys)
	keys = slices.Compact(keys)
	for index := range keys {
		keys[index] = cleanPart(keys[index])
	}
	return keys
}

// listed writes a few names as text.
func listed(keys []string) string {
	if len(keys) > 4 {
		return strings.Join(keys[:4], ", ") + " and others"
	}
	return strings.Join(keys, ", ")
}
