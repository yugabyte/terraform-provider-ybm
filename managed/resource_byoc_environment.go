/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

const byocEnvironmentDeregistered = "DEREGISTERED"

// byocEnvironmentImported is the private state key an import sets: it knows only the ID, so the
// next apply may record any name that derives it.
const byocEnvironmentImported = "imported"

func (r *resourceByocEnvironment) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: `The resource to register a BYOC (bring your own cloud) environment for PostgreSQL clusters. ` +
			`Registering returns an API key for the environment's agent; install the agent in your Kubernetes cluster ` +
			`with install_hint, and the environment becomes READY once the agent enrolls. ` +
			`The key is only returned by the apply that registers the environment: importing cannot recover it, and replacing ` +
			`or destroying the environment revokes it. An environment's name stays claimed after it is destroyed, so it cannot be registered again.`,
		Attributes: map[string]schema.Attribute{
			"account_id": schema.StringAttribute{
				Description:   "The ID of the account this environment belongs to.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"environment_id": schema.StringAttribute{
				Description:   "The ID of the environment, derived from its name.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"environment_uuid": schema.StringAttribute{
				Description:   "The UUID of the environment.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description: "The name of the environment, 3 to 60 characters. Its environment_id is derived from it: lowercased, " +
					"with spaces, underscores and slashes turned into hyphens. A registered environment keeps its name, so a change " +
					"that derives the same ID, such as the case, is refused, and any other change forces a new environment. " +
					"An import records the ID as the name, and the next apply may record any name that derives it.",
				Required:   true,
				Validators: []validator.String{stringvalidator.LengthBetween(3, 60)},
			},
			"region": schema.StringAttribute{
				Description: "The region the environment's agent reported when it enrolled.",
				Computed:    true,
			},
			"placement": schema.StringAttribute{
				Description: "Where the environment runs. Defaults to cloud. The environment is registered with it, and install_hint passes it " +
					"to the agent. It cannot be changed once the environment is registered. It is the placement the environment reports, " +
					"which is the agent's once the agent enrolls.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"state": schema.StringAttribute{
				Description: "The state of the environment, such as PENDING, ENROLLING or READY.",
				Computed:    true,
			},
			"cloud_provider": schema.StringAttribute{
				Description: "The cloud provider the agent reported.",
				Computed:    true,
			},
			"k8s_version": schema.StringAttribute{
				Description: "The Kubernetes version the agent reported.",
				Computed:    true,
			},
			"agent_api_key": schema.StringAttribute{
				Description:   "The API key the environment's agent authenticates with. Only available from the apply that registers the environment, and not after an import.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"install_hint": schema.StringAttribute{
				Description: "The command that installs the environment's agent.",
				Computed:    true,
			},
		},
	}
}

func newResourceByocEnvironment() resource.Resource {
	return &resourceByocEnvironment{}
}

func (r *resourceByocEnvironment) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_amp_byoc_environment"
}

func (r *resourceByocEnvironment) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.p = configuredProvider(req.ProviderData)
}

type resourceByocEnvironment struct {
	p provider
}

// byocEnvironmentID derives an environment's ID from its name the way YCP does.
func byocEnvironmentID(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	return strings.NewReplacer(" ", "-", "_", "-", "/", "-").Replace(s)
}

// ModifyPlan replaces the environment only for a name that derives another ID, since a
// replacement revokes the agent's key and the old name stays claimed. For the same environment it
// refuses another name or placement, which YCP has no update for (see refuseByocEnvironmentEdits).
func (r resourceByocEnvironment) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state ByocEnvironment
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Name.IsUnknown() || byocEnvironmentID(plan.Name.ValueString()) != state.EnvironmentID.ValueString() {
		// A new environment is registered with the planned placement.
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("name"))
		return
	}
	imported, diags := req.Private.GetKey(ctx, byocEnvironmentImported)
	resp.Diagnostics.Append(diags...)
	refuseByocEnvironmentEdits(&resp.Diagnostics, state, plan, imported != nil)
}

