package notifications

import (
	"strconv"
	"strings"
)

// useCaseReadyEnglishNames are the dashboard names of the known use cases in
// English, matching the kombify-Cloud dashboard catalog
// (overview.home.use_case.* and homelab_automation / homelab_network) and the
// Homelab app wizard (marketplace). Each one also names its catalog message
// suffix: homelab.use-case.ready.<slug>.
var useCaseReadyEnglishNames = map[string]string{
	"photos":      "Photos and Memories",
	"media":       "Media Library",
	"vault":       "Password Vault",
	"files":       "Documents and Files",
	"smart-home":  "Smart Home",
	"ai":          "Private AI",
	"dev":         "Developer Platform",
	"mail":        "Private Mail",
	"game":        "Game Server",
	"automation":  "Automation",
	"marketplace": "Marketplace",
	"network":     "Network",
}

// UseCaseReadyNotice returns the fallback text and catalog reference of one
// use case that finished rolling out. slug is the use-case slug, title its
// English catalog title for an unknown slug, stackName the name of the home
// when there is one, and firstSteps the number of waiting first steps.
func UseCaseReadyNotice(slug, title, stackName string, firstSteps int) (subject, body string, message map[string]any) {
	slug = strings.TrimSpace(slug)
	title = strings.TrimSpace(title)
	stackName = strings.TrimSpace(stackName)
	name, known := useCaseReadyEnglishNames[slug]
	id := "homelab.use-case.ready"
	params := map[string]string{}
	subjectTemplate := ""
	if known {
		id += "." + slug
		subjectTemplate = name + " is ready"
		if strings.Contains(name, " and ") {
			subjectTemplate = name + " are ready"
		}
	} else {
		name = title
		if name == "" {
			name = slug
		}
		params["use_case"] = name
		subjectTemplate = "{use_case} is ready"
	}
	bodyTemplate := "It is ready."
	switch {
	case stackName != "" && firstSteps > 0:
		id += ".on-server-steps"
		params["stack"] = stackName
		params["count"] = strconv.Itoa(firstSteps)
		bodyTemplate = "It is ready on {stack}. First steps waiting: {count}."
	case stackName != "":
		id += ".on-server"
		params["stack"] = stackName
		bodyTemplate = "It is ready on {stack}."
	case firstSteps > 0:
		id += ".steps"
		params["count"] = strconv.Itoa(firstSteps)
		bodyTemplate = "It is ready. First steps waiting: {count}."
	}
	return noticeText{id: id, subject: subjectTemplate, body: bodyTemplate}.render(params)
}
