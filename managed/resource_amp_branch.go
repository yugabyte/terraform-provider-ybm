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

// ampForkParent is what a snapshot says of the branch a new branch is forked from.
type ampForkParent struct {
	// exists is whether the cluster is declared and the parent branch is declared or reported.
	exists bool
	// needsPassword is whether the parent is a main branch without a password yet. Only main, the
	// branch the cluster is created with, can be without one: a fork copies its parent's.
	needsPassword bool
	// writer is the path of the read_write endpoint declared on the parent, or "".
	writer string
	// env is the environment that declares the cluster, also when the parent does not exist.
	env ampEnvironmentResources
}

func ampForkParentOf(snap []ampEnvironmentResources, pool, clusterName, parent string) ampForkParent {
	env, ok := ampEnvDeclaring(snap, ampKindCluster, ampClusterName(pool, clusterName))
	if !ok {
		return ampForkParent{}
	}
	parentPath := ampBranchName(pool, clusterName, parent)
	if _, declared := findAmpDesired(env.Desired, ampKindBranch, parentPath); !declared {
		if _, reported := findAmpObserved(env.Observed, ampKindBranch, parentPath); !reported {
			return ampForkParent{env: env}
		}
	}
	required, _ := ampBranchPasswordRequired(snap, pool, clusterName, parent)
	return ampForkParent{
		exists:        true,
		needsPassword: required && parent == ampDefaultBranch,
		writer:        ampBranchWriter(env.Desired, parentPath),
		env:           env,
	}
}

// needsWriter is whether AMP needs the parent's read_write endpoint to fork from it. It needs it
// for two things: on main, the first one sets the cluster's password, which a fork copies, so a
// fork of main before it is refused; and unless the fork point is given, AMP forks at the parent's
// latest point, which it reads from that endpoint.
func (f ampForkParent) needsWriter(forkPointGiven bool) bool {
	return f.needsPassword || !forkPointGiven
}

// noWriterError says what a fork of a parent without a read_write endpoint needs.
func (f ampForkParent) noWriterError(clusterName, parent string) error {
	hint := ampParentEndpointHint(parent)
	if f.needsPassword && !f.exists {
		return fmt.Errorf("branch %s of cluster %s does not exist yet, so the cluster has no password yet, "+
			"and AMP does not fork a branch without one. If this configuration creates the cluster, create %s", parent, clusterName, hint)
	}
	if f.needsPassword {
		return fmt.Errorf("branch %s of cluster %s has no read_write endpoint, so the cluster has no password yet, "+
			"and AMP does not fork a branch without one. Create %s", parent, clusterName, hint)
	}
	if !f.exists {
		return fmt.Errorf("branch %s of cluster %s does not exist yet, so it has no read_write endpoint, which AMP forks a branch from. "+
			"If this configuration creates it, create %s", parent, clusterName, hint)
	}
	return fmt.Errorf("branch %s of cluster %s has no read_write endpoint, which AMP reads the fork point from. "+
		"Create %s For a fork at a given point, set fork_point_lsn instead.", parent, clusterName, hint)
}

// ampParentEndpointHint is the rest of a sentence that says how a configuration gives a new
// branch its parent's read_write endpoint. Terraform creates a branch and its parent's endpoint
// in any order unless the branch refers to the endpoint, and the provider cannot see the endpoint
// in the configuration otherwise. Only main's first read_write endpoint needs a password.
func ampParentEndpointHint(parent string) string {
	password := ""
	if parent == ampDefaultBranch {
		password = ", with a password if it is the cluster's first,"
	}
	return fmt.Sprintf("a read_write ybm_amp_endpoint on %s%s and set parent_endpoint_id of this branch to its endpoint_id, "+
		"so that the branch is created after it.", parent, password)
}

// checkAmpParentEndpointID returns an error when id is not the ID of the read_write endpoint of
// the parent branch.
func checkAmpParentEndpointID(f ampForkParent, pool, clusterName, parent, id string) error {
	clusterPrefix := ampKindEndpoint + "/" + ampClusterName(pool, clusterName) + "/"
	parentPrefix := ampKindEndpoint + "/" + ampBranchName(pool, clusterName, parent) + "/"
	for _, o := range f.env.Observed {
		if o.Kind != ampKindEndpoint || o.Attrs["id"] != id || !strings.HasPrefix(o.ID, clusterPrefix) {
			continue
		}
		names := strings.Split(strings.TrimPrefix(o.ID, clusterPrefix), "/")
		endpoint := names[len(names)-1]
		if !strings.HasPrefix(o.ID, parentPrefix) {
			return fmt.Errorf("parent_endpoint_id %s is endpoint %s of branch %s, not of %s, which this branch is forked from",
				id, endpoint, names[0], parent)
		}
		// The role is the endpoint's own: the parent's writer may be another endpoint, as while
		// this one is being deleted.
		declared, ok := findAmpDesired(f.env.Desired, ampKindEndpoint, strings.TrimPrefix(o.ID, ampKindEndpoint+"/"))
		if !ok {
			return fmt.Errorf("parent_endpoint_id %s is endpoint %s of branch %s, which is being deleted", id, endpoint, parent)
		}
		var spec ampEndpointSpec
		_ = json.Unmarshal(declared.Spec, &spec)
		if role := spec.Role; role != ampRoleReadWrite && (role != "" || o.Attrs["role"] != ampRoleReadWrite) {
			return fmt.Errorf("parent_endpoint_id %s is endpoint %s of branch %s, which is not read_write. "+
				"AMP forks a branch from its parent's read_write endpoint", id, endpoint, parent)
		}
		return nil
	}
	return fmt.Errorf("parent_endpoint_id %s is not the ID of an endpoint of cluster %s", id, clusterName)
}

