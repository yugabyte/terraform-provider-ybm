/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"net/http"
	"strings"
	"testing"

	gomock "github.com/golang/mock/gomock"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	mocks "github.com/yugabyte/terraform-provider-ybm/mock_yugabytedb_managed_go_client_internal"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

const (
	testVpcAccountID = "test-account-id"
	testVpcProjectID = "test-project-id"
	testVpcID        = "test-vpc-id"
)

var vpcZoneObjectType = types.ObjectType{AttrTypes: vpcZoneAttrTypes}

func zoneIDsValue(ids ...string) types.List {
	values := make([]attr.Value, len(ids))
	for i, id := range ids {
		values[i] = types.StringValue(id)
	}
	return types.ListValueMust(types.StringType, values)
}

func zoneMappings(pairs ...string) []openapiclient.AvailabilityZoneMapping {
	zones := []openapiclient.AvailabilityZoneMapping{}
	for i := 0; i+1 < len(pairs); i += 2 {
		zones = append(zones, *openapiclient.NewAvailabilityZoneMapping(pairs[i], pairs[i+1]))
	}
	return zones
}

func vpcRegionSpec(region, cidr string, zoneIDs []string, zones []openapiclient.AvailabilityZoneMapping) openapiclient.VpcRegionSpec {
	spec := *openapiclient.NewVpcRegionSpecWithDefaults()
	spec.SetRegion(region)
	spec.SetCidr(cidr)
	if zoneIDs != nil {
		spec.SetZoneIds(zoneIDs)
	}
	if zones != nil {
		spec.SetZones(zones)
	}
	return spec
}

// plannedRegion is a region_cidr_info element as Terraform plans it for a create: the computed
// zones are unknown.
func plannedRegion(region, cidr string, zoneIDs types.List) VPCRegionInfo {
	return VPCRegionInfo{
		Region:  types.StringValue(region),
		CIDR:    types.StringValue(cidr),
		ZoneIDs: zoneIDs,
		Zones:   types.ListUnknown(vpcZoneObjectType),
	}
}

