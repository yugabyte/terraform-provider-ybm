/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	//"github.com/hashicorp/terraform-plugin-log/tflog"
	retry "github.com/sethvargo/go-retry"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

func (r *resourceVPCPeering) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: `The resource to create a VPC peering in YugabyteDB Aeon.`,
		Attributes: map[string]schema.Attribute{
			"account_id": schema.StringAttribute{
				Description: "The ID of the account this VPC peering belongs to.",
				Computed:    true,
			},
			"project_id": schema.StringAttribute{
				Description: "The ID of the project this VPC peering belongs to.",
				Computed:    true,
			},
			"vpc_peering_id": schema.StringAttribute{
				Description: "The ID of the VPC peering.",
				Computed:    true,
			},
			"name": schema.StringAttribute{
				Description:   "The name of the VPC peering.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"yugabytedb_vpc_id": schema.StringAttribute{
				Description:   "The ID of the VPC where the YugabyteDB cluster is deployed.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"application_vpc_info": schema.SingleNestedAttribute{
				Description: "The details for the VPC where the application is deployed.",
				Required:    true,
				Attributes: map[string]schema.Attribute{
					"cloud": schema.StringAttribute{
						Description:   "The cloud provider (AWS, AZURE or GCP) where the application is deployed.",
						Required:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"project": schema.StringAttribute{
						Description:   "The project ID for GCP.",
						Optional:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"account_id": schema.StringAttribute{
						Description:   "The account ID for AWS.",
						Optional:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"region": schema.StringAttribute{
						Description:   "The region where the application is deployed.",
						Optional:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"vpc_id": schema.StringAttribute{
						Description:   "The ID of the VPC in which the application is deployed.",
						Required:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"cidr": schema.StringAttribute{
						Description:        "One CIDR of the VPC in which the application is deployed: the first one the API returns. Use cidrs instead. Upgrade the provider before you edit the CIDRs of a peering outside Terraform: with an older provider, removing that CIDR outside Terraform makes the next plan replace the peering.",
						DeprecationMessage: "Use cidrs instead. cidr is one CIDR of cidrs.",
						Computed:           true,
						Optional:           true,
						Validators: []validator.String{
							stringvalidator.ConflictsWith(path.MatchRelative().AtParent().AtName("cidrs")),
						},
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.RequiresReplaceIfConfigured(),
							vpcPeeringCIDRPlanModifier{},
						},
					},
					"cidrs": schema.SetAttribute{
						Description: "The CIDRs of the VPC in which the application is deployed. Required for AWS, unless cidr is set. At most one on GCP. The order does not matter. " +
							"On AWS, a change updates the VPC peering in place. A CIDR that you remove loses access at once, and its open connections break. On GCP, a change replaces the VPC peering. " +
							"While cidrs is set, a CIDR added to the peering outside Terraform is removed by the next apply: add the CIDR to cidrs instead. " +
							"Upgrade the provider before you edit the CIDRs of a peering outside Terraform: an older provider cannot read a peering while its CIDRs are being edited.",
						ElementType: types.StringType,
						Computed:    true,
						Optional:    true,
						Validators: []validator.Set{
							setvalidator.SizeAtLeast(1),
							setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1)),
						},
						PlanModifiers: []planmodifier.Set{vpcPeeringCIDRsPlanModifier{}},
					},
				},
			},
			"vpc_peering_state": schema.StringAttribute{
				Description:   "The state of the VPC peering.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{vpcPeeringStatePlanModifier{}},
			},
		},
	}
}

func newResourceVPCPeering() resource.Resource {
	return &resourceVPCPeering{}
}

func (r *resourceVPCPeering) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vpc_peering"
}

func (r *resourceVPCPeering) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.p = configuredProvider(req.ProviderData)
}

type resourceVPCPeering struct {
	p provider
}

// The peering states of a CIDR edit.
const (
	vpcPeeringStateActive       = string(openapiclient.PEERINGSTATEENUM_ACTIVE)
	vpcPeeringStateUpdating     = string(openapiclient.PEERINGSTATEENUM_UPDATING)
	vpcPeeringStateUpdateFailed = string(openapiclient.PEERINGSTATEENUM_UPDATE_FAILED)
)

var (
	// vpcPeeringPollInterval is how often the provider reads a peering while it waits for it.
	// Tests make it shorter.
	vpcPeeringPollInterval = 10 * time.Second
	// vpcPeeringEditTimeout is how long the provider waits for a CIDR edit to finish. An edit changes
	// routes and the firewalls of every cluster that uses the peering.
	vpcPeeringEditTimeout = 30 * time.Minute
	// vpcPeeringBusyTimeout is how long the provider retries an edit that the API refuses with 409,
	// because a cluster that uses the peering is busy.
	vpcPeeringBusyTimeout = 5 * time.Minute
)