// checkAmpParentEndpointPlan refuses, at plan time, a new branch that AMP could not fork: one
// whose parent has no read_write endpoint and that does not say, with parent_endpoint_id, that the
// configuration creates one. Terraform shows the provider one resource at a time, so the reference
// is the only way to tell that configuration from one that forgot the endpoint; it also makes
// Terraform create the endpoint first. An endpoint_id that is not known yet is one of an endpoint
// this apply creates, and is checked when the branch is created. A known one is checked here.
//
// A branch that is created again because its cluster is replaced, which shows as a cluster_id not
// known yet, is planned like a new one in a new cluster. An existing branch is left alone: its
// parent's endpoint mattered only when it was forked.
//
// What cannot be read is left to the apply, which reports it in full.
func checkAmpParentEndpointPlan(ctx context.Context, p provider, req resource.ModifyPlanRequest) diag.Diagnostics {
	var diags diag.Diagnostics
	if !p.configured {
		return diags
	}
	config := func(name string) types.String {
		var v types.String
		if req.Config.GetAttribute(ctx, path.Root(name), &v).HasError() {
			return types.StringUnknown()
		}
		return v
	}
	clusterID := config("cluster_id")
	if !req.State.Raw.IsNull() && !clusterID.IsUnknown() {
		return diags
	}
	endpointID, parentBranch, forkPoint := config("parent_endpoint_id"), config("parent_branch"), config("fork_point_lsn")
	environmentId, storagePool, clusterName := config("environment_id"), config("storage_pool"), config("cluster_name")
	if endpointID.IsUnknown() || parentBranch.IsUnknown() || clusterName.IsUnknown() {
		return diags
	}
	parent := stringOr(parentBranch, ampDefaultBranch)
	// A cluster whose ID, environment or storage pool is not known yet does not exist yet, and
	// neither does anything in it.
	var forkParent ampForkParent
	pool, located := "", false
	if !clusterID.IsUnknown() && !environmentId.IsUnknown() && !storagePool.IsUnknown() {
		accountId, ok, _ := getAccountId(ctx, p.client)
		if !ok {
			return diags
		}
		scope := newAmpScope(p.client, accountId, stringOr(environmentId, ""), stringOr(storagePool, ""))
		snap, err := scope.snapshot(ctx)
		if err != nil {
			return diags
		}
		pool, located = scope.pool(), true
		forkParent = ampForkParentOf(snap, pool, clusterName.ValueString(), parent)
	}
	// A main that does not exist yet is that of a cluster that does not, which has no password.
	if !forkParent.exists && parent == ampDefaultBranch {
		forkParent.needsPassword = true
	}
	if !endpointID.IsNull() {
		// An ID that is known is that of an endpoint that exists, so it is checked also when the
		// parent does not: it cannot be the endpoint of a branch that is not there yet.
		if located {
			if err := checkAmpParentEndpointID(forkParent, pool, clusterName.ValueString(), parent, endpointID.ValueString()); err != nil {
				diags.AddAttributeError(path.Root("parent_endpoint_id"), "Not the parent's read_write endpoint", err.Error())
			}
		}
		return diags
	}
	if forkParent.writer == "" && forkParent.needsWriter(!forkPoint.IsNull()) {
		diags.AddAttributeError(path.Root("parent_endpoint_id"), "Missing parent_endpoint_id",
			forkParent.noWriterError(clusterName.ValueString(), parent).Error())
	}
	return diags
}

