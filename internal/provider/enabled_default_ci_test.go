package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// TestEnabledDefault_CreateSendsTrue: the controller stores a missing `enabled`
// as false, so an omitted one must reach the wire as true.
func TestEnabledDefault_CreateSendsTrue(t *testing.T) {
	for typ, tc := range map[string]struct {
		path   string
		config map[string]any
	}{
		"unifi_network_traffic_route": {"/trafficroutes", map[string]any{"matching_target": "INTERNET", "network_id": "vpn1"}},
		"unifi_network_traffic_rule":  {"/trafficrules", map[string]any{"matching_target": "INTERNET", "action": "BLOCK"}},
		"unifi_network_static_route":  {"/rest/routing", map[string]any{"name": "r", "network": "203.0.113.0/24", "next_hop": "192.0.2.2"}},
		"unifi_network_port_forward":  {"/rest/portforward", map[string]any{"name": "p", "destination_port": "8080", "forward_ip": "192.0.2.10", "forward_port": "80"}},
	} {
		for name, set := range map[string]any{"omitted": nil, "false": false} {
			t.Run(typ+"/"+name, func(t *testing.T) {
				config := map[string]any{"enabled": set}
				for k, v := range tc.config {
					config[k] = v
				}
				if got, want := createdEnabled(t, typ, tc.path, config), set == nil; got != want {
					t.Errorf("sent enabled = %v, want %v", got, want)
				}
			})
		}
	}
}

// createdEnabled plans and applies a create, returning the POSTed `enabled`.
func createdEnabled(t *testing.T, typ, path string, config map[string]any) any {
	t.Helper()
	t.Setenv("UNIFI_DISABLE_CLIENT_CACHE", "1")
	ctx := context.Background()
	fc := newFakeController(t, map[string]string{"POST " + path: "<echo>"})
	srv := providerserver.NewProtocol6(New("test")())()
	gpr, err := srv.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	configureBindProvider(t, srv, gpr, fc.URL)
	ty := gpr.ResourceSchemas[typ].ValueType().(tftypes.Object)
	cfg, _ := tfprotov6.NewDynamicValue(ty, tfValue(ty, config))
	prior, _ := tfprotov6.NewDynamicValue(ty, tftypes.NewValue(ty, nil))
	plan, err := srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: typ, PriorState: &prior, Config: &cfg, ProposedNewState: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	assertNoErrorDiags(t, "plan", plan.Diagnostics)
	// The apply response doesn't matter here: the fake echoes no id.
	if _, err := srv.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{TypeName: typ, PriorState: &prior, Config: &cfg, PlannedState: plan.PlannedState}); err != nil {
		t.Fatal(err)
	}
	call, ok := fc.lastCall(http.MethodPost, path)
	if !ok {
		t.Fatal("no POST")
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(call.Body), &body); err != nil {
		t.Fatal(err)
	}
	return body["enabled"]
}
