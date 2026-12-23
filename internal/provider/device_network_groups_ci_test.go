package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	gatewayMAC = "00:00:5e:00:53:01"
	deviceType = "unifi_network_device"

	eth0LAN     = `{"ifname":"eth0","networkgroup":"LAN"}`
	eth1LAN     = `{"ifname":"eth1","networkgroup":"LAN"}`
	eth2LAN     = `{"ifname":"eth2","networkgroup":"LAN"}`
	eth2WAN2    = `{"ifname":"eth2","networkgroup":"WAN2"}`
	eth3Unknown = `{"ifname":"eth3","disabled":false,"networkgroup":"LAN","x_future":{"b":1,"a":[2]}}`
	eth4WAN     = `{"ifname":"eth4","networkgroup":"WAN"}`
)

var factoryPorts = []string{eth0LAN, eth1LAN, eth2LAN, eth3Unknown, eth4WAN}

// fakeGateway is a five-port gateway (port N is eth(N-1), port 5 the primary
// WAN) with the controller's save rules: top-level merge, arrays replaced,
// ethernet_overrides never shorter, and portconf_id/forward stripped from the
// port_overrides of WAN ports.
type fakeGateway struct {
	mu   sync.Mutex
	doc  map[string]json.RawMessage
	puts []string
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	list := func() {
		b, _ := json.Marshal(g.doc)
		_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[` + string(b) + `]}`))
	}
	switch {
	case r.URL.Path == "/api/auth/login":
		http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: bindTestJWT(), Path: "/"})
		_, _ = w.Write([]byte(`{}`))
	case strings.HasSuffix(r.URL.Path, "/stat/sysinfo"):
		_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[{"version":"11.0.104"}]}`))
	case strings.HasPrefix(r.URL.Path, "/proxy/protect/"), strings.Contains(r.URL.Path, "userCertificates"):
		w.WriteHeader(http.StatusNotFound)
	case strings.HasSuffix(r.URL.Path, "/stat/device"):
		list()
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/rest/device/gw1"):
		body, _ := io.ReadAll(r.Body)
		g.puts = append(g.puts, string(body))
		var in map[string]json.RawMessage
		_ = json.Unmarshal(body, &in)
		if v, ok := in["ethernet_overrides"]; ok && len(rawArray(v)) < len(rawArray(g.doc["ethernet_overrides"])) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"meta":{"rc":"error","msg":"api.err.EthernetOverrideEntryCannotBeRemoved"},"data":[]}`))
			return
		}
		for k, v := range in {
			g.doc[k] = v
		}
		g.stripWANPorts()
		list()
	default:
		_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
	}
}

func (g *fakeGateway) stripWANPorts() {
	wan := map[string]bool{}
	for _, e := range rawArray(g.doc["ethernet_overrides"]) {
		var f struct{ Ifname, Networkgroup string }
		_ = json.Unmarshal(e, &f)
		wan[f.Ifname] = strings.HasPrefix(f.Networkgroup, "WAN")
	}
	overrides := []map[string]any{}
	_ = json.Unmarshal(g.doc["port_overrides"], &overrides)
	for _, o := range overrides {
		if wan["eth"+string(rune('0'+int(o["port_idx"].(float64))-1))] {
			delete(o, "portconf_id")
			delete(o, "forward")
		}
	}
	g.doc["port_overrides"], _ = json.Marshal(overrides)
}

func rawArray(v json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	_ = json.Unmarshal(v, &out)
	return out
}

func rawStrings(v json.RawMessage) []string {
	var out []string
	for _, e := range rawArray(v) {
		out = append(out, string(e))
	}
	return out
}

func (g *fakeGateway) live() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return rawStrings(g.doc["ethernet_overrides"])
}

func (g *fakeGateway) setLive(entries ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.doc["ethernet_overrides"] = json.RawMessage("[" + strings.Join(entries, ",") + "]")
}

func (g *fakeGateway) putCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.puts)
}

// lastPut returns the last write's ethernet_overrides; sent is false when the
// write left the key out.
func (g *fakeGateway) lastPut(t *testing.T) (entries []string, sent bool) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.puts) == 0 {
		t.Fatal("no PUT")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(g.puts[len(g.puts)-1]), &body); err != nil {
		t.Fatal(err)
	}
	v, ok := body["ethernet_overrides"]
	return rawStrings(v), ok
}

// gatewayTF drives the provider over the plugin protocol the way Terraform does.
type gatewayTF struct {
	t   *testing.T
	gw  *fakeGateway
	srv tfprotov6.ProviderServer
	sch *tfprotov6.Schema
	ty  tftypes.Object
}

func newGatewayTF(t *testing.T, entries ...string) *gatewayTF {
	t.Helper()
	t.Setenv("UNIFI_DISABLE_CLIENT_CACHE", "1")
	gw := &fakeGateway{doc: map[string]json.RawMessage{
		"_id": json.RawMessage(`"gw1"`), "mac": json.RawMessage(`"` + gatewayMAC + `"`), "adopted": json.RawMessage(`true`),
		"name": json.RawMessage(`"Gateway"`), "model": json.RawMessage(`"UCGMAX"`), "type": json.RawMessage(`"udm"`),
		"version": json.RawMessage(`"6.0.19"`), "ip": json.RawMessage(`"192.0.2.1"`), "state": json.RawMessage(`1`),
		"port_overrides": json.RawMessage(`[]`),
		"port_table": json.RawMessage(`[{"port_idx":1,"ifname":"eth0"},{"port_idx":2,"ifname":"eth1"},` +
			`{"port_idx":3,"ifname":"eth2"},{"port_idx":4,"ifname":"eth3"},{"port_idx":5,"ifname":"eth4"}]`),
	}}
	gw.setLive(entries...)
	hs := httptest.NewServer(gw)
	t.Cleanup(hs.Close)
	srv := providerserver.NewProtocol6(New("test")())()
	gpr, err := srv.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	configureBindProvider(t, srv, gpr, hs.URL)
	sch := gpr.ResourceSchemas[deviceType]
	return &gatewayTF{t: t, gw: gw, srv: srv, sch: sch, ty: sch.ValueType().(tftypes.Object)}
}

type portCfg = map[string]map[string]tftypes.Value

func (g *gatewayTF) config(groups map[string]string, overrides portCfg) tftypes.Value {
	vals := map[string]tftypes.Value{}
	for name, ty := range g.ty.AttributeTypes {
		vals[name] = tftypes.NewValue(ty, nil)
	}
	vals["mac"] = tftypes.NewValue(tftypes.String, gatewayMAC)
	if groups != nil {
		m := map[string]tftypes.Value{}
		for k, v := range groups {
			m[k] = tftypes.NewValue(tftypes.String, v)
		}
		vals["port_network_groups"] = tftypes.NewValue(g.ty.AttributeTypes["port_network_groups"], m)
	}
	if overrides != nil {
		mt := g.ty.AttributeTypes["port_overrides"].(tftypes.Map)
		m := map[string]tftypes.Value{}
		for port, set := range overrides {
			o := map[string]tftypes.Value{}
			for name, ty := range mt.ElementType.(tftypes.Object).AttributeTypes {
				o[name] = tftypes.NewValue(ty, nil)
				if v, ok := set[name]; ok {
					o[name] = v
				}
			}
			m[port] = tftypes.NewValue(mt.ElementType, o)
		}
		vals["port_overrides"] = tftypes.NewValue(mt, m)
	}
	return tftypes.NewValue(g.ty, vals)
}

func (g *gatewayTF) dv(v tftypes.Value) *tfprotov6.DynamicValue {
	d, err := tfprotov6.NewDynamicValue(g.ty, v)
	if err != nil {
		g.t.Fatal(err)
	}
	return &d
}

func (g *gatewayTF) null() *tfprotov6.DynamicValue { return g.dv(tftypes.NewValue(g.ty, nil)) }

func (g *gatewayTF) validate(cfg tftypes.Value) []*tfprotov6.Diagnostic {
	resp, err := g.srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{TypeName: deviceType, Config: g.dv(cfg)})
	if err != nil {
		g.t.Fatal(err)
	}
	return resp.Diagnostics
}

func (g *gatewayTF) plan(prior *tfprotov6.DynamicValue, cfg tftypes.Value) *tfprotov6.PlanResourceChangeResponse {
	g.t.Helper()
	assertNoErrorDiags(g.t, "validate", g.validate(cfg))
	pv, err := prior.Unmarshal(g.ty)
	if err != nil {
		g.t.Fatal(err)
	}
	resp, err := g.srv.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: deviceType, PriorState: prior, Config: g.dv(cfg), ProposedNewState: g.dv(g.proposed(cfg, pv)),
	})
	if err != nil {
		g.t.Fatal(err)
	}
	return resp
}

// proposed is Terraform core's proposed new state, including the per-key merge of
// port_overrides that proposedNewState doesn't do for maps.
func (g *gatewayTF) proposed(cfg, prior tftypes.Value) tftypes.Value {
	var c, p map[string]tftypes.Value
	_ = cfg.As(&c)
	if prior.IsNull() {
		return cfg
	}
	_ = prior.As(&p)
	out := map[string]tftypes.Value{}
	for _, a := range g.sch.Block.Attributes {
		switch {
		case a.Name == "port_overrides" && !c[a.Name].IsNull():
			var cm, pm map[string]tftypes.Value
			_ = c[a.Name].As(&cm)
			_ = p[a.Name].As(&pm)
			m := map[string]tftypes.Value{}
			for k, v := range cm {
				m[k] = v
				if old, ok := pm[k]; ok {
					m[k] = proposedNewState(v, old, a.NestedType.Attributes)
				}
			}
			out[a.Name] = tftypes.NewValue(c[a.Name].Type(), m)
		case c[a.Name].IsNull() && a.Computed:
			out[a.Name] = p[a.Name]
		default:
			out[a.Name] = c[a.Name]
		}
	}
	return tftypes.NewValue(g.ty, out)
}

func (g *gatewayTF) apply(prior *tfprotov6.DynamicValue, cfg tftypes.Value) (*tfprotov6.DynamicValue, []*tfprotov6.Diagnostic) {
	g.t.Helper()
	plan := g.plan(prior, cfg)
	assertNoErrorDiags(g.t, "plan", plan.Diagnostics)
	resp, err := g.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: deviceType, PriorState: prior, Config: g.dv(cfg), PlannedState: plan.PlannedState,
	})
	if err != nil {
		g.t.Fatal(err)
	}
	assertNoErrorDiags(g.t, "apply", resp.Diagnostics)
	g.assertMatchesPlan(plan.PlannedState, resp.NewState)
	return resp.NewState, resp.Diagnostics
}

// assertMatchesPlan is core's "inconsistent result after apply" check: every
// known planned value must come back unchanged.
func (g *gatewayTF) assertMatchesPlan(planned, got *tfprotov6.DynamicValue) {
	g.t.Helper()
	pv, _ := planned.Unmarshal(g.ty)
	gv, _ := got.Unmarshal(g.ty)
	diffs, _ := pv.Diff(gv)
	for _, d := range diffs {
		if d.Value1 != nil && d.Value1.IsFullyKnown() {
			g.t.Errorf("inconsistent result after apply at %s: %v -> %v", d.Path, d.Value1, d.Value2)
		}
	}
}

func (g *gatewayTF) destroy(prior *tfprotov6.DynamicValue) []*tfprotov6.Diagnostic {
	g.t.Helper()
	resp, err := g.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: deviceType, PriorState: prior, Config: g.null(), PlannedState: g.null(),
	})
	if err != nil {
		g.t.Fatal(err)
	}
	assertNoErrorDiags(g.t, "destroy", resp.Diagnostics)
	return resp.Diagnostics
}

func (g *gatewayTF) refresh(state *tfprotov6.DynamicValue) *tfprotov6.DynamicValue {
	g.t.Helper()
	resp, err := g.srv.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{TypeName: deviceType, CurrentState: state})
	if err != nil {
		g.t.Fatal(err)
	}
	assertNoErrorDiags(g.t, "read", resp.Diagnostics)
	return resp.NewState
}

func (g *gatewayTF) importDevice() *tfprotov6.DynamicValue {
	g.t.Helper()
	resp, err := g.srv.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: deviceType, ID: gatewayMAC})
	if err != nil {
		g.t.Fatal(err)
	}
	assertNoErrorDiags(g.t, "import", resp.Diagnostics)
	return g.refresh(resp.ImportedResources[0].State)
}

func (g *gatewayTF) assertClean(state *tfprotov6.DynamicValue, cfg tftypes.Value) {
	g.t.Helper()
	plan := g.plan(state, cfg)
	assertNoErrorDiags(g.t, "plan", plan.Diagnostics)
	pv, _ := state.Unmarshal(g.ty)
	nv, _ := plan.PlannedState.Unmarshal(g.ty)
	diffs, _ := pv.Diff(nv)
	for _, d := range diffs {
		g.t.Errorf("plan not clean at %s: %v -> %v", d.Path, d.Value1, d.Value2)
	}
}

func (g *gatewayTF) assertLive(want ...string) {
	g.t.Helper()
	if got := g.gw.live(); !reflect.DeepEqual(got, want) {
		g.t.Errorf("live ethernet_overrides\n got %v\nwant %v", got, want)
	}
}

func assertDiag(t *testing.T, diags []*tfprotov6.Diagnostic, sev tfprotov6.DiagnosticSeverity, text string) {
	t.Helper()
	for _, d := range diags {
		if d.Severity == sev && strings.Contains(d.Summary+" "+d.Detail, text) {
			return
		}
	}
	t.Errorf("no severity-%v diagnostic containing %q in %v", sev, text, diags)
}

func TestDeviceNetworkGroups_AssignKeepsOtherEntries(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	cfg := g.config(map[string]string{"3": "WAN2"}, nil)
	state, _ := g.apply(g.importDevice(), cfg)

	want := []string{eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN}
	if got, _ := g.gw.lastPut(t); !reflect.DeepEqual(got, want) {
		t.Errorf("PUT ethernet_overrides\n got %v\nwant %v", got, want)
	}
	g.assertClean(g.refresh(state), cfg)
}

func TestDeviceNetworkGroups_CreateAssigns(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	cfg := g.config(map[string]string{"3": "WAN2"}, nil)
	state, _ := g.apply(g.null(), cfg)
	g.assertLive(eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN)
	g.assertClean(g.refresh(state), cfg)
}

func TestDeviceNetworkGroups_AssignedPortKeepsUnmodeledKeys(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	g.apply(g.importDevice(), g.config(map[string]string{"4": "WAN2"}, nil))
	var got, want any
	_ = json.Unmarshal([]byte(g.gw.live()[3]), &got)
	_ = json.Unmarshal([]byte(strings.Replace(eth3Unknown, `"LAN"`, `"WAN2"`, 1)), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("port 4 entry = %v, want %v", got, want)
	}
}

func TestDeviceNetworkGroups_PortWithoutEntryIsAdded(t *testing.T) {
	g := newGatewayTF(t, eth0LAN, eth4WAN)
	g.apply(g.importDevice(), g.config(map[string]string{"3": "WAN2"}, nil))
	g.assertLive(eth0LAN, eth4WAN, eth2WAN2)
}

func TestDeviceNetworkGroups_OmittedNeverDiffsOrWrites(t *testing.T) {
	g := newGatewayTF(t, eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN)
	state := g.importDevice()
	g.assertClean(state, g.config(nil, nil))

	// Another change to the device leaves the array out of the write.
	cfg := g.config(nil, portCfg{"1": {"name": tftypes.NewValue(tftypes.String, "Desk")}})
	g.apply(state, cfg)
	if got, sent := g.gw.lastPut(t); sent {
		t.Errorf("PUT carries ethernet_overrides %v", got)
	}
}

func TestDeviceNetworkGroups_UnchangedAssignmentIsNotRewritten(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	groups := map[string]string{"3": "WAN2"}
	state, _ := g.apply(g.importDevice(), g.config(groups, nil))
	g.apply(state, g.config(groups, portCfg{"1": {"name": tftypes.NewValue(tftypes.String, "Desk")}}))
	if got, sent := g.gw.lastPut(t); sent {
		t.Errorf("PUT carries ethernet_overrides %v", got)
	}
	g.assertLive(eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN)
}

func TestDeviceNetworkGroups_RevertOnRemoval(t *testing.T) {
	assigned := map[string]string{"3": "WAN2"}
	for name, after := range map[string]map[string]string{"attribute removed": nil, "port removed": {}} {
		t.Run(name, func(t *testing.T) {
			g := newGatewayTF(t, factoryPorts...)
			state, _ := g.apply(g.importDevice(), g.config(assigned, nil))
			cfg := g.config(after, nil)
			state, _ = g.apply(state, cfg)
			g.assertLive(factoryPorts...)
			g.assertClean(g.refresh(state), cfg)
		})
	}
	t.Run("destroy", func(t *testing.T) {
		g := newGatewayTF(t, factoryPorts...)
		state, _ := g.apply(g.importDevice(), g.config(assigned, nil))
		g.destroy(state)
		g.assertLive(factoryPorts...)
	})
}

// Giving up management of the primary WAN must not take the site offline.
func TestDeviceNetworkGroups_PrimaryWANSurvivesRemoval(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	state, _ := g.apply(g.importDevice(), g.config(map[string]string{"3": "WAN2", "5": "WAN"}, nil))
	state, diags := g.apply(state, g.config(map[string]string{"3": "WAN2"}, nil))
	assertDiag(t, diags, tfprotov6.DiagnosticSeverityWarning, "Port 5")
	g.assertLive(eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN)
	g.destroy(state)
	g.assertLive(factoryPorts...)

	g = newGatewayTF(t, factoryPorts...)
	state, _ = g.apply(g.importDevice(), g.config(map[string]string{"5": "WAN"}, nil))
	puts := g.gw.putCount()
	assertDiag(t, g.destroy(state), tfprotov6.DiagnosticSeverityWarning, "Port 5")
	if g.gw.putCount() != puts {
		t.Error("destroy wrote to the device with nothing to revert")
	}
	g.assertLive(factoryPorts...)
}

func TestDeviceNetworkGroups_PrimaryWANMoves(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	cfg := g.config(map[string]string{"3": "WAN", "5": "LAN"}, nil)
	g.apply(g.importDevice(), cfg)
	g.assertLive(eth0LAN, eth1LAN, `{"ifname":"eth2","networkgroup":"WAN"}`, eth3Unknown, `{"ifname":"eth4","networkgroup":"LAN"}`)
}

func TestDeviceNetworkGroups_PlanRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		groups map[string]string
		want   string
	}{
		"port that does not exist":           {map[string]string{"9": "WAN2"}, "port 9 is not an assignable"},
		"WAN held by an undeclared port":     {map[string]string{"3": "WAN"}, "port 5 already does"},
		"leaving no port on the primary WAN": {map[string]string{"5": "WAN2"}, "no port would serve the primary WAN"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGatewayTF(t, factoryPorts...)
			for _, prior := range []*tfprotov6.DynamicValue{g.importDevice(), g.null()} {
				plan := g.plan(prior, g.config(tc.groups, nil))
				assertDiag(t, plan.Diagnostics, tfprotov6.DiagnosticSeverityError, tc.want)
			}
		})
	}
}

// The gateway can change between plan and apply, so apply checks again.
func TestDeviceNetworkGroups_ApplyRefusesWANTakenSincePlan(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	prior, cfg := g.importDevice(), g.config(map[string]string{"3": "WAN2"}, nil)
	plan := g.plan(prior, cfg)
	assertNoErrorDiags(t, "plan", plan.Diagnostics)
	g.gw.setLive(eth0LAN, `{"ifname":"eth1","networkgroup":"WAN2"}`, eth2LAN, eth3Unknown, eth4WAN)
	resp, err := g.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: deviceType, PriorState: prior, Config: g.dv(cfg), PlannedState: plan.PlannedState,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertDiag(t, resp.Diagnostics, tfprotov6.DiagnosticSeverityError, "port 2 already does")
	if g.gw.putCount() != 0 {
		t.Error("refused change was still written")
	}
}

func TestDeviceNetworkGroups_ValidateRefuses(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	for name, tc := range map[string]struct {
		groups    map[string]string
		overrides portCfg
		want      string
	}{
		"one WAN on two ports": {map[string]string{"2": "WAN2", "3": "WAN2"}, nil, "both serve WAN2"},
		"key is not a port":    {map[string]string{"eth2": "WAN2"}, nil, "must be a port number"},
		"unknown group":        {map[string]string{"3": "WAN1"}, nil, "must be WAN"},
		"port profile on a WAN port": {map[string]string{"3": "WAN2"},
			portCfg{"3": {"port_profile_id": tftypes.NewValue(tftypes.String, "prof1")}}, "Remove port_profile_id"},
		"disabled WAN port": {map[string]string{"3": "WAN2"},
			portCfg{"3": {"disabled": tftypes.NewValue(tftypes.Bool, true)}}, "Remove disabled"},
	} {
		t.Run(name, func(t *testing.T) {
			assertDiag(t, g.validate(g.config(tc.groups, tc.overrides)), tfprotov6.DiagnosticSeverityError, tc.want)
		})
	}
	assertNoErrorDiags(t, "several LAN ports", g.validate(g.config(map[string]string{"2": "LAN", "3": "LAN"}, nil)))
}

// A name and native network may stay on a port that becomes a WAN.
func TestDeviceNetworkGroups_CoexistsWithPortOverride(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	g.gw.doc["port_overrides"] = json.RawMessage(`[{"port_idx":3,"name":"Uplink 2","native_networkconf_id":"net1","forward":"native"}]`)
	overrides := portCfg{"3": {
		"name":              tftypes.NewValue(tftypes.String, "Uplink 2"),
		"native_network_id": tftypes.NewValue(tftypes.String, "net1"),
	}}
	state := g.importDevice()
	g.assertClean(state, g.config(nil, overrides))
	cfg := g.config(map[string]string{"3": "WAN2"}, overrides)
	state, _ = g.apply(state, cfg)
	g.assertLive(eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN)
	g.assertClean(g.refresh(state), cfg)
}

func TestDeviceNetworkGroups_DriftIsPlannedBack(t *testing.T) {
	g := newGatewayTF(t, factoryPorts...)
	cfg := g.config(map[string]string{"3": "WAN2"}, nil)
	state, _ := g.apply(g.importDevice(), cfg)
	g.gw.setLive(factoryPorts...)
	state = g.refresh(state)
	v, _ := state.Unmarshal(g.ty)
	got, want := attribute(v, "port_network_groups"), attribute(g.config(map[string]string{"3": "LAN"}, nil), "port_network_groups")
	if !got.Equal(want) {
		t.Errorf("refreshed port_network_groups = %v, want %v", got, want)
	}
	g.apply(state, cfg)
	g.assertLive(eth0LAN, eth1LAN, eth2WAN2, eth3Unknown, eth4WAN)
}

func attribute(obj tftypes.Value, name string) tftypes.Value {
	var m map[string]tftypes.Value
	_ = obj.As(&m)
	return m[name]
}
