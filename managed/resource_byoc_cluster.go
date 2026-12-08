/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	retry "github.com/sethvargo/go-retry"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

const (
	byocEnvironmentPending = "PENDING"
	byocEnvironmentReady   = "READY"
)

// Environment states in which the agent will never act on desired state.
var byocInactiveStates = map[string]string{
	"SUSPENDED":    "it is suspended",
	"DRAINING":     "it is draining",
	"DEREGISTERED": "it is deregistered",
}

func ampStoragePoolAttribute(description string, required bool) schema.Attribute {
	return schema.StringAttribute{
		Description:   description,
		Required:      required,
		Optional:      !required,
		Validators:    []validator.String{stringvalidator.RegexMatches(ampNamePattern, ampNameRule)},
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
	}
}

func (r *resourceByocCluster) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attributes := ampClusterAttributes()
	attributes["environment_id"] = schema.StringAttribute{
		Description:   "The ID of the BYOC environment to create the cluster in. " + ampClusterFixed,
		Required:      true,
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
	}
	attributes["storage_pool"] = ampStoragePoolAttribute(
		"The name of the storage pool to create the cluster in, such as a ybm_amp_byoc_storage_pool's name. "+ampClusterFixed, true)
	resp.Schema = schema.Schema{
		Description: `The resource to create a PostgreSQL cluster in a storage pool of a BYOC environment registered with ybm_amp_byoc_environment. ` +
			`The cluster is created with its main branch once the environment's agent picks it up. ` +
			`Connect to it through a ybm_amp_endpoint on main with role read_write, and add branches with ybm_amp_branch.`,
		Attributes: attributes,
	}
}

func newResourceByocCluster() resource.Resource {
	return &resourceByocCluster{}
}

func (r *resourceByocCluster) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_amp_byoc_cluster"
}

func (r *resourceByocCluster) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.p = configuredProvider(req.ProviderData)
}

type resourceByocCluster struct {
	p provider
}

func byocDesiredPath(environmentId string) string {
	return "/environments/" + url.PathEscape(environmentId) + "/desired"
}

// byocDesiredState is an environment's desired state as YCP returned it.
type byocDesiredState struct {
	Resources []ampResource `json:"resources"`
	// Version is the concurrency token of the set: a replace sends it back as expected_version and
	// is refused with a 409 when the set has changed since. It is empty when YCP does not return one.
	Version string `json:"version"`
}

func readByocDesired(ctx context.Context, apiClient *openapiclient.APIClient, accountId string, environmentId string) (byocDesiredState, error) {
	var desired byocDesiredState
	data, err := ycpDo(ctx, apiClient, http.MethodGet, accountId, byocDesiredPath(environmentId), nil, nil)
	if err != nil {
		return desired, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &desired); err != nil {
			return desired, fmt.Errorf("unable to parse the desired state of environment %s: %v", environmentId, err)
		}
	}
	return desired, nil
}

func getByocDesired(ctx context.Context, apiClient *openapiclient.APIClient, accountId string, environmentId string) ([]ampResource, error) {
	desired, err := readByocDesired(ctx, apiClient, accountId, environmentId)
	return desired.Resources, err
}

// setByocDesired replaces the environment's whole desired state, on condition that it is still at
// expectedVersion. An empty expectedVersion is left out, which makes the replace unconditional: a
// YCP that returns no version rejects the field it does not know.
func setByocDesired(ctx context.Context, apiClient *openapiclient.APIClient, accountId string, environmentId string, resources []ampResource, expectedVersion string) error {
	if resources == nil {
		resources = []ampResource{}
	}
	body := map[string]interface{}{"resources": resources}
	if len(resources) == 0 {
		body["allow_empty"] = true
	}
	if expectedVersion != "" {
		body["expected_version"] = expectedVersion
	}
	_, err := ycpDo(ctx, apiClient, http.MethodPost, accountId, byocDesiredPath(environmentId), nil, body)
	return err
}

