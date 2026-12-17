/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func (r *resourceAmpEndpoint) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attributes := ampEndpointAttributes()
	for k, v := range ampParentAttributes("Changing it forces a new endpoint.") {
		attributes[k] = v
	}
	attributes["credentials"] = ampCredentialsAttribute(
		"The credentials of a read_write endpoint. The password belongs to the cluster, not to the endpoint: the cluster's first read_write " +
			"endpoint, the one on main, sets it, and every branch forked from main and every endpoint shares it. " +
			"So set a password on the read_write endpoint on main. Each branch reports whether its read_write endpoint needs one: " +
			"where it needs none, a password on the read_write endpoint of a ybm_amp_branch is refused, since it would not be applied. " +
			"A read_only endpoint takes none.")
	attributes["pg_settings"] = ampPgSettingsAttribute("PostgreSQL settings of the endpoint, such as work_mem. A key set here overrides the same key in its branch's settings.")
	attributes["pageserver_settings"] = ampDaemonSettingsAttribute("pageserver")
	attributes["safekeeper_settings"] = ampDaemonSettingsAttribute("safekeeper")
	attributes["tolerations"] = ampTolerationsAttribute()
	attributes["topology_spread_constraints"] = ampTopologySpreadAttribute()
	attributes["branch_name"] = schema.StringAttribute{
		Description:   "The name of the branch the endpoint serves. Defaults to main. Changing it forces a new endpoint.",
		Optional:      true,
		Computed:      true,
		Validators:    []validator.String{stringvalidator.RegexMatches(ampNamePattern, ampNameRule)},
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
	}
	attributes["endpoint_name"] = ampNameAttribute("The name of the endpoint, unique within its branch. Changing it forces a new endpoint.")
	attributes["role"] = schema.StringAttribute{
		Description:   "read_write or read_only. Defaults to read_only. A branch can have at most one read_write endpoint. Changing it forces a new endpoint.",
		Optional:      true,
		Computed:      true,
		Validators:    []validator.String{stringvalidator.OneOf(ampRoleReadWrite, ampRoleReadOnly)},
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
	}
	attributes["endpoint_id"] = schema.StringAttribute{
		Description:   "The ID of the endpoint.",
		Computed:      true,
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
	}
	resp.Schema = schema.Schema{
		Description: `The resource to create an endpoint of a PostgreSQL cluster: compute that serves one branch, ` +
			`such as the cluster's read-write endpoint on main, a read-only replica, or the read-write endpoint of a ybm_amp_branch. ` +
			`Works for shared clusters (ybm_amp_cluster) and, with environment_id, BYOC clusters (ybm_amp_byoc_cluster).`,
		Attributes: attributes,
	}
}

func newResourceAmpEndpoint() resource.Resource {
	return &resourceAmpEndpoint{}
}

func (r *resourceAmpEndpoint) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_amp_endpoint"
}

func (r *resourceAmpEndpoint) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.p = configuredProvider(req.ProviderData)
}

type resourceAmpEndpoint struct {
	p provider
}

func (r resourceAmpEndpoint) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	resp.Diagnostics.Append(checkAmpParentPlan(ctx, req.Plan)...)
	account := checkAmpByocAccountPlan(ctx, r.p, req)
	resp.Diagnostics.Append(account...)
	// An account refused here is one for BYOC clusters, whose endpoints take every mode: the
	// endpoint only lacks its environment_id, and is not one of a shared cluster.
	if !account.HasError() {
		resp.Diagnostics.Append(checkAmpSharedConnectivityPlan(ctx, req)...)
	}
	resp.Diagnostics.Append(checkAmpSchedulingPlan(ctx, req)...)
	// role defaults to read_only, so an unset one is not known in the plan.
	var role types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("role"), &role)...)
	roleName := ""
	if !role.IsUnknown() {
		roleName = stringOr(role, ampRoleReadOnly)
	}
	if c, ok := ampPlanCheckFrom(ctx, req, roleName); ok {
		resp.Diagnostics.Append(c.check()...)
		if roleName == ampRoleReadWrite && !resp.Diagnostics.HasError() {
			resp.Diagnostics.Append(r.planWriterPassword(ctx, req, c)...)
		}
	}
	resp.Diagnostics.Append(planAmpMemory(ctx, req, resp)...)
}

