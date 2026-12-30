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
	"strings"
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

	//"github.com/hashicorp/terraform-plugin-log/tflog"
	retry "github.com/sethvargo/go-retry"
	"github.com/yugabyte/terraform-provider-ybm/managed/fflags"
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
						Description:        "Deprecated. Use cidrs.",
						DeprecationMessage: `Use cidrs instead: replace cidr = "X" with cidrs = ["X"]. This does not change the VPC peering.`,
						Computed:           true,
						Optional:           true,
						Validators:         []validator.String{vpcPeeringCIDRValidator{}},
						PlanModifiers:      []planmodifier.String{vpcPeeringCIDRPlanModifier{}},
					},
					"cidrs": schema.SetAttribute{
						Description: "The CIDRs of the VPC in which the application is deployed. Required for AWS. A change updates the VPC peering in place, and needs the VPC_PEERING_UPDATE feature flag (YBM_FF_VPC_PEERING_UPDATE=true).",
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
func setApplicationVPCCIDRs(ctx context.Context, info ApplicationVPCInfo, spec *openapiclient.CustomerVpcSpec, diags *diag.Diagnostics) bool {
	if !info.CIDRs.IsNull() && !info.CIDRs.IsUnknown() {
		var cidrs []string
		diags.Append(info.CIDRs.ElementsAs(ctx, &cidrs, false)...)
		if diags.HasError() {
			return false
		}
		spec.SetCidrs(cidrs)
		return true
	}
	if !info.CIDR.IsNull() && !info.CIDR.IsUnknown() && info.CIDR.ValueString() != "" {
		spec.SetCidr(info.CIDR.ValueString())
		return true
	}
	return false
}

// keepCIDR sets the deprecated cidr of the peering to prior while the peering still has that CIDR.
// The API returns the first CIDR of the peering as cidr, and that can change with any edit. Without
// this, a config with cidr = "X" would plan a change to cidr after an edit outside Terraform.
func keepCIDR(vpcPeering *VPCPeering, prior types.String) {
	if prior.IsNull() || prior.IsUnknown() || vpcPeering.ApplicationVPCInfo.CIDRs.IsNull() {
		return
	}
	for _, e := range vpcPeering.ApplicationVPCInfo.CIDRs.Elements() {
		if e.Equal(prior) {
			vpcPeering.ApplicationVPCInfo.CIDR = prior
			return
		}
	}
}

// vpcPeeringCIDRValidator refuses the deprecated cidr together with cidrs.
type vpcPeeringCIDRValidator struct{}

var _ validator.String = vpcPeeringCIDRValidator{}

func (v vpcPeeringCIDRValidator) Description(_ context.Context) string {
	return "cidr cannot be set together with cidrs."
}

func (v vpcPeeringCIDRValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v vpcPeeringCIDRValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() {
		return
	}
	var cidrs types.Set
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, req.Path.ParentPath().AtName("cidrs"), &cidrs)...)
	if !cidrs.IsNull() {
		resp.Diagnostics.AddAttributeError(req.Path, "cidr is deprecated", "cidr is deprecated. Remove it and use cidrs.")
	}
}

// vpcPeeringCIDRPlanModifier refuses a change to the deprecated cidr: the CIDRs change through
// cidrs. A cidr that is not known at plan time is checked by Update.
type vpcPeeringCIDRPlanModifier struct{}

var _ planmodifier.String = vpcPeeringCIDRPlanModifier{}

func (m vpcPeeringCIDRPlanModifier) Description(_ context.Context) string {
	return "cidr cannot change."
}

func (m vpcPeeringCIDRPlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m vpcPeeringCIDRPlanModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if !req.ConfigValue.Equal(req.StateValue) {
		resp.Diagnostics.AddAttributeError(req.Path, "cidr cannot change", "cidr cannot change. Use cidrs.")
	}
}

// vpcPeeringCIDRsEditDisabled is the error for an edit of the CIDRs while the VPC_PEERING_UPDATE
// feature flag is off.
const vpcPeeringCIDRsEditDisabled = "Editing the CIDRs of a VPC peering is gated by the VPC_PEERING_UPDATE feature flag. Set YBM_FF_VPC_PEERING_UPDATE=true to enable it."

// vpcPeeringCIDRsPlanModifier refuses a change to cidrs while the VPC_PEERING_UPDATE feature flag
// is off. A change that is not known at plan time is checked by Update.
type vpcPeeringCIDRsPlanModifier struct{}

