/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/yugabyte/terraform-provider-ybm/managed/fflags"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

const autoscalerDriftWarningSummary = "Set ignore_num_nodes_changes to avoid Terraform drift"
const enableIgnoreNumNodesWithDriftErrorSummary = "Cannot enable ignore_num_nodes_changes while node-count drift exists"
const disableIgnoreNumNodesWithDriftErrorSummary = "Cannot disable ignore_num_nodes_changes while node-count drift exists"

func ignoreNumNodesChangesEnabled(region RegionInfo) bool {
	return !region.IgnoreNumNodesChanges.IsNull() &&
		!region.IgnoreNumNodesChanges.IsUnknown() &&
		region.IgnoreNumNodesChanges.ValueBool()
}

// plannedRegionFlags records, per cluster and region, whether the planned ybm_cluster lacks
// ignore_num_nodes_changes = true. A policy that takes its cluster_id from a ybm_cluster is planned
// after it, in the same provider process, so it can look the answer up here.
type plannedRegionFlags struct {
	mu    sync.Mutex
	lacks map[[2]string]bool
}

// record stores the planned regions of a cluster. A cluster that is about to be created has no ID
// yet and is stored under "", where a region lacks the flag if it does in any such cluster.
func (f *plannedRegionFlags) record(clusterID string, regions []RegionInfo) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lacks == nil {
		f.lacks = map[[2]string]bool{}
	}
	for _, region := range regions {
		key := [2]string{clusterID, region.Region.ValueString()}
		// An unknown flag may still turn out to be true, so it does not count as lacking.
		lacks := !region.IgnoreNumNodesChanges.IsUnknown() && !ignoreNumNodesChangesEnabled(region)
		f.lacks[key] = lacks || (clusterID == "" && f.lacks[key])
	}
}

// lacksIgnore is false for a cluster that was not planned in this run: nothing is known about its
// flag then, and that includes the apply phase of an unchanged cluster whose plan already warned.
func (f *plannedRegionFlags) lacksIgnore(clusterID, region string) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lacks[[2]string{clusterID, region}]
}

// recordPlannedRegions records the planned cluster for the policies planned after it. It is only
// advisory, so a plan whose regions cannot be decoded yet is skipped rather than reported.
func recordPlannedRegions(ctx context.Context, plan tfsdk.Plan, flags *plannedRegionFlags) {
	var clusterID types.String
	var regionList types.List
	if plan.GetAttribute(ctx, path.Root("cluster_id"), &clusterID).HasError() ||
		plan.GetAttribute(ctx, path.Root("cluster_region_info"), &regionList).HasError() ||
		regionList.IsNull() || regionList.IsUnknown() {
		return
	}
	var regions []RegionInfo
	if regionList.ElementsAs(ctx, &regions, false).HasError() {
		return
	}
	flags.record(clusterID.ValueString(), regions)
}

func addAutoscalerDriftWarning(diags *diag.Diagnostics, regions []string) {
	diags.AddWarning(
		autoscalerDriftWarningSummary,
		fmt.Sprintf(
			"When an autoscaler policy is ACTIVE, YugabyteDB Aeon may change the region's node count outside Terraform. "+
				"Set ignore_num_nodes_changes = true on the ybm_cluster cluster_region_info entry of %s so Terraform does not treat those changes as drift. "+
				"See the ybm_cluster ignore_num_nodes_changes attribute and the autoscaler-drift-handling example.",
			strings.Join(regions, ", "),
		),
	)
}

// warnIfAutoscaledWithoutIgnore warns at plan time about every region that has an ACTIVE
// autoscaler policy while its configured ignore_num_nodes_changes is not true. A policy that is
// only being activated by this plan is reported by ybm_autoscaler_policy instead.
func warnIfAutoscaledWithoutIgnore(
	ctx context.Context,
	diags *diag.Diagnostics,
	configRegions []RegionInfo,
	accountID, projectID, clusterID types.String,
	apiClient *openapiclient.APIClient,
) {
	if !fflags.IsFeatureFlagEnabled(fflags.Autoscaling) || apiClient == nil ||
		accountID.ValueString() == "" || projectID.ValueString() == "" || clusterID.ValueString() == "" {
		return
	}

	var affected []string
	for _, region := range configRegions {
		regionCode := region.Region.ValueString()
		// An unknown flag may still turn out to be true, so it is not worth a warning.
		if regionCode == "" || region.IgnoreNumNodesChanges.IsUnknown() || ignoreNumNodesChangesEnabled(region) {
			continue
		}
		policy, response, err := apiClient.AutoscalerApi.GetAutoscalerPolicy(
			ctx, accountID.ValueString(), projectID.ValueString(), clusterID.ValueString(), regionCode, "PRIMARY",
		).Execute()
		if err != nil {
			// No policy is the usual case, and an advisory warning must not fail the plan.
			if response == nil || response.StatusCode != http.StatusNotFound {
				tflog.Warn(ctx, "Unable to check the autoscaler policy for node-count drift", map[string]interface{}{
					"region": regionCode, "error": getErrorMessage(response, err)})
			}
			continue
		}
		data := policy.GetData()
		if data.GetStatus() == openapiclient.AUTOSCALERPOLICYSTATUSENUM_ACTIVE {
			affected = append(affected, regionCode)
		}
	}
	if len(affected) > 0 {
		addAutoscalerDriftWarning(diags, affected)
	}
}

