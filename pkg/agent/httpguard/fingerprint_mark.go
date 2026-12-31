package httpguard

import (
	"context"
	"encoding/base64"
	"net/http"
	"regexp"
	"strings"
)

// An application nothing names still has a face: the icon its own port serves.
// The Guard reads it on the server, so an app reachable only at home needs no
// outside lookup, and the control plane shows it to this account alone.

// markLimit bounds the icon the inventory carries.
const markLimit = 24 << 10

var (
	iconLinkPattern = regexp.MustCompile(`(?is)<link\b[^>]*\brel\s*=\s*["'](?:shortcut )?icon["'][^>]*>`)
	iconHrefPattern = regexp.MustCompile(`(?is)\bhref\s*=\s*["']([^"']+)["']`)
)

// appMark is a small raster image as an inline address, or "" for anything
// else. SVG is left out: it is markup, not a picture.
func appMark(body []byte) string {
	if len(body) == 0 || len(body) > markLimit {
		return ""
	}
	switch kind := http.DetectContentType(body); kind {
	case "image/png", "image/x-icon", "image/gif", "image/jpeg", "image/webp":
		return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(body)
	}
	return ""
}

// readMark is the port's favicon, else the first icon its start page links on
// the same origin.
func readMark(ctx context.Context, client *http.Client, scheme, origin string, favicon, page []byte) string {
	if mark := appMark(favicon); mark != "" {
		return mark
	}
	for _, link := range iconLinkPattern.FindAll(page, 3) {
		match := iconHrefPattern.FindSubmatch(link)
		if match == nil {
			continue
		}
		href := strings.TrimPrefix(strings.TrimSpace(string(match[1])), "./")
		if href == "" || strings.HasPrefix(href, "//") || strings.Contains(href, ":") {
			continue
		}
		if !strings.HasPrefix(href, "/") {
			href = "/" + href
		}
		icon, err := fetchPage(ctx, client, scheme, origin, href, markLimit)
		if err != nil || icon.observation.Status != http.StatusOK || icon.truncated {
			continue
		}
		if mark := appMark(icon.observation.Body); mark != "" {
			return mark
		}
	}
	return ""
}
