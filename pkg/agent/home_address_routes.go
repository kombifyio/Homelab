package agent

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// homeAddressRoute is one name the public listener serves. service is the
// container's service when it belongs to the home's own core, else "".
// waiting is a container whose health check has not passed yet or fails.
type homeAddressRoute struct {
	host    string
	paths   []string
	service string
	waiting bool
}

// homeAddressGateRoute is one line of the table the running Access Gate decides
// by (StackKits internal/accessgatetable).
type homeAddressGateRoute struct {
	Host           string `json:"host"`
	Path           string `json:"path"`
	Exposure       string `json:"exposure"`
	Privilege      string `json:"privilege"`
	Authentication string `json:"authentication"`
}

// homeAddressGateTable takes the one variable with the gate's routes out of its
// container's environment. No other one is looked at.
func homeAddressGateTable(environment []string) ([]homeAddressGateRoute, error) {
	for _, variable := range environment {
		content, found := strings.CutPrefix(variable, homeAddressGateRoutes)
		if !found {
			continue
		}
		var table struct {
			Schema string                 `json:"schema"`
			Routes []homeAddressGateRoute `json:"routes"`
		}
		if json.Unmarshal([]byte(content), &table) != nil || table.Schema != homeAddressGateSchema {
			break
		}
		return table.Routes, nil
	}
	return nil, errors.New("the access gate's routes cannot be read")
}

func homeAddressLabelRoutes(labels map[string]string, service string) ([]homeAddressRoute, error) {
	var routes []homeAddressRoute
	for key, rule := range labels {
		router, isRule := strings.CutSuffix(key, ".rule")
		if !isRule || !strings.HasPrefix(strings.ToLower(router), "traefik.") {
			continue
		}
		// A route that names no entry is served on every one.
		if entries := labels[router+".entrypoints"]; entries != "" && !slices.Contains(strings.Split(strings.ReplaceAll(entries, " ", ""), ","), "remote") {
			continue
		}
		if !strings.HasPrefix(router, homeAddressHTTPRouter) {
			return nil, errors.New("a container has a route past the access gate")
		}
		hosts, paths, exact := homeAddressRule(rule)
		if !exact {
			return nil, errors.New("a public route has no exact name")
		}
		if len(paths) == 0 {
			paths = homeAddressStrangerPaths
		}
		for _, host := range hosts {
			routes = append(routes, homeAddressRoute{host: host, paths: paths, service: service})
		}
	}
	return routes, nil
}

// homeAddressUnknownAppHost is a personal server address nobody was given, new
// for every question. parent starts with a dot.
func homeAddressUnknownAppHost(parent string) string {
	var bits [17]byte
	_, _ = rand.Read(bits[:]) // never fails (crypto/rand)
	return "app-" + strings.ToLower(base32.StdEncoding.EncodeToString(bits[:]))[:26] + parent
}

// homeAddressSplit cuts a rule at every operator outside brackets and names.
func homeAddressSplit(rule, operator string) []string {
	var parts []string
	depth, quoted, from := 0, false, 0
	for at := 0; at < len(rule); at++ {
		switch {
		case rule[at] == '`':
			quoted = !quoted
		case quoted:
		case rule[at] == '(':
			depth++
		case rule[at] == ')':
			depth--
		case depth == 0 && strings.HasPrefix(rule[at:], operator):
			parts, from = append(parts, rule[from:at]), at+len(operator)
			at += len(operator) - 1
		}
	}
	return append(parts, rule[from:])
}

// homeAddressUnwrap removes one pair of brackets around the whole rule.
func homeAddressUnwrap(rule string) (string, bool) {
	if !strings.HasPrefix(rule, "(") || !strings.HasSuffix(rule, ")") {
		return "", false
	}
	depth, quoted := 0, false
	for at := 0; at < len(rule); at++ {
		switch {
		case rule[at] == '`':
			quoted = !quoted
		case quoted:
		case rule[at] == '(':
			depth++
		case rule[at] == ')':
			if depth--; depth == 0 && at != len(rule)-1 {
				return "", false
			}
		}
	}
	return rule[1 : len(rule)-1], true
}
