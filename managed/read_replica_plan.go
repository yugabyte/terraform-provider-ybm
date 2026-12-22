/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// planReadReplicasByRegion plans the computed attributes that a read replica does not configure
// with the values its region has in state, wherever the region was in the list. Those of a new
// region stay unknown, except cloud_type.
func planReadReplicasByRegion(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() || req.Plan.Raw.Equal(req.State.Raw) {
		return
	}
	list := path.Root("read_replicas_info")
	var prior []ReadReplicaInfo
	var replicas types.List
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, list, &prior)...)
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, list, &replicas)...)
	if resp.Diagnostics.HasError() || replicas.IsNull() || replicas.IsUnknown() {
		return
	}

	priorByRegion := map[string]ReadReplicaInfo{}
	clouds := map[types.String]bool{}
	for _, replica := range prior {
		priorByRegion[replica.Region.ValueString()] = replica
		clouds[replica.CloudType] = true
	}

	for i := range replicas.Elements() {
		at := list.AtListIndex(i)
		// keep plans the prior value for an attribute that is unknown because it is not configured.
		keep := func(p path.Path, value attr.Value) {
			var configured, planned attr.Value
			resp.Diagnostics.Append(req.Config.GetAttribute(ctx, p, &configured)...)
			resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, p, &planned)...)
			if !resp.Diagnostics.HasError() && configured.IsNull() && planned.IsUnknown() && !value.IsNull() {
				resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p, value)...)
			}
		}

		var region types.String
		resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, at.AtName("region"), &region)...)
		if resp.Diagnostics.HasError() {
			return
		}
		replica, ok := priorByRegion[region.ValueString()]
		if !ok {
			// The API needs a cloud: use the one the other regions have, if they share it.
			if len(clouds) == 1 {
				keep(at.AtName("cloud_type"), prior[0].CloudType)
			}
			continue
		}
		keep(at.AtName("cloud_type"), replica.CloudType)
		keep(at.AtName("vpc_id"), replica.VPCID)
		keep(at.AtName("vpc_name"), replica.VPCName)
		keep(at.AtName("multi_zone"), replica.MultiZone)
		keep(at.AtName("endpoint"), replica.Endpoint)
		keep(at.AtName("node_config").AtName("disk_iops"), replica.NodeConfig.DiskIops)
	}
}