var _ planmodifier.Set = vpcPeeringCIDRsPlanModifier{}

func (m vpcPeeringCIDRsPlanModifier) Description(_ context.Context) string {
	return "cidrs can change only with the VPC_PEERING_UPDATE feature flag."
}

func (m vpcPeeringCIDRsPlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m vpcPeeringCIDRsPlanModifier) PlanModifySet(_ context.Context, req planmodifier.SetRequest, resp *planmodifier.SetResponse) {
	if fflags.IsFeatureFlagEnabled(fflags.VPCPeeringUpdate) || req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.PlanValue.IsUnknown() || req.StateValue.IsNull() {
		return
	}
	if !req.PlanValue.Equal(req.StateValue) {
		resp.Diagnostics.AddAttributeError(req.Path, "Editing the CIDRs is disabled", vpcPeeringCIDRsEditDisabled)
	}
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
	// The retry is an edit, so it needs the feature flag.
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.StateValue.ValueString() != vpcPeeringStateUpdateFailed || !fflags.IsFeatureFlagEnabled(fflags.VPCPeeringUpdate) {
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
			return errors.New("Editing the CIDRs of a VPC peering is not enabled for this account.\n\n" + getErrorMessage(response, err))
		}
		return errors.New(getErrorMessage(response, err))
	})
}

// Read vpc peering
func (r resourceVPCPeering) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state VPCPeering
	getIDsFromVPCPeeringState(ctx, req.State, &state)
	req.State.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cidr"), &state.ApplicationVPCInfo.CIDR)

	vpc, readOK, message := resourceVPCPeeringRead(state.AccountID.ValueString(), state.ProjectID.ValueString(), state.VPCPeeringID.ValueString(), r.p.client)
	if !readOK {
		resp.Diagnostics.AddError("Unable to read the state of the VPC peering", message)
		return
	}
	keepCIDR(&vpc, state.ApplicationVPCInfo.CIDR)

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
// Only the CIDRs of a peering change in place: a change to any other attribute replaces it. The
// update edits the CIDRs and waits for the edit to finish. It edits them again after a failed edit,
// and does not edit them when the peering already has them, as when a config moves from cidr = "X"
// to cidrs = ["X"] against a state that an older provider wrote. The API decides which peerings can
// be edited, and the update fails with its message when it refuses.
//
// When the edit fails, the update fails and keeps the state it had. The next refresh then reads the
// peering as UPDATE_FAILED, and the next plan retries the edit.
func (r resourceVPCPeering) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state VPCPeering
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	getIDsFromVPCPeeringState(ctx, req.State, &state)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("application_vpc_info").AtName("cidr"), &state.ApplicationVPCInfo.CIDR)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A cidr that was not known at plan time.
	if cidr := plan.ApplicationVPCInfo.CIDR; !cidr.IsUnknown() && !cidr.IsNull() && !cidr.Equal(state.ApplicationVPCInfo.CIDR) {
		resp.Diagnostics.AddAttributeError(path.Root("application_vpc_info").AtName("cidr"), "cidr cannot change", "cidr cannot change. Use cidrs.")
		return
	}
	if plan.ApplicationVPCInfo.CIDRs.IsUnknown() || plan.ApplicationVPCInfo.CIDRs.IsNull() {
		resp.Diagnostics.AddError("Unable to update VPC peering.", "The CIDRs of the VPC peering are not known.")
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

	if !plan.ApplicationVPCInfo.CIDRs.Equal(current.ApplicationVPCInfo.CIDRs) || current.VPCPeeringState.ValueString() == vpcPeeringStateUpdateFailed {
		if !fflags.IsFeatureFlagEnabled(fflags.VPCPeeringUpdate) {
			resp.Diagnostics.AddAttributeError(path.Root("application_vpc_info").AtName("cidrs"), "Editing the CIDRs is disabled", vpcPeeringCIDRsEditDisabled)
			return
		}
		var cidrs []string
		resp.Diagnostics.Append(plan.ApplicationVPCInfo.CIDRs.ElementsAs(ctx, &cidrs, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if err := editVPCPeeringCIDRs(ctx, apiClient, accountId, projectId, vpcPeeringId, cidrs); err != nil {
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

	keepCIDR(&current, state.ApplicationVPCInfo.CIDR)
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
