/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/yugabyte/terraform-provider-ybm/managed/util"
)

// isGcpOrAzure reports whether the API may return disk IOPS that nobody asked for. On AWS every
// node has had IOPS from the start; on GCP and Azure the API reports none (0 in state) until it
// records the IOPS of a node's disk, which need not follow the rules for IOPS a user sets.
func isGcpOrAzure(cloud string) bool {
	return cloud == "GCP" || cloud == "AZURE"
}

// checkDiskIops returns why the planned disk IOPS are invalid, or "". On GCP and Azure, IOPS equal
// to current, the region's value in state (null when it has none), are not checked: the API reports
// values such as 4500, and accepts them back unchanged.
func checkDiskIops(cloud, tier string, planned, current types.Int64) string {
	if planned.IsNull() || planned.IsUnknown() {
		return ""
	}
	if isGcpOrAzure(cloud) && planned.Equal(current) {
		return ""
	}
	_, message := util.IsDiskIopsValid(cloud, tier, planned.ValueInt64())
	return message
}

// checkReadReplicaDiskIops checks the disk IOPS of GCP and Azure read replicas. Those of AWS read
// replicas are left to the API.
func checkReadReplicaDiskIops(planned, current []ReadReplicaInfo) diag.Diagnostics {
	var diags diag.Diagnostics
	currentIops := map[string]types.Int64{}
	for _, replica := range current {
		currentIops[replica.Region.ValueString()] = replica.NodeConfig.DiskIops
	}
	for _, replica := range planned {
		cloud, region := replica.CloudType.ValueString(), replica.Region.ValueString()
		if !isGcpOrAzure(cloud) {
			continue
		}
		if message := checkDiskIops(cloud, "PAID", replica.NodeConfig.DiskIops, currentIops[region]); message != "" {
			diags.AddError("Invalid disk IOPS in "+region, message)
		}
	}
	return diags
}

// settleDiskIops compares the disk IOPS a GCP or Azure apply planned with those the API returned,
// and gives the value to keep in state. Terraform fails an apply whose result differs from its
// plan with an error that blames the provider, and taints a resource it has just created.
//
//   - disk_iops = 0 sends no IOPS, so the API picks them. State keeps the 0, with a warning.
//   - Any other difference means that the API ignored the requested IOPS, as older versions of it
//     do for existing nodes while custom disk IOPS are not enabled for the account. That is an error.
func settleDiskIops(diags *diag.Diagnostics, cloud, where string, planned, actual types.Int64) types.Int64 {
	if !isGcpOrAzure(cloud) || planned.IsNull() || planned.IsUnknown() || planned.Equal(actual) {
		return actual
	}
	if planned.ValueInt64() == 0 {
		diags.AddWarning("disk_iops = 0 has no effect in "+where,
			fmt.Sprintf("The nodes have %d disk IOPS. Remove disk_iops from the configuration to accept that value. "+
				"Until then, Terraform shows a difference on every plan.", actual.ValueInt64()))
		return planned
	}
	diags.AddError("Disk IOPS not applied in "+where,
		fmt.Sprintf("disk_iops = %d was requested, but YugabyteDB Aeon kept %d. Custom disk IOPS on %s may not be enabled for your account.",
			planned.ValueInt64(), actual.ValueInt64(), cloud))
	return actual
}

// settleClusterDiskIops applies settleDiskIops to a cluster read back after a create or update.
func settleClusterDiskIops(diags *diag.Diagnostics, plan Cluster, cluster *Cluster) {
	cloud := cluster.CloudType.ValueString()
	if plan.NodeConfig != nil && cluster.NodeConfig != nil {
		cluster.NodeConfig.DiskIops = settleDiskIops(diags, cloud, "node_config", plan.NodeConfig.DiskIops, cluster.NodeConfig.DiskIops)
	}
	planned := regionInfoByRegion(plan.ClusterRegionInfo)
	for i, region := range cluster.ClusterRegionInfo {
		name := region.Region.ValueString()
		if p, ok := planned[name]; ok {
			cluster.ClusterRegionInfo[i].DiskIops = settleDiskIops(diags, cloud, name, p.DiskIops, region.DiskIops)
		}
	}
}

// settleReadReplicaDiskIops applies settleDiskIops to read replicas read back after a create or
// update.
func settleReadReplicaDiskIops(diags *diag.Diagnostics, planned, actual []ReadReplicaInfo) {
	plannedIops := map[string]types.Int64{}
	for _, replica := range planned {
		plannedIops[replica.Region.ValueString()] = replica.NodeConfig.DiskIops
	}
	for i, replica := range actual {
		region := replica.Region.ValueString()
		if p, ok := plannedIops[region]; ok {
			actual[i].NodeConfig.DiskIops = settleDiskIops(diags, replica.CloudType.ValueString(), region, p, replica.NodeConfig.DiskIops)
		}
	}
}

// planReadReplicaDiskIops makes disk_iops unknown for the GCP and Azure read replicas that do not
// configure it, when the plan changes something. The schema's plan modifier fills in the prior
// value at the same list index instead, which is wrong once the API reports IOPS: adding a region
// in front of another would request the other region's IOPS for it, and a resize can give a node
// with no IOPS a disk that has them. An unknown value is not sent, so each region keeps its own.
func planReadReplicaDiskIops(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() || req.Plan.Raw.Equal(req.State.Raw) {
		return
	}
	var replicas types.List
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("read_replicas_info"), &replicas)...)
	if resp.Diagnostics.HasError() || replicas.IsNull() || replicas.IsUnknown() {
		return
	}
	for i := range replicas.Elements() {
		replica := path.Root("read_replicas_info").AtListIndex(i)
		iops := replica.AtName("node_config").AtName("disk_iops")
		var cloud types.String
		var configured, planned types.Int64
		resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, replica.AtName("cloud_type"), &cloud)...)
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, iops, &configured)...)
		resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, iops, &planned)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if isGcpOrAzure(cloud.ValueString()) && configured.IsNull() && !planned.IsNull() && !planned.IsUnknown() {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, iops, types.Int64Unknown())...)
		}
	}
}