// createVPC runs Create for a VPC planned with regions. It expects the API to be sent requested
// as the region specs, and answers every read of the VPC with returned.
func createVPC(t *testing.T, cloud string, regions []VPCRegionInfo, requested, returned []openapiclient.VpcRegionSpec) (VPC, *resource.CreateResponse) {
	t.Helper()
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockNetworkApi := mocks.NewMockNetworkApi(mockCtrl)
	mockAccountApi := mocks.NewMockAccountApi(mockCtrl)
	cfg := openapiclient.NewConfiguration()
	apiClient := openapiclient.NewAPIClient(cfg)
	apiClient.NetworkApi = mockNetworkApi
	apiClient.AccountApi = mockAccountApi
	r := resourceVPC{p: provider{configured: true, client: apiClient}}
	httpOK := &http.Response{Status: "200 OK", StatusCode: 200}

	accountRequest := getCurrentAccountRequest(ctx, cfg, mockAccountApi)
	mockAccountApi.EXPECT().GetCurrentAccount(ctx).Return(*accountRequest).AnyTimes()
	mockAccountApi.EXPECT().GetCurrentAccountExecute(*accountRequest).Return(*getCurrentAccountResponse(testVpcAccountID, testVpcProjectID), httpOK, nil).AnyTimes()

	testClient := openapiclient.NewAPIClient(cfg)
	createRequest := testClient.NetworkApi.CreateVpc(ctx, testVpcAccountID, testVpcProjectID)
	createRequest.ApiService = mockNetworkApi
	expected := createRequest.SingleTenantVpcRequest(*openapiclient.NewSingleTenantVpcRequest(
		*openapiclient.NewSingleTenantVpcSpec("test-vpc", openapiclient.CloudEnum(cloud), requested)))

	info := *openapiclient.NewSingleTenantVpcDataResponseInfo(testVpcID, []string{}, []string{}, openapiclient.VPCStateEnum("ACTIVE"))
	info.SetExternalVpcId("vpc-0123")
	vpcResponse := openapiclient.NewSingleTenantVpcResponse()
	vpcResponse.SetData(*openapiclient.NewSingleTenantVpcDataResponse(
		*openapiclient.NewSingleTenantVpcSpec("test-vpc", openapiclient.CloudEnum(cloud), returned), info))

	getRequest := testClient.NetworkApi.GetSingleTenantVpc(ctx, testVpcAccountID, testVpcProjectID, testVpcID)
	getRequest.ApiService = mockNetworkApi

	mockNetworkApi.EXPECT().CreateVpc(ctx, testVpcAccountID, testVpcProjectID).Return(createRequest).Times(1)
	mockNetworkApi.EXPECT().CreateVpcExecute(expected).Return(*vpcResponse, httpOK, nil).Times(1)
	mockNetworkApi.EXPECT().GetSingleTenantVpc(ctx, testVpcAccountID, testVpcProjectID, testVpcID).Return(getRequest).AnyTimes()
	mockNetworkApi.EXPECT().GetSingleTenantVpcExecute(getRequest).Return(*vpcResponse, httpOK, nil).AnyTimes()

	schema, diags := resourceSchema(ctx, &resourceVPC{})
	if diags.HasError() {
		t.Fatalf("schema: %v", diags)
	}
	req := resource.CreateRequest{}
	req.Plan.Schema = schema
	resp := &resource.CreateResponse{}
	resp.State.Schema = schema
	if diags := req.Plan.Set(ctx, &VPC{
		AccountID:      types.StringUnknown(),
		ProjectID:      types.StringUnknown(),
		VPCID:          types.StringUnknown(),
		Name:           types.StringValue("test-vpc"),
		Cloud:          types.StringValue(cloud),
		GlobalCIDR:     types.StringUnknown(),
		ExternalVPCID:  types.StringUnknown(),
		RegionCIDRInfo: regions,
	}); diags.HasError() {
		t.Fatalf("plan: %v", diags)
	}

	r.Create(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	var state VPC
	if diags := resp.State.Get(ctx, &state); diags.HasError() {
		t.Fatalf("state: %v", diags)
	}
	return state, resp
}

func requireRegions(t *testing.T, got []VPCRegionInfo, want []VPCRegionInfo) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d regions %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if !got[i].Region.Equal(want[i].Region) || !got[i].CIDR.Equal(want[i].CIDR) ||
			!got[i].ZoneIDs.Equal(want[i].ZoneIDs) || !got[i].Zones.Equal(want[i].Zones) {
			t.Errorf("region %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

// The zone IDs are sent in the order given, and the state holds them with the zones the server
// chose, in that order.
func TestCreateVPCWithZoneIDs(t *testing.T) {
	zones := zoneMappings("use1-az4", "us-east-1a", "use1-az1", "us-east-1b")
	state, _ := createVPC(t, "AWS",
		[]VPCRegionInfo{plannedRegion("us-east-1", "10.231.0.0/24", zoneIDsValue("use1-az4", "use1-az1"))},
		[]openapiclient.VpcRegionSpec{vpcRegionSpec("us-east-1", "10.231.0.0/24", []string{"use1-az4", "use1-az1"}, nil)},
		[]openapiclient.VpcRegionSpec{vpcRegionSpec("us-east-1", "10.231.0.0/24", nil, zones)},
	)
	requireRegions(t, state.RegionCIDRInfo, []VPCRegionInfo{{
		Region:  types.StringValue("us-east-1"),
		CIDR:    types.StringValue("10.231.0.0/24"),
		ZoneIDs: zoneIDsValue("use1-az4", "use1-az1"),
		Zones:   vpcZonesValue(zones),
	}})
	if state.VPCID.ValueString() != testVpcID || state.ExternalVPCID.ValueString() != "vpc-0123" {
		t.Errorf("got vpc_id %v and external_vpc_id %v", state.VPCID, state.ExternalVPCID)
	}
}

// Without zone_ids, which Terraform then plans unknown, the request carries none, as before, and
// both zone attributes are null.
func TestCreateVPCWithoutZoneIDs(t *testing.T) {
	state, _ := createVPC(t, "AWS",
		[]VPCRegionInfo{plannedRegion("us-east-1", "10.231.0.0/24", types.ListUnknown(types.StringType))},
		[]openapiclient.VpcRegionSpec{vpcRegionSpec("us-east-1", "10.231.0.0/24", nil, nil)},
		[]openapiclient.VpcRegionSpec{vpcRegionSpec("us-east-1", "10.231.0.0/24", nil, nil)},
	)
	requireRegions(t, state.RegionCIDRInfo, []VPCRegionInfo{{
		Region:  types.StringValue("us-east-1"),
		CIDR:    types.StringValue("10.231.0.0/24"),
		ZoneIDs: types.ListNull(types.StringType),
		Zones:   types.ListNull(vpcZoneObjectType),
	}})
}

// The regions keep their configured order although the API returns them sorted and the planned
// zone_ids and zones are unknown: a different order would be an inconsistent result after apply.
func TestCreateVPCKeepsConfiguredRegionOrder(t *testing.T) {
	state, _ := createVPC(t, "GCP",
		[]VPCRegionInfo{
			plannedRegion("us-west2", "10.9.0.0/24", types.ListUnknown(types.StringType)),
			plannedRegion("europe-central2", "10.231.0.0/24", types.ListUnknown(types.StringType)),
		},
		[]openapiclient.VpcRegionSpec{
			vpcRegionSpec("us-west2", "10.9.0.0/24", nil, nil),
			vpcRegionSpec("europe-central2", "10.231.0.0/24", nil, nil),
		},
		[]openapiclient.VpcRegionSpec{
			vpcRegionSpec("europe-central2", "10.231.0.0/24", nil, nil),
			vpcRegionSpec("us-west2", "10.9.0.0/24", nil, nil),
		},
	)
	requireRegions(t, state.RegionCIDRInfo, []VPCRegionInfo{
		{Region: types.StringValue("us-west2"), CIDR: types.StringValue("10.9.0.0/24"), ZoneIDs: types.ListNull(types.StringType), Zones: types.ListNull(vpcZoneObjectType)},
		{Region: types.StringValue("europe-central2"), CIDR: types.StringValue("10.231.0.0/24"), ZoneIDs: types.ListNull(types.StringType), Zones: types.ListNull(vpcZoneObjectType)},
	})
}

// A read, as on import, gives zone_ids from the zones the API returns, in their order: the API
// never returns zone_ids.
func TestVPCRegionInfoFromSpec(t *testing.T) {
	zones := zoneMappings("use1-az4", "us-east-1a", "use1-az1", "us-east-1b")
	got := vpcRegionInfoFromSpec(vpcRegionSpec("us-east-1", "10.231.0.0/24", nil, zones))
	requireRegions(t, []VPCRegionInfo{got}, []VPCRegionInfo{{
		Region:  types.StringValue("us-east-1"),
		CIDR:    types.StringValue("10.231.0.0/24"),
		ZoneIDs: zoneIDsValue("use1-az4", "use1-az1"),
		Zones:   vpcZonesValue(zones),
	}})

	got = vpcRegionInfoFromSpec(vpcRegionSpec("us-east-1", "10.231.0.0/24", nil, nil))
	if !got.ZoneIDs.IsNull() || !got.Zones.IsNull() {
		t.Errorf("got zone_ids %v and zones %v for zones Aeon chose, want both null", got.ZoneIDs, got.Zones)
	}
}

func TestKeepRegionOrder(t *testing.T) {
	zones := vpcZonesValue(zoneMappings("use1-az4", "us-east-1a"))
	read := []VPCRegionInfo{
		{Region: types.StringValue("a"), CIDR: types.StringValue("10.0.0.0/24"), ZoneIDs: types.ListNull(types.StringType), Zones: types.ListNull(vpcZoneObjectType)},
		{Region: types.StringValue("b"), CIDR: types.StringValue("10.1.0.0/24"), ZoneIDs: zoneIDsValue("use1-az4"), Zones: zones},
	}
	reversed := []VPCRegionInfo{
		plannedRegion("b", "10.1.0.0/24", zoneIDsValue("use1-az4")),
		plannedRegion("a", "10.0.0.0/24", types.ListNull(types.StringType)),
	}

	t.Run("same regions keep the prior order with the read zones", func(t *testing.T) {
		requireRegions(t, keepRegionOrder(read, reversed), []VPCRegionInfo{read[1], read[0]})
	})
	t.Run("other zone_ids give the regions as read", func(t *testing.T) {
		prior := []VPCRegionInfo{plannedRegion("b", "10.1.0.0/24", zoneIDsValue("use1-az1")), reversed[1]}
		requireRegions(t, keepRegionOrder(read, prior), read)
	})
	t.Run("another cidr gives the regions as read", func(t *testing.T) {
		prior := []VPCRegionInfo{reversed[0], plannedRegion("a", "10.9.0.0/24", types.ListNull(types.StringType))}
		requireRegions(t, keepRegionOrder(read, prior), read)
	})
	t.Run("another number of regions gives the regions as read", func(t *testing.T) {
		requireRegions(t, keepRegionOrder(read, reversed[:1]), read)
	})
	t.Run("no regions on either side keep the prior value", func(t *testing.T) {
		if got := keepRegionOrder([]VPCRegionInfo{}, nil); got != nil {
			t.Errorf("got %v, want nil", got)
		}
	})
}

func vpcConfig(cloud interface{}, region map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"name":             "test-vpc",
		"cloud":            cloud,
		"region_cidr_info": []map[string]interface{}{region},
	}
}

func TestVPCZoneIDsValidation(t *testing.T) {
	cases := []struct {
		name    string
		flag    bool
		config  map[string]interface{}
		wantErr string
	}{
		{"flag off", false, vpcConfig("AWS", map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{"use1-az1"}}), "YBM_FF_AWS_VPC_ZONE_IDS=true"},
		{"not AWS", true, vpcConfig("GCP", map[string]interface{}{"region": "us-west2", "cidr": "10.231.0.0/24", "zone_ids": []string{"use1-az1"}}), "supported only for AWS"},
		{"empty", true, vpcConfig("AWS", map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{}}), "at least 1"},
		{"repeated", true, vpcConfig("AWS", map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{"use1-az1", "use1-az1"}}), "duplicate"},
		{"zone name", true, vpcConfig("AWS", map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{"us-east-1a"}}), "not a zone name"},
		{"upper case", true, vpcConfig("AWS", map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{"USE1-AZ1"}}), "not a zone name"},
		{"valid", true, vpcConfig("AWS", map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{"use1-az4", "use1-az1"}}), ""},
		{"unknown cloud", true, vpcConfig(unknown{}, map[string]interface{}{"region": "us-east-1", "cidr": "10.231.0.0/24", "zone_ids": []string{"use1-az1"}}), ""},
		{"no zone_ids with the flag off", false, vpcConfig("GCP", map[string]interface{}{"region": "us-west2", "cidr": "10.231.0.0/24"}), ""},
	}
	h := newTfHarness(t)
	prior := tftypes.NewValue(h.resourceType("ybm_vpc"), nil)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.flag {
				t.Setenv("YBM_FF_AWS_VPC_ZONE_IDS", "true")
			} else {
				t.Setenv("YBM_FF_AWS_VPC_ZONE_IDS", "")
			}
			res := h.with(t).plan("ybm_vpc", prior, c.config)
			if c.wantErr == "" {
				if hasErrors(res.diags) {
					t.Fatalf("unexpected errors: %s", diagText(res.diags))
				}
				return
			}
			if !hasErrors(res.diags) || !strings.Contains(diagText(res.diags), c.wantErr) {
				t.Fatalf("got %q, want an error containing %q", diagText(res.diags), c.wantErr)
			}
		})
	}
}
