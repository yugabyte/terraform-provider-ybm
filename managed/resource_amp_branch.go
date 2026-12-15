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
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var ampLsnPattern = regexp.MustCompile(`^[0-9A-Fa-f]+/[0-9A-Fa-f]+$`)

// ampParentAttributes are the attributes that place a branch or endpoint in its cluster. onChange
// is what their descriptions say a change to them does.
func ampParentAttributes(onChange string) map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"account_id": schema.StringAttribute{
			Description:   "The ID of the account the cluster belongs to.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"environment_id": schema.StringAttribute{
			Description:   "The ID of the BYOC environment the cluster is in. Leave it unset for a shared cluster (ybm_amp_cluster). " + onChange,
			Optional:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		},
		"storage_pool": ampStoragePoolAttribute("The storage pool of the BYOC cluster. Required with environment_id, and not allowed without it. "+onChange, false),
		"cluster_name": ampNameAttribute("The name of the cluster. " + onChange),
		"cluster_id": schema.StringAttribute{
			Description: "The ID of the cluster. Set it to the cluster resource's cluster_id so that replacing the cluster, which deletes its " +
				"branches and endpoints, replaces this resource too. Read from the cluster when unset. " + onChange,
			Optional:      true,
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
		},
	}
}

// checkAmpParentPlan returns the errors in where a planned branch or endpoint places itself.
func checkAmpParentPlan(ctx context.Context, plan tfsdk.Plan) diag.Diagnostics {
	var diags diag.Diagnostics
	var environmentId, storagePool types.String
	diags.Append(plan.GetAttribute(ctx, path.Root("environment_id"), &environmentId)...)
	diags.Append(plan.GetAttribute(ctx, path.Root("storage_pool"), &storagePool)...)
	if diags.HasError() || environmentId.IsUnknown() || storagePool.IsUnknown() {
		return diags
	}
	if !environmentId.IsNull() && storagePool.IsNull() {
		diags.AddAttributeError(path.Root("storage_pool"), "Missing storage pool", "A BYOC cluster's branches and endpoints need its storage_pool.")
	}
	if environmentId.IsNull() && !storagePool.IsNull() {
		diags.AddAttributeError(path.Root("storage_pool"), "Unexpected storage pool",
			"A shared cluster is always in the account's storage pool; set storage_pool only with environment_id.")
	}
	return diags
}

// checkAmpByocAccountPlan refuses, at plan time, a new branch or endpoint that places itself in the
// wrong kind of account: one without environment_id whose account is refused the listing of its
// shared clusters, as an account for BYOC clusters is, and one with environment_id whose account
// is refused the environment, as an account for shared clusters is.
// The apply would fail on the same 403, with the same hint (see ampChildScope); this gives it
// before anything is applied. A 403 has other causes too, so the error is a hint and carries the
// service's message. The listing runs each time a new resource is planned, which Terraform does at
// plan and again at apply; any other error of it is left to the apply, which reports it in full.
func checkAmpByocAccountPlan(ctx context.Context, p provider, req resource.ModifyPlanRequest) diag.Diagnostics {
	var diags diag.Diagnostics
	if !p.configured || !req.State.Raw.IsNull() {
		return diags
	}
	var environmentId types.String
	if req.Config.GetAttribute(ctx, path.Root("environment_id"), &environmentId).HasError() || environmentId.IsUnknown() {
		return diags
	}
	accountId, ok, _ := getAccountId(ctx, p.client)
	if !ok {
		return diags
	}
	var apiErr *ycpError
	if !environmentId.IsNull() {
		// The other way round: an account for shared clusters is refused the BYOC environments.
		_, err := getByocEnvironment(ctx, p.client, accountId, environmentId.ValueString())
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
			diags.AddAttributeError(path.Root("environment_id"), "Only for BYOC clusters",
				fmt.Sprintf("environment_id and storage_pool place the cluster in a BYOC environment, and reading environment %s was refused: %v. "+
					"If the cluster is a shared one, as one created with ybm_amp_cluster, remove environment_id and storage_pool.",
					environmentId.ValueString(), err))
		}
		return diags
	}
	_, err := listAmpManagedResources(ctx, p.client, accountId)
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		diags.AddAttributeError(path.Root("environment_id"), "Missing environment_id",
			fmt.Sprintf("Without environment_id the cluster is looked for among the account's shared clusters, and "+
				"listing them was refused: %v. If the cluster is in a BYOC environment, as one created with "+
				"ybm_amp_byoc_cluster, set environment_id and storage_pool to the cluster's.", err))
	}
	return diags
}