// ampEndpointReplaceAttributes are the attributes whose change replaces an endpoint.
var ampEndpointReplaceAttributes = []string{
	"environment_id", "storage_pool", "cluster_name", "cluster_id", "branch_name", "endpoint_name", "role", "connectivity_mode",
}

// planWriterPassword makes, at plan time, the check Create makes of a new read_write endpoint's
// password, for an endpoint that is created or replaced. A replacement would otherwise destroy the
// endpoint before Create refuses the new one. Only what the branch reports now is checked: values
// not known yet, and a cluster or branch that is not there yet, are left to Create, which stays
// the final check.
func (r resourceAmpEndpoint) planWriterPassword(ctx context.Context, req resource.ModifyPlanRequest, c ampEndpointPlanCheck) diag.Diagnostics {
	var diags diag.Diagnostics
	if !r.p.configured {
		return diags
	}
	if c.Exists {
		replaced := false
		for _, name := range ampEndpointReplaceAttributes {
			var planned, prior types.String
			if req.Plan.GetAttribute(ctx, path.Root(name), &planned).HasError() || req.State.GetAttribute(ctx, path.Root(name), &prior).HasError() {
				return diags
			}
			replaced = replaced || !planned.Equal(prior)
		}
		if !replaced {
			return diags
		}
	}
	var environmentId, storagePool, clusterName, branchName, configuredClusterID types.String
	for name, v := range map[string]*types.String{
		"environment_id": &environmentId, "storage_pool": &storagePool, "cluster_name": &clusterName, "branch_name": &branchName,
	} {
		// From the configuration: an unset branch_name is not known in the plan of a new endpoint.
		if req.Config.GetAttribute(ctx, path.Root(name), v).HasError() || v.IsUnknown() {
			return diags
		}
	}
	// A cluster_id that is not known yet is that of a cluster this apply creates or replaces, so
	// what the cluster of that name reports now says nothing about it.
	if req.Config.GetAttribute(ctx, path.Root("cluster_id"), &configuredClusterID).HasError() || configuredClusterID.IsUnknown() {
		return diags
	}
	password := types.StringNull()
	if c.Credentials != nil {
		password = c.Credentials.Password
	}
	if clusterName.IsNull() || password.IsUnknown() {
		return diags
	}
	accountId, ok, message := getAccountId(ctx, r.p.client)
	if !ok {
		tflog.Debug(ctx, "Skipping the plan-time password check of the endpoint: unable to get account ID: "+message)
		return diags
	}
	scope := newAmpScope(r.p.client, accountId, stringOr(environmentId, ""), stringOr(storagePool, ""))
	snap, err := scope.snapshot(ctx)
	if err != nil {
		tflog.Debug(ctx, "Skipping the plan-time password check of the endpoint: "+err.Error())
		return diags
	}
	_, found := checkAmpWriterPassword(snap, scope.pool(), clusterName.ValueString(), stringOr(branchName, ampDefaultBranch), !password.IsNull())
	// The warning is given once, by Create.
	diags.Append(found.Errors()...)
	return diags
}

// planAmpMemory keeps an unset memory as it is unless cpu changes, when it follows the new cpu.
// Terraform would otherwise plan it as unknown on every update.
func planAmpMemory(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) diag.Diagnostics {
	var diags diag.Diagnostics
	if req.State.Raw.IsNull() {
		return diags
	}
	var configMemory, plannedCpu, priorCpu, priorMemory types.String
	diags.Append(req.Config.GetAttribute(ctx, path.Root("memory"), &configMemory)...)
	diags.Append(resp.Plan.GetAttribute(ctx, path.Root("cpu"), &plannedCpu)...)
	diags.Append(req.State.GetAttribute(ctx, path.Root("cpu"), &priorCpu)...)
	diags.Append(req.State.GetAttribute(ctx, path.Root("memory"), &priorMemory)...)
	if diags.HasError() || !configMemory.IsNull() || !plannedCpu.Equal(priorCpu) {
		return diags
	}
	diags.Append(resp.Plan.SetAttribute(ctx, path.Root("memory"), priorMemory)...)
	return diags
}

func stringOr(v types.String, fallback string) string {
	if known(v.IsNull(), v.IsUnknown()) {
		return v.ValueString()
	}
	return fallback
}