// A replace that lost to another writer is redone this many times, waiting longer each time up to
// the maximum: about 20 seconds in all.
const (
	byocDesiredConflictRetries    = 8
	byocDesiredConflictMaxBackoff = 5 * time.Second
)

// A var so tests can retry without waiting.
var byocDesiredConflictBackoff = 250 * time.Millisecond

// isYcpConflict reports whether the error is a 409. From a desired-state replace it means another
// writer got in first: the set is no longer at the version sent (VERSION_CONFLICT), or the write
// lost a database conflict and was rolled back (CONCURRENT_UPDATE). Nothing was written in either
// case. A 409 from anywhere else, such as a create of what already exists, is not that.
func isYcpConflict(err error) bool {
	var apiErr *ycpError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

// updateByocDesired applies change to the environment's desired state. Desired state is replaced
// as a whole, so the read and write happen under the environment's lock, which keeps the resources
// of one apply from conflicting with each other. Other writers (the console, another workspace) are
// handled by the version: when the set changed between the read and the write, YCP refuses the
// write, and it is redone from a fresh read, so change may run more than once. Whatever the write
// depends on must be checked inside change: only that sees the state the write is applied to.
func updateByocDesired(ctx context.Context, apiClient *openapiclient.APIClient, accountId string, environmentId string, change func([]ampResource) ([]ampResource, error)) error {
	unlock := lockByocEnvironment(environmentId)
	defer unlock()

	backoff := retry.WithMaxRetries(byocDesiredConflictRetries,
		retry.WithCappedDuration(byocDesiredConflictMaxBackoff,
			retry.WithJitterPercent(20, retry.NewExponential(byocDesiredConflictBackoff))))
	// The last write YCP refused. Only that is redone and reported as a conflict with another
	// writer: a 409 the change itself returns, such as a create of what already exists, is the
	// caller's answer and goes back as it is.
	var refused error
	err := retry.Do(ctx, backoff, func(ctx context.Context) error {
		refused = nil
		current, err := readByocDesired(ctx, apiClient, accountId, environmentId)
		if err != nil {
			return err
		}
		desired, err := change(current.Resources)
		if err != nil {
			return err
		}
		err = setByocDesired(ctx, apiClient, accountId, environmentId, desired, current.Version)
		if isYcpConflict(err) {
			refused = err
			tflog.Debug(ctx, "The desired state of environment "+environmentId+" changed during the write; retrying: "+err.Error())
			return retry.RetryableError(err)
		}
		return err
	})
	// Out of retries; a cancelled apply is reported as that.
	if refused != nil && err == refused {
		return &ycpError{StatusCode: http.StatusConflict, Message: fmt.Sprintf(
			"the desired state of environment %s kept changing while it was written (%d attempts), so nothing was written; "+
				"another client is writing to the environment, apply again once it is done. Last response: %v",
			environmentId, byocDesiredConflictRetries+1, err)}
	}
	return err
}

func mustMarshal(v interface{}) json.RawMessage {
	if raw, ok := v.(json.RawMessage); ok {
		return raw
	}
	b, _ := json.Marshal(v)
	return b
}

// byocEnvironmentPendingTimeout is how long a resource waits for an environment that is still
// PENDING, which is one whose agent was never installed. It is far shorter than an AMP operation
// may take: an agent installed in the same apply reports within minutes, and one that was never
// installed should fail the apply, not hold it for an hour. A var so tests can time out without
// waiting.
var byocEnvironmentPendingTimeout = 10 * time.Minute

// waitForActiveByocEnvironment waits for the environment to become READY, so the environment, the
// agent's install and the cluster can all come from one apply. It fails at once for an environment
// whose agent will never act on desired state, and after byocEnvironmentPendingTimeout for one
// that is still PENDING. Once the environment has left PENDING its agent is bringing it up, which
// may take as long as any AMP operation.
func waitForActiveByocEnvironment(ctx context.Context, apiClient *openapiclient.APIClient, accountId string, environmentId string) error {
	what := "environment " + environmentId + " to become " + byocEnvironmentReady
	started := time.Now()
	return ampPoll(ctx, what, func(ctx context.Context) (string, error) {
		env, err := getByocEnvironment(ctx, apiClient, accountId, environmentId)
		if err != nil {
			return "", err
		}
		if reason, inactive := byocInactiveStates[env.State]; inactive {
			return "", fmt.Errorf("environment %s is %s: %s", environmentId, env.State, reason)
		}
		if env.State == byocEnvironmentPending {
			status := fmt.Sprintf("environment %s is %s, so its agent has not reported yet. Install the agent with the environment's install_hint, "+
				"or make this resource depend on the one that installs it, and apply again", environmentId, env.State)
			if time.Since(started) >= byocEnvironmentPendingTimeout {
				return "", fmt.Errorf("timed out after %v waiting for %s; last status: %s", byocEnvironmentPendingTimeout, what, status)
			}
			return status, nil
		}
		if env.State != byocEnvironmentReady {
			return fmt.Sprintf("environment %s is %s, not %s", environmentId, env.State, byocEnvironmentReady), nil
		}
		return "", nil
	})
}

func byocClusterConfigFromPlan(plan ByocCluster, prior *ByocCluster) ampClusterConfig {
	priorPg := types.MapNull(types.StringType)
	if prior != nil {
		priorPg = prior.BranchPgSettings
	}
	return newAmpClusterConfig(plan.PgVersion, plan.Engine, plan.BranchPgSettings, plan.BranchExtensions, priorPg)
}

func (r resourceByocCluster) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	modifyAmpClusterPlan(ctx, req, resp, "environment_id", "storage_pool")
}