// ampClusterID returns the ID the agent reported for a cluster, or "" before it has.
func ampClusterID(snap []ampEnvironmentResources, pool, clusterName string) string {
	return ampObservedID(snap, ampKindCluster, ampClusterName(pool, clusterName))
}

// checkAmpClusterID returns an error when a configured cluster_id is not the cluster's.
func checkAmpClusterID(ctx context.Context, scope ampScope, configured types.String, clusterName string) error {
	if !known(configured.IsNull(), configured.IsUnknown()) {
		return nil
	}
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return err
	}
	if id := ampClusterID(snap, scope.pool(), clusterName); id != "" && id != configured.ValueString() {
		return fmt.Errorf("cluster_id %s is not the ID of cluster %s, which is %s", configured.ValueString(), clusterName, id)
	}
	return nil
}

// ampClusterIDToTf returns the cluster_id to store: the reported one, or the prior one until the
// cluster is reported.
func ampClusterIDToTf(snap []ampEnvironmentResources, pool, clusterName string, prior types.String) types.String {
	if id := ampClusterID(snap, pool, clusterName); id != "" {
		return types.StringValue(id)
	}
	return optionalString(prior)
}

// ampParentWriterGrace is how long a new branch waits for its parent to have a read_write endpoint
// declared. In one apply that endpoint is usually declared within moments of the branch, so a
// parent with none after this long is taken to be one that will not get one. A var so tests can
// run out of it without waiting.
var ampParentWriterGrace = 3 * time.Minute

// waitForAmpParentWriter waits until AMP can fork a new branch from its parent. AMP needs the
// parent's read_write endpoint for two things: on main, the first one sets the cluster's
// password, which a fork copies, so a fork of main before it is refused; and unless the fork point
// is given, AMP forks at the parent's latest point, which it reads from that endpoint. The
// endpoint is often created in the same apply as the branch, so the branch waits for it: as long
// as it takes once it is declared, and ampParentWriterGrace until then, after which it fails and
// says what to create.
func waitForAmpParentWriter(ctx context.Context, scope ampScope, clusterName, parent string, forkPointGiven bool) error {
	pool := scope.pool()
	parentPath := ampBranchName(pool, clusterName, parent)
	started := time.Now()
	retried := ampRetryClock{}
	return ampPoll(ctx, "a read_write endpoint on branch "+parent, func(ctx context.Context) (string, error) {
		snap, err := scope.snapshot(ctx)
		if err != nil {
			return "", err
		}
		env, ok := ampEnvDeclaring(snap, ampKindCluster, ampClusterName(pool, clusterName))
		if !ok {
			// Creating the branch reports the missing cluster.
			return "", nil
		}
		if _, declared := findAmpDesired(env.Desired, ampKindBranch, parentPath); !declared {
			if _, reported := findAmpObserved(env.Observed, ampKindBranch, parentPath); !reported {
				// Creating the branch reports the missing parent.
				return "", nil
			}
		}
		// Only main, the branch the cluster is created with, can be without a password: a fork
		// copies its parent's.
		required, _ := ampBranchPasswordRequired(snap, pool, clusterName, parent)
		needsPassword := required && parent == ampDefaultBranch
		if !needsPassword && forkPointGiven {
			return "", nil
		}
		writer := ampBranchWriter(env.Desired, parentPath)
		if writer == "" {
			if time.Since(started) < ampParentWriterGrace {
				return fmt.Sprintf("branch %s has no read_write endpoint yet", parent), nil
			}
			if needsPassword {
				return "", fmt.Errorf("branch %s of cluster %s has no read_write endpoint, so the cluster has no password yet, "+
					"and AMP does not fork a branch without one. Create the read_write endpoint on %s, with a password, "+
					"before this branch or in the same apply. %s", parent, clusterName, parent, ampDependsOnHint)
			}
			return "", fmt.Errorf("branch %s of cluster %s has no read_write endpoint, which AMP reads the fork point from. "+
				"Create a read_write endpoint on %s before this branch or in the same apply, or set fork_point_lsn. %s",
				parent, clusterName, parent, ampDependsOnHint)
		}
		if o, ok := findAmpObserved(env.Observed, ampKindEndpoint, writer); ok {
			err = retried.check(o)
		}
		done, waitingOn, progressErr := ampResourceProgress(env.Desired, env.Observed, ampKindEndpoint, writer)
		if err == nil {
			err = progressErr
		}
		if err != nil {
			return "", fmt.Errorf("the read_write endpoint of branch %s, which this branch is forked from, did not become ready: %v", parent, err)
		}
		if !done {
			return waitingOn, nil
		}
		return "", nil
	})
}