var _ resource.ResourceWithValidateConfig = &resourceVPCPeering{}

// ValidateConfig refuses more than one CIDR on GCP at plan time. Multiple CIDRs on a peering are an
// AWS feature: GCP peering exchanges subnet routes by itself, and uses the CIDRs only to check for
// overlap with the YugabyteDB Aeon VPC. One CIDR stays allowed, so a GCP config can move off the
// deprecated cidr.
func (r resourceVPCPeering) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cloud types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cloud"), &cloud)...)
	_, cidrs := vpcPeeringCIDRsInConfig(ctx, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || cloud.IsNull() || cloud.IsUnknown() || cloud.ValueString() != "GCP" {
		return
	}
	// An unknown set, or one with unknown elements, may still hold one CIDR: the API checks it then.
	if values, ok := knownStrings(ctx, cidrs); ok && len(values) > 1 {
		resp.Diagnostics.AddAttributeError(path.Root("application_vpc_info").AtName("cidrs"), "Only one CIDR on GCP",
			"More than one CIDR on a VPC peering is supported only for AWS. Set at most one CIDR in cidrs for GCP.")
	}
}

func getVPCPeeringPlan(ctx context.Context, plan tfsdk.Plan, vpcPeering *VPCPeering) diag.Diagnostics {
	// NOTE: currently must manually fill out each attribute due to usage of Go structs
	// Once the opt-in conversion of null or unknown values to the empty value is implemented, this can all be replaced with req.Plan.Get(ctx, &vpc)
	// See https://www.terraform.io/plugin/framework/accessing-values#conversion-rules
	// I tried implementing Unknownable instead but could not get it to work.
	var diags diag.Diagnostics

	diags.Append(plan.GetAttribute(ctx, path.Root("vpc_peering_id"), &vpcPeering.VPCPeeringID)...)
	diags.Append(plan.GetAttribute(ctx, path.Root("yugabytedb_vpc_id"), &vpcPeering.YugabyteDBVPCID)...)
	diags.Append(plan.GetAttribute(ctx, path.Root("name"), &vpcPeering.Name)...)
	diags.Append(plan.GetAttribute(ctx, path.Root("application_vpc_info"), &vpcPeering.ApplicationVPCInfo)...)

	return diags
}

