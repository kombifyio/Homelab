package substrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ObservedGuestGrant is a separately approved and durably retained source
// power grant. It never grants deletion, configuration or device transfer.
type ObservedGuestGrant struct {
	ID           int       `json:"id"`
	Name         string    `json:"name"`
	ConfigDigest string    `json:"config_digest"`
	ExpiresAt    time.Time `json:"expires_at"`
	AllowStart   bool      `json:"allow_start"`
	AllowStop    bool      `json:"allow_stop"`
}

func GuestConfigDigest(guest Guest) string {
	payload, _ := json.Marshal(guest.Config)
	digest := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// StartsAtBoot says whether the node starts this guest together with itself.
func StartsAtBoot(guest Guest) bool {
	switch v := guest.Config["onboot"].(type) {
	case nil:
		return false
	case float64:
		return v != 0
	case string:
		return v != "0" && v != ""
	default:
		return true
	}
}

func (c *Client) SubmitObservedLifecycle(ctx context.Context, grant ObservedGuestGrant, action string) (Submission, error) {
	if !grant.ExpiresAt.After(time.Now()) || (action != "start" && action != "stop" && action != "shutdown") || (action == "start" && !grant.AllowStart) || (action != "start" && !grant.AllowStop) {
		return Submission{}, ErrOwnership
	}
	guest, err := c.Guest(ctx, grant.ID)
	if err != nil {
		return Submission{}, err
	}
	if guest.Name != grant.Name || GuestConfigDigest(guest) != grant.ConfigDigest {
		return Submission{}, ErrOwnership
	}
	if guest.Lock != "" {
		return Submission{}, fmt.Errorf("%w: %w: guest is locked", ErrTransient, ErrOwnership)
	}
	if (action == "start" && guest.Status == "running") || (action != "start" && guest.Status == "stopped") {
		return Submission{Recovered: true, GuestID: guest.ID}, nil
	}
	return c.submit(ctx, http.MethodPost, c.vmPath(guest.ID)+"/status/"+action, url.Values{})
}

// SetNetworkIsolation changes only the existing production NIC link state,
// while the exact owned VM is stopped. It does not prove management isolation.
func (c *Client) SetNetworkIsolation(ctx context.Context, identity GuestIdentity, isolated bool) error {
	guest, err := c.ownedGuest(ctx, identity)
	if err != nil {
		return err
	}
	if guest.Lock != "" {
		return fmt.Errorf("%w: %w: guest is locked", ErrTransient, ErrConflict)
	}
	if guest.Status != "stopped" {
		return ErrConflict
	}
	network, ok := guest.Config["net0"].(string)
	if !ok || network == "" {
		return ErrCapability
	}
	parts := strings.Split(network, ",")
	filtered := make([]string, 0, len(parts)+1)
	for _, part := range parts {
		if !strings.HasPrefix(part, "link_down=") {
			filtered = append(filtered, part)
		}
	}
	if isolated {
		filtered = append(filtered, "link_down=1")
	}
	return c.request(ctx, http.MethodPut, c.vmPath(identity.ID)+"/config", url.Values{"net0": {strings.Join(filtered, ",")}, "digest": {stringConfig(guest.Config, "digest")}}, nil)
}

type ManagementIsolation struct {
	Bridge    string `json:"bridge"`
	ManagerIP string `json:"manager_ip"`
	Port      string `json:"port"`
}

// ConfigureManagementIsolation configures only this stopped owned guest. It
// uses an existing bridge; host/datacenter enforcement must already be enabled
// so configuring a new VM cannot alter other tenants' firewall behavior.
func (c *Client) ConfigureManagementIsolation(ctx context.Context, identity GuestIdentity, management ManagementIsolation) error {
	if !identifier.MatchString(management.Bridge) || net.ParseIP(management.ManagerIP) == nil || (management.Port != "8123" && management.Port != "80" && management.Port != "443") {
		return ErrCapability
	}
	guest, err := c.ownedGuest(ctx, identity)
	if err != nil {
		return err
	}
	if guest.Lock != "" {
		return fmt.Errorf("%w: %w: guest is locked", ErrTransient, ErrConflict)
	}
	if guest.Status != "stopped" {
		return ErrConflict
	}
	inventory, err := c.Inventory(ctx)
	if err != nil {
		return err
	}
	bridge := false
	for _, network := range inventory.Networks {
		if network.Name == management.Bridge && network.Type == "bridge" && network.Active == 1 {
			bridge = true
		}
	}
	if !bridge {
		return ErrCapability
	}
	for _, path := range []string{"/cluster/firewall/options", c.nodePath() + "/firewall/options"} {
		var options map[string]any
		if err := c.request(ctx, http.MethodGet, path, nil, &options); err != nil {
			return err
		}
		if options["enable"] != float64(1) {
			return errors.New("substrate: existing host firewall enforcement required")
		}
	}
	if existing := stringConfig(guest.Config, "net1"); existing != "" && (!optionEquals(existing, "bridge", management.Bridge) || !optionEquals(existing, "firewall", "1")) {
		return ErrConflict
	}
	if err := c.SetNetworkIsolation(ctx, identity, true); err != nil {
		return err
	}
	if stringConfig(guest.Config, "net1") == "" {
		if err := c.request(ctx, http.MethodPut, c.vmPath(identity.ID)+"/config", url.Values{"net1": {"virtio,bridge=" + management.Bridge + ",firewall=1"}}, nil); err != nil {
			return err
		}
	}
	if err := c.request(ctx, http.MethodPut, c.vmPath(identity.ID)+"/firewall/options", url.Values{"enable": {"1"}, "policy_in": {"DROP"}, "policy_out": {"DROP"}, "dhcp": {"1"}, "ndp": {"0"}, "radv": {"0"}}, nil); err != nil {
		return err
	}
	var rules []map[string]any
	if err := c.request(ctx, http.MethodGet, c.vmPath(identity.ID)+"/firewall/rules", nil, &rules); err != nil {
		return err
	}
	for _, rule := range rules {
		if rule["action"] == "ACCEPT" && rule["type"] == "in" && rule["source"] == management.ManagerIP && rule["dport"] == management.Port {
			return nil
		}
	}
	if len(rules) != 0 {
		return errors.New("substrate: existing guest firewall rules require explicit reconciliation")
	}
	return c.request(ctx, http.MethodPost, c.vmPath(identity.ID)+"/firewall/rules", url.Values{"type": {"in"}, "action": {"ACCEPT"}, "enable": {"1"}, "iface": {"net1"}, "source": {management.ManagerIP}, "proto": {"tcp"}, "dport": {management.Port}, "comment": {"kombify management ingress"}}, nil)
}

const productionRuleComment = "kombify approved production "

type ProductionNetworkPolicy struct {
	AllowedDestinations []string `json:"allowed_destinations"`
}

var networkKey = regexp.MustCompile(`^net[0-9]+$`)

// ProductionRules lists the positions of the rules ActivateProductionNetwork
// made for this guest, and says which of them still apply. They stay as proof
// that the guest was opened to the production network once.
func (c *Client) ProductionRules(ctx context.Context, identity GuestIdentity) (made int, active []string, err error) {
	if _, err = c.ownedGuest(ctx, identity); err != nil {
		return 0, nil, err
	}
	var rules []map[string]any
	if err = c.request(ctx, http.MethodGet, c.vmPath(identity.ID)+"/firewall/rules", nil, &rules); err != nil {
		return 0, nil, err
	}
	for _, rule := range rules {
		comment, _ := rule["comment"].(string)
		if !strings.HasPrefix(comment, productionRuleComment) || rule["type"] != "out" || rule["iface"] != "net0" {
			continue
		}
		made++
		if rule["enable"] == float64(0) {
			continue
		}
		position, ok := rule["pos"].(float64)
		if !ok || position < 0 {
			return 0, nil, ErrCapability
		}
		active = append(active, strconv.Itoa(int(position)))
	}
	return made, active, nil
}

// DeactivateProductionNetwork disconnects the stopped guest from the production
// network and switches off the rules that opened it.
func (c *Client) DeactivateProductionNetwork(ctx context.Context, identity GuestIdentity) error {
	if err := c.SetNetworkIsolation(ctx, identity, true); err != nil {
		return err
	}
	_, active, err := c.ProductionRules(ctx, identity)
	if err != nil {
		return err
	}
	// Switching a rule off keeps every position.
	for _, position := range active {
		if err = c.request(ctx, http.MethodPut, c.vmPath(identity.ID)+"/firewall/rules/"+position, url.Values{"enable": {"0"}}, nil); err != nil {
			return err
		}
	}
	if _, active, err = c.ProductionRules(ctx, identity); err != nil {
		return err
	}
	if len(active) != 0 {
		return ErrConflict
	}
	return nil
}

// ActivateProductionNetwork keeps firewall enforcement and permits only the
// destinations explicitly retained in the approved production policy. The
// production adapter is connected only while everything that limits it was just
// observed, and disconnected again when that does not hold afterwards.
func (c *Client) ActivateProductionNetwork(ctx context.Context, spec GuestSpec, management ManagementIsolation, policy ProductionNetworkPolicy) error {
	guest, err := c.ownedGuest(ctx, spec.GuestIdentity)
	if err != nil {
		return err
	}
	if guest.Lock != "" {
		return fmt.Errorf("%w: %w: guest is locked", ErrTransient, ErrConflict)
	}
	if guest.Status != "stopped" {
		return ErrConflict
	}
	if err := policy.validate(); err != nil {
		return err
	}
	// An earlier attempt may have connected it without an answer.
	if err := c.SetNetworkIsolation(ctx, spec.GuestIdentity, true); err != nil {
		return err
	}
	for index, destination := range policy.AllowedDestinations {
		var rules []map[string]any
		if err := c.request(ctx, http.MethodGet, c.vmPath(spec.ID)+"/firewall/rules", nil, &rules); err != nil {
			return err
		}
		found := false
		for _, rule := range rules {
			if rule["enable"] == float64(1) && productionRule(rule) == destination {
				found = true
			}
		}
		if !found {
			if err := c.request(ctx, http.MethodPost, c.vmPath(spec.ID)+"/firewall/rules", url.Values{"type": {"out"}, "action": {"ACCEPT"}, "enable": {"1"}, "iface": {"net0"}, "dest": {destination}, "comment": {productionRuleComment + strconv.Itoa(index)}}, nil); err != nil {
				return err
			}
		}
	}
	if err := c.VerifyProductionNetwork(ctx, spec, management, policy, false); err != nil {
		return err
	}
	err = c.SetNetworkIsolation(ctx, spec.GuestIdentity, false)
	if err == nil {
		err = c.VerifyProductionNetwork(ctx, spec, management, policy, true)
	}
	if err != nil {
		return errors.Join(err, c.SetNetworkIsolation(ctx, spec.GuestIdentity, true))
	}
	return nil
}

func (p ProductionNetworkPolicy) validate() error {
	if len(p.AllowedDestinations) == 0 || len(p.AllowedDestinations) > 16 {
		return ErrConflict
	}
	for _, destination := range p.AllowedDestinations {
		_, network, err := net.ParseCIDR(destination)
		if err != nil || network.String() != destination {
			return ErrCapability
		}
	}
	return nil
}

// productionRule names the destination of a rule that allows exactly one
// destination on the production adapter and nothing else.
func productionRule(rule map[string]any) string {
	destination, _ := rule["dest"].(string)
	if rule["type"] != "out" || rule["action"] != "ACCEPT" || rule["iface"] != "net0" {
		return ""
	}
	for _, key := range []string{"macro", "source", "proto", "sport", "dport", "icmp-type"} {
		if rule[key] != nil && rule[key] != "" {
			return ""
		}
	}
	return destination
}

// VerifyManagementIsolation checks the actual existing Proxmox firewall and
// NIC configuration. The requested management path is never provisioned or
// assumed from a caller boolean. Complex inherited rules are refused until a
// dedicated verified policy supports them.
func (c *Client) VerifyManagementIsolation(ctx context.Context, identity GuestIdentity, management ManagementIsolation) (string, error) {
	return c.verifyNetwork(ctx, identity, management, nil)
}

// VerifyProductionNetwork proves that nothing but the approved destinations can
// be reached over the filtered production adapter. While it is disconnected the
// approved rules may still be missing.
func (c *Client) VerifyProductionNetwork(ctx context.Context, spec GuestSpec, management ManagementIsolation, policy ProductionNetworkPolicy, connected bool) error {
	if err := policy.validate(); err != nil {
		return err
	}
	_, err := c.verifyNetwork(ctx, spec.GuestIdentity, management, &productionNetwork{bridge: spec.Bridge, allowed: policy.AllowedDestinations, connected: connected})
	return err
}

// ManagementAdapter is the hardware address of the management adapter this owned
// guest runs with. Proxmox made it up for this guest alone, so whoever has it is
// this guest, whatever address leads there.
func (c *Client) ManagementAdapter(ctx context.Context, identity GuestIdentity) (string, error) {
	if _, err := c.ownedGuest(ctx, identity); err != nil {
		return "", err
	}
	running, err := c.runningConfig(ctx, identity.ID)
	if err != nil {
		return "", err
	}
	if address := adapterAddress(running, "net1"); address != "" {
		return address, nil
	}
	return "", errors.New("substrate: management adapter without a hardware address")
}

// Adapters are the hardware addresses of the network adapters a guest has now.
func (c *Client) Adapters(ctx context.Context, id int) ([]string, error) {
	running, err := c.runningConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	var addresses []string
	for key := range running {
		if address := adapterAddress(running, key); networkKey.MatchString(key) && address != "" {
			addresses = append(addresses, address)
		}
	}
	return addresses, nil
}

func adapterAddress(config map[string]any, key string) string {
	for _, option := range strings.Split(stringConfig(config, key), ",") {
		_, value, _ := strings.Cut(option, "=")
		if address, err := net.ParseMAC(value); err == nil && len(address) == 6 {
			return address.String()
		}
	}
	return ""
}

type productionNetwork struct {
	bridge    string
	allowed   []string
	connected bool
}

// verifyNetwork observes both adapters and every rule. Without production the
// guest is isolated: its production adapter is disconnected and nothing goes out.
func (c *Client) verifyNetwork(ctx context.Context, identity GuestIdentity, management ManagementIsolation, production *productionNetwork) (string, error) {
	if !identifier.MatchString(management.Bridge) || net.ParseIP(management.ManagerIP) == nil || (management.Port != "8123" && management.Port != "80" && management.Port != "443") {
		return "", ErrCapability
	}
	guest, err := c.ownedGuest(ctx, identity)
	if err != nil {
		return "", err
	}
	running, err := c.runningConfig(ctx, identity.ID)
	if err != nil {
		return "", err
	}
	for _, config := range []map[string]any{guest.Config, running} {
		net0 := stringConfig(config, "net0")
		net1 := stringConfig(config, "net1")
		if net0 == "" || optionEquals(net0, "link_down", "1") == (production != nil && production.connected) || !optionEquals(net1, "bridge", management.Bridge) || !optionEquals(net1, "firewall", "1") || optionEquals(net1, "link_down", "1") {
			return "", errors.New("substrate: production NIC in its expected state and filtered management NIC required")
		}
		if production != nil && (!optionEquals(net0, "firewall", "1") || !optionEquals(net0, "bridge", production.bridge)) {
			return "", errors.New("substrate: production NIC is not filtered or on another network than reserved")
		}
		for key := range config {
			if networkKey.MatchString(key) && key != "net0" && key != "net1" {
				return "", errors.New("substrate: guest has a further network adapter")
			}
		}
	}
	observed := map[string]any{"guest": guest.Config, "running": running}
	for _, path := range []string{"/cluster/firewall/options", c.nodePath() + "/firewall/options", c.vmPath(identity.ID) + "/firewall/options"} {
		var options map[string]any
		if err := c.request(ctx, http.MethodGet, path, nil, &options); err != nil {
			return "", err
		}
		if options["enable"] != float64(1) {
			return "", errors.New("substrate: firewall enforcement is not enabled at every level")
		}
		if strings.HasPrefix(path, c.vmPath(identity.ID)+"/") && (options["policy_in"] != "DROP" || options["policy_out"] != "DROP") {
			return "", errors.New("substrate: default deny in both directions required")
		}
		observed[path] = options
	}
	allowed := false
	reachable := map[string]bool{}
	for _, path := range []string{"/cluster/firewall/rules", c.nodePath() + "/firewall/rules", c.vmPath(identity.ID) + "/firewall/rules"} {
		var rules []map[string]any
		if err := c.request(ctx, http.MethodGet, path, nil, &rules); err != nil {
			return "", err
		}
		for _, rule := range rules {
			if rule["enable"] == float64(0) {
				continue
			}
			if rule["action"] == "DROP" || rule["action"] == "REJECT" {
				continue
			}
			own := path == c.vmPath(identity.ID)+"/firewall/rules"
			if destination := productionRule(rule); own && production != nil && slices.Contains(production.allowed, destination) {
				reachable[destination] = true
				continue
			}
			// Without an adapter of its own the rule would also open production.
			everywhere := rule["iface"] == nil && production == nil
			if !own || rule["type"] != "in" || rule["action"] != "ACCEPT" || rule["source"] != management.ManagerIP || rule["proto"] != "tcp" || rule["dport"] != management.Port || (rule["macro"] != nil && rule["macro"] != "") || (!everywhere && rule["iface"] != "net1") {
				return "", errors.New("substrate: firewall contains an unverified traffic allowance")
			}
			allowed = true
		}
		observed[path] = rules
	}
	if !allowed {
		return "", errors.New("substrate: no exact management ingress rule")
	}
	if production != nil && production.connected {
		for _, destination := range production.allowed {
			if !reachable[destination] {
				return "", errors.New("substrate: an approved production destination has no rule")
			}
		}
	}
	payload, _ := json.Marshal(observed)
	hash := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(hash[:]), nil
}

func stringConfig(config map[string]any, key string) string {
	value, _ := config[key].(string)
	return value
}
func optionEquals(value, key, want string) bool {
	for _, option := range strings.Split(value, ",") {
		if option == key+"="+want {
			return true
		}
	}
	return false
}
