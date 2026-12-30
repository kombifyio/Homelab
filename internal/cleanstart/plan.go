package cleanstart

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// payloadRoot is where the memory system finds what the host stage handed over.
const payloadRoot = "kombify-clean-start"

// plan is what the running system hands to the system in memory. It carries the
// pairing capability and password hashes, so it exists only in root-only files
// and in memory.
type plan struct {
	Manifest json.RawMessage `json:"manifest"`
	Release  string          `json:"release"`
	Disk     diskIdentity    `json:"disk"`
	Network  network         `json:"network"`
	Hostname string          `json:"hostname"`
	Timezone string          `json:"timezone,omitempty"`
	// ClockOffset is how far the hardware clock is behind the system clock, in
	// seconds. The enrollment proof allows one minute.
	ClockOffset int64     `json:"clockOffset,omitempty"`
	Accounts    []account `json:"accounts"`
	Server      string    `json:"server"`
	Token       string    `json:"token"`
	LANPin      string    `json:"lanPin,omitempty"`
}

// diskIdentity recognises the confirmed disk again: device names can change
// between two kernels, the partition table cannot.
type diskIdentity struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	TableSHA256 string `json:"tableSha256"`
	// Serials holds every serial number the kernel shows, by its sysfs file. A
	// newer kernel can show more of them, so one common equal value decides.
	Serials map[string]string `json:"serials,omitempty"`
}

// is reports whether a disk of the memory system is the confirmed one.
func (d *diskIdentity) is(other *diskIdentity) bool {
	if d.Size != other.Size || d.TableSHA256 != other.TableSHA256 {
		return false
	}
	for file, serial := range d.Serials {
		if other.Serials[file] == serial {
			return true
		}
	}
	return len(d.Serials) == 0
}

type address struct {
	CIDR    string `json:"cidr"`
	Dynamic bool   `json:"dynamic"`
}

type network struct {
	MAC       string    `json:"mac"`
	Addresses []address `json:"addresses"`
	Gateway   string    `json:"gateway"`
	MTU       int       `json:"mtu,omitempty"`
	DNS       []string  `json:"dns"`
}

type account struct {
	Name         string   `json:"name"`
	PasswordHash string   `json:"passwordHash,omitempty"`
	Keys         []string `json:"keys"`
	// FreeSudo means that sudo asked this account for no password.
	FreeSudo bool `json:"freeSudo,omitempty"`
}

const (
	cloudConfig = "/etc/cloud/cloud.cfg.d/99-kombify-clean-start.cfg"
	// addressRequest extends the network file netplan writes for "uplink".
	addressRequest = "/etc/systemd/network/10-netplan-uplink.network.d/clean-start.conf"
)

// seed renders the cloud-init files of the new system. JSON is valid YAML.
func (p *plan) seed() (map[string]string, error) {
	users := []any{}
	root := false
	for _, a := range p.Accounts {
		user := map[string]any{"name": a.Name, "lock_passwd": a.PasswordHash == ""}
		if len(a.Keys) > 0 {
			user["ssh_authorized_keys"] = a.Keys
		}
		if a.PasswordHash != "" {
			user["hashed_passwd"] = a.PasswordHash
		}
		if a.Name == "root" {
			root = true
		} else {
			user["shell"] = "/bin/bash"
			user["groups"] = []string{"adm", "sudo"}
			if a.PasswordHash == "" || a.FreeSudo {
				user["sudo"] = "ALL=(ALL) NOPASSWD:ALL"
			}
		}
		users = append(users, user)
	}
	config := map[string]any{
		"hostname": p.Hostname, "preserve_hostname": false, "manage_etc_hosts": true,
		"users": users, "disable_root": !root, "ssh_pwauth": false,
		// The enrollment is already in place; this hands the bound Guard its
		// runtime layout, as the connect command does.
		"runcmd": [][]string{{"/usr/local/bin/homelab", "guard", "layout", "apply", "--activate"}},
	}
	if p.Timezone != "" {
		config["timezone"] = p.Timezone
	}
	userData, err := json.MarshalIndent(config, "", " ")
	if err != nil {
		return nil, err
	}
	ethernet := map[string]any{"match": map[string]string{"macaddress": p.Network.MAC}}
	static, requested := []string{}, ""
	for _, a := range p.Network.Addresses {
		if a.Dynamic {
			// The new system has a new machine id, so the router may take it for a
			// new machine. It also asks for the address it had; the router decides.
			if requested == "" { // the first one is the primary address
				requested, _, _ = strings.Cut(a.CIDR, "/")
			}
			ethernet["dhcp4"], ethernet["dhcp-identifier"] = true, "mac"
		} else {
			static = append(static, a.CIDR)
		}
	}
	if len(static) > 0 {
		ethernet["addresses"] = static
	}
	if ethernet["dhcp4"] == nil {
		ethernet["routes"] = []any{map[string]any{"to": "default", "via": p.Network.Gateway, "on-link": true}}
		ethernet["nameservers"] = map[string]any{"addresses": p.Network.DNS}
	}
	if p.Network.MTU != 0 && p.Network.MTU != 1500 {
		ethernet["mtu"] = p.Network.MTU
	}
	networkData, err := json.MarshalIndent(map[string]any{"version": 2, "ethernets": map[string]any{"uplink": ethernet}}, "", " ")
	if err != nil {
		return nil, err
	}
	metaData, err := json.Marshal(map[string]string{
		"instance-id": "kombify-clean-start-" + p.Disk.TableSHA256[:16], "local-hostname": p.Hostname,
	})
	if err != nil {
		return nil, err
	}
	const seedDir = "/var/lib/cloud/seed/nocloud/"
	files := map[string]string{
		seedDir + "user-data":      "#cloud-config\n" + string(userData) + "\n",
		seedDir + "meta-data":      string(metaData) + "\n",
		seedDir + "network-config": string(networkData) + "\n",
		// A virtual machine can also have a metadata service or a configuration
		// drive of its old system; only this configuration counts.
		cloudConfig: "datasource_list: [NoCloud, None]\ndatasource: {NoCloud: {fs_label: null}}\n",
	}
	if requested != "" {
		files[addressRequest] = "[DHCPv4]\nRequestAddress=" + requested + "\n"
	}
	return files, nil
}

// writeArchive writes an uncompressed cpio archive (newc) with root-only
// entries. The kernel unpacks it before the published initrd that follows it.
func writeArchive(w io.Writer, files map[string][]byte) error {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	inode := 0
	entry := func(name string, mode int, data []byte) error {
		inode++
		header := fmt.Sprintf("070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
			inode, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0)
		body := bytes.NewBufferString(header + name + "\x00")
		body.Write(make([]byte, -body.Len()&3))
		if _, err := w.Write(body.Bytes()); err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		_, err := w.Write(make([]byte, -len(data)&3))
		return err
	}
	if err := entry(payloadRoot, 0o040700, nil); err != nil {
		return err
	}
	for _, name := range names {
		mode := 0o100600
		if strings.HasSuffix(name, "/homelab") {
			mode = 0o100700
		}
		if err := entry(name, mode, files[name]); err != nil {
			return err
		}
	}
	return entry("TRAILER!!!", 0, nil)
}
