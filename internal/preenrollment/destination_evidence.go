package preenrollment

import (
	"net"
	"strconv"
	"strings"
)

// MaxDestinations bounds one destination evidence question.
const MaxDestinations = 100

// Destination is the form in which the Gateway's untrusted-read check names an
// SSH destination (kombify-Gateway ADR 0045 section 3a): the host in lower case
// and the port, `host:port`, an IPv6 host in brackets. Empty when host or port
// is not one.
func Destination(host string, port int) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if port == 0 {
		port = 22
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/@[]") || port < 1 || port > 65535 {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// ParseDestination normalises one requested `host:port` (a bare host means
// port 22); empty when it is not one.
func ParseDestination(value string) string {
	value = strings.TrimSpace(value)
	host, rawPort, err := net.SplitHostPort(value)
	if err != nil {
		return Destination(value, 22)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		return ""
	}
	return Destination(host, port)
}

// SetByPerson answers, for each requested SSH destination, whether the person
// set it themselves (platform-pjs4av): it is the connect-remote target the
// person entered in their own request on one of their live stacks, the record
// Record keeps and PersonEntered reads (platform-x21l30). configs are the
// configurations of the stacks the person owns that are not deleted; the
// caller selects them.
//
// Only that record counts. A target an agent or an automation stored, a stack
// written before the record existed, a Node address a worker or Guard reports,
// a managed VM's provider-assigned SSH host and a device a network scan found
// are no evidence that the person chose the destination, so they answer false
// and the check asks. The SSH login is not part of the destination: the same
// host and port entered with another user still counts.
func SetByPerson(configs []map[string]any, requested []string) map[string]bool {
	entered := make(map[string]bool, len(configs))
	for _, config := range configs {
		if !PersonEntered(config) {
			continue
		}
		target := StoredTarget(config)
		if destination := Destination(target.Host, target.Port); destination != "" {
			entered[destination] = true
		}
	}
	answer := make(map[string]bool, len(requested))
	for _, value := range requested {
		destination := ParseDestination(value)
		answer[value] = destination != "" && entered[destination]
	}
	return answer
}