func (r resourceByocCluster) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if !r.p.configured {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The provider wasn't configured before being applied, likely because it depends on an unknown value from another resource.",
		)
		return
	}

	var plan ByocCluster
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountId, getAccountOK, message := getAccountId(ctx, r.p.client)
	if !getAccountOK {
		resp.Diagnostics.AddError("Unable to get account ID", message)
		return
	}
	environmentId := plan.EnvironmentID.ValueString()
	clusterName := plan.ClusterName.ValueString()
	if err := waitForActiveByocEnvironment(ctx, r.p.client, accountId, environmentId); err != nil {
		resp.Diagnostics.AddError("Environment "+environmentId+" cannot run clusters", err.Error())
		return
	}

	scope := newAmpScope(r.p.client, accountId, environmentId, plan.StoragePool.ValueString())
	created, createErr := createAmpCluster(ctx, scope, "", clusterName, byocClusterConfigFromPlan(plan, nil))
	if !created {
		resp.Diagnostics.AddError("Unable to create cluster "+clusterName, createErr.Error())
		return
	}
	// The cluster exists from here on, so its state is saved even when the create did not finish:
	// Terraform then marks it tainted rather than losing track of it.
	cluster, found, err := resourceByocClusterRead(ctx, scope, clusterName, plan)
	err = requireAmpFound(found, err, "cluster "+clusterName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of cluster "+clusterName, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &cluster)...)
	if createErr != nil {
		resp.Diagnostics.AddError("Unable to create cluster "+clusterName, createErr.Error())
	}
}

func resourceByocClusterRead(ctx context.Context, scope ampScope, clusterName string, prior ByocCluster) (cluster ByocCluster, found bool, err error) {
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return cluster, false, err
	}
	status, ok, err := readAmpCluster(snap[0].Desired, snap[0].Observed, scope.pool(), clusterName)
	if err != nil || !ok {
		return cluster, ok, err
	}
	cluster = ByocCluster{
		AccountID:        types.StringValue(scope.accountId),
		EnvironmentID:    types.StringValue(scope.environmentId),
		StoragePool:      types.StringValue(scope.pool()),
		ClusterName:      types.StringValue(clusterName),
		PgVersion:        tfInt64(status.Config.PgVersion),
		Engine:           tfString(status.Config.Engine),
		BranchPgSettings: mapToTf(derefMap(status.Config.BranchPgSettings), prior.BranchPgSettings),
		BranchExtensions: stringsToTf(ampKeptExtensions(status.Config.BranchExtensions, prior.BranchExtensions), prior.BranchExtensions),
		BranchID:         tfString(status.BranchID),
		BranchState:      tfString(status.BranchState),
		ForceDestroy:     prior.ForceDestroy,
		ClusterID:        tfString(status.ClusterID),
		State:            tfString(status.State),
	}
	return cluster, true, nil
}

