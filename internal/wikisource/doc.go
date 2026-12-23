// Package wikisource projects the Homelab Runtime's own state and change
// receipts into the neutral document a Space Wiki refresh reads
// (platform-m09kf.5.11, D-2026-11-22-04).
//
// The source entries are state, not Wiki semantics: they name servers, apps and their
// versions, addresses, storage, backups, the network a server belongs to and
// the completed change receipts of the tenant. The AI Platform maps it to
// claims, so the evidence class is not the runtime's to choose: a document
// read from here is a receipt, never an assertion about a person.
//
// One source per server keeps change detection granular: an unchanged server
// costs no refresh, and a changed app only rewrites that server's source. One
// source per change receipt makes the receipt the cited source of the version
// it changed. Failure occurrences stay in the tenant that saw them
// (D-2026-10-26-07): they are only ever read for the authenticated owner and
// are never aggregated across installations here.
package wikisource

import (
	"cmp"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/kombifyio/homelab/internal/wikibaseline"
)

const (
	// Schema is the wire schema of one document.
	Schema = "kombify.homelab-wiki/v1"
	// AddressPrefix is the source address prefix the Wiki stores.
	AddressPrefix = "homelab://"
	// AreaSpace is the area the person's own Wiki lists.
	AreaSpace = "space"

	// MaxServers bounds one document; a larger installation reports the
	// first servers in stable id order and says so in Skipped.
	MaxServers = 200
	// MaxServicesPerServer bounds the service inventory of one server source.
	MaxServicesPerServer = 48
	// MaxReceipts bounds the change receipts of one document, newest first.
	MaxReceipts = 100
	// MaxAddresses bounds the addresses listed for one server.
	MaxAddresses = 4
	// MaxFailures bounds the tenant-owned failure occurrences of one source.
	MaxFailures = 4
	// MaxSubstrateGuests bounds the virtual machines listed for one hypervisor.
	MaxSubstrateGuests = 64
	// MaxUseCases bounds the active use cases listed for one server.
	MaxUseCases = 16
	// MaxPorts bounds the ports listed for one service, the Wiki parser's cap.
	MaxPorts = 8

	// CompleteExposesPort is the only set predicate a service names in
	// Complete: the Guard reads a container's published ports whole. A
	// service's dependencies, served domains and proxy targets have no whole
	// read (a Compose depends_on label is start order within one project),
	// so depends_on, serves and proxies_to are never declared.
	CompleteExposesPort = "exposes_port"
	// maxSubjectName is the subject name length the Wiki keeps (it keys a
	// subject by the first 80 UTF-16 units, lowercased).
	maxSubjectName = 80

	// SubstrateProxmox is the only hypervisor platform a substrate reports.
	SubstrateProxmox = "proxmox"
	// GuestManaged is a virtual machine kombify created and holds custody of;
	// GuestObserved is one the hypervisor reports that kombify did not create.
	GuestManaged  = "managed"
	GuestObserved = "observed"
)

// Document is one owner-scoped projection of the runtime. It is the body of
// GET /api/v1/wiki/sources and the body a report pushes to the Wiki.
type Document struct {
	Schema         string `json:"schema"`
	OwnerSubjectID string `json:"ownerSubjectId"`
	// Area is the Wiki area the sources are written to ("space").
	Area        string   `json:"area"`
	GeneratedAt string   `json:"generatedAt"`
	Sources     []Source `json:"sources"`
	// Skipped names truncated or unavailable portions of the report.
	Skipped []string `json:"skipped,omitempty"`
}

// Source is one stable address the Wiki refresh stores and cites. Exactly one
// of Server and Receipt is set. A server source may carry that server's own
// curated baseline; the Wiki reconciles it only in that server's Space.
type Source struct {
	Address  string               `json:"address"`
	ReadAt   string               `json:"readAt"`
	Server   *ServerState         `json:"server,omitempty"`
	Baseline *wikibaseline.Bundle `json:"baseline,omitempty"`
	Receipt  *Receipt             `json:"receipt,omitempty"`
}