// ampDependsOnHint is for an endpoint that is in the configuration but was not started in time:
// Terraform runs a limited number of resources at once, and waiting branches can hold them all.
const ampDependsOnHint = "If the endpoint is in the configuration, make this branch depend on it with depends_on."

// ampBranchWriter returns the path of the read_write endpoint declared on a branch, or "" when
// there is none.
func ampBranchWriter(desired []ampResource, branchPath string) string {
	for _, r := range desired {
		if r.Kind != ampKindEndpoint || !strings.HasPrefix(r.Name, branchPath+"/") {
			continue
		}
		var spec ampEndpointSpec
		if json.Unmarshal(r.Spec, &spec) == nil && spec.Role == ampRoleReadWrite {
			return r.Name
		}
	}
	return ""
}

// ampChildScope returns the scope of the cluster a branch or endpoint belongs to, and the region
// to write it in. It waits for a BYOC environment's agent to enroll.
func ampChildScope(ctx context.Context, p provider, environmentId types.String, storagePool types.String, clusterName string) (ampScope, string, error) {
	accountId, ok, message := getAccountId(ctx, p.client)
	if !ok {
		return ampScope{}, "", fmt.Errorf("unable to get account ID: %s", message)
	}
	scope := newAmpScope(p.client, accountId, stringOr(environmentId, ""), stringOr(storagePool, ""))
	if scope.isByoc() {
		if err := waitForActiveByocEnvironment(ctx, p.client, accountId, scope.environmentId); err != nil {
			return scope, "", err
		}
	}
	region, err := scope.clusterRegion(ctx, clusterName)
	// Without an environment_id the cluster is looked for among the account's shared clusters, which
	// an account for BYOC clusters is refused. That refusal says nothing of what was left out, so
	// a 403 there is given the hint. It is only a hint: a 403 has other causes too.
	var apiErr *ycpError
	if !scope.isByoc() && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		err = fmt.Errorf("%v. If cluster %s is in a BYOC environment, as one created with ybm_amp_byoc_cluster, "+
			"set environment_id and storage_pool to the cluster's", err, clusterName)
	}
	return scope, region, err
}

func optionalString(v types.String) types.String {
	if v.IsUnknown() {
		return types.StringNull()
	}
	return v
}

