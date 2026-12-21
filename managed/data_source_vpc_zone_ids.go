/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

package managed

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func (r *dataVPCZoneIDsType) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: `The data source to fetch the availability zone IDs that can be chosen for a dedicated AWS VPC in a region, for the zone_ids of a ybm_vpc.`,
		Attributes: map[string]schema.Attribute{
			"account_id": schema.StringAttribute{
				Description: "The ID of the account.",
				Computed:    true,
			},
			"project_id": schema.StringAttribute{
				Description: "The ID of the project.",
				Computed:    true,
			},
			"region": schema.StringAttribute{
				Description: "The AWS region, for example us-east-1.",
				Required:    true,
			},
			"zones": schema.ListNestedAttribute{
				Description: "The availability zones that can be chosen, in YugabyteDB Aeon's order, as the zone ID and the zone name in YugabyteDB Aeon's AWS account.",
				Computed:    true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"zone_id": schema.StringAttribute{
							Description: vpcZoneIDDescription,
							Computed:    true,
						},
						"zone_name": schema.StringAttribute{
							Description: vpcZoneNameDescription,
							Computed:    true,
						},
					},
				},
			},
			"max_zones": schema.Int64Attribute{
				Description: "The most availability zone IDs that can be chosen for one VPC in this region.",
				Computed:    true,
			},
		},
	}
}

func newDataSourceVPCZoneIDs() datasource.DataSource {
	return &dataVPCZoneIDsType{}
}

func (r *dataVPCZoneIDsType) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vpc_zone_ids"
}

func (r *dataVPCZoneIDsType) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	r.p = configuredProvider(req.ProviderData)
}

type dataVPCZoneIDsType struct {
	p provider
}

func (r dataVPCZoneIDsType) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if !r.p.configured {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The provider wasn't configured before being applied, likely because it depends on an unknown value from another resource.",
		)
		return
	}

	var config VPCZoneIDs
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	apiClient := r.p.client
	accountId, getAccountOK, message := getAccountId(ctx, apiClient)
	if !getAccountOK {
		resp.Diagnostics.AddError("Unable to get account ID", message)
		return
	}
	projectId, getProjectOK, message := getProjectId(ctx, apiClient, accountId)
	if !getProjectOK {
		resp.Diagnostics.AddError("Unable to get the project ID", message)
		return
	}

	region := config.Region.ValueString()
	zoneIdsResp, response, err := apiClient.NetworkApi.ListAwsVpcZoneIds(ctx, accountId, projectId, region).Execute()
	if err != nil {
		resp.Diagnostics.AddError("Unable to get the availability zone IDs for region "+region, getErrorMessage(response, err))
		return
	}
	data := zoneIdsResp.GetData()

	resp.Diagnostics.Append(resp.State.Set(ctx, &VPCZoneIDs{
		AccountID: types.StringValue(accountId),
		ProjectID: types.StringValue(projectId),
		Region:    types.StringValue(region),
		// In the server's order, which is not sorted.
		Zones:    vpcZonesValue(data.GetZones()),
		MaxZones: types.Int64Value(int64(data.GetMaxZones())),
	})...)
}