// waitForAmpParentWriter waits until AMP can fork a new branch from its parent, which it does
// from the parent's read_write endpoint (see needsWriter). A parent without one fails at once and
// says what to create: the plan lets a branch through only when the endpoint exists or is given
// with parent_endpoint_id, which makes Terraform create it first. An endpoint that is declared is
// waited for, for as long as it takes to come up.
func waitForAmpParentWriter(ctx context.Context, scope ampScope, clusterName, parent string, forkPointGiven bool, parentEndpointID string) error {
	pool := scope.pool()
	retried := ampRetryClock{}
	return ampPoll(ctx, "a read_write endpoint on branch "+parent, func(ctx context.Context) (string, error) {
		snap, err := scope.snapshot(ctx)
		if err != nil {
			return "", err
		}
		forkParent := ampForkParentOf(snap, pool, clusterName, parent)
		if !forkParent.exists {
			// Creating the branch reports the missing cluster or parent.
			return "", nil
		}
		if parentEndpointID != "" {
			if err := checkAmpParentEndpointID(forkParent, pool, clusterName, parent, parentEndpointID); err != nil {
				return "", err
			}
		}
		if !forkParent.needsWriter(forkPointGiven) {
			return "", nil
		}
		writer := forkParent.writer
		if writer == "" {
			return "", forkParent.noWriterError(clusterName, parent)
		}
		env := forkParent.env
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
		"set its settings with the cluster's main_branch. " + ampBranchFixed)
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
	attributes["parent_endpoint_id"] = schema.StringAttribute{
		Description: "The endpoint_id of the parent branch's read_write endpoint, which AMP forks the branch from. " +
			"Set it to that ybm_amp_endpoint's endpoint_id when the endpoint is created in the same apply as this branch: " +
			"the branch is then created after it. Required when the parent branch has no read_write endpoint yet, " +
			"unless fork_point_lsn is given and the cluster has its password. Used only to create the branch: " +
			"a later change to it, or to the endpoint, changes nothing in the branch, and shows as an in-place update, " +
			"as it does for an imported branch. While it refers to the endpoint, the branch depends on it: " +
			"terraform destroy -target of the endpoint destroys the branch too, with its data. " +
			"To avoid that, remove the attribute once the branch exists.",
		Optional: true,
	}
	attributes["pg_settings"] = ampPgSettingsAttribute("PostgreSQL settings of the branch, such as work_mem. They apply to every endpoint on the branch; " +
		"an endpoint's own pg_settings override them.")
	attributes["write_lease"] = ampWriteLeaseAttribute("the branch")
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
	resp.Diagnostics.Append(checkAmpParentEndpointPlan(ctx, r.p, req)...)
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
	if err := waitForAmpParentWriter(ctx, scope, clusterName, parent, spec.ForkPointLsn != "", plan.ParentEndpointID.ValueString()); err != nil {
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
		// AMP refuses a write lease and extensions on a new branch, so they are declared once it
		// exists, the extensions with those it started with from its parent.
		after := ampBranchSpec{WriteTokenSettings: managedWriteLease(plan.WriteLease, nil)}
		what := "the write lease was not applied"
		if extensions := stringsFromTf(plan.Extensions); len(extensions) > 0 {
			snap, err := scope.snapshot(ctx)
			if err != nil {
				return err
			}
			if env, ok := ampEnvDeclaring(snap, ampKindBranch, branchPath); ok {
				extensions = ampWithExtensions(extensions, ampBranchExtensions(env, pool, clusterName, branchName, false))
			}
			after.Extensions, what = extensions, "the extensions were not added"
			if after.WriteTokenSettings != nil {
				what = "the write lease and extensions were not applied"
			}
		}
		if after.WriteTokenSettings == nil && after.Extensions == nil {
			return nil
		}
		items := []ampPatchItem{{Kind: ampKindBranch, Name: branchPath, Spec: after}}
		if err := scope.apply(ctx, region, ampIntentUpdate, items); err != nil {
			return fmt.Errorf("%s: %v", what, err)
		}
		if err := waitForAmp(ctx, scope, targets); err != nil {
			return ampWithdrawRefused(ctx, scope, region, clusterName, branchName, fmt.Errorf("%s: %v", what, err))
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
		AccountID:        types.StringValue(scope.accountId),
		EnvironmentID:    optionalString(prior.EnvironmentID),
		StoragePool:      optionalString(prior.StoragePool),
		ClusterName:      types.StringValue(clusterName),
		ClusterID:        ampClusterIDToTf(snap, pool, clusterName, prior.ClusterID),
		BranchName:       types.StringValue(branchName),
		ForkPointLsn:     tfString(spec.ForkPointLsn),
		ParentEndpointID: optionalString(prior.ParentEndpointID),
		PgSettings:       mapToTf(derefMap(spec.PgSettings), prior.PgSettings),
		WriteLease:       ampWriteLeaseToTf(spec.WriteTokenSettings, prior.WriteLease),
		Extensions:       stringsToTf(ampKeptExtensions(extensions, prior.Extensions), prior.Extensions),
		Ttl:              types.StringNull(),
		ForceDestroy:     prior.ForceDestroy,
		State:            types.StringValue("creating"),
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
		state.PgSettings, state.WriteLease, state.Extensions = ampEmptyMap(), ampImportedWriteLease(), ampAllExtensions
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
	spec := ampBranchSpec{
		PgSettings:         managedMap(plan.PgSettings, state.PgSettings),
		WriteTokenSettings: managedWriteLease(plan.WriteLease, state.WriteLease),
		Extensions:         stringsFromTf(plan.Extensions),
	}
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
	if spec.PgSettings != nil || spec.WriteTokenSettings != nil || spec.Extensions != nil {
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