// ServerState is the state of one server and what runs on it.
type ServerState struct {
	Server   Server    `json:"server"`
	Network  *Network  `json:"network,omitempty"`
	Services []Service `json:"services"`
	Backup   *Backup   `json:"backup,omitempty"`
	Security *Security `json:"security,omitempty"`
	Failures []Failure `json:"failures,omitempty"`
	// Kit is the StackKit installed on this server; UseCases are the catalog
	// use cases its managed services serve.
	Kit      *Kit      `json:"kit,omitempty"`
	UseCases []UseCase `json:"useCases,omitempty"`
	// Substrate is set on a hypervisor node (server_node_role substrate):
	// the platform and the virtual machines it hosts.
	Substrate *Substrate `json:"substrate,omitempty"`
	// HostedOn is set on a server that is a kombify-managed virtual machine
	// of a hypervisor in the same report (the part_of relation to its host).
	HostedOn *HostedOn `json:"hostedOn,omitempty"`
}

// Kit names the StackKit installed on a server.
type Kit struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UseCase is one active catalog use case and, when known, its selected tool.
type UseCase struct {
	Slug      string `json:"slug"`
	Selection string `json:"selection,omitempty"`
}

// Substrate is the hypervisor a node runs and the virtual machines it hosts.
// A managed guest repeats its own server's name, kit and use cases, because
// the host's Wiki receives only the host's own source.
type Substrate struct {
	Platform   string           `json:"platform"`
	Node       string           `json:"node,omitempty"`
	Version    string           `json:"version,omitempty"`
	ObservedAt string           `json:"observedAt,omitempty"`
	Guests     []SubstrateGuest `json:"guests"`
}

// SubstrateGuest is one virtual machine of a hypervisor.
type SubstrateGuest struct {
	GuestID    int       `json:"guestId"`
	Name       string    `json:"name"`
	Status     string    `json:"status,omitempty"`
	Management string    `json:"management"`
	ServerID   string    `json:"serverId,omitempty"`
	Kit        *Kit      `json:"kit,omitempty"`
	UseCases   []UseCase `json:"useCases,omitempty"`
}

// HostedOn names the hypervisor node a managed virtual machine runs on.
type HostedOn struct {
	ServerID string `json:"serverId"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	GuestID  int    `json:"guestId"`
}

// Server is one secret-free server projection.
type Server struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	OperatingSystem string   `json:"operatingSystem,omitempty"`
	OSVersion       string   `json:"osVersion,omitempty"`
	Addresses       []string `json:"addresses,omitempty"`
	DiskPercent     *float64 `json:"diskPercent,omitempty"`
	Lifecycle       string   `json:"lifecycle,omitempty"`
}

// Service is one app or service projection. Version is the application
// version when the runtime verified one, else the StackKits release.
type Service struct {
	ID                string   `json:"id"`
	Key               string   `json:"key"`
	Name              string   `json:"name"`
	ServerID          string   `json:"serverId"`
	Version           string   `json:"version,omitempty"`
	ObservedAt        string   `json:"observedAt,omitempty"`
	Hostnames         []string `json:"hostnames,omitempty"`
	Ports             []int    `json:"ports,omitempty"`
	Observed          string   `json:"observedState,omitempty"`
	WorkloadClass     string   `json:"workloadClass,omitempty"`
	ServiceRole       string   `json:"serviceRole,omitempty"`
	ManagementState   string   `json:"managementState,omitempty"`
	ParentServiceName string   `json:"parentServiceName,omitempty"`
	DependsOn         []string `json:"dependsOn,omitempty"`
	// Complete names the lists above that hold their whole set
	// (kombify.homelab-wiki/v1, AI Platform wiki spec.md section 5.2): the
	// Wiki then ends a member the list omits. Build derives it from the
	// observed flags below; an absent entry leaves the set partial and never
	// ends a member.
	Complete []string `json:"complete,omitempty"`

	// PortsObservedComplete says the Guard read every port Ports lists for
	// this service in one whole read and the service has no port it did not
	// read. It is not sent; Build turns it into Complete.
	PortsObservedComplete bool `json:"-"`

	BaselineUseCase   string `json:"-"`
	BaselineSelection string `json:"-"`
	BaselineOrigin    string `json:"-"`
}

// Network is the private network a server is addressed on.
type Network struct {
	Name string `json:"name"`
	CIDR string `json:"cidr"`
}

// Backup is one stack's backup state for a server.
type Backup struct {
	Target       string `json:"target,omitempty"`
	State        string `json:"state,omitempty"`
	LastRunAt    string `json:"lastRunAt,omitempty"`
	LastResult   string `json:"lastResult,omitempty"`
	RestoreDrill string `json:"restoreDrill,omitempty"`
}

type Security struct {
	State      string            `json:"state"`
	ObservedAt string            `json:"observedAt,omitempty"`
	Findings   []SecurityFinding `json:"findings"`
}

type SecurityFinding struct {
	Control    string `json:"control"`
	State      string `json:"state"`
	Severity   string `json:"severity"`
	ObservedAt string `json:"observedAt"`
}

// Failure is one tenant-owned failure occurrence summary. It never leaves the
// owner's own Wiki.
type Failure struct {
	ServerID  string `json:"serverId,omitempty"`
	ServiceID string `json:"serviceId,omitempty"`
	Step      string `json:"step,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Count     int    `json:"count"`
	LastAt    string `json:"lastAt"`
}