// refuseByocEnvironmentEdits adds an error for a name or placement that differs from what the
// registered environment has. YCP takes both only at registration: it keeps just the ID derived
// from the name, and has no update for the placement. After an import, which knows only the ID,
// any name may be recorded; ModifyPlan has already replaced the environment for one that derives
// another ID, or one that is unknown. An unknown placement is left for Update to check.
func refuseByocEnvironmentEdits(diags *diag.Diagnostics, state, plan ByocEnvironment, imported bool) {
	environmentId := state.EnvironmentID.ValueString()
	if !imported && known(state.Name.IsNull(), state.Name.IsUnknown()) && known(plan.Name.IsNull(), plan.Name.IsUnknown()) &&
		!plan.Name.Equal(state.Name) {
		diags.AddAttributeError(path.Root("name"), "Name cannot be changed",
			fmt.Sprintf("Environment %s is registered as %q, and the name of a registered environment cannot be changed, "+
				"not even its case. Set name to %q.", environmentId, state.Name.ValueString(), state.Name.ValueString()))
	}
	if known(state.Placement.IsNull(), state.Placement.IsUnknown()) && known(plan.Placement.IsNull(), plan.Placement.IsUnknown()) &&
		!plan.Placement.Equal(state.Placement) {
		diags.AddAttributeError(path.Root("placement"), "Placement cannot be changed",
			fmt.Sprintf("Environment %s has placement %q, and the placement of a registered environment cannot be changed. "+
				"Set placement to %q, or remove it. To run in %q, register a new environment under another name.",
				environmentId, state.Placement.ValueString(), state.Placement.ValueString(), plan.Placement.ValueString()))
	}
}

type ycpEnvironment struct {
	UUID        string        `json:"uuid"`
	ID          string        `json:"id"`
	AccountID   string        `json:"account_id"`
	Placement   string        `json:"placement"`
	Region      string        `json:"region"`
	State       string        `json:"state"`
	Provider    string        `json:"provider"`
	K8sVersion  string        `json:"k8s_version"`
	InstallHint string        `json:"install_hint"`
	Resources   []ampObserved `json:"resources"`
}

func byocEnvironmentToState(accountId string, name types.String, env ycpEnvironment, apiKey types.String, installHint string) ByocEnvironment {
	if installHint == "" {
		installHint = env.InstallHint
	}
	return ByocEnvironment{
		AccountID:       types.StringValue(accountId),
		EnvironmentID:   types.StringValue(env.ID),
		EnvironmentUUID: tfString(env.UUID),
		Name:            name,
		Region:          tfString(env.Region),
		Placement:       tfString(env.Placement),
		State:           tfString(env.State),
		Provider:        tfString(env.Provider),
		K8sVersion:      tfString(env.K8sVersion),
		AgentApiKey:     apiKey,
		InstallHint:     tfString(installHint),
	}
}

func getByocEnvironment(ctx context.Context, apiClient *openapiclient.APIClient, accountId string, environmentId string) (ycpEnvironment, error) {
	var env ycpEnvironment
	data, err := ycpDo(ctx, apiClient, http.MethodGet, accountId, "/environments/"+url.PathEscape(environmentId), nil, nil)
	if err != nil {
		return env, err
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return env, fmt.Errorf("unable to parse environment %s: %v", environmentId, err)
	}
	return env, nil
}