func (r *resourceAmpBranch) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attributes := ampParentAttributes(ampBranchFixed)
	branchName := ampNameAttribute("The name of the branch. The default branch, main, is created with the cluster and cannot be managed here; " +
		"set its settings with the cluster's main_branch.pg_settings and main_branch.extensions. " + ampBranchFixed)
	branchName.Validators = append(branchName.Validators, stringvalidator.NoneOf(ampDefaultBranch))
	attributes["branch_name"] = branchName
	attributes["parent_branch"] = schema.StringAttribute{
		Description:   "The name of the branch to fork from. Defaults to main. " + ampBranchFixed,
		Optional:      true,
		Computed:      true,
		Validators:    []validator.String{stringvalidator.RegexMatches(ampNamePattern, ampNameRule)},
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
	}
	attributes["fork_point_lsn"] = schema.StringAttribute{
		Description:   "The LSN of the parent branch to fork at, such as 0/16B3748. Defaults to the parent's latest. " + ampBranchFixed,
		Optional:      true,
		Validators:    []validator.String{stringvalidator.RegexMatches(ampLsnPattern, "must be an LSN of the form X/X")},
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
	}
	attributes["pg_settings"] = ampPgSettingsAttribute("PostgreSQL settings of the branch, such as work_mem. They apply to every endpoint on the branch; " +
		"an endpoint's own pg_settings override them.")
	attributes["extensions"] = ampExtensionsAttribute("Extensions to install in the branch.")
	attributes["ttl"] = schema.StringAttribute{
		Description: "Reserved for deleting the branch automatically after a duration, such as 24h. Not supported yet.",
		Optional:    true,
	}
	attributes["force_destroy"] = ampForceDestroyAttribute(
		"Whether destroying or replacing the branch may also delete its endpoints and the branches forked from it. " +
			"Without it, deleting a branch that still has them fails.")
	attributes["branch_id"] = schema.StringAttribute{
		Description:   "The ID of the branch.",
		Computed:      true,
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
	}
	attributes["state"] = schema.StringAttribute{
		Description: "The state the branch last reported.",
		Computed:    true,
	}
	resp.Schema = schema.Schema{
		Description: `The resource to create a branch of a PostgreSQL cluster: a copy-on-write fork of another branch ` +
			`with its own settings. Works for shared clusters (ybm_amp_cluster) and, with environment_id, BYOC clusters (ybm_amp_byoc_cluster). ` +
			`Connect to a branch through a ybm_amp_endpoint on it.`,
		Attributes: attributes,
	}
}

func newResourceAmpBranch() resource.Resource {
	return &resourceAmpBranch{}
}

func (r *resourceAmpBranch) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_amp_branch"
}

func (r *resourceAmpBranch) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.p = configuredProvider(req.ProviderData)
}

type resourceAmpBranch struct {
	p provider
}

func (r resourceAmpBranch) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	resp.Diagnostics.Append(checkAmpParentPlan(ctx, req.Plan)...)
	resp.Diagnostics.Append(checkAmpByocAccountPlan(ctx, r.p, req)...)
	resp.Diagnostics.Append(ampRefuseReplacement(ctx, req, "branch", "data, endpoints or forks", ampBranchFixedAttributes)...)
	var ttl types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("ttl"), &ttl)...)
	if known(ttl.IsNull(), ttl.IsUnknown()) {
		resp.Diagnostics.AddAttributeError(path.Root("ttl"), "Not supported yet", "Branches cannot expire yet. Remove ttl.")
	}
	resp.Diagnostics.Append(checkExtensionsKept(ctx, req.Plan, req.State, req.Private, path.Root("extensions"))...)
}

// ampObservedID returns the AMP ID of a resource the agent has reported.
func ampObservedID(snap []ampEnvironmentResources, kind, name string) string {
	for _, env := range snap {
		if o, ok := findAmpObserved(env.Observed, kind, name); ok {
			return o.Attrs["id"]
		}
	}
	return ""
}

// ampBranchNameByID returns the name of the cluster's branch with the given AMP ID.
func ampBranchNameByID(observed []ampObserved, clusterPath, id string) string {
	for _, o := range observed {
		if o.Kind == ampKindBranch && o.Attrs["id"] == id && strings.HasPrefix(o.ID, ampKindBranch+"/"+clusterPath+"/") {
			return strings.TrimPrefix(o.ID, ampKindBranch+"/"+clusterPath+"/")
		}
	}
	return ""
}

// ampImportedForkExtensions are the extensions an imported fork reads into state: of those it has,
// only the ones declared on it. The provider declares a fork's extensions only when its
// configuration lists some, and then with those it inherited from its parent. So a fork whose
// configuration lists none has none declared, and imports with none, rather than with every
// extension it inherited, which its configuration would then plan to remove.
func ampImportedForkExtensions(spec ampBranchSpec, has []string) []string {
	declared := map[string]bool{}
	for _, name := range spec.Extensions {
		declared[strings.TrimSpace(name)] = true
	}
	var own []string
	for _, name := range has {
		if declared[name] {
			own = append(own, name)
		}
	}
	return own
}

