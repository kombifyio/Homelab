package appcatalog

import (
	"net/url"
	"slices"
	"strings"
)

// siteIconBase is where the kombify Gateway serves the icon of an application's
// own website: it reads it once per domain and keeps it, so no page asks an
// outside logo service.
const siteIconBase = "https://api.kombify.io/v1/site-icons/"

// sharedHosts serve many projects, so their icon is the host's, not the
// application's. kombify's own hosts are refused by the Gateway.
var sharedHosts = []string{
	"apps.apple.com", "bitbucket.org", "codeberg.org", "github.com", "gitlab.com", "hub.docker.com",
	"ko-fi.com", "medium.com", "opencollective.com", "patreon.com", "paypal.com", "play.google.com",
	"reddit.com", "sourceforge.net", "youtu.be", "youtube.com",
	"kombify.dev", "kombify.io", "kombify.me",
}

// WebsiteLogo is the logo of an application kombify mirrors no icon for, taken
// from its own website. nil for an address that names no such website.
func WebsiteLogo(rawURL string) *Logo {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme != "https" || parsed.Port() != "" {
		return nil
	}
	host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
	if !isValidPublicDomain(host) || slices.ContainsFunc(sharedHosts, func(shared string) bool {
		return host == shared || strings.HasSuffix(host, "."+shared)
	}) {
		return nil
	}
	return &Logo{URL: siteIconBase + host, Source: genericIconSlug}
}