func (r resourceAmpEndpoint) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if !r.p.configured {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The provider wasn't configured before being applied, likely because it depends on an unknown value from another resource.",
		)
		return
	}
	var plan AmpEndpoint
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	clusterName := plan.ClusterName.ValueString()
	branchName := stringOr(plan.BranchName, ampDefaultBranch)
	endpointName := plan.EndpointName.ValueString()
	role := stringOr(plan.Role, ampRoleReadOnly)
	config, err := newAmpEndpointConfig(role, plan, nil)
	if err != nil {
		resp.Diagnostics.AddError("Invalid endpoint configuration", err.Error())
		return
	}

	scope, region, err := ampChildScope(ctx, r.p, plan.EnvironmentID, plan.StoragePool, clusterName)
	if err == nil {
		err = checkAmpClusterID(ctx, scope, plan.ClusterID, clusterName)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to create endpoint "+endpointName, err.Error())
		return
	}
	if role == ampRoleReadWrite {
		snap, err := scope.snapshot(ctx)
		if err != nil {
			resp.Diagnostics.AddError("Unable to create endpoint "+endpointName, err.Error())
			return
		}
		send, diags := checkAmpWriterPassword(snap, scope.pool(), clusterName, branchName, config.Password != "")
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		if !send {
			config.Password = ""
		}
	}
	endpointPath := ampEndpointPath(scope.pool(), clusterName, branchName, endpointName)
	items := []ampPatchItem{{Kind: ampKindEndpoint, Name: endpointPath, Spec: config.spec(true)}}
	if err := scope.apply(ctx, region, ampIntentCreate, items); err != nil {
		resp.Diagnostics.AddError("Unable to create endpoint "+endpointName, err.Error())
		return
	}
	waitErr := waitForAmp(ctx, scope, []ampTarget{{Kind: ampKindEndpoint, Name: endpointPath}})
	// The endpoint exists from here on, so its state is saved even when it did not become ready:
	// Terraform then marks it tainted rather than losing track of it.
	plan.BranchName = types.StringValue(branchName)
	endpoint, found, err := resourceAmpEndpointRead(ctx, scope, plan)
	err = requireAmpFound(found, err, "endpoint "+endpointName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of endpoint "+endpointName, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &endpoint)...)
	if waitErr != nil {
		resp.Diagnostics.AddError("Endpoint "+endpointName+" did not become ready", waitErr.Error())
	}
}

// ampBranchPasswordRequired returns whether the branch's next read_write endpoint must carry a
// password, as the branch reports it: true while the branch has none, which is main before the
// cluster's first read_write endpoint. reported is false when the branch does not say, as before
// it is reported at all.
func ampBranchPasswordRequired(snap []ampEnvironmentResources, pool, clusterName, branchName string) (required bool, reported bool) {
	env, ok := ampEnvDeclaring(snap, ampKindCluster, ampClusterName(pool, clusterName))
	if !ok {
		return false, false
	}
	o, ok := findAmpObserved(env.Observed, ampKindBranch, ampBranchName(pool, clusterName, branchName))
	if !ok {
		return false, false
	}
	required, err := strconv.ParseBool(o.Attrs["password_required"])
	return required, err == nil
}

// checkAmpWriterPassword checks a new read_write endpoint's password against what its branch
// needs, so that the password in state is one the endpoint accepts. AMP ignores a password on a
// read_write endpoint that does not set one, and will come to reject it; it rejects the endpoint
// that must set one and has none only after it is declared. send is whether the configured
// password goes into the endpoint's spec.
func checkAmpWriterPassword(snap []ampEnvironmentResources, pool, clusterName, branchName string, hasPassword bool) (send bool, diags diag.Diagnostics) {
	required, reported := ampBranchPasswordRequired(snap, pool, clusterName, branchName)
	switch {
	case !reported:
		// Nothing to go by, so the password is sent as configured.
		return hasPassword, diags
	case required && !hasPassword:
		diags.AddAttributeError(path.Root("credentials"), "Password required",
			fmt.Sprintf("Branch %s of cluster %s requires a password on its read_write endpoint. Set credentials.password.", branchName, clusterName))
	case !required && hasPassword && branchName != ampDefaultBranch:
		diags.AddAttributeError(path.Root("credentials").AtName("password"), "Unexpected password",
			fmt.Sprintf("Branch %s of cluster %s takes no password on its read_write endpoint: it shares the cluster's password, which the "+
				"read_write endpoint on %s sets. A password on this endpoint would not be applied. Remove credentials, and connect with the cluster's password.",
				branchName, clusterName, ampDefaultBranch))
	case !required && hasPassword:
		// As when the read_write endpoint on main is replaced: its configuration still has the
		// password the first one set. It stays in state and is not sent again.
		diags.AddAttributeWarning(path.Root("credentials").AtName("password"), "Password is only recorded",
			fmt.Sprintf("Cluster %s already has a password, set by an earlier read_write endpoint, and passwords cannot be changed yet. "+
				"This password is not sent, only stored in state. Make sure it is the cluster's current password.", clusterName))
	}
	return required && hasPassword, diags
}