// Create vpc peering
func (r resourceVPCPeering) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {

	if !r.p.configured {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The provider wasn't configured before being applied, likely because it depends on an unknown value from another resource.",
		)
		return
	}

	var plan VPCPeering
	var accountId, message string
	var getAccountOK bool
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	resp.Diagnostics.Append(getVPCPeeringPlan(ctx, req.Plan, &plan)...)
	// The CIDRs are sent as configured: the plan also has cidrs computed from cidr, and cidr from
	// cidrs.
	var config VPCPeering
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	apiClient := r.p.client

	accountId, getAccountOK, message = getAccountId(ctx, apiClient)
	if !getAccountOK {
		resp.Diagnostics.AddError("Unable to get account ID", message)
		return
	}

	if (!plan.VPCPeeringID.IsUnknown() && !plan.VPCPeeringID.IsNull()) || plan.VPCPeeringID.ValueString() != "" {
		resp.Diagnostics.AddError(
			"VPC Peering ID provided for new VPC peering",
			"The vpc_peering_id was provided even though a new VPC peering is being created. Do not include this field in the provider when creating a new peering.",
		)
		return
	}
	projectId, getProjectOK, message := getProjectId(ctx, apiClient, accountId)
	if !getProjectOK {
		resp.Diagnostics.AddError("Unable to get project ID", message)
		return
	}

	vpcPeeringName := plan.Name.ValueString()
	yugabyteDBVPCID := plan.YugabyteDBVPCID.ValueString()
	applicationCloud := plan.ApplicationVPCInfo.Cloud.ValueString()
	applicationVPCID := plan.ApplicationVPCInfo.VPCID.ValueString()

	applicationVPCSpec := *openapiclient.NewCustomerVpcSpecWithDefaults()
	applicationVPCSpec.SetExternalVpcId(applicationVPCID)
	applicationVPCSpec.SetCloudInfo(*openapiclient.NewVpcCloudInfo(openapiclient.CloudEnum(applicationCloud)))

	// The Region, CIDR and Account ID are required only for AWS. They are not required for GCP. Project is required only in GCP.
	if applicationCloud == "AWS" {
		if !plan.ApplicationVPCInfo.Project.IsNull() {
			resp.Diagnostics.AddError("Project needs to specified only in GCP", "You must not specify the application VPC project for AWS.")
			return
		}
		if plan.ApplicationVPCInfo.Region.IsNull() {
			resp.Diagnostics.AddError("No region specified", "You must specify the application VPC region for AWS.")
			return
		}
		applicationRegion := plan.ApplicationVPCInfo.Region.ValueString()
		applicationVPCSpec.CloudInfo.SetRegion(applicationRegion)
		if !setApplicationVPCCIDRs(ctx, config.ApplicationVPCInfo, &applicationVPCSpec, &resp.Diagnostics) {
			if !resp.Diagnostics.HasError() {
				resp.Diagnostics.AddError("No Application VPC CIDR specified", "The application VPC CIDRs (cidrs) must be provided for AWS cloud.")
			}
			return
		}
		if plan.ApplicationVPCInfo.AccountID.IsNull() {
			resp.Diagnostics.AddError("No Application VPC Account ID specified", "The application VPC Account ID must be provided for AWS cloud.")
			return
		}
		applicationVPCAccountID := plan.ApplicationVPCInfo.AccountID.ValueString()
		applicationVPCSpec.SetCloudProviderProject(applicationVPCAccountID)
	} else if applicationCloud == "GCP" {
		if !plan.ApplicationVPCInfo.AccountID.IsNull() {
			resp.Diagnostics.AddError("Account ID needs to specifid only in AWS", "You must not specify the application VPC account ID for GCP.")
			return
		}
		if !plan.ApplicationVPCInfo.Region.IsNull() {
			resp.Diagnostics.AddError("Region needs to specifid only in AWS", "You must not specify the application VPC region for GCP.")
			return
		}
		if plan.ApplicationVPCInfo.Project.IsNull() {
			resp.Diagnostics.AddError("No Application VPC Project specified", "The application VPC Project must be provided for GCP cloud.")
			return
		}
		applicationVPCProject := plan.ApplicationVPCInfo.Project.ValueString()
		applicationVPCSpec.SetCloudProviderProject(applicationVPCProject)
		setApplicationVPCCIDRs(ctx, config.ApplicationVPCInfo, &applicationVPCSpec, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}

	} else {
		resp.Diagnostics.AddError("Invalid cloud provider specified", "The cloud provider must be either AWS or GCP.")
		return
	}

	vpcPeeringSpec := *openapiclient.NewVpcPeeringSpec(yugabyteDBVPCID, vpcPeeringName, applicationVPCSpec)

	vpcPeeringResp, response, err := apiClient.NetworkApi.CreateVpcPeering(ctx, accountId, projectId).VpcPeeringSpec(vpcPeeringSpec).Execute()
	if err != nil {
		errMsg := getErrorMessage(response, err)
		resp.Diagnostics.AddError("Unable to create VPC peering", errMsg)
		return
	}
	vpcPeeringId := vpcPeeringResp.Data.Info.Id

	if recordCreatedResource(ctx, req.Plan, resp, "VPC peering", vpcPeeringId, map[string]attr.Value{"account_id": types.StringValue(accountId), "project_id": types.StringValue(projectId), "vpc_peering_id": types.StringValue(vpcPeeringId)}) {
		defer warnIfCreateIncomplete(resp, "VPC peering", vpcPeeringId)
	}

	retryPolicy := retry.NewConstant(10 * time.Second)
	retryPolicy = retry.WithMaxDuration(600*time.Second, retryPolicy)
	err = retry.Do(ctx, retryPolicy, func(ctx context.Context) error {
		vpcResp, _, err := apiClient.NetworkApi.GetVpcPeering(ctx, accountId, projectId, vpcPeeringId).Execute()
		if err == nil {
			// VPC peering is a 2 step process. Once it is in pending state, it is up to the customer to confirm the peering.
			if vpcResp.Data.Info.State == "ACTIVE" || vpcResp.Data.Info.State == "PENDING" {
				return nil
			}
		}
		return retry.RetryableError(errors.New("VPC peering creation in progress."))
	})

	if err != nil {
		resp.Diagnostics.AddError("Could not create vpc peering", "The operation timed out waiting for the VPC peering creation.")
		return
	}

	vpcPeering, readOK, message := resourceVPCPeeringRead(accountId, projectId, vpcPeeringId, apiClient)
	if !readOK {
		resp.Diagnostics.AddError("Unable to read the state of the VPC peering", message)
		return
	}

	diags = resp.State.Set(ctx, &vpcPeering)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func getIDsFromVPCPeeringState(ctx context.Context, state tfsdk.State, vpcPeering *VPCPeering) {
	state.GetAttribute(ctx, path.Root("account_id"), &vpcPeering.AccountID)
	state.GetAttribute(ctx, path.Root("project_id"), &vpcPeering.ProjectID)
	state.GetAttribute(ctx, path.Root("vpc_peering_id"), &vpcPeering.VPCPeeringID)
}

