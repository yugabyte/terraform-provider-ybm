/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

// autoscalingTestClient returns a client of an API served by handler, which gets the request path
// and returns a status and a JSON body.
func autoscalingTestClient(t *testing.T, handler func(path string) (int, string)) *openapiclient.APIClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := handler(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	cfg := openapiclient.NewConfiguration()
	cfg.Scheme = "http"
	cfg.Host = strings.TrimPrefix(server.URL, "http://")
	cfg.Servers = openapiclient.ServerConfigurations{{URL: server.URL}}
	return openapiclient.NewAPIClient(cfg)
}

func policyBody(status string) string {
	return fmt.Sprintf(`{"data":{"status":%q}}`, status)
}

// planExistingCluster runs ModifyPlan over an existing one-region cluster whose configured
// ignore_num_nodes_changes is ignore.
func planExistingCluster(t *testing.T, client *openapiclient.APIClient, ignore tftypes.Value) resource.ModifyPlanResponse {
	t.Helper()
	ctx := context.Background()
	schema, diags := resourceSchema(ctx, &resourceCluster{})
	if diags.HasError() {
		t.Fatalf("GetSchema: %v", diags)
	}
	schemaType := schema.Type().TerraformType(ctx)
	regionType := schemaType.(tftypes.Object).AttributeTypes["cluster_region_info"].(tftypes.List).ElementType

	regions, err := tftypes.Transform(
		clusterRegionInfoValue(t, regionType, tftypes.NewValue(tftypes.Bool, true)),
		func(p *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
			if strings.Contains(p.String(), "ignore_num_nodes_changes") {
				return ignore, nil
			}
			return v, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	config := clusterValue(t, schemaType, regions)
	var attrs map[string]tftypes.Value
	if err := config.As(&attrs); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"account_id": "acc", "project_id": "proj", "cluster_id": "c1"} {
		attrs[name] = tftypes.NewValue(tftypes.String, id)
	}
	existing := tftypes.NewValue(schemaType, attrs)

	req := resource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: schema, Raw: config},
		Plan:   tfsdk.Plan{Schema: schema, Raw: existing},
		State:  tfsdk.State{Schema: schema, Raw: existing},
	}
	resp := resource.ModifyPlanResponse{Plan: req.Plan}
	resourceCluster{p: provider{configured: true, client: client}}.ModifyPlan(ctx, req, &resp)
	return resp
}