// Receipt is one completed change of the runtime: who asked for it, what it
// did and which release it moved. It is the evidence of the version claim.
type Receipt struct {
	ID            string `json:"id"`
	Action        string `json:"action"`
	Actor         string `json:"actor,omitempty"`
	Result        string `json:"result"`
	ServiceID     string `json:"serviceId,omitempty"`
	ServiceKey    string `json:"serviceKey,omitempty"`
	ServiceName   string `json:"serviceName,omitempty"`
	ServerID      string `json:"serverId,omitempty"`
	PriorVersion  string `json:"priorVersion,omitempty"`
	TargetVersion string `json:"targetVersion,omitempty"`
	At            string `json:"at"`
	Summary       string `json:"summary,omitempty"`
}

// Input is the already owner-authorized read a document is built from.
type Input struct {
	OwnerSubjectID string
	GeneratedAt    time.Time
	Servers        []Server
	Services       []Service
	Backups        []BackupState
	Security       map[string]Security
	Receipts       []Receipt
	Failures       []Failure
	// Baselines holds each server's curated baseline by server ID.
	Baselines map[string]*wikibaseline.Bundle
	// Kits and UseCases hold each server's installed kit and active use
	// cases by server ID.
	Kits     map[string]Kit
	UseCases map[string][]UseCase
	// Substrates holds each hypervisor node's platform and guests by server
	// ID. A guest's ServerID links it to the managed server it became.
	Substrates map[string]Substrate
	// ServicesPartial says Services may lack another server's services, so
	// a shared name cannot be ruled out and no service declares Complete.
	ServicesPartial bool
}

// BackupState binds one backup projection to its server.
type BackupState struct {
	ServerID string
	Backup   Backup
}