func resourceVPCPeeringRead(accountId string, projectId string, vpcPeeringId string, apiClient *openapiclient.APIClient) (vpcPeering VPCPeering, readOK bool, errorMessage string) {
	vpcPeeringResp, response, err := apiClient.NetworkApi.GetVpcPeering(context.Background(), accountId, projectId, vpcPeeringId).Execute()
	if err != nil {
		errMsg := getErrorMessage(response, err)
		return vpcPeering, false, errMsg
	}

	vpcPeering.AccountID = types.StringValue(accountId)
	vpcPeering.ProjectID = types.StringValue(projectId)
	vpcPeering.VPCPeeringID = types.StringValue(vpcPeeringId)

	vpcPeering.Name = types.StringValue(vpcPeeringResp.Data.Spec.GetName())
	vpcPeering.YugabyteDBVPCID = types.StringValue(vpcPeeringResp.Data.Spec.GetInternalYugabyteVpcId())
	vpcPeering.VPCPeeringState = types.StringValue(string(vpcPeeringResp.Data.Info.GetState()))
	cloud := string(vpcPeeringResp.Data.Spec.CustomerVpc.CloudInfo.GetCode())
	vpcPeering.ApplicationVPCInfo.Cloud = types.StringValue(cloud)
	if cloud == "AWS" {
		vpcPeering.ApplicationVPCInfo.AccountID = types.StringValue(vpcPeeringResp.Data.Spec.CustomerVpc.GetCloudProviderProject())
		vpcPeering.ApplicationVPCInfo.Project = types.StringNull()
		vpcPeering.ApplicationVPCInfo.Region = types.StringValue(vpcPeeringResp.Data.Spec.CustomerVpc.CloudInfo.GetRegion())
	} else {
		vpcPeering.ApplicationVPCInfo.Project = types.StringValue(vpcPeeringResp.Data.Spec.CustomerVpc.GetCloudProviderProject())
		vpcPeering.ApplicationVPCInfo.AccountID = types.StringNull()
		vpcPeering.ApplicationVPCInfo.Region = types.StringNull()
	}

	vpcPeering.ApplicationVPCInfo.VPCID = types.StringValue(vpcPeeringResp.Data.Spec.CustomerVpc.GetExternalVpcId())
	cidr := vpcPeeringResp.Data.Spec.CustomerVpc.GetCidr()
	vpcPeering.ApplicationVPCInfo.CIDR = types.StringValue(cidr)
	cidrs := vpcPeeringResp.Data.Spec.CustomerVpc.GetCidrs()
	if len(cidrs) == 0 && cidr != "" {
		// An apiserver older than the cidrs field returns only cidr.
		cidrs = []string{cidr}
	}
	if len(cidrs) == 0 {
		vpcPeering.ApplicationVPCInfo.CIDRs = types.SetNull(types.StringType)
	} else {
		vpcPeering.ApplicationVPCInfo.CIDRs = stringSet(cidrs)
	}

	return vpcPeering, true, ""
}

// stringSet returns a known set of the strings.
func stringSet(values []string) types.Set {
	elems := make([]attr.Value, 0, len(values))
	for _, v := range values {
		elems = append(elems, types.StringValue(v))
	}
	return types.SetValueMust(types.StringType, elems)
}

// setApplicationVPCCIDRs sets the CIDRs of the configuration on the spec: cidrs if it is
// configured, else the deprecated cidr. It returns false when the configuration has neither.
// cidrs is sent sorted, so the first CIDR, which the API returns as cidr, does not depend on the
// order Terraform gives the set in.
func setApplicationVPCCIDRs(ctx context.Context, info ApplicationVPCInfo, spec *openapiclient.CustomerVpcSpec, diags *diag.Diagnostics) bool {
	if !info.CIDRs.IsNull() && !info.CIDRs.IsUnknown() {
		var cidrs []string
		diags.Append(info.CIDRs.ElementsAs(ctx, &cidrs, false)...)
		if diags.HasError() {
			return false
		}
		slices.Sort(cidrs)
		spec.SetCidrs(cidrs)
		return true
	}
	if !info.CIDR.IsNull() && !info.CIDR.IsUnknown() && info.CIDR.ValueString() != "" {
		spec.SetCidr(info.CIDR.ValueString())
		return true
	}
	return false
}