func (r resourceAmpBranch) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if !r.p.configured {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The provider wasn't configured before being applied, likely because it depends on an unknown value from another resource.",
		)
		return
	}
	var plan AmpBranch
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	clusterName, branchName := plan.ClusterName.ValueString(), plan.BranchName.ValueString()
	scope, region, err := ampChildScope(ctx, r.p, plan.EnvironmentID, plan.StoragePool, clusterName)
	if err == nil {
		err = checkAmpClusterID(ctx, scope, plan.ClusterID, clusterName)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to create branch "+branchName, err.Error())
		return
	}
	pool := scope.pool()
	branchPath := ampBranchName(pool, clusterName, branchName)

	parent := ampDefaultBranch
	if known(plan.ParentBranch.IsNull(), plan.ParentBranch.IsUnknown()) {
		parent = plan.ParentBranch.ValueString()
	}
	spec := ampBranchSpec{ForkPointLsn: plan.ForkPointLsn.ValueString()}
	if err := waitForAmpParentWriter(ctx, scope, clusterName, parent, spec.ForkPointLsn != ""); err != nil {
		resp.Diagnostics.AddError("Unable to create branch "+branchName, err.Error())
		return
	}
	if parent != ampDefaultBranch {
		snap, err := scope.snapshot(ctx)
		if err != nil {
			resp.Diagnostics.AddError("Unable to create branch "+branchName, err.Error())
			return
		}
		spec.ParentBranchID = ampObservedID(snap, ampKindBranch, ampBranchName(pool, clusterName, parent))
		if spec.ParentBranchID == "" {
			resp.Diagnostics.AddError("Unable to create branch "+branchName, fmt.Sprintf("parent branch %s does not exist yet", parent))
			return
		}
	}
	spec.PgSettings = managedMap(plan.PgSettings, types.MapNull(types.StringType))

	items := []ampPatchItem{{Kind: ampKindBranch, Name: branchPath, Spec: spec}}
	if err := scope.apply(ctx, region, ampIntentCreate, items); err != nil {
		resp.Diagnostics.AddError("Unable to create branch "+branchName, err.Error())
		return
	}
	targets := []ampTarget{{Kind: ampKindBranch, Name: branchPath}}
	createErr := func() error {
		if err := waitForAmp(ctx, scope, targets); err != nil {
			return fmt.Errorf("the branch did not become ready: %v", err)
		}
		// AMP refuses extensions on a new branch, so they are added once it exists, with those it
		// started with from its parent.
		if extensions := stringsFromTf(plan.Extensions); len(extensions) > 0 {
			snap, err := scope.snapshot(ctx)
			if err != nil {
				return err
			}
			if env, ok := ampEnvDeclaring(snap, ampKindBranch, branchPath); ok {
				extensions = ampWithExtensions(extensions, ampBranchExtensions(env, pool, clusterName, branchName, false))
			}
			items := []ampPatchItem{{Kind: ampKindBranch, Name: branchPath, Spec: ampBranchSpec{Extensions: extensions}}}
			if err := scope.apply(ctx, region, ampIntentUpdate, items); err != nil {
				return fmt.Errorf("unable to add extensions: %v", err)
			}
			if err := waitForAmp(ctx, scope, targets); err != nil {
				return ampWithdrawRefused(ctx, scope, region, clusterName, branchName, fmt.Errorf("the extensions were not added: %v", err))
			}
		}
		return nil
	}()

	// The branch exists from here on, so its state is saved even when the create did not finish:
	// Terraform then marks it tainted rather than losing track of it.
	plan.ParentBranch = types.StringValue(parent)
	branch, found, err := resourceAmpBranchRead(ctx, scope, clusterName, branchName, plan)
	err = requireAmpFound(found, err, "branch "+branchName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of branch "+branchName, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &branch)...)
	if createErr != nil {
		resp.Diagnostics.AddError("Unable to create branch "+branchName, createErr.Error())
	}
}