// Build projects the input into one document, keeping source addresses and
// content stable across reads of unchanged facts.
func Build(input Input) Document {
	now := input.GeneratedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	readAt := now.Format(time.RFC3339)
	document := Document{
		Schema:         Schema,
		OwnerSubjectID: strings.TrimSpace(input.OwnerSubjectID),
		Area:           AreaSpace,
		GeneratedAt:    readAt,
		Sources:        []Source{},
	}
	servers := append([]Server(nil), input.Servers...)
	sort.SliceStable(servers, func(i, j int) bool { return servers[i].ID < servers[j].ID })
	if len(servers) > MaxServers {
		document.Skipped = append(document.Skipped, "servers:"+strconv.Itoa(len(servers)-MaxServers))
		servers = servers[:MaxServers]
	}

	backupByServer := make(map[string]Backup, len(input.Backups))
	for _, entry := range input.Backups {
		backupByServer[strings.TrimSpace(entry.ServerID)] = entry.Backup
	}
	servicesByServer := make(map[string][]Service, len(servers))
	// The Wiki names a service's subject by its lowercased name within the
	// area, and each server is its own source. A name more than one service
	// in this inventory carries is one subject fed by several lists, so no
	// single list is its whole set.
	shared := make(map[string]int, len(input.Services))
	for _, service := range input.Services {
		shared[serviceSubjectName(service)]++
	}
	if input.ServicesPartial || len(input.Servers) > MaxServers {
		shared = nil
	}
	for _, service := range input.Services {
		serverID := strings.TrimSpace(service.ServerID)
		if serverID == "" {
			continue
		}
		service.ServerID = serverID
		servicesByServer[serverID] = append(servicesByServer[serverID], service)
	}
	failuresByServer := make(map[string][]Failure, len(servers))
	for _, failure := range input.Failures {
		if failure.ServerID != "" {
			if _, known := backupByServer[failure.ServerID]; known || serverKnown(servers, failure.ServerID) {
				failuresByServer[failure.ServerID] = append(failuresByServer[failure.ServerID], failure)
			}
			continue
		}
		for _, server := range servers {
			if failure.ServiceID == "" || serviceOfServer(server.ID, failure.ServiceID, servicesByServer[server.ID]) {
				failuresByServer[server.ID] = append(failuresByServer[server.ID], failure)
				break
			}
		}
	}

	names := make(map[string]string, len(servers))
	for _, server := range servers {
		names[server.ID] = normalizeServer(server).Name
	}
	kits := make(map[string]*Kit, len(input.Kits))
	for id, kit := range input.Kits {
		if kit = normalizeKit(kit); kit.ID != "" {
			kits[id] = &kit
		}
	}
	useCases := make(map[string][]UseCase, len(input.UseCases))
	for id, entries := range input.UseCases {
		useCases[id] = normalizeUseCases(entries)
	}
	substrates := make(map[string]*Substrate, len(input.Substrates))
	hostedOn := make(map[string]*HostedOn)
	for _, server := range servers {
		raw, ok := input.Substrates[server.ID]
		if !ok {
			continue
		}
		substrate := normalizeSubstrate(raw, names, kits, useCases)
		substrates[server.ID] = &substrate
		for _, guest := range substrate.Guests {
			if guest.ServerID == "" || guest.ServerID == server.ID {
				continue
			}
			if _, claimed := hostedOn[guest.ServerID]; !claimed {
				hostedOn[guest.ServerID] = &HostedOn{ServerID: server.ID, Name: names[server.ID], Platform: substrate.Platform, GuestID: guest.GuestID}
			}
		}
	}

	for _, server := range servers {
		state := ServerState{
			Server:    normalizeServer(server),
			Network:   networkOf(server),
			Services:  projectServices(servicesByServer[server.ID], server.ID, shared),
			Failures:  trimFailures(failuresByServer[server.ID]),
			Kit:       kits[server.ID],
			UseCases:  useCases[server.ID],
			Substrate: substrates[server.ID],
			HostedOn:  hostedOn[server.ID],
		}
		if backup, ok := backupByServer[server.ID]; ok {
			copied := backup
			state.Backup = &copied
		}
		if security, ok := input.Security[server.ID]; ok {
			state.Security = &security
		}
		source := Source{
			Address: AddressPrefix + "state/servers/" + escape(server.ID),
			ReadAt:  readAt,
			Server:  &state,
		}
		if baseline := input.Baselines[server.ID]; baseline != nil {
			bundle := *baseline
			bundle.Packs = slices.Clone(bundle.Packs)
			bundle.Pages = slices.Clone(bundle.Pages)
			source.Baseline = &bundle
		}
		document.Sources = append(document.Sources, source)
	}

	receipts := append([]Receipt(nil), input.Receipts...)
	sort.SliceStable(receipts, func(i, j int) bool {
		if receipts[i].At != receipts[j].At {
			return receipts[i].At > receipts[j].At
		}
		return receipts[i].ID > receipts[j].ID
	})
	if len(receipts) > MaxReceipts {
		document.Skipped = append(document.Skipped, "receipts:"+strconv.Itoa(len(receipts)-MaxReceipts))
		receipts = receipts[:MaxReceipts]
	}
	for index := range receipts {
		receipt := normalizeReceipt(receipts[index])
		if receipt.ID == "" {
			continue
		}
		document.Sources = append(document.Sources, Source{
			Address: AddressPrefix + "receipts/" + escape(receipt.ID),
			ReadAt:  readAt,
			Receipt: &receipt,
		})
	}
	return document
}

func normalizeKit(kit Kit) Kit {
	kit.ID = strings.TrimSpace(kit.ID)
	kit.Name = strings.TrimSpace(kit.Name)
	if kit.Name == "" {
		kit.Name = kit.ID
	}
	return kit
}

func normalizeUseCases(entries []UseCase) []UseCase {
	out := make([]UseCase, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		entry.Slug, entry.Selection = strings.TrimSpace(entry.Slug), strings.TrimSpace(entry.Selection)
		if entry.Slug == "" || seen[entry.Slug] {
			continue
		}
		seen[entry.Slug] = true
		out = append(out, entry)
	}
	slices.SortFunc(out, func(left, right UseCase) int { return cmp.Compare(left.Slug, right.Slug) })
	if len(out) == 0 {
		return nil
	}
	return out[:min(len(out), MaxUseCases)]
}