// knownStrings returns the strings of a known, non-null set, sorted. It returns false when the set
// or any of its elements is null or unknown.
func knownStrings(ctx context.Context, s types.Set) ([]string, bool) {
	if s.IsNull() || s.IsUnknown() {
		return nil, false
	}
	var values []string
	if diags := s.ElementsAs(ctx, &values, false); diags.HasError() {
		return nil, false
	}
	slices.Sort(values)
	return values, true
}

// vpcPeeringIdentityPaths are the attributes, other than cidr and cidrs, that a configuration sets:
// each one the schema marks required or optional, as names from the root. Every change to one of
// them replaces the peering. They come from the schema, so a new attribute is part of them.
var vpcPeeringIdentityPaths = sync.OnceValue(func() [][]string {
	var resp resource.SchemaResponse
	(&resourceVPCPeering{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	var paths [][]string
	var walk func(prefix []string, attrs map[string]schema.Attribute)
	walk = func(prefix []string, attrs map[string]schema.Attribute) {
		for name, a := range attrs {
			p := append(slices.Clone(prefix), name)
			if nested, ok := a.(schema.SingleNestedAttribute); ok {
				walk(p, nested.Attributes)
				continue
			}
			if (a.IsRequired() || a.IsOptional()) && name != "cidr" && name != "cidrs" {
				paths = append(paths, p)
			}
		}
	}
	walk(nil, resp.Schema.Attributes)
	slices.SortFunc(paths, func(a, b []string) int { return slices.Compare(a, b) })
	return paths
})

// rawAt returns the value at the attribute names in v, or false if a step is missing, null or
// unknown before the last name.
func rawAt(v tftypes.Value, names []string) (tftypes.Value, bool) {
	for _, name := range names {
		var attrs map[string]tftypes.Value
		if !v.IsKnown() || v.IsNull() || v.As(&attrs) != nil {
			return tftypes.Value{}, false
		}
		next, ok := attrs[name]
		if !ok {
			return tftypes.Value{}, false
		}
		v = next
	}
	return v, true
}

// vpcPeeringIdentityChanged reports whether an attribute other than the CIDRs differs between the
// plan and the state, or cannot be told yet. The peering is then replaced, and a computed CIDR value
// from the state is wrong.
func vpcPeeringIdentityChanged(plan tftypes.Value, state tftypes.Value) bool {
	for _, p := range vpcPeeringIdentityPaths() {
		planned, ok1 := rawAt(plan, p)
		prior, ok2 := rawAt(state, p)
		if !ok1 || !ok2 || !planned.IsFullyKnown() || !planned.Equal(prior) {
			return true
		}
	}
	return false
}

// vpcPeeringCIDRsInConfig returns the configured cidr and cidrs of application_vpc_info.
func vpcPeeringCIDRsInConfig(ctx context.Context, config tfsdk.Config, diags *diag.Diagnostics) (types.String, types.Set) {
	var cidr types.String
	var cidrs types.Set
	diags.Append(config.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cidr"), &cidr)...)
	diags.Append(config.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cidrs"), &cidrs)...)
	return cidr, cidrs
}

// vpcPeeringCIDRPlanModifier plans the deprecated cidr when the config does not set it. cidr is one
// CIDR of cidrs: the first one the API returns. With cidrs configured, a peering that stays with the
// same CIDRs keeps its cidr. A new peering gets the first CIDR in sorted order, as the provider sends
// cidrs sorted. Without this, a config that moves from cidr = "X" to cidrs = ["X"] would show cidr
// as known after apply.
type vpcPeeringCIDRPlanModifier struct{}

var _ planmodifier.String = vpcPeeringCIDRPlanModifier{}

func (m vpcPeeringCIDRPlanModifier) Description(_ context.Context) string {
	return "Plans cidr as a CIDR of cidrs, or keeps its state when neither is configured."
}

func (m vpcPeeringCIDRPlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m vpcPeeringCIDRPlanModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.ConfigValue.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	_, cidrs := vpcPeeringCIDRsInConfig(ctx, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	stays := !req.State.Raw.IsNull() && !req.StateValue.IsNull() && !req.StateValue.IsUnknown() &&
		!vpcPeeringIdentityChanged(req.Plan.Raw, req.State.Raw)
	if !cidrs.IsNull() {
		values, ok := knownStrings(ctx, cidrs)
		if !ok {
			// Not known yet: cidr stays unknown.
			return
		}
		if stays {
			// The CIDRs of the peering before this plan. A state from an older provider has only cidr.
			var priorCIDRs types.Set
			resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cidrs"), &priorCIDRs)...)
			prior, priorKnown := knownStrings(ctx, priorCIDRs)
			if !priorKnown {
				prior, priorKnown = []string{req.StateValue.ValueString()}, true
			}
			if slices.Equal(prior, values) {
				resp.PlanValue = req.StateValue
				return
			}
		}
		resp.PlanValue = types.StringValue(values[0])
		return
	}
	// Neither is configured: an existing peering keeps its CIDR unless it is replaced.
	if stays {
		resp.PlanValue = req.StateValue
	}
}

// vpcPeeringCIDRsPlanModifier plans cidrs, and replaces a GCP peering when its CIDRs change.
//
// On AWS a change to cidrs updates the peering in place. Only an AWS peering's CIDRs can be edited,
// so on GCP a change replaces the peering. The order does not matter. A config that moves from
// cidr = "X" to cidrs = ["X"] is no change, even against a state that an older provider wrote,
// which has no cidrs. When cidrs is not configured, it is the configured cidr, or keeps its state.
type vpcPeeringCIDRsPlanModifier struct{}

var _ planmodifier.Set = vpcPeeringCIDRsPlanModifier{}

func (m vpcPeeringCIDRsPlanModifier) Description(_ context.Context) string {
	return "Updates an AWS VPC peering in place when its CIDRs change, and replaces a GCP one."
}

func (m vpcPeeringCIDRsPlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m vpcPeeringCIDRsPlanModifier) PlanModifySet(ctx context.Context, req planmodifier.SetRequest, resp *planmodifier.SetResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	cidr, cidrs := vpcPeeringCIDRsInConfig(ctx, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	hasState := !req.State.Raw.IsNull()
	var priorCIDR types.String
	if hasState {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cidr"), &priorCIDR)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	// The CIDRs of the peering before this plan. A state from an older provider has only cidr.
	prior, priorKnown := knownStrings(ctx, req.StateValue)
	if !priorKnown && !priorCIDR.IsNull() && !priorCIDR.IsUnknown() && priorCIDR.ValueString() != "" {
		prior, priorKnown = []string{priorCIDR.ValueString()}, true
	}

	if !cidrs.IsNull() {
		configured, ok := knownStrings(ctx, cidrs)
		// A value not known yet may differ from the state, so it is a change too.
		if hasState && (!ok || !priorKnown || !slices.Equal(configured, prior)) {
			var cloud types.String
			resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cloud"), &cloud)...)
			if cloud.ValueString() != "AWS" {
				resp.RequiresReplace = true
			}
		}
		return
	}
	if cidr.IsUnknown() {
		if hasState {
			resp.RequiresReplace = true
		}
		return
	}

	if !cidr.IsNull() && cidr.ValueString() != "" {
		// The deprecated cidr is configured. A change to it replaces the peering.
		if hasState && priorCIDR.Equal(cidr) && !vpcPeeringIdentityChanged(req.Plan.Raw, req.State.Raw) {
			// The peering keeps the CIDRs it has, including ones added outside Terraform. A state
			// from an older provider has no cidrs until the next refresh.
			if !req.StateValue.IsNull() {
				resp.PlanValue = req.StateValue
			}
			return
		}
		resp.PlanValue = stringSet([]string{cidr.ValueString()})
		return
	}

	// Neither is configured: an existing peering keeps its CIDRs unless it is replaced.
	if !hasState || req.StateValue.IsNull() || vpcPeeringIdentityChanged(req.Plan.Raw, req.State.Raw) {
		return
	}
	resp.PlanValue = req.StateValue
}

// vpcPeeringStatePlanModifier plans ACTIVE for a peering whose last CIDR edit failed. The API then
// already returns the CIDRs of the failed edit, so the config and the state agree, and without this
// the next apply would not retry the edit. With it, the plan shows the state change, and Update
// sends the CIDRs again.
type vpcPeeringStatePlanModifier struct{}

var _ planmodifier.String = vpcPeeringStatePlanModifier{}

func (m vpcPeeringStatePlanModifier) Description(_ context.Context) string {
	return "Plans a retry of a failed CIDR edit."
}

func (m vpcPeeringStatePlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m vpcPeeringStatePlanModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.StateValue.ValueString() != vpcPeeringStateUpdateFailed ||
		vpcPeeringIdentityChanged(req.Plan.Raw, req.State.Raw) {
		return
	}
	resp.PlanValue = types.StringValue(vpcPeeringStateActive)
}

// waitWhileVPCPeeringUpdating reads the peering until no CIDR edit runs on it, and returns it.
func waitWhileVPCPeeringUpdating(ctx context.Context, apiClient *openapiclient.APIClient, accountId, projectId, vpcPeeringId string) (VPCPeering, error) {
	var vpcPeering VPCPeering
	policy := retry.WithMaxDuration(vpcPeeringEditTimeout, retry.NewConstant(vpcPeeringPollInterval))
	err := retry.Do(ctx, policy, func(ctx context.Context) error {
		p, readOK, message := resourceVPCPeeringRead(accountId, projectId, vpcPeeringId, apiClient)
		if !readOK {
			return errors.New(message)
		}
		vpcPeering = p
		if p.VPCPeeringState.ValueString() == vpcPeeringStateUpdating {
			return retry.RetryableError(errors.New("the CIDRs of the VPC peering are still being edited"))
		}
		return nil
	})
	return vpcPeering, err
}

// firstCIDRFirst returns the sorted CIDRs with the planned cidr moved to the front. The API returns
// the first CIDR it gets as cidr, so the peering then has the planned cidr. The plan keeps the cidr
// of the state when the CIDRs do not change, as when a failed edit is retried, and that cidr need
// not be the smallest CIDR.
func firstCIDRFirst(sorted []string, cidr types.String) []string {
	i := slices.Index(sorted, cidr.ValueString())
	if cidr.IsNull() || cidr.IsUnknown() || i <= 0 {
		return sorted
	}
	return append([]string{sorted[i]}, slices.Delete(slices.Clone(sorted), i, i+1)...)
}

// editVPCPeeringCIDRs asks the API to set the CIDRs of the peering. It retries while a cluster
// that uses the peering is busy. The returned error is for the user.
func editVPCPeeringCIDRs(ctx context.Context, apiClient *openapiclient.APIClient, accountId, projectId, vpcPeeringId string, cidrs []string) error {
	spec := openapiclient.NewEditVpcPeeringSpec(*openapiclient.NewEditCustomerVpcSpec(cidrs))
	policy := retry.WithMaxDuration(vpcPeeringBusyTimeout, retry.NewConstant(vpcPeeringPollInterval))
	return retry.Do(ctx, policy, func(ctx context.Context) error {
		_, response, err := apiClient.NetworkApi.EditVpcPeering(ctx, accountId, projectId, vpcPeeringId).EditVpcPeeringSpec(*spec).Execute()
		if err == nil {
			return nil
		}
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		var apiErr openapiclient.GenericOpenAPIError
		switch {
		case status == http.StatusConflict:
			return retry.RetryableError(errors.New(getErrorMessage(response, err)))
		case status == http.StatusBadRequest && errors.As(err, &apiErr) && strings.Contains(string(apiErr.Body()), "already has these CIDRs"):
			// An earlier request, or someone else, set these CIDRs.
			return nil
		case status == http.StatusNotFound:
			// The peering was read just before, so the edit API is not enabled for the account.
			return errors.New("Editing the CIDRs of a VPC peering is not enabled for this account. " +
				"To change the CIDRs, replace the peering: run terraform apply with -replace and the address of this resource.\n\n" +
				getErrorMessage(response, err))
		}
		return errors.New(getErrorMessage(response, err))
	})
}

// Read vpc peering
func (r resourceVPCPeering) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state VPCPeering
	getIDsFromVPCPeeringState(ctx, req.State, &state)

	vpc, readOK, message := resourceVPCPeeringRead(state.AccountID.ValueString(), state.ProjectID.ValueString(), state.VPCPeeringID.ValueString(), r.p.client)
	if !readOK {
		resp.Diagnostics.AddError("Unable to read the state of the VPC peering", message)
		return
	}

	if vpc.VPCPeeringState.ValueString() == vpcPeeringStateUpdateFailed {
		resp.Diagnostics.AddWarning("The last CIDR edit of the VPC peering failed",
			fmt.Sprintf("The last edit of the CIDRs of VPC peering %s failed. The next apply retries it.", vpc.Name.ValueString()))
	}

	diags := resp.State.Set(ctx, &vpc)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
}

// Update vpc peering
//
// Only the CIDRs of a peering change in place: any other change replaces it. The update edits the
// CIDRs and waits for the edit to finish. It edits them again after a failed edit, and does not
// edit them when the peering already has them, as when a config moves from cidr = "X" to
// cidrs = ["X"] against a state that an older provider wrote.
//
// When the edit fails, the update fails and keeps the state it had. The next refresh then reads the
// peering as UPDATE_FAILED, and the next plan retries the edit.
func (r resourceVPCPeering) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if vpcPeeringIdentityChanged(req.Plan.Raw, req.State.Raw) {
		resp.Diagnostics.AddError("Unable to update VPC peering.", "Only the CIDRs of a VPC peering can change in place. A change to any other attribute replaces the peering.")
		return
	}
	var plan, state VPCPeering
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	getIDsFromVPCPeeringState(ctx, req.State, &state)
	if resp.Diagnostics.HasError() {
		return
	}
	accountId := state.AccountID.ValueString()
	projectId := state.ProjectID.ValueString()
	vpcPeeringId := state.VPCPeeringID.ValueString()
	apiClient := r.p.client

	// An edit made outside Terraform may still run.
	current, err := waitWhileVPCPeeringUpdating(ctx, apiClient, accountId, projectId, vpcPeeringId)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the state of the VPC peering", err.Error())
		return
	}

	planned, plannedKnown := knownStrings(ctx, plan.ApplicationVPCInfo.CIDRs)
	if !plannedKnown {
		resp.Diagnostics.AddError("Unable to update VPC peering.", "The CIDRs of the VPC peering are not known.")
		return
	}
	actual, _ := knownStrings(ctx, current.ApplicationVPCInfo.CIDRs)
	if !slices.Equal(planned, actual) || current.VPCPeeringState.ValueString() == vpcPeeringStateUpdateFailed {
		if current.ApplicationVPCInfo.Cloud.ValueString() != "AWS" {
			resp.Diagnostics.AddError("Unable to update VPC peering.", "Only the CIDRs of an AWS VPC peering can be edited.")
			return
		}
		if err := editVPCPeeringCIDRs(ctx, apiClient, accountId, projectId, vpcPeeringId, firstCIDRFirst(planned, plan.ApplicationVPCInfo.CIDR)); err != nil {
			resp.Diagnostics.AddError("Unable to edit the CIDRs of the VPC peering", err.Error())
			return
		}
		current, err = waitWhileVPCPeeringUpdating(ctx, apiClient, accountId, projectId, vpcPeeringId)
		if err != nil {
			resp.Diagnostics.AddError("Unable to edit the CIDRs of the VPC peering",
				"The edit did not finish in time. It may still be running: run terraform apply again once it finishes.\n\n"+err.Error())
			return
		}
		if current.VPCPeeringState.ValueString() != vpcPeeringStateActive {
			resp.Diagnostics.AddError("Unable to edit the CIDRs of the VPC peering",
				fmt.Sprintf("The edit of the CIDRs of VPC peering %s failed, and the peering is in state %s. "+
					"Run terraform apply again to retry the edit, or contact support.", current.Name.ValueString(), current.VPCPeeringState.ValueString()))
			return
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &current)...)
}

// Delete vpc peering
func (r resourceVPCPeering) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state VPCPeering
	getIDsFromVPCPeeringState(ctx, req.State, &state)
	accountId := state.AccountID.ValueString()
	projectId := state.ProjectID.ValueString()
	vpcPeeringId := state.VPCPeeringID.ValueString()

	apiClient := r.p.client

	// The API refuses to delete a peering while its CIDRs are being edited. A read error is left to
	// the delete to report.
	_, _ = waitWhileVPCPeeringUpdating(ctx, apiClient, accountId, projectId, vpcPeeringId)

	response, err := apiClient.NetworkApi.DeleteVpcPeering(ctx, accountId, projectId, vpcPeeringId).Execute()
	if err != nil {
		errMsg := getErrorMessage(response, err)
		resp.Diagnostics.AddError("Unable to delete the VPC peering", errMsg)
		return
	}

	retryPolicy := retry.NewConstant(10 * time.Second)
	retryPolicy = retry.WithMaxDuration(300*time.Second, retryPolicy)
	err = retry.Do(ctx, retryPolicy, func(ctx context.Context) error {
		_, resp, err := apiClient.NetworkApi.GetVpcPeering(ctx, accountId, projectId, vpcPeeringId).Execute()
		if err != nil {
			if resp.StatusCode == 404 {
				return nil
			}
		}
		return retry.RetryableError(errors.New("VPC peering deletion in progress."))
	})

	if err != nil {
		resp.Diagnostics.AddError("Unable to delete VPC peering", "The operation timed out waiting for the VPC peering to be deleted.")
		return
	}

	resp.State.RemoveResource(ctx)

}

// Import vpc peering
func (r resourceVPCPeering) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// Save the import identifier in the id attribute
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