func resourceAmpBranchRead(ctx context.Context, scope ampScope, clusterName, branchName string, prior AmpBranch) (branch AmpBranch, found bool, err error) {
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return branch, false, err
	}
	pool := scope.pool()
	branchPath := ampBranchName(pool, clusterName, branchName)
	env, ok := ampEnvDeclaring(snap, ampKindBranch, branchPath)
	if !ok {
		return branch, false, nil
	}
	res, _ := findAmpDesired(env.Desired, ampKindBranch, branchPath)
	var spec ampBranchSpec
	if len(res.Spec) > 0 {
		if err := json.Unmarshal(res.Spec, &spec); err != nil {
			return branch, true, fmt.Errorf("unable to parse the spec of branch %s: %v", branchName, err)
		}
	}
	extensions := ampBranchExtensions(env, pool, clusterName, branchName, !ampBranchRefused(env, branchPath))
	if ampTakesAllExtensions(prior.Extensions) {
		extensions = ampImportedForkExtensions(spec, extensions)
	}
	branch = AmpBranch{
		AccountID:     types.StringValue(scope.accountId),
		EnvironmentID: optionalString(prior.EnvironmentID),
		StoragePool:   optionalString(prior.StoragePool),
		ClusterName:   types.StringValue(clusterName),
		ClusterID:     ampClusterIDToTf(snap, pool, clusterName, prior.ClusterID),
		BranchName:    types.StringValue(branchName),
		ForkPointLsn:  tfString(spec.ForkPointLsn),
		PgSettings:    mapToTf(derefMap(spec.PgSettings), prior.PgSettings),
		Extensions:    stringsToTf(ampKeptExtensions(extensions, prior.Extensions), prior.Extensions),
		Ttl:           types.StringNull(),
		ForceDestroy:  prior.ForceDestroy,
		State:         types.StringValue("creating"),
	}
	if o, ok := findAmpObserved(env.Observed, ampKindBranch, branchPath); ok {
		branch.BranchID = tfString(o.Attrs["id"])
		branch.State = tfString(o.State)
	} else {
		branch.BranchID = types.StringNull()
	}
	// The parent comes from the spec, which names it by ID. Until the agent reports the parent,
	// its name is not known, so the prior one is kept.
	branch.ParentBranch = types.StringValue(ampDefaultBranch)
	if spec.ParentBranchID != "" {
		if name := ampBranchNameByID(env.Observed, ampClusterName(pool, clusterName), spec.ParentBranchID); name != "" {
			branch.ParentBranch = types.StringValue(name)
		} else if p := optionalString(prior.ParentBranch); !p.IsNull() {
			branch.ParentBranch = p
		}
	}
	return branch, true, nil
}

func (r resourceAmpBranch) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state AmpBranch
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
	// Until its first apply, an imported branch takes its settings and the extensions declared on it
	// from AMP (see ampImportedForkExtensions).
	imported := ampImported(ctx, req.Private)
	if imported {
		state.PgSettings, state.Extensions = ampEmptyMap(), ampAllExtensions
	}
	branch, found, err := resourceAmpBranchRead(ctx, scope, state.ClusterName.ValueString(), state.BranchName.ValueString(), state)
	if isYcpNotFound(err) || (err == nil && !found) {
		tflog.Warn(ctx, "Branch "+state.BranchName.ValueString()+" no longer exists; removing it from state")
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of branch "+state.BranchName.ValueString(), err.Error())
		return
	}
	if imported {
		branch.PgSettings, branch.Extensions = ampImportedMap(branch.PgSettings), ampImportedStrings(branch.Extensions)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &branch)...)
}

func (r resourceAmpBranch) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state AmpBranch
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	clusterName, branchName := state.ClusterName.ValueString(), state.BranchName.ValueString()
	scope, region, err := ampChildScope(ctx, r.p, state.EnvironmentID, state.StoragePool, clusterName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to update branch "+branchName, err.Error())
		return
	}
	branchPath := ampBranchName(scope.pool(), clusterName, branchName)
	// Settings Terraform has never managed are left out, so a fork keeps those it inherited.
	spec := ampBranchSpec{PgSettings: managedMap(plan.PgSettings, state.PgSettings), Extensions: stringsFromTf(plan.Extensions)}
	if spec.Extensions != nil {
		snap, err := scope.snapshot(ctx)
		if err != nil {
			resp.Diagnostics.AddError("Unable to update branch "+branchName, err.Error())
			return
		}
		if env, ok := ampEnvDeclaring(snap, ampKindBranch, branchPath); ok {
			spec.Extensions = ampWithExtensions(spec.Extensions, ampBranchExtensions(env, scope.pool(), clusterName, branchName, false))
		}
	}
	if spec.PgSettings != nil || spec.Extensions != nil {
		items := []ampPatchItem{{Kind: ampKindBranch, Name: branchPath, Spec: spec}}
		if err := scope.apply(ctx, region, ampIntentUpdate, items); err != nil {
			resp.Diagnostics.AddError("Unable to update branch "+branchName, err.Error())
			return
		}
	}
	if err := waitForAmp(ctx, scope, []ampTarget{{Kind: ampKindBranch, Name: branchPath}}); err != nil {
		err = ampWithdrawRefused(ctx, scope, region, clusterName, branchName, err)
		resp.Diagnostics.AddError("Branch "+branchName+" did not converge", err.Error())
		return
	}
	branch, found, err := resourceAmpBranchRead(ctx, scope, clusterName, branchName, plan)
	err = requireAmpFound(found, err, "branch "+branchName)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of branch "+branchName, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, ampImportedKey, nil)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &branch)...)
}