func regionInfoByRegion(regions []RegionInfo) map[string]RegionInfo {
	result := make(map[string]RegionInfo, len(regions))
	for _, region := range regions {
		result[region.Region.ValueString()] = region
	}
	return result
}

// applyIgnoredNumNodesChanges keeps Terraform's managed num_nodes in state when
// ignore_num_nodes_changes is enabled, instead of writing the runtime YBM value.
// managedRegions should be state on Read and plan on Create/Update so intentional
// config changes (e.g. 3 -> 6) are persisted after apply.
func applyIgnoredNumNodesChanges(cluster *Cluster, managedRegions []RegionInfo) {
	managedByRegion := regionInfoByRegion(managedRegions)

	for i := range cluster.ClusterRegionInfo {
		regionCode := cluster.ClusterRegionInfo[i].Region.ValueString()
		managedRegion, ok := managedByRegion[regionCode]
		if !ok {
			continue
		}

		cluster.ClusterRegionInfo[i].IgnoreNumNodesChanges = managedRegion.IgnoreNumNodesChanges
		if !ignoreNumNodesChangesEnabled(managedRegion) {
			continue
		}

		cluster.ClusterRegionInfo[i].NumNodes = managedRegion.NumNodes
	}
}

// resolveNumNodesForEdit chooses the node count for a cluster edit payload.
// Explicit num_nodes changes and ignore=false both use the configured/plan value.
// When ignore remains true with no explicit num_nodes change, the live YBM count is kept.
func resolveNumNodesForEdit(planRegion RegionInfo, stateRegion RegionInfo, actualNumNodes int32) int32 {
	planIgnoreEnabled := ignoreNumNodesChangesEnabled(planRegion)
	numNodesChanged := planRegion.NumNodes.ValueInt64() != stateRegion.NumNodes.ValueInt64()
	if numNodesChanged {
		return int32(planRegion.NumNodes.ValueInt64())
	}
	if !planIgnoreEnabled {
		return int32(planRegion.NumNodes.ValueInt64())
	}
	return actualNumNodes
}

// ignoreNumNodesDriftDetail builds plan-error detail. action is "enable" or "disable".
func ignoreNumNodesDriftDetail(regionCode string, currentNodes, configuredNodes int64, action string) string {
	return fmt.Sprintf(
		"Region %s currently has %d nodes, while num_nodes is configured as %d. "+
			"Align the node counts before %sing ignore_num_nodes_changes. "+
			"To keep %d nodes, set num_nodes to %d and apply first. To use %d nodes, "+
			"resize the cluster to %d first. Then %s ignore_num_nodes_changes.",
		regionCode,
		currentNodes,
		configuredNodes,
		strings.TrimSuffix(action, "e"),
		currentNodes,
		currentNodes,
		configuredNodes,
		configuredNodes,
		action,
	)
}

// addIgnoreNumNodesDriftErrors errors when ignore_num_nodes_changes is changing and
// current nodes != configured num_nodes. For false→true, live counts come from
// refreshed state. For true→false, liveNumNodesByRegion must supply GetCluster counts.
func addIgnoreNumNodesDriftErrors(
	diags *diag.Diagnostics,
	configRegions []RegionInfo,
	stateRegions []RegionInfo,
	liveNumNodesByRegion map[string]int64,
) {
	if diags == nil {
		return
	}
	stateByRegion := regionInfoByRegion(stateRegions)
	for _, configRegion := range configRegions {
		regionCode := configRegion.Region.ValueString()
		stateRegion, ok := stateByRegion[regionCode]
		if !ok {
			continue
		}

		configIgnore := ignoreNumNodesChangesEnabled(configRegion)
		stateIgnore := ignoreNumNodesChangesEnabled(stateRegion)
		if configIgnore == stateIgnore {
			continue
		}

		configuredNodes := configRegion.NumNodes.ValueInt64()

		if !stateIgnore && configIgnore {
			currentNodes := stateRegion.NumNodes.ValueInt64()
			if currentNodes != configuredNodes {
				diags.AddError(
					enableIgnoreNumNodesWithDriftErrorSummary,
					ignoreNumNodesDriftDetail(regionCode, currentNodes, configuredNodes, "enable"),
				)
			}
			continue
		}

		currentNodes, hasLive := liveNumNodesByRegion[regionCode]
		if !hasLive {
			diags.AddError(
				disableIgnoreNumNodesWithDriftErrorSummary,
				fmt.Sprintf(
					"Unable to verify the current node count for region %s while disabling ignore_num_nodes_changes. "+
						"Retry the plan, or set num_nodes to the current YugabyteDB Aeon node count and apply while "+
						"ignore_num_nodes_changes is still enabled before disabling it.",
					regionCode,
				),
			)
			continue
		}
		if currentNodes != configuredNodes {
			diags.AddError(
				disableIgnoreNumNodesWithDriftErrorSummary,
				ignoreNumNodesDriftDetail(regionCode, currentNodes, configuredNodes, "disable"),
			)
		}
	}
}
