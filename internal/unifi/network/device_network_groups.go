package network

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// A gateway's ethernet_overrides array says which network group (LAN, WAN,
// WAN2, …) each interface serves. The controller replaces the array wholesale,
// so every write starts from the live one, and losing the entry that holds the
// primary WAN would cut the site's internet.
const (
	networkGroupLAN = "LAN"
	networkGroupWAN = "WAN"
)

// IsWANGroup reports whether a network group is an uplink (WAN, WAN2, …). An
// uplink group belongs to one port; LAN is shared.
func IsWANGroup(group string) bool { return strings.HasPrefix(group, networkGroupWAN) }

// PortNetworkGroups returns the network group each gateway port serves, by port
// number. Ports without an ethernet_overrides entry are absent.
func (s DevicesService) PortNetworkGroups(ctx context.Context, id string) (map[int]string, error) {
	raw, err := s.rawDevice(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := decodeEthernetPorts(raw)
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	for idx, ifname := range p.ifnames {
		if i := p.find(ifname); i >= 0 {
			out[idx] = p.entries[i].group
		}
	}
	return out, nil
}

// CheckPortNetworkGroups runs the checks UpdateConfig makes before its PUT,
// without writing. kept is as in UpdateConfig.
func (s DevicesService) CheckPortNetworkGroups(ctx context.Context, id string, desired map[int]string, owned []int) (kept []int, err error) {
	raw, err := s.rawDevice(ctx, id)
	if err != nil {
		return nil, err
	}
	_, kept, err = mergeEthernetOverrides(raw, desired, owned)
	return kept, err
}

type ethernetPorts struct {
	ifnames map[int]string // port number → interface, from port_table
	entries []ethernetEntry
}

type ethernetEntry struct {
	raw    json.RawMessage // sent back untouched unless the group changes
	ifname string
	group  string
}

func decodeEthernetPorts(raw map[string]json.RawMessage) (*ethernetPorts, error) {
	p := &ethernetPorts{ifnames: map[int]string{}}
	var table []struct {
		PortIdx int    `json:"port_idx"`
		Ifname  string `json:"ifname"`
	}
	if v := raw["port_table"]; len(v) > 0 {
		if err := json.Unmarshal(v, &table); err != nil {
			return nil, fmt.Errorf("decode port_table: %w", err)
		}
	}
	for _, t := range table {
		if t.Ifname != "" {
			p.ifnames[t.PortIdx] = t.Ifname
		}
	}
	var entries []json.RawMessage
	if v := raw["ethernet_overrides"]; len(v) > 0 {
		if err := json.Unmarshal(v, &entries); err != nil {
			return nil, fmt.Errorf("decode ethernet_overrides: %w", err)
		}
	}
	for _, e := range entries {
		var f struct {
			Ifname       string `json:"ifname"`
			Networkgroup string `json:"networkgroup"`
		}
		if err := json.Unmarshal(e, &f); err != nil {
			return nil, fmt.Errorf("decode ethernet_overrides: %w", err)
		}
		p.entries = append(p.entries, ethernetEntry{raw: e, ifname: f.Ifname, group: f.Networkgroup})
	}
	return p, nil
}

func (p *ethernetPorts) find(ifname string) int {
	return slices.IndexFunc(p.entries, func(e ethernetEntry) bool { return e.ifname == ifname })
}

// set assigns a group to an interface, keeping the entry's other keys.
func (p *ethernetPorts) set(ifname, group string) error {
	i := p.find(ifname)
	if i < 0 {
		p.entries = append(p.entries, ethernetEntry{raw: json.RawMessage(`{}`), ifname: ifname})
		i = len(p.entries) - 1
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(p.entries[i].raw, &fields); err != nil {
		return err
	}
	for k, v := range map[string]string{"ifname": ifname, "networkgroup": group} {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		fields[k] = b
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	p.entries[i].raw, p.entries[i].group = b, group
	return nil
}

// describe names an interface by its port number when it has one.
func (p *ethernetPorts) describe(ifname string) string {
	for idx, name := range p.ifnames {
		if name == ifname {
			return fmt.Sprintf("port %d", idx)
		}
	}
	return "interface " + ifname
}

// heldElsewhere reports whether an entry other than ifname's matches.
func (p *ethernetPorts) heldElsewhere(ifname string, match func(group string) bool) bool {
	return slices.ContainsFunc(p.entries, func(e ethernetEntry) bool { return e.ifname != ifname && match(e.group) })
}

func isPrimaryWAN(group string) bool { return group == networkGroupWAN }

// mergeEthernetOverrides overlays the desired port → group assignments onto the
// device's live ethernet_overrides. An owned port with no desired group goes
// back to LAN, except one whose loss would leave the gateway without its primary
// WAN (or without any WAN): that one is left alone and returned in kept. The
// result is nil when nothing changes. Entries are never dropped; the controller
// refuses a shorter array.
func mergeEthernetOverrides(raw map[string]json.RawMessage, desired map[int]string, owned []int) (merged []json.RawMessage, kept []int, err error) {
	p, err := decodeEthernetPorts(raw)
	if err != nil {
		return nil, nil, err
	}
	changed := false
	assign := func(ifname, group string) error {
		if i := p.find(ifname); i >= 0 && p.entries[i].group == group {
			return nil
		}
		changed = true
		return p.set(ifname, group)
	}

	ports := make([]int, 0, len(desired))
	for idx := range desired {
		ports = append(ports, idx)
	}
	slices.Sort(ports)
	for _, idx := range ports {
		ifname, ok := p.ifnames[idx]
		if !ok {
			return nil, nil, fmt.Errorf("port %d is not an assignable gateway port on this device (assignable ports: %s)", idx, p.portList())
		}
		if err := assign(ifname, desired[idx]); err != nil {
			return nil, nil, err
		}
	}

	for _, idx := range owned {
		ifname := p.ifnames[idx]
		i := p.find(ifname)
		if _, ok := desired[idx]; ok || ifname == "" || i < 0 {
			continue
		}
		group := p.entries[i].group
		if IsWANGroup(group) &&
			(!p.heldElsewhere(ifname, IsWANGroup) || isPrimaryWAN(group) && !p.heldElsewhere(ifname, isPrimaryWAN)) {
			kept = append(kept, idx)
			continue
		}
		if err := assign(ifname, networkGroupLAN); err != nil {
			return nil, nil, err
		}
	}

	for _, idx := range ports {
		group, ifname := desired[idx], p.ifnames[idx]
		if !IsWANGroup(group) {
			continue
		}
		for _, e := range p.entries {
			if e.ifname != ifname && e.group == group {
				return nil, nil, fmt.Errorf("port %d cannot serve %s: %s already does, and a WAN group belongs to one port", idx, group, p.describe(e.ifname))
			}
		}
	}
	if len(desired) > 0 && !p.heldElsewhere("", isPrimaryWAN) {
		return nil, nil, fmt.Errorf("no port would serve the primary WAN (network group %s); assign it to a port in the same change", networkGroupWAN)
	}
	if !changed {
		return nil, kept, nil
	}
	merged = make([]json.RawMessage, len(p.entries))
	for i, e := range p.entries {
		merged[i] = e.raw
	}
	return merged, kept, nil
}

func (p *ethernetPorts) portList() string {
	if len(p.ifnames) == 0 {
		return "none"
	}
	idxs := make([]int, 0, len(p.ifnames))
	for idx := range p.ifnames {
		idxs = append(idxs, idx)
	}
	slices.Sort(idxs)
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(idxs), " ", ", "), "[]")
}