func (r resourceAmpBranch) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state AmpBranch
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	scope := newAmpScope(r.p.client, state.AccountID.ValueString(), state.EnvironmentID.ValueString(), state.StoragePool.ValueString())
	clusterName, branchName := state.ClusterName.ValueString(), state.BranchName.ValueString()
	err := deleteAmpBranch(ctx, scope, clusterName, branchName, boolValue(state.ForceDestroy))
	if err != nil && !isYcpNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete branch "+branchName, err.Error())
		return
	}
	resp.State.RemoveResource(ctx)
}

// deleteAmpBranch deletes a branch with its endpoints and the branches forked from it. Unless
// forced, it refuses while the branch has any, so Terraform state never keeps resources the
// deletion took with it.
func deleteAmpBranch(ctx context.Context, scope ampScope, clusterName, branchName string, force bool) error {
	clusterPath := ampClusterName(scope.pool(), clusterName)
	branchPath := ampBranchName(scope.pool(), clusterName, branchName)
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return err
	}
	env, ok := ampEnvDeclaring(snap, ampKindBranch, branchPath)
	if !ok {
		// Deleting the cluster already took the branch with it.
		return nil
	}
	roots := append([]string{branchPath}, ampForks(env, clusterPath, branchPath)...)
	// As for a cluster, the check is also made on the desired state the delete is applied to.
	// Forks are found by the branch IDs the agent reported, which the snapshot has.
	var check func(desired []ampResource) error
	if !force {
		check = func(desired []ampResource) error {
			current := ampEnvironmentResources{Desired: desired, Observed: env.Observed}
			currentRoots := append([]string{branchPath}, ampForks(current, clusterPath, branchPath)...)
			if dependents := ampDependents(current, currentRoots, map[string]bool{ampKindBranch + " " + branchPath: true}); len(dependents) > 0 {
				return fmt.Errorf("branch %s still has %s. Delete them first, or set force_destroy = true and apply "+
					"before destroying the branch to delete them with it", branchName, strings.Join(dependents, ", "))
			}
			return nil
		}
		if err := check(env.Desired); err != nil {
			return err
		}
	}
	items := make([]ampPatchItem, 0, len(roots))
	targets := make([]ampTarget, 0, len(roots))
	for _, root := range roots {
		items = append(items, ampPatchItem{Kind: ampKindBranch, Name: root})
		targets = append(targets, ampTarget{Kind: ampKindBranch, Name: root})
	}
	if err := scope.applyIf(ctx, env.Region, ampIntentDelete, items, check); err != nil && !isYcpNotFound(err) {
		return err
	}
	return waitForAmpGone(ctx, scope, targets)
}

// ImportState imports a branch by "<cluster_name>/<branch_name>", or
// "<environment_id>/<storage_pool>/<cluster_name>/<branch_name>" for a BYOC cluster.
func (r resourceAmpBranch) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) == 4 && parts[0] != "" && parts[1] != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("environment_id"), parts[0])...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("storage_pool"), parts[1])...)
		parts = parts[2:]
	}
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Expected <cluster_name>/<branch_name> or <environment_id>/<storage_pool>/<cluster_name>/<branch_name>, got "+req.ID)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("cluster_name"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("branch_name"), parts[1])...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, ampImportedKey, []byte("true"))...)
}