func TestModifyPlanAutoscalerDriftWarning(t *testing.T) {
	cases := []struct {
		name        string
		flagOff     bool
		ignore      interface{}
		status      int
		body        string
		wantWarning bool
		wantCalls   int
	}{
		{name: "active policy, ignore unset", ignore: nil, status: 200, body: policyBody("ACTIVE"), wantWarning: true, wantCalls: 1},
		{name: "active policy, ignore false", ignore: false, status: 200, body: policyBody("ACTIVE"), wantWarning: true, wantCalls: 1},
		{name: "active policy, ignore true", ignore: true, status: 200, body: policyBody("ACTIVE")},
		{name: "active policy, ignore unknown", ignore: tftypes.UnknownValue, status: 200, body: policyBody("ACTIVE")},
		{name: "inactive policy", ignore: nil, status: 200, body: policyBody("INACTIVE"), wantCalls: 1},
		{name: "no policy", ignore: nil, status: 404, body: `{"error":{"detail":"not found","status":404}}`, wantCalls: 1},
		{name: "API failure does not fail the plan", ignore: nil, status: 500, body: `{"error":{"detail":"boom","status":500}}`, wantCalls: 1},
		{name: "autoscaling feature flag off", flagOff: true, ignore: nil, status: 200, body: policyBody("ACTIVE")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("YBM_FF_AUTOSCALING", fmt.Sprint(!tc.flagOff))
			calls := 0
			client := autoscalingTestClient(t, func(path string) (int, string) {
				calls++
				for _, part := range []string{"c1", "us-west2", "PRIMARY"} {
					if !strings.Contains(path, part) {
						t.Errorf("request path %q lacks %q", path, part)
					}
				}
				return tc.status, tc.body
			})
			resp := planExistingCluster(t, client, tftypes.NewValue(tftypes.Bool, tc.ignore))
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if got := resp.Diagnostics.WarningsCount() == 1; got != tc.wantWarning {
				t.Fatalf("warned = %v, want %v: %v", got, tc.wantWarning, resp.Diagnostics)
			}
			if tc.wantWarning && !strings.Contains(resp.Diagnostics.Warnings()[0].Detail(), "us-west2") {
				t.Fatalf("warning does not name the region: %v", resp.Diagnostics)
			}
			if calls != tc.wantCalls {
				t.Fatalf("policy API calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// ybm_cluster cannot see a policy that does not exist yet, so the plan that activates one gives the
// warning itself, from what the cluster planned earlier in the same run.
func TestAutoscalerPolicyActivationWarning(t *testing.T) {
	ctx := context.Background()
	unknown := types.StringUnknown()
	c1 := types.StringValue("c1")
	region := func(ignore types.Bool) []RegionInfo {
		return []RegionInfo{{Region: types.StringValue("us-west2"), IgnoreNumNodesChanges: ignore}}
	}
	type planned struct {
		clusterID string
		ignore    types.Bool
	}
	cases := []struct {
		name        string
		clusters    []planned
		clusterID   types.String
		clusterType string
		stateStatus string // "" for a new policy
		status      string
		want        bool
	}{
		{"new policy, flag unset", []planned{{"c1", types.BoolNull()}}, c1, "PRIMARY", "", "ACTIVE", true},
		{"new policy, flag false", []planned{{"c1", types.BoolValue(false)}}, c1, "PRIMARY", "", "ACTIVE", true},
		{"new policy, flag true", []planned{{"c1", types.BoolValue(true)}}, c1, "PRIMARY", "", "ACTIVE", false},
		{"new policy, flag unknown", []planned{{"c1", types.BoolUnknown()}}, c1, "PRIMARY", "", "ACTIVE", false},
		{"re-enabled, flag unset", []planned{{"c1", types.BoolNull()}}, c1, "PRIMARY", "INACTIVE", "ACTIVE", true},
		{"already active is left to the cluster", []planned{{"c1", types.BoolNull()}}, c1, "PRIMARY", "ACTIVE", "ACTIVE", false},
		{"new inactive policy", []planned{{"c1", types.BoolNull()}}, c1, "PRIMARY", "", "INACTIVE", false},
		{"read replica", []planned{{"c1", types.BoolNull()}}, c1, "READ_REPLICA", "", "ACTIVE", false},
		{"cluster not planned", nil, c1, "PRIMARY", "", "ACTIVE", false},
		{"new cluster, flag unset", []planned{{"", types.BoolNull()}}, unknown, "PRIMARY", "", "ACTIVE", true},
		{"new cluster, flag true", []planned{{"", types.BoolValue(true)}}, unknown, "PRIMARY", "", "ACTIVE", false},
		{"two new clusters, one without the flag", []planned{{"", types.BoolNull()}, {"", types.BoolValue(true)}}, unknown, "PRIMARY", "", "ACTIVE", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags := &plannedRegionFlags{}
			for _, c := range tc.clusters {
				flags.record(c.clusterID, region(c.ignore))
			}
			r := resourceAutoscalerPolicy{p: provider{plannedRegions: flags}}
			schema, diags := resourceSchema(ctx, &r)
			if diags.HasError() {
				t.Fatalf("GetSchema: %v", diags)
			}
			null := tftypes.NewValue(schema.Type().TerraformType(ctx), nil)
			plan := tfsdk.Plan{Schema: schema, Raw: null}
			for name, v := range map[string]types.String{
				"cluster_id": tc.clusterID, "region": types.StringValue("us-west2"),
				"type": types.StringValue(tc.clusterType), "status": types.StringValue(tc.status),
			} {
				if diags := plan.SetAttribute(ctx, path.Root(name), v); diags.HasError() {
					t.Fatal(diags)
				}
			}
			state := tfsdk.State{Schema: schema, Raw: null}
			if tc.stateStatus != "" {
				if diags := state.SetAttribute(ctx, path.Root("status"), tc.stateStatus); diags.HasError() {
					t.Fatal(diags)
				}
			}
			resp := resource.ModifyPlanResponse{Plan: plan}
			r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: plan, State: state}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if got := resp.Diagnostics.WarningsCount() == 1; got != tc.want {
				t.Fatalf("warned = %v, want %v", got, tc.want)
			}
		})
	}
}

// ignore_num_nodes_changes is not returned by the API. After an import it has to be null, like a
// config that does not set it, and a refresh has to keep whatever the state already holds.
func TestClusterReadIgnoreNumNodesChanges(t *testing.T) {
	ctx := context.Background()
	client := autoscalingTestClient(t, func(path string) (int, string) {
		switch {
		case strings.HasSuffix(path, "/clusters/c1"):
			return 200, `{"data":{
				"spec":{
					"name":"c",
					"software_info":{"track_id":"t1"},
					"cluster_info":{"cluster_tier":"PAID","cluster_type":"SYNCHRONOUS","fault_tolerance":"NONE","num_faults_to_tolerate":0,"version":1},
					"cluster_region_info":[{"placement_info":{"cloud_info":{"code":"AWS","region":"us-west2"},"num_nodes":3}}]
				},
				"info":{"id":"c1","state":"ACTIVE","metadata":{"created_on":"","updated_on":""}}
			}}`
		case strings.HasSuffix(path, "/cmks"), strings.HasSuffix(path, "/cmk"):
			return 200, `{}`
		case strings.Contains(path, "connection-certificate"), strings.Contains(path, "certificate"):
			return 200, `{"data":"cert"}`
		case strings.Contains(path, "tracks"):
			return 200, `{"data":{"spec":{"name":"Stable"},"info":{"id":"t1"}}}`
		case strings.HasSuffix(path, "/account"):
			return 200, `{"data":{"info":{"id":"acc","projects":[{"info":{"id":"proj"}}]}}}`
		}
		t.Logf("unhandled path %s", path)
		return 404, `{"error":{"detail":"not found","status":404}}`
	})
	r := resourceCluster{p: provider{configured: true, client: client}}
	schema, diags := resourceSchema(ctx, &r)
	if diags.HasError() {
		t.Fatalf("GetSchema: %v", diags)
	}
	empty := tfsdk.State{Schema: schema, Raw: tftypes.NewValue(schema.Type().TerraformType(ctx), nil)}
	ignorePath := path.Root("cluster_region_info").AtListIndex(0).AtName("ignore_num_nodes_changes")

	imported := resource.ImportStateResponse{State: empty}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "c1"}, &imported)
	read := func(state tfsdk.State) (tfsdk.State, types.Bool) {
		t.Helper()
		resp := resource.ReadResponse{State: state}
		r.Read(ctx, resource.ReadRequest{State: state}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("Read: %v", resp.Diagnostics)
		}
		var ignore types.Bool
		if diags := resp.State.GetAttribute(ctx, ignorePath, &ignore); diags.HasError() {
			t.Fatalf("read ignore_num_nodes_changes: %v", diags)
		}
		return resp.State, ignore
	}

	state, ignore := read(imported.State)
	if !ignore.IsNull() {
		t.Fatalf("after import ignore_num_nodes_changes = %v, want null", ignore)
	}
	for _, want := range []types.Bool{types.BoolNull(), types.BoolValue(false), types.BoolValue(true)} {
		if diags := state.SetAttribute(ctx, ignorePath, want); diags.HasError() {
			t.Fatal(diags)
		}
		if _, got := read(state); !got.Equal(want) {
			t.Fatalf("after refresh ignore_num_nodes_changes = %v, want %v", got, want)
		}
	}
}
