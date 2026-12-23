package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/dovys/terraform-provider-unifi/internal/unifi/network"
)

var (
	portNumberRe   = regexp.MustCompile(`^[1-9][0-9]*$`)
	networkGroupRe = regexp.MustCompile(`^(LAN[2-8]?|WAN[2-9]?|MGMT)$`)
)

// portNetworkGroupsAttribute is Optional but not Computed, so removing it plans
// the revert and omitting it never plans anything.
func portNetworkGroupsAttribute() schema.Attribute {
	return schema.MapAttribute{
		Optional:    true,
		ElementType: types.StringType,
		MarkdownDescription: "Gateways only: the network group each port serves, keyed by physical port number. " +
			"`{ \"3\" = \"WAN2\" }` makes port 3 the second WAN. Values are the controller's group names: `WAN` " +
			"(primary), `WAN2` to `WAN9`, `LAN`, `LAN2` to `LAN8`, `MGMT`; the same name goes in " +
			"`unifi_network_wan.network_group`. Ports not listed keep their group. Planning fails if the port doesn't " +
			"exist, if another port already serves that WAN, or if no port would serve `WAN`. Removing a port, or " +
			"destroying the resource, returns it to `LAN`, except the port serving `WAN` or the only remaining WAN, " +
			"which is left alone with a warning. Import doesn't fill this in. HIL-unverified.",
		Validators: []validator.Map{
			mapvalidator.KeysAre(stringvalidator.RegexMatches(portNumberRe, "must be a port number")),
			mapvalidator.ValueStringsAre(stringvalidator.RegexMatches(networkGroupRe, "must be WAN, WAN2-WAN9, LAN, LAN2-LAN8 or MGMT")),
		},
	}
}

// knownPortNetworkGroups decodes the map, skipping unknown values. The schema
// validates the keys.
func knownPortNetworkGroups(m types.Map) map[int]string {
	out := map[int]string{}
	for k, v := range m.Elements() {
		idx, err := strconv.Atoi(k)
		if s, ok := v.(types.String); err == nil && ok && configuredString(s) {
			out[idx] = s.ValueString()
		}
	}
	return out
}

func sortedPorts(groups map[int]string) []int {
	ports := make([]int, 0, len(groups))
	for idx := range groups {
		ports = append(ports, idx)
	}
	slices.Sort(ports)
	return ports
}

// ownedPorts returns the ports the state manages.
func ownedPorts(ctx context.Context, state *deviceResourceModel, diags *diag.Diagnostics) network.Owned {
	return network.Owned{
		PortOverrides:     portKeys(ctx, state.PortOverrides, diags),
		PortNetworkGroups: sortedPorts(knownPortNetworkGroups(state.PortNetworkGroups)),
	}
}

// validatePortNetworkGroups rejects what the config alone shows to be wrong: two
// ports on one WAN, and a WAN port whose port_overrides entry sets fields the
// controller strips from WAN ports, which would diff forever.
func validatePortNetworkGroups(m types.Map, overrides map[string]portOverrideObject, diags *diag.Diagnostics) {
	groups := knownPortNetworkGroups(m)
	holder := map[string]int{}
	for _, idx := range sortedPorts(groups) {
		group := groups[idx]
		if !network.IsWANGroup(group) {
			continue
		}
		key := strconv.Itoa(idx)
		if first, dup := holder[group]; dup {
			diags.AddAttributeError(path.Root("port_network_groups").AtMapKey(key), "WAN assigned to two ports",
				fmt.Sprintf("Ports %d and %d both serve %s. A WAN group belongs to one port.", first, idx, group))
		} else {
			holder[group] = idx
		}
		o := overrides[key]
		for name, set := range map[string]bool{
			"port_profile_id": configuredString(o.PortProfileID),
			"disabled":        o.Disabled.ValueBool(),
		} {
			if set {
				diags.AddAttributeError(path.Root("port_overrides").AtMapKey(key).AtName(name), "Setting not kept on a WAN port",
					fmt.Sprintf("Port %d serves %s, and the controller strips port profiles and forwarding from WAN ports. "+
						"Remove %s from this port.", idx, group, name))
			}
		}
	}
}

// ModifyPlan checks a changed port_network_groups against the live gateway, so a
// missing port or a WAN another port already serves fails the plan.
func (r *deviceResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.net == nil {
		return
	}
	var plan, state deviceResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	state.PortNetworkGroups = types.MapNull(types.StringType)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() || plan.PortNetworkGroups.Equal(state.PortNetworkGroups) || plan.MAC.IsUnknown() {
		return
	}
	if plan.PortNetworkGroups.IsUnknown() || slices.ContainsFunc(mapValues(plan.PortNetworkGroups), attr.Value.IsUnknown) {
		return // apply checks again before it writes
	}
	dev, err := r.net.Devices().GetByMAC(ctx, plan.MAC.ValueString())
	if isNotFoundErr(err) {
		return // Create reports it
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to look up device", err.Error())
		return
	}
	kept, err := r.net.Devices().CheckPortNetworkGroups(ctx, deref(dev.UnderscoreId),
		knownPortNetworkGroups(plan.PortNetworkGroups), sortedPorts(knownPortNetworkGroups(state.PortNetworkGroups)))
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("port_network_groups"), "Invalid port assignment", err.Error())
		return
	}
	warnKeptWAN(kept, &resp.Diagnostics)
}

func mapValues(m types.Map) []attr.Value {
	out := make([]attr.Value, 0, len(m.Elements()))
	for _, v := range m.Elements() {
		out = append(out, v)
	}
	return out
}

// readPortNetworkGroups refreshes the managed ports only. A port the gateway no
// longer reports drops out, which the next plan shows as drift.
func (r *deviceResource) readPortNetworkGroups(ctx context.Context, m *deviceResourceModel, diags *diag.Diagnostics) {
	managed := sortedPorts(knownPortNetworkGroups(m.PortNetworkGroups))
	if len(managed) == 0 {
		return
	}
	live, err := r.net.Devices().PortNetworkGroups(ctx, m.ID.ValueString())
	if err != nil {
		diags.AddError("Failed to read port network groups", err.Error())
		return
	}
	elems := map[string]attr.Value{}
	for _, idx := range managed {
		if group, ok := live[idx]; ok {
			elems[strconv.Itoa(idx)] = types.StringValue(group)
		}
	}
	m.PortNetworkGroups = types.MapValueMust(types.StringType, elems)
}

func warnKeptWAN(kept []int, diags *diag.Diagnostics) {
	for _, idx := range kept {
		diags.AddWarning("WAN port left assigned",
			fmt.Sprintf("Port %d is no longer managed but still serves a WAN: no other port does, so returning it to LAN "+
				"would cut the internet connection. Assign the WAN to another port first.", idx))
	}
}
