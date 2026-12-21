/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	gomock "github.com/golang/mock/gomock"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	mocks "github.com/yugabyte/terraform-provider-ybm/mock_yugabytedb_managed_go_client_internal"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

// readVPCZoneIDs reads ybm_vpc_zone_ids for region, with the API answering the zone IDs request
// with data or err.
func readVPCZoneIDs(t *testing.T, region string, data *openapiclient.AwsVpcZoneIdsData, err error) *datasource.ReadResponse {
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
	d := dataVPCZoneIDsType{p: provider{configured: true, client: apiClient}}
	httpOK := &http.Response{Status: "200 OK", StatusCode: 200}

	accountRequest := getCurrentAccountRequest(ctx, cfg, mockAccountApi)
	mockAccountApi.EXPECT().GetCurrentAccount(ctx).Return(*accountRequest).AnyTimes()
	mockAccountApi.EXPECT().GetCurrentAccountExecute(*accountRequest).Return(*getCurrentAccountResponse(testVpcAccountID, testVpcProjectID), httpOK, nil).AnyTimes()

	testClient := openapiclient.NewAPIClient(cfg)
	request := testClient.NetworkApi.ListAwsVpcZoneIds(ctx, testVpcAccountID, testVpcProjectID, region)
	request.ApiService = mockNetworkApi
	response := openapiclient.NewAwsVpcZoneIdsResponse()
	if data != nil {
		response.SetData(*data)
	}
	mockNetworkApi.EXPECT().ListAwsVpcZoneIds(ctx, testVpcAccountID, testVpcProjectID, region).Return(request).Times(1)
	mockNetworkApi.EXPECT().ListAwsVpcZoneIdsExecute(request).Return(*response, nil, err).Times(1)

	schemaResp := &datasource.SchemaResponse{}
	d.Schema(ctx, datasource.SchemaRequest{}, schemaResp)
	s := schemaResp.Schema
	objType := s.Type().TerraformType(ctx).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	vals["region"] = tftypes.NewValue(tftypes.String, region)
	req := datasource.ReadRequest{Config: tfsdk.Config{Schema: s, Raw: tftypes.NewValue(objType, vals)}}
	resp := &datasource.ReadResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(objType, nil)}}

	d.Read(ctx, req, resp)
	return resp
}

// The zones keep the server's order, which is not sorted, and come with the most that can be
// chosen.
func TestReadVPCZoneIDs(t *testing.T) {
	zones := zoneMappings("use1-az4", "us-east-1a", "use1-az1", "us-east-1b", "use1-az2", "us-east-1c")
	resp := readVPCZoneIDs(t, "us-east-1", openapiclient.NewAwsVpcZoneIdsData(zones, 3), nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics)
	}
	var got VPCZoneIDs
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("state: %v", diags)
	}
	if got.Region.ValueString() != "us-east-1" || got.AccountID.ValueString() != testVpcAccountID || got.ProjectID.ValueString() != testVpcProjectID {
		t.Errorf("got region %v, account %v and project %v", got.Region, got.AccountID, got.ProjectID)
	}
	if !got.Zones.Equal(vpcZonesValue(zones)) {
		t.Errorf("got zones %v, want %v in that order", got.Zones, vpcZonesValue(zones))
	}
	if got.MaxZones.ValueInt64() != 3 {
		t.Errorf("got max_zones %v, want 3", got.MaxZones)
	}
}

func TestReadVPCZoneIDsError(t *testing.T) {
	resp := readVPCZoneIDs(t, "us-east-1", nil, errors.New("400 Bad Request"))
	if !resp.Diagnostics.HasError() {
		t.Fatal("got no error")
	}
	if summary := resp.Diagnostics.Errors()[0].Summary(); !strings.Contains(summary, "us-east-1") {
		t.Errorf("got summary %q, want it to name the region", summary)
	}
}

func dataSourceNames(t *testing.T) map[string]bool {
	t.Helper()
	ctx := context.Background()
	names := map[string]bool{}
	for _, newDataSource := range (&provider{}).DataSources(ctx) {
		resp := &datasource.MetadataResponse{}
		newDataSource().Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: "ybm"}, resp)
		names[resp.TypeName] = true
	}
	return names
}

func TestVPCZoneIDsDataSourceIsFeatureFlagged(t *testing.T) {
	t.Setenv("YBM_FF_AWS_VPC_ZONE_IDS", "")
	if dataSourceNames(t)["ybm_vpc_zone_ids"] {
		t.Error("ybm_vpc_zone_ids is registered with the feature flag off")
	}
	t.Setenv("YBM_FF_AWS_VPC_ZONE_IDS", "true")
	if !dataSourceNames(t)["ybm_vpc_zone_ids"] {
		t.Error("ybm_vpc_zone_ids is not registered with the feature flag on")
	}
	// The provider server serves its schema, which the framework validates.
	schemas, err := newTfHarness(t).srv.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil || hasErrors(schemas.Diagnostics) {
		t.Fatalf("schema: %v %s", err, diagText(schemas.Diagnostics))
	}
	if _, ok := schemas.DataSourceSchemas["ybm_vpc_zone_ids"]; !ok {
		t.Error("the provider serves no schema for ybm_vpc_zone_ids")
	}
}
