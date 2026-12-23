/*
 * Copyright © 2026-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestConnectionPoolingStateFromAPI(t *testing.T) {
	enabled, disabled := true, false
	cases := []struct {
		name    string
		value   *bool
		ok      bool
		want    string
		wantNil bool
	}{
		{name: "enabled", value: &enabled, ok: true, want: "Enabled"},
		{name: "disabled", value: &disabled, ok: true, want: "Disabled"},
		{name: "unset means unknown", value: nil, ok: false, wantNil: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := connectionPoolingStateFromAPI(c.value, c.ok)
			if c.wantNil {
				if !got.IsNull() {
					t.Fatalf("got %q, want null", got.ValueString())
				}
				return
			}
			if got.ValueString() != c.want {
				t.Fatalf("got %q, want %q", got.ValueString(), c.want)
			}
		})
	}
}

// Read keeps desired_connection_pooling_state from state when the API leaves
// is_connection_pooling_enabled unset, and takes the API's value when it is set.
func TestClusterReadKeepsConnectionPoolingStateWhenUnknown(t *testing.T) {
	ctx := context.Background()
	cpField := ""
	client := autoscalingTestClient(t, func(urlPath string) (int, string) {
		switch {
		case strings.HasSuffix(urlPath, "/clusters/c1"):
			return 200, `{"data":{
				"spec":{
					"name":"c",
					"software_info":{"track_id":"t1"},
					"cluster_info":{"cluster_tier":"PAID","cluster_type":"SYNCHRONOUS","fault_tolerance":"NONE","num_faults_to_tolerate":0,"version":1},
					"cluster_region_info":[{"placement_info":{"cloud_info":{"code":"AWS","region":"us-west2"},"num_nodes":3}}]
				},
				"info":{"id":"c1","state":"ACTIVE",` + cpField + `"metadata":{"created_on":"","updated_on":""}}
			}}`
		case strings.HasSuffix(urlPath, "/cmks"), strings.HasSuffix(urlPath, "/cmk"):
			return 200, `{}`
		case strings.Contains(urlPath, "certificate"):
			return 200, `{"data":"cert"}`
		case strings.Contains(urlPath, "tracks"):
			return 200, `{"data":{"spec":{"name":"Stable"},"info":{"id":"t1"}}}`
		case strings.HasSuffix(urlPath, "/account"):
			return 200, `{"data":{"info":{"id":"acc","projects":[{"info":{"id":"proj"}}]}}}`
		}
		t.Logf("unhandled path %s", urlPath)
		return 404, `{"error":{"detail":"not found","status":404}}`
	})
	r := resourceCluster{p: provider{configured: true, client: client}}
	schema, diags := resourceSchema(ctx, &r)
	if diags.HasError() {
		t.Fatalf("GetSchema: %v", diags)
	}
	empty := tfsdk.State{Schema: schema, Raw: tftypes.NewValue(schema.Type().TerraformType(ctx), nil)}
	cpPath := path.Root("desired_connection_pooling_state")

	read := func(state tfsdk.State) (tfsdk.State, types.String) {
		t.Helper()
		resp := resource.ReadResponse{State: state}
		r.Read(ctx, resource.ReadRequest{State: state}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("Read: %v", resp.Diagnostics)
		}
		var got types.String
		if diags := resp.State.GetAttribute(ctx, cpPath, &got); diags.HasError() {
			t.Fatalf("read desired_connection_pooling_state: %v", diags)
		}
		return resp.State, got
	}

	imported := resource.ImportStateResponse{State: empty}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "c1"}, &imported)
	state, got := read(imported.State)
	if !got.IsNull() {
		t.Fatalf("after import with the state unknown, got %v, want null", got)
	}

	if diags := state.SetAttribute(ctx, cpPath, types.StringValue("Enabled")); diags.HasError() {
		t.Fatal(diags)
	}
	state, got = read(state)
	if got.ValueString() != "Enabled" {
		t.Fatalf("with the state unknown, got %v, want the value in state (Enabled)", got)
	}

	cpField = `"is_connection_pooling_enabled":false,`
	if _, got = read(state); got.ValueString() != "Disabled" {
		t.Fatalf("with the API reporting false, got %v, want Disabled", got)
	}
}