func resourceAmpEndpointRead(ctx context.Context, scope ampScope, prior AmpEndpoint) (endpoint AmpEndpoint, found bool, err error) {
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return endpoint, false, err
	}
	clusterName := prior.ClusterName.ValueString()
	branchName := stringOr(prior.BranchName, ampDefaultBranch)
	endpointPath := ampEndpointPath(scope.pool(), clusterName, branchName, prior.EndpointName.ValueString())
	env, ok := ampEnvDeclaring(snap, ampKindEndpoint, endpointPath)
	if !ok {
		return endpoint, false, nil
	}
	status, _, err := readAmpEndpoint(env.Desired, env.Observed, endpointPath)
	if err != nil {
		return endpoint, true, err
	}
	endpoint = AmpEndpoint{
		AccountID:             types.StringValue(scope.accountId),
		EnvironmentID:         optionalString(prior.EnvironmentID),
		StoragePool:           optionalString(prior.StoragePool),
		ClusterName:           types.StringValue(clusterName),
		ClusterID:             ampClusterIDToTf(snap, scope.pool(), clusterName, prior.ClusterID),
		BranchName:            types.StringValue(branchName),
		EndpointName:          prior.EndpointName,
		Role:                  types.StringValue(status.Config.Role),
		Credentials:           ampCredentialsToTf(prior.Credentials),
		Cpu:                   tfString(status.Config.Cpu),
		Memory:                tfString(status.Config.Memory),
		SuspendTimeoutSeconds: types.Int64Null(),
		ConnectivityMode:      tfString(status.Config.ConnectivityMode),
		AllowedCidrs:          stringsToTf(derefStrings(status.Config.AllowedCidrs), prior.AllowedCidrs),
		PgSettings:            mapToTf(derefMap(status.Config.PgSettings), prior.PgSettings),
		PageserverSettings:    ampDaemonToTf(status.Config.PageserverSettings, prior.PageserverSettings),
		SafekeeperSettings:    ampDaemonToTf(status.Config.SafekeeperSettings, prior.SafekeeperSettings),
		Tolerations:           ampTolerationsToTf(status.Config.Tolerations, prior.Tolerations),
		TopologySpread:        ampTopologySpreadToTf(status.Config.TopologySpread, prior.TopologySpread),
		EndpointID:            tfString(status.EndpointID),
		State:                 tfString(status.State),
		Host:                  tfString(status.Host),
		Port:                  tfString(status.Port),
		Username:              types.StringValue(ampUsername),
		Database:              types.StringValue(ampDatabase),
		TlsCaCertificate:      tfString(status.TlsCaCertificate),
	}
	return endpoint, true, nil
}

func (r resourceAmpEndpoint) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state AmpEndpoint
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// An imported endpoint takes allowed_cidrs, its settings and its scheduling from the endpoint
	// on its first read.
	imported := ampImported(ctx, req.Private)
	if imported {
		state.AllowedCidrs = []types.String{}
		state.PgSettings, state.PageserverSettings, state.SafekeeperSettings = ampEmptyMap(), ampEmptyMap(), ampEmptyMap()
		state.Tolerations, state.TopologySpread = []AmpToleration{}, []AmpTopologySpread{}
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
	endpoint, found, err := resourceAmpEndpointRead(ctx, scope, state)
	if isYcpNotFound(err) || (err == nil && !found) {
		tflog.Warn(ctx, "Endpoint "+state.EndpointName.ValueString()+" no longer exists; removing it from state")
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of endpoint "+state.EndpointName.ValueString(), err.Error())
		return
	}
	if imported {
		endpoint.AllowedCidrs = ampImportedStrings(endpoint.AllowedCidrs)
		endpoint.PgSettings = ampImportedMap(endpoint.PgSettings)
		endpoint.PageserverSettings = ampImportedMap(endpoint.PageserverSettings)
		endpoint.SafekeeperSettings = ampImportedMap(endpoint.SafekeeperSettings)
		if len(endpoint.Tolerations) == 0 {
			endpoint.Tolerations = nil
		}
		if len(endpoint.TopologySpread) == 0 {
			endpoint.TopologySpread = nil
		}
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, ampImportedKey, nil)...)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &endpoint)...)
}