// normalizeSubstrate keeps one entry per guest ID, sorted, and copies a
// managed guest's server name, kit and use cases from the same report. A
// guest whose server is not in this report stays observed: the host's Wiki
// never names a server the report does not carry.
func normalizeSubstrate(substrate Substrate, names map[string]string, kits map[string]*Kit, useCases map[string][]UseCase) Substrate {
	out := Substrate{Platform: SubstrateProxmox, Node: strings.TrimSpace(substrate.Node),
		Version: strings.TrimSpace(substrate.Version), ObservedAt: strings.TrimSpace(substrate.ObservedAt), Guests: []SubstrateGuest{}}
	byID := map[int]SubstrateGuest{}
	for _, guest := range substrate.Guests {
		if guest.GuestID < 100 || guest.GuestID > 999999999 {
			continue
		}
		guest.Name, guest.Status, guest.ServerID = strings.TrimSpace(guest.Name), strings.TrimSpace(guest.Status), strings.TrimSpace(guest.ServerID)
		guest.Management, guest.Kit, guest.UseCases = GuestObserved, nil, nil
		if guest.ServerID != "" {
			// A custody record only marks a guest managed. One whose server is
			// not in this report names no guest the Guard is known to run.
			name, known := names[guest.ServerID]
			if !known {
				continue
			}
			guest.Management, guest.Name = GuestManaged, name
			guest.Kit, guest.UseCases = kits[guest.ServerID], useCases[guest.ServerID]
		}
		if guest.Name == "" {
			guest.Name = "VM " + strconv.Itoa(guest.GuestID)
		}
		prior, exists := byID[guest.GuestID]
		if exists && (prior.Management == GuestManaged || guest.Management != GuestManaged) {
			if prior.Status == "" {
				prior.Status = guest.Status
				byID[guest.GuestID] = prior
			}
			continue
		}
		if exists && guest.Status == "" {
			guest.Status = prior.Status
		}
		byID[guest.GuestID] = guest
	}
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		out.Guests = append(out.Guests, byID[id])
	}
	out.Guests = out.Guests[:min(len(out.Guests), MaxSubstrateGuests)]
	return out
}

func normalizeServer(server Server) Server {
	server.ID = strings.TrimSpace(server.ID)
	server.Name = strings.TrimSpace(server.Name)
	server.OperatingSystem = strings.TrimSpace(server.OperatingSystem)
	server.OSVersion = strings.TrimSpace(server.OSVersion)
	server.Lifecycle = strings.TrimSpace(server.Lifecycle)
	if server.Name == "" {
		server.Name = server.ID
	}
	addresses := make([]string, 0, MaxAddresses)
	seen := map[string]struct{}{}
	for _, address := range server.Addresses {
		address = strings.TrimSpace(address)
		if address == "" {
			continue
		}
		if _, duplicate := seen[address]; duplicate {
			continue
		}
		if len(addresses) >= MaxAddresses {
			break
		}
		seen[address] = struct{}{}
		addresses = append(addresses, address)
	}
	server.Addresses = addresses
	return server
}

// networkOf names the private network a server is addressed on: the /24 of
// its first private address. A server without one reports no network.
func networkOf(server Server) *Network {
	for _, address := range server.Addresses {
		cidr, ok := privateNetwork(address)
		if !ok {
			continue
		}
		return &Network{Name: "Private network " + cidr, CIDR: cidr}
	}
	return nil
}

// privateNetwork maps a private IPv4 address to its /24. Public addresses
// name no LAN, so a document never publishes a public prefix as a network.
func privateNetwork(address string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(address), ".")
	if len(parts) != 4 {
		return "", false
	}
	octets := make([]int, 4)
	for index, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 || value > 255 {
			return "", false
		}
		octets[index] = value
	}
	private := octets[0] == 10 ||
		(octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31) ||
		(octets[0] == 192 && octets[1] == 168)
	if !private {
		return "", false
	}
	return strconv.Itoa(octets[0]) + "." + strconv.Itoa(octets[1]) + "." + strconv.Itoa(octets[2]) + ".0/24", true
}

// serviceSubjectName is the name the Wiki keys a service's subject by, as
// projectServices derives it. It is exact only for a short ASCII name; any
// other name never declares a complete set (subjectNameExact).
func serviceSubjectName(service Service) string {
	return subjectKey(firstNonEmpty(strings.TrimSpace(service.Name), strings.TrimSpace(service.Key), strings.TrimSpace(service.ID)))
}