func (r resourceByocCluster) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ByocCluster
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountId := state.AccountID.ValueString()
	if accountId == "" {
		var ok bool
		var message string
		accountId, ok, message = getAccountId(ctx, r.p.client)
		if !ok {
			resp.Diagnostics.AddError("Unable to get account ID", message)
			return
		}
	}

	scope := newAmpScope(r.p.client, accountId, state.EnvironmentID.ValueString(), state.StoragePool.ValueString())
	// Until its first apply, an imported cluster takes main's settings and all its extensions from AMP.
	imported := ampImported(ctx, req.Private)
	if imported {
		state.BranchPgSettings, state.BranchExtensions = ampEmptyMap(), ampAllExtensions
	}
	cluster, found, err := resourceByocClusterRead(ctx, scope, state.ClusterName.ValueString(), state)
	if isYcpNotFound(err) || (err == nil && !found) {
		tflog.Warn(ctx, "Cluster "+state.ClusterName.ValueString()+" no longer exists; removing it from state")
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of cluster "+state.ClusterName.ValueString(), err.Error())
		return
	}
	if imported {
		cluster.BranchPgSettings, cluster.BranchExtensions = ampImportedMap(cluster.BranchPgSettings), ampImportedStrings(cluster.BranchExtensions)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &cluster)...)
}

func (r resourceByocCluster) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ByocCluster
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	scope := newAmpScope(r.p.client, state.AccountID.ValueString(), state.EnvironmentID.ValueString(), state.StoragePool.ValueString())
	clusterName := state.ClusterName.ValueString()
	// The agent will never act on a change to an environment that is not READY, so this fails at
	// once rather than after the whole wait.
	if err := waitForActiveByocEnvironment(ctx, r.p.client, scope.accountId, scope.environmentId); err != nil {
		resp.Diagnostics.AddError("Environment "+scope.environmentId+" cannot run clusters", err.Error())
		return
	}
	if err := updateAmpCluster(ctx, scope, "", clusterName, byocClusterConfigFromPlan(plan, &state)); err != nil {
		resp.Diagnostics.AddError("Unable to update cluster "+clusterName, err.Error())
		return
	}
	if err := waitForAmp(ctx, scope, ampClusterTargets(scope.pool(), clusterName)); err != nil {
		err = ampWithdrawRefused(ctx, scope, "", clusterName, ampDefaultBranch, err)
		resp.Diagnostics.AddError("Cluster "+clusterName+" did not converge", err.Error())
		return
	}
	cluster, found, err := resourceByocClusterRead(ctx, scope, clusterName, plan)
	err = requireAmpFound(found, err, "cluster "+clusterName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of cluster "+clusterName, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, ampImportedKey, nil)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &cluster)...)
}

func (r resourceByocCluster) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ByocCluster
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	scope := newAmpScope(r.p.client, state.AccountID.ValueString(), state.EnvironmentID.ValueString(), state.StoragePool.ValueString())
	clusterName := state.ClusterName.ValueString()
	// The agent garbage-collects what desired state no longer declares.
	err := deleteAmpCluster(ctx, scope, "", clusterName, boolValue(state.ForceDestroy))
	if err != nil && !isYcpNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete cluster "+clusterName, err.Error())
		return
	}
	resp.State.RemoveResource(ctx)
}

// ImportState imports a cluster by "<environment_id>/<storage_pool>/<cluster_name>".
func (r resourceByocCluster) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Expected <environment_id>/<storage_pool>/<cluster_name>, got "+req.ID)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("environment_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("storage_pool"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("cluster_name"), parts[2])...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, ampImportedKey, []byte("true"))...)
}