func (r resourceByocEnvironment) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if !r.p.configured {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The provider wasn't configured before being applied, likely because it depends on an unknown value from another resource.",
		)
		return
	}

	var plan ByocEnvironment
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	apiClient := r.p.client

	accountId, getAccountOK, message := getAccountId(ctx, apiClient)
	if !getAccountOK {
		resp.Diagnostics.AddError("Unable to get account ID", message)
		return
	}

	body := map[string]interface{}{
		"name": plan.Name.ValueString(),
		"kind": "amp",
		"type": "BYOC",
	}
	if known(plan.Placement.IsNull(), plan.Placement.IsUnknown()) {
		body["placement"] = plan.Placement.ValueString()
	}
	data, err := ycpDo(ctx, apiClient, http.MethodPost, accountId, "/environments", nil, body)
	if err != nil {
		resp.Diagnostics.AddError("Unable to register environment "+plan.Name.ValueString(), err.Error())
		return
	}
	var registered struct {
		Environment ycpEnvironment `json:"environment"`
		InstallHint string         `json:"install_hint"`
		ApiKey      string         `json:"api_key"`
	}
	if err := json.Unmarshal(data, &registered); err != nil {
		resp.Diagnostics.AddError("Unable to parse the registered environment", err.Error())
		return
	}

	state := byocEnvironmentToState(accountId, plan.Name, registered.Environment, tfString(registered.ApiKey), registered.InstallHint)
	if known(plan.Placement.IsNull(), plan.Placement.IsUnknown()) {
		state.Placement = plan.Placement
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r resourceByocEnvironment) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ByocEnvironment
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

	env, err := getByocEnvironment(ctx, r.p.client, accountId, state.EnvironmentID.ValueString())
	if isYcpNotFound(err) || (err == nil && env.State == byocEnvironmentDeregistered) {
		tflog.Warn(ctx, "Environment "+state.EnvironmentID.ValueString()+" no longer exists; removing it from state")
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read environment "+state.EnvironmentID.ValueString(), err.Error())
		return
	}

	name := state.Name
	if name.IsNull() || name.ValueString() == "" {
		// An import knows only the ID, which is derived from the name.
		name = types.StringValue(env.ID)
	}
	newState := byocEnvironmentToState(accountId, name, env, state.AgentApiKey, "")
	if newState.AgentApiKey.IsUnknown() {
		newState.AgentApiKey = types.StringNull()
	}
	// The placement is the one YCP reports: the registered one, and the agent's once it enrolls.
	if env.Placement == "" {
		newState.Placement = state.Placement
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
}

// Update records the name after an import and refreshes the computed attributes. It refuses a
// placement that was unknown at plan time and differs from the environment's; an unknown name
// replaces the environment instead (see ModifyPlan).
func (r resourceByocEnvironment) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ByocEnvironment
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	imported, diags := req.Private.GetKey(ctx, byocEnvironmentImported)
	resp.Diagnostics.Append(diags...)
	refuseByocEnvironmentEdits(&resp.Diagnostics, state, plan, imported != nil)
	if resp.Diagnostics.HasError() {
		return
	}
	env, err := getByocEnvironment(ctx, r.p.client, state.AccountID.ValueString(), state.EnvironmentID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read environment "+state.EnvironmentID.ValueString(), err.Error())
		return
	}
	newState := byocEnvironmentToState(state.AccountID.ValueString(), plan.Name, env, state.AgentApiKey, "")
	if known(plan.Placement.IsNull(), plan.Placement.IsUnknown()) {
		newState.Placement = plan.Placement
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
	// The name is recorded now, and kept from here on.
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, byocEnvironmentImported, nil)...)
}

func (r resourceByocEnvironment) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ByocEnvironment
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Deregistering also revokes the agent's API key.
	_, err := ycpDo(ctx, r.p.client, http.MethodDelete, state.AccountID.ValueString(), "/environments/"+url.PathEscape(state.EnvironmentID.ValueString()), nil, nil)
	if err != nil && !isYcpNotFound(err) {
		resp.Diagnostics.AddError("Unable to deregister environment "+state.EnvironmentID.ValueString(), err.Error())
		return
	}
	resp.State.RemoveResource(ctx)
}

// ImportState imports an environment by its ID, and marks it so that the next apply may record
// any name that derives the ID.
func (r resourceByocEnvironment) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("environment_id"), req, resp)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, byocEnvironmentImported, []byte("true"))...)
}