func (r resourceAmpEndpoint) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state AmpEndpoint
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	endpointName := state.EndpointName.ValueString()
	config, err := newAmpEndpointConfig(state.Role.ValueString(), plan, &state)
	if err != nil {
		resp.Diagnostics.AddError("Invalid endpoint configuration", err.Error())
		return
	}
	scope, region, err := ampChildScope(ctx, r.p, state.EnvironmentID, state.StoragePool, state.ClusterName.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to update endpoint "+endpointName, err.Error())
		return
	}
	endpointPath := ampEndpointPath(scope.pool(), state.ClusterName.ValueString(), state.BranchName.ValueString(), endpointName)
	spec := config.spec(false)
	// What the endpoint declares now, to put back should AMP refuse what this update declares.
	before, err := ampDeclaredSpec(ctx, scope, ampKindEndpoint, endpointPath)
	if err != nil {
		resp.Diagnostics.AddError("Unable to update endpoint "+endpointName, err.Error())
		return
	}
	items := []ampPatchItem{{Kind: ampKindEndpoint, Name: endpointPath, Spec: spec}}
	if err := scope.apply(ctx, region, ampIntentUpdate, items); err != nil {
		resp.Diagnostics.AddError("Unable to update endpoint "+endpointName, err.Error())
		return
	}
	if err := waitForAmp(ctx, scope, []ampTarget{{Kind: ampKindEndpoint, Name: endpointPath}}); err != nil {
		err = ampWithdrawRefusedSettings(ctx, scope, region, endpointPath, spec, before, err)
		resp.Diagnostics.AddError("Endpoint "+endpointName+" did not converge", err.Error())
		return
	}
	endpoint, found, err := resourceAmpEndpointRead(ctx, scope, plan)
	err = requireAmpFound(found, err, "endpoint "+endpointName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of endpoint "+endpointName, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &endpoint)...)
}

func (r resourceAmpEndpoint) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state AmpEndpoint
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	endpointName := state.EndpointName.ValueString()
	scope := newAmpScope(r.p.client, state.AccountID.ValueString(), state.EnvironmentID.ValueString(), state.StoragePool.ValueString())
	region, err := scope.clusterRegion(ctx, state.ClusterName.ValueString())
	if isYcpNotFound(err) {
		// Deleting the cluster already took the endpoint with it.
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to delete endpoint "+endpointName, err.Error())
		return
	}
	endpointPath := ampEndpointPath(scope.pool(), state.ClusterName.ValueString(), state.BranchName.ValueString(), endpointName)
	if err := scope.apply(ctx, region, ampIntentDelete, []ampPatchItem{{Kind: ampKindEndpoint, Name: endpointPath}}); err != nil && !isYcpNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete endpoint "+endpointName, err.Error())
		return
	}
	if err := waitForAmpGone(ctx, scope, []ampTarget{{Kind: ampKindEndpoint, Name: endpointPath}}); err != nil {
		resp.Diagnostics.AddError("Unable to delete endpoint "+endpointName, err.Error())
		return
	}
	resp.State.RemoveResource(ctx)
}

// ImportState imports an endpoint by "<cluster_name>/<branch_name>/<endpoint_name>", or
// "<environment_id>/<storage_pool>/<cluster_name>/<branch_name>/<endpoint_name>" for a BYOC cluster.
func (r resourceAmpEndpoint) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) == 5 && parts[0] != "" && parts[1] != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("environment_id"), parts[0])...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("storage_pool"), parts[1])...)
		parts = parts[2:]
	}
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		resp.Diagnostics.AddError("Invalid import ID",
			"Expected <cluster_name>/<branch_name>/<endpoint_name> or <environment_id>/<storage_pool>/<cluster_name>/<branch_name>/<endpoint_name>, got "+req.ID)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("cluster_name"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("branch_name"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("endpoint_name"), parts[2])...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, ampImportedKey, []byte("true"))...)
}