// subjectKey is the Wiki's subject key of a name: its first 80 UTF-16 units,
// lowercased, so two names that differ only past them are one subject.
func subjectKey(name string) string {
	// JavaScript's trim also strips U+FEFF, which strings.TrimSpace keeps.
	units := utf16.Encode([]rune(strings.TrimFunc(name, func(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' })))
	if len(units) > maxSubjectName {
		units = units[:maxSubjectName]
	}
	return strings.ToLower(string(utf16.Decode(units)))
}

// subjectNameExact reports whether the Wiki keys this name exactly as
// serviceSubjectName does: no truncation and no Unicode case folding that
// could differ between runtimes.
func subjectNameExact(name string) bool {
	return len(name) <= maxSubjectName && !strings.ContainsFunc(name, func(r rune) bool { return r > 0x7e || r < 0x20 })
}

func projectServices(services []Service, serverID string, shared map[string]int) []Service {
	out := make([]Service, 0, len(services))
	for _, service := range services {
		service.ID = strings.TrimSpace(service.ID)
		service.Key = strings.TrimSpace(service.Key)
		service.Name = strings.TrimSpace(service.Name)
		service.Version = strings.TrimSpace(service.Version)
		service.Observed = strings.TrimSpace(service.Observed)
		service.ServerID = serverID
		if service.Name == "" {
			service.Name = firstNonEmpty(service.Key, service.ID)
		}
		if service.Name == "" {
			continue
		}
		out = append(out, service)
	}
	slices.SortStableFunc(out, func(left, right Service) int {
		return cmp.Or(cmp.Compare(workloadPriority(left.WorkloadClass), workloadPriority(right.WorkloadClass)),
			cmp.Compare(left.Name, right.Name), cmp.Compare(left.ID, right.ID))
	})
	out = out[:min(len(out), MaxServicesPerServer)]
	for index := range out {
		service := &out[index]
		service.DependsOn = projectServiceDependencies(service.Name, service.DependsOn)
		portsWhole := len(service.Ports) <= MaxPorts
		service.Ports = service.Ports[:min(len(service.Ports), MaxPorts)]
		service.Complete = nil
		if shared == nil || shared[subjectKey(service.Name)] != 1 || !subjectNameExact(service.Name) {
			continue
		}
		if service.PortsObservedComplete && portsWhole && slices.IsSorted(service.Ports) &&
			!slices.ContainsFunc(service.Ports, func(port int) bool { return port < 1 || port > 65535 }) &&
			len(slices.Compact(slices.Clone(service.Ports))) == len(service.Ports) {
			service.Complete = []string{CompleteExposesPort}
		}
	}
	return out
}

// LinkShape derives the hostnames and ports of one service access link. It is
// exported for the route that projects a sanitized URL into the document.
func LinkShape(rawURL string) (hostname string, port int) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return "", 0
	}
	hostname = strings.ToLower(parsed.Hostname())
	if value := parsed.Port(); value != "" {
		port, _ = strconv.Atoi(value)
	} else if parsed.Scheme == "https" {
		port = 443
	} else if parsed.Scheme == "http" {
		port = 80
	}
	return hostname, port
}

func trimFailures(failures []Failure) []Failure {
	if len(failures) == 0 {
		return nil
	}
	sorted := append([]Failure(nil), failures...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].LastAt > sorted[j].LastAt })
	if len(sorted) > MaxFailures {
		sorted = sorted[:MaxFailures]
	}
	return sorted
}

func serviceOfServer(serverID, serviceID string, services []Service) bool {
	for _, service := range services {
		if service.ID == serviceID && service.ServerID == serverID {
			return true
		}
	}
	return false
}

func serverKnown(servers []Server, serverID string) bool {
	for _, server := range servers {
		if server.ID == serverID {
			return true
		}
	}
	return false
}

func normalizeReceipt(receipt Receipt) Receipt {
	receipt.ID = strings.TrimSpace(receipt.ID)
	receipt.Action = strings.TrimSpace(receipt.Action)
	receipt.Actor = strings.TrimSpace(receipt.Actor)
	receipt.Result = strings.TrimSpace(receipt.Result)
	receipt.ServiceID = strings.TrimSpace(receipt.ServiceID)
	receipt.ServiceKey = strings.TrimSpace(receipt.ServiceKey)
	receipt.ServiceName = strings.TrimSpace(receipt.ServiceName)
	receipt.ServerID = strings.TrimSpace(receipt.ServerID)
	receipt.PriorVersion = strings.TrimSpace(receipt.PriorVersion)
	receipt.TargetVersion = strings.TrimSpace(receipt.TargetVersion)
	receipt.At = strings.TrimSpace(receipt.At)
	receipt.Summary = strings.TrimSpace(receipt.Summary)
	return receipt
}

// Escape keeps a source address one path segment.
func Escape(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	return url.PathEscape(value)
}

func escape(value string) string { return Escape(value) }

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
