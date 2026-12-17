/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	ampRoleReadWrite = "read_write"
	ampRoleReadOnly  = "read_only"
)

// Vars so tests can poll without waiting.
var (
	ampPollInterval     = 10 * time.Second
	ampOperationTimeout = 60 * time.Minute
)

// Names become a segment of the resource path, so they cannot contain a slash.
var ampNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

const ampNameRule = "must be lowercase letters, digits and hyphens, starting with a letter or digit"

// Kubernetes quantities: CPU in cores or millicores, memory in bytes with an optional suffix.
var (
	ampCpuPattern    = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?|[0-9]+m)$`)
	ampMemoryPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(k|M|G|T|P|E|Ki|Mi|Gi|Ti|Pi|Ei)?$`)
)

var ampEngines = []string{"postgres", "aidb", "oracle", "sqlserver", "documentdb"}

// ampConnectivityClusterIP exposes an endpoint only inside its Kubernetes cluster.
const ampConnectivityClusterIP = "cluster_ip"

var ampConnectivityModes = []string{ampConnectivityClusterIP, "ingress_internal", "ingress_external", "nlb_internal", "nlb_external"}

// ampSharedConnectivityModes are the modes of an endpoint of a shared cluster. Such an endpoint
// runs in the service's own network, so only a public one can be connected to: the service takes
// cluster_ip and nlb_internal too, and gives an address that is reachable only inside that network.
var ampSharedConnectivityModes = []string{"nlb_external", "ingress_external"}

// checkAmpSharedConnectivityPlan refuses an endpoint of a shared cluster that would not be
// reachable: one created without a connectivity_mode, which the service makes cluster_ip, or with
// a mode other than a public one. An existing endpoint is checked only when its mode changes.
func checkAmpSharedConnectivityPlan(ctx context.Context, req resource.ModifyPlanRequest) diag.Diagnostics {
	var diags diag.Diagnostics
	var environmentId, configured, prior types.String
	if req.Config.GetAttribute(ctx, path.Root("environment_id"), &environmentId).HasError() || !environmentId.IsNull() {
		return diags
	}
	if req.Config.GetAttribute(ctx, path.Root("connectivity_mode"), &configured).HasError() || configured.IsUnknown() {
		return diags
	}
	exists := !req.State.Raw.IsNull()
	if exists && (req.State.GetAttribute(ctx, path.Root("connectivity_mode"), &prior).HasError() || configured.IsNull() || configured.Equal(prior)) {
		return diags
	}
	public := strings.Join(ampSharedConnectivityModes, " or ")
	switch mode := configured.ValueString(); {
	case configured.IsNull():
		diags.AddAttributeError(path.Root("connectivity_mode"), "Missing connectivity_mode",
			fmt.Sprintf("An endpoint of a shared cluster needs connectivity_mode set to %s. Left unset, the service makes it %s, "+
				"which is reachable only inside the service's own network.", public, ampConnectivityClusterIP))
	case mode != ampSharedConnectivityModes[0] && mode != ampSharedConnectivityModes[1]:
		diags.AddAttributeError(path.Root("connectivity_mode"), "Not available on a shared cluster",
			fmt.Sprintf("connectivity_mode %s is not available on a shared cluster: the endpoint would be reachable only inside the service's own network. Use %s.",
				mode, public))
	}
	return diags
}

const ampSettingsManaged = "Leave it unset to leave the settings as they are, such as those a fork inherits from its parent; " +
	"set it to {} to clear them. Removing a key resets the setting: an endpoint setting falls back to its branch's value, " +
	"and a branch setting to the PostgreSQL default."

// How the descriptions of a cluster's and a branch's attributes say that they cannot be changed.
const (
	ampClusterFixed = "It cannot be changed once the cluster is created: destroy the cluster and create it again to change it."
	ampBranchFixed  = "It cannot be changed once the branch is created: destroy the branch and create it again to change it."
)

func ampNameAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Description:   description,
		Required:      true,
		Validators:    []validator.String{stringvalidator.RegexMatches(ampNamePattern, ampNameRule)},
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
	}
}

func ampPgSettingsAttribute(description string) schema.Attribute {
	return schema.MapAttribute{
		Description: description + " Can be changed in place. " + ampSettingsManaged,
		ElementType: types.StringType,
		Optional:    true,
	}
}

// ampCIDRValidator checks that a string is a CIDR block, with the parse AMP uses. AMP refuses
// what does not parse, a bare IP address most often, only after the endpoint is declared, so it
// is caught here at plan time. The check here is a little stricter: AMP trims spaces around an
// entry and skips an empty one, and both are refused here.
type ampCIDRValidator struct{}

func (ampCIDRValidator) Description(context.Context) string {
	return "must be a CIDR block, such as 203.0.113.0/24"
}

func (v ampCIDRValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ampCIDRValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	if _, _, err := net.ParseCIDR(value); err == nil {
		return
	}
	hint := "A valid one looks like 203.0.113.0/24."
	trimmed := strings.TrimSpace(value)
	if _, _, err := net.ParseCIDR(trimmed); err == nil {
		hint = "Remove the spaces around it."
	} else if net.ParseIP(value) != nil {
		// A bare address: the block of just that address is what was meant. The length goes by
		// how the address is written, since an IPv4 address written inside an IPv6 one, such as
		// ::ffff:203.0.113.4, is 128 bits wide.
		length := "/32"
		if strings.Contains(value, ":") {
			length = "/128"
		}
		hint = fmt.Sprintf("A prefix length is required, such as %s%s.", value, length)
	}
	resp.Diagnostics.AddAttributeError(req.Path, "Invalid CIDR block", fmt.Sprintf("%q is not a valid CIDR block. %s", value, hint))
}

func ampExtensionsAttribute(description string) schema.Attribute {
	return schema.SetAttribute{
		Description: description + " Extensions can be added in place but not removed. Leaving it unset stops managing them, " +
			"and the branch keeps them.",
		ElementType: types.StringType,
		Optional:    true,
	}
}

func ampForceDestroyAttribute(description string) schema.Attribute {
	return schema.BoolAttribute{
		Description: description + " Defaults to false. It is read from state, so apply it before the destroy or replacement that needs it.",
		Optional:    true,
	}
}

func ampCredentialsAttribute(description string) schema.Attribute {
	return schema.SingleNestedAttribute{
		Description: description,
		Optional:    true,
		Attributes: map[string]schema.Attribute{
			"username": schema.StringAttribute{
				Description: "The user. Only the default, " + ampUsername + ", is supported for now.",
				Optional:    true,
			},
			"password": schema.StringAttribute{
				Description: "The password, 8 to 128 printable ASCII characters. It is stored in state as configured and never read back. " +
					"It cannot be changed yet, since passwords cannot be rotated.",
				Optional:   true,
				Sensitive:  true,
				Validators: []validator.String{stringvalidator.LengthBetween(8, 128)},
			},
			"password_wo": schema.StringAttribute{
				Description: "Reserved for a write-only password that is never stored in state. Not supported yet.",
				Optional:    true,
				Sensitive:   true,
			},
			"password_wo_version": schema.Int64Attribute{
				Description: "Reserved for rotating password_wo: changing it sets the new password. Not supported yet.",
				Optional:    true,
			},
		},
	}
}

// ampEndpointAttributes are the attributes of the ybm_amp_endpoint resource's compute and
// connection details.
func ampEndpointAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"cpu": schema.StringAttribute{
			Description:   "The CPU of the endpoint as a Kubernetes quantity, such as 2 or 500m. Defaults to the service's default. Can be changed in place to resize the endpoint.",
			Optional:      true,
			Computed:      true,
			Validators:    []validator.String{stringvalidator.RegexMatches(ampCpuPattern, "must be a CPU quantity such as 2, 0.5 or 500m")},
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"memory": schema.StringAttribute{
			Description: "The memory of the endpoint as a Kubernetes quantity, such as 16Gi. Must be at least 8Gi per vCPU. " +
				"Defaults to the service's default for the cpu. When it is unset, changing cpu resizes memory to 8Gi per vCPU. Can be changed in place.",
			Optional:   true,
			Computed:   true,
			Validators: []validator.String{stringvalidator.RegexMatches(ampMemoryPattern, "must be a memory quantity such as 16Gi or 512Mi")},
		},
		"suspend_timeout_seconds": schema.Int64Attribute{
			Description: "Reserved for suspending the endpoint after this many idle seconds. Not supported yet.",
			Optional:    true,
		},
		"connectivity_mode": schema.StringAttribute{
			Description: "How the endpoint is exposed: " + strings.Join(ampConnectivityModes, ", ") + ". An endpoint of a shared cluster must set it, to " +
				strings.Join(ampSharedConnectivityModes, " or ") + ". For a BYOC cluster it defaults to the service's default. Changing it forces a replacement.",
			Optional:      true,
			Computed:      true,
			Validators:    []validator.String{stringvalidator.OneOf(ampConnectivityModes...)},
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
		},
		"allowed_cidrs": schema.SetAttribute{
			Description: "CIDR blocks allowed to connect to the endpoint, such as 203.0.113.0/24, or 203.0.113.4/32 for one address. " +
				"A public endpoint, as every endpoint of a shared cluster is, accepts connections from any address without it, so set it on one. " +
				"Leave it unset to leave them as they are.",
			ElementType: types.StringType,
			Optional:    true,
			Validators:  []validator.Set{setvalidator.ValueStringsAre(ampCIDRValidator{})},
		},
		"state": schema.StringAttribute{
			Description: "The state the endpoint last reported, such as ready or provisioning.",
			Computed:    true,
		},
		"host": schema.StringAttribute{
			Description:   "The host of the endpoint.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"port": schema.StringAttribute{
			Description:   "The port of the endpoint.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"username": schema.StringAttribute{
			Description:   "The user to connect as.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"database": schema.StringAttribute{
			Description:   "The database to connect to.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"tls_ca_certificate": schema.StringAttribute{
			Description:   "The CA certificate to verify the endpoint's TLS certificate with, when the endpoint requires one.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
	}
}

// ampClusterAttributes are the attributes shared by the shared and BYOC cluster resources: a
// cluster and its main branch. Endpoints, including the read-write one, are ybm_amp_endpoint
// resources.
func ampClusterAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"account_id": schema.StringAttribute{
			Description:   "The ID of the account this cluster belongs to.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"cluster_name": ampNameAttribute("The name of the cluster. Must be unique within its storage pool. " + ampClusterFixed),
		"pg_version": schema.Int64Attribute{
			Description:   "The PostgreSQL major version. Defaults to the service's default. " + ampClusterFixed,
			Optional:      true,
			Computed:      true,
			PlanModifiers: []planmodifier.Int64{int64planmodifier.UseNonNullStateForUnknown(), int64planmodifier.RequiresReplaceIfConfigured()},
		},
		"engine": schema.StringAttribute{
			Description:   "The database engine: " + strings.Join(ampEngines, ", ") + ". Defaults to postgres. " + ampClusterFixed,
			Optional:      true,
			Computed:      true,
			Validators:    []validator.String{stringvalidator.OneOf(ampEngines...)},
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
		},
		"cluster_id": schema.StringAttribute{
			Description:   "The ID of the cluster. Set a branch's or endpoint's cluster_id to it so that replacing the cluster replaces them too.",
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
		},
		"state": schema.StringAttribute{
			Description: "The state the cluster last reported, such as ready or provisioning.",
			Computed:    true,
		},
		"main_branch": schema.SingleNestedAttribute{
			Description: "The main branch, which the cluster is created with. Removing this attribute clears its pg_settings, resets its write_lease and " +
				"stops managing its extensions, which the branch keeps, as removing them one by one does.",
			Optional: true,
			Computed: true,
			Attributes: map[string]schema.Attribute{
				"pg_settings": ampPgSettingsAttribute(
					"PostgreSQL settings of the main branch, such as work_mem. They apply to every endpoint on main; an endpoint's own pg_settings override them."),
				"write_lease": ampWriteLeaseAttribute("the main branch"),
				"extensions":  ampExtensionsAttribute("Extensions to install in the main branch. A branch forked from main starts with them."),
				"id": schema.StringAttribute{
					Description:   "The ID of the main branch.",
					Computed:      true,
					PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
				},
				"state": schema.StringAttribute{
					Description: "The state the main branch last reported.",
					Computed:    true,
				},
			},
		},
		"force_destroy": ampForceDestroyAttribute(
			"Whether destroying or replacing the cluster may also delete its endpoints and the branches other than main. " +
				"Without it, deleting a cluster that still has them fails."),
	}
}

// ampEndpointConfig is the configuration of an endpoint. Empty strings and nil collections are
// not sent, so the service chooses or keeps them.
type ampEndpointConfig struct {
	Role             string
	Password         string
	Cpu              string
	Memory           string
	ConnectivityMode string
	// nil when Terraform does not manage them.
	AllowedCidrs       *[]string
	PgSettings         *map[string]string
	PageserverSettings *map[string]interface{}
	SafekeeperSettings *map[string]interface{}
	Tolerations        *[]ampToleration
	TopologySpread     *[]ampTopologySpread
}

// ampClusterConfig is the configuration of a cluster and its main branch.
type ampClusterConfig struct {
	PgVersion        int64
	Engine           string
	BranchPgSettings *map[string]string
	BranchWriteLease *ampWriteTokenSettings
	BranchExtensions []string
}

func ampPassword(c *AmpCredentials) string {
	if c == nil {
		return ""
	}
	return c.Password.ValueString()
}

func newAmpEndpointConfig(role string, plan AmpEndpoint, prior *AmpEndpoint) (ampEndpointConfig, error) {
	c := ampEndpointConfig{
		Role:             role,
		Password:         ampPassword(plan.Credentials),
		Cpu:              stringOr(plan.Cpu, ""),
		Memory:           stringOr(plan.Memory, ""),
		ConnectivityMode: stringOr(plan.ConnectivityMode, ""),
	}
	var priorCidrs []types.String
	priorPg := types.MapNull(types.StringType)
	if prior != nil {
		priorCidrs, priorPg = prior.AllowedCidrs, prior.PgSettings
	}
	c.AllowedCidrs = managedStrings(plan.AllowedCidrs, priorCidrs)
	c.PgSettings = managedMap(plan.PgSettings, priorPg)
	if prior == nil {
		c.PageserverSettings = managedDaemonSettings(plan.PageserverSettings, nil)
		c.SafekeeperSettings = managedDaemonSettings(plan.SafekeeperSettings, nil)
		c.Tolerations = managedScheduling(plan.Tolerations != nil, ampTolerationsFromTf(plan.Tolerations), false, false, nil)
		c.TopologySpread = managedScheduling(plan.TopologySpread != nil, ampTopologySpreadFromTf(plan.TopologySpread), false, false, nil)
	} else {
		c.PageserverSettings = managedDaemonSettings(plan.PageserverSettings, &prior.PageserverSettings)
		c.SafekeeperSettings = managedDaemonSettings(plan.SafekeeperSettings, &prior.SafekeeperSettings)
		c.Tolerations = managedScheduling(plan.Tolerations != nil, ampTolerationsFromTf(plan.Tolerations),
			true, prior.Tolerations != nil, ampTolerationsFromTf(prior.Tolerations))
		c.TopologySpread = managedScheduling(plan.TopologySpread != nil, ampTopologySpreadFromTf(plan.TopologySpread),
			true, prior.TopologySpread != nil, ampTopologySpreadFromTf(prior.TopologySpread))
	}
	// AMP wants cpu and memory declared together on a resize, so an unset memory follows the new
	// cpu the way the service defaults it.
	if prior != nil && c.Memory == "" && c.Cpu != "" {
		m, err := ampDefaultMemory(c.Cpu)
		if err != nil {
			return c, err
		}
		c.Memory = m
	}
	return c, nil
}

// newAmpClusterConfig returns the configuration of a cluster with the given main_branch. prior is
// the main_branch in state, or null for a new cluster.
func newAmpClusterConfig(pgVersion types.Int64, engine types.String, mainBranch, prior types.Object) ampClusterConfig {
	main, priorMain := ampMainBranchOf(mainBranch), ampMainBranchOf(prior)
	c := ampClusterConfig{
		Engine:           stringOr(engine, ""),
		BranchPgSettings: managedMap(main.PgSettings, priorMain.PgSettings),
		BranchWriteLease: managedWriteLease(main.WriteLease, priorMain.WriteLease),
		BranchExtensions: stringsFromTf(main.Extensions),
	}
	if known(pgVersion.IsNull(), pgVersion.IsUnknown()) {
		c.PgVersion = pgVersion.ValueInt64()
	}
	return c
}

func known(null, unknown bool) bool {
	return !null && !unknown
}

func stringsFromTf(values []types.String) []string {
	if values == nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, v.ValueString())
	}
	return out
}

// stringsToTf returns the collection to store: nil when Terraform does not manage it, as when
// it was never configured, and otherwise the service's values, empty rather than nil so the
// read-back matches the plan.
func stringsToTf(values []string, prior []types.String) []types.String {
	if prior == nil {
		return nil
	}
	out := make([]types.String, 0, len(values))
	for _, v := range values {
		out = append(out, types.StringValue(v))
	}
	return out
}

// managedStrings returns what to send for a collection: the configured values, an empty one to
// clear the values when the configuration was removed, or nil to leave them alone.
func managedStrings(values []types.String, prior []types.String) *[]string {
	switch {
	case values != nil:
		out := stringsFromTf(values)
		return &out
	case prior != nil:
		return &[]string{}
	}
	return nil
}

func mapFromTf(m types.Map) map[string]string {
	out := map[string]string{}
	for k, v := range m.Elements() {
		if s, ok := v.(types.String); ok {
			out[k] = s.ValueString()
		}
	}
	return out
}

// managedMap is managedStrings for a map.
func managedMap(m types.Map, prior types.Map) *map[string]string {
	switch {
	case known(m.IsNull(), m.IsUnknown()):
		out := mapFromTf(m)
		return &out
	case known(prior.IsNull(), prior.IsUnknown()):
		return &map[string]string{}
	}
	return nil
}

// mapToTf is stringsToTf for a map.
func mapToTf(m map[string]string, prior types.Map) types.Map {
	if !known(prior.IsNull(), prior.IsUnknown()) {
		return types.MapNull(types.StringType)
	}
	elems := make(map[string]attr.Value, len(m))
	for k, v := range m {
		elems[k] = types.StringValue(v)
	}
	return types.MapValueMust(types.StringType, elems)
}

// ampCredentialsToTf returns the credentials to store. The password is never read back: the
// service may stop returning it, or return a verifier instead, so the configured one is kept.
func ampCredentialsToTf(prior *AmpCredentials) *AmpCredentials {
	if prior == nil {
		return nil
	}
	c := *prior
	if c.Password.IsUnknown() {
		c.Password = types.StringNull()
	}
	return &c
}

// ampDefaultMemory returns 8Gi per vCPU of the given Kubernetes CPU quantity.
func ampDefaultMemory(cpu string) (string, error) {
	if strings.HasSuffix(cpu, "m") {
		milli, err := strconv.ParseInt(strings.TrimSuffix(cpu, "m"), 10, 64)
		if err != nil || milli <= 0 {
			return "", fmt.Errorf("cpu %q is not a valid quantity; set memory explicitly", cpu)
		}
		return fmt.Sprintf("%dMi", milli*8192/1000), nil
	}
	vcpus, err := strconv.ParseFloat(cpu, 64)
	if err != nil || vcpus <= 0 {
		return "", fmt.Errorf("cpu %q is not a valid quantity; set memory explicitly", cpu)
	}
	return fmt.Sprintf("%dMi", int64(vcpus*8192)), nil
}

// clusterSpec returns the spec a cluster is created with. It carries the main branch's extensions,
// which is how the main branch gets them from the start.
func (c ampClusterConfig) clusterSpec() ampClusterSpec {
	return ampClusterSpec{PgVersion: c.PgVersion, Engine: c.Engine, Extensions: c.BranchExtensions}
}

// mainBranchSpec returns the main branch's spec. A new branch takes no extensions, and the main
// branch has the cluster's from the start, so they are only declared on it once it exists, which
// is how more are added. A new branch takes no write lease either.
func (c ampClusterConfig) mainBranchSpec(exists bool) ampBranchSpec {
	spec := ampBranchSpec{PgSettings: c.BranchPgSettings}
	if exists {
		spec.Extensions = c.BranchExtensions
		spec.WriteTokenSettings = c.BranchWriteLease
	}
	return spec
}

// spec returns the endpoint's spec. A full spec carries the create-time fields; otherwise only the
// fields AMP can change in place are sent. Nested maps are sent whole, since an update replaces
// them rather than merging them.
func (c ampEndpointConfig) spec(full bool) ampEndpointSpec {
	spec := ampEndpointSpec{
		PgSettings: c.PgSettings, PageserverSettings: c.PageserverSettings, SafekeeperSettings: c.SafekeeperSettings,
		Tolerations: c.Tolerations, TopologySpreadConstraints: c.TopologySpread,
	}
	if c.Cpu != "" || c.Memory != "" {
		spec.Resources = &ampEndpointResources{CPU: c.Cpu, Memory: c.Memory}
	}
	// An update replaces connectivity whole, so it is sent only to change allowed_cidrs, and then
	// with the mode it already has.
	if c.AllowedCidrs != nil || (full && c.ConnectivityMode != "") {
		spec.Connectivity = &ampEndpointConnectivity{Mode: c.ConnectivityMode, AllowedCidrs: c.AllowedCidrs}
	}
	if full {
		spec.Role = c.Role
		spec.Password = c.Password
	}
	return spec
}

// ampEndpointPlanCheck is what the plan-time checks of an endpoint need.
type ampEndpointPlanCheck struct {
	Credentials *AmpCredentials
	// The prior credentials when the endpoint already exists.
	PriorCredentials *AmpCredentials
	Exists           bool
	// Empty when the role is not known yet.
	Role string
	// The branch the endpoint serves; main when it is not known yet.
	Branch         string
	SuspendTimeout types.Int64
	// Unknown for a new endpoint that leaves the mode to the service.
	ConnectivityMode types.String
	AllowedCidrs     types.Set
}

// check returns the errors in an endpoint's planned configuration, so they show at plan time
// rather than part way through an apply.
func (c ampEndpointPlanCheck) check() diag.Diagnostics {
	var diags diag.Diagnostics
	if known(c.SuspendTimeout.IsNull(), c.SuspendTimeout.IsUnknown()) {
		diags.AddAttributeError(path.Root("suspend_timeout_seconds"), "Not supported yet",
			"Endpoints cannot suspend when idle yet. Remove suspend_timeout_seconds.")
	}
	// AMP refuses the two together, but only after the endpoint is declared.
	if c.ConnectivityMode.ValueString() == ampConnectivityClusterIP && !c.AllowedCidrs.IsUnknown() && len(c.AllowedCidrs.Elements()) > 0 {
		diags.AddAttributeError(path.Root("allowed_cidrs"), "Not allowed with cluster_ip",
			fmt.Sprintf("allowed_cidrs does not apply to connectivity_mode %s: such an endpoint is reachable only from inside its Kubernetes cluster. "+
				"Remove allowed_cidrs, or use another connectivity_mode.", ampConnectivityClusterIP))
	}
	password := types.StringNull()
	if c.Credentials != nil {
		creds := c.Credentials
		if !creds.PasswordWo.IsNull() || !creds.PasswordWoVersion.IsNull() {
			diags.AddAttributeError(path.Root("credentials").AtName("password_wo"), "Not supported yet",
				"Write-only passwords and password rotation are not supported yet. Set credentials.password instead.")
		}
		if known(creds.Username.IsNull(), creds.Username.IsUnknown()) && creds.Username.ValueString() != ampUsername {
			diags.AddAttributeError(path.Root("credentials").AtName("username"), "Not supported yet",
				fmt.Sprintf("Only the %s user is supported for now.", ampUsername))
		}
		password = creds.Password
	}
	if c.Role == ampRoleReadOnly && !password.IsNull() {
		diags.AddAttributeError(path.Root("credentials"), "Unexpected password",
			"A read_only endpoint does not take a password; it uses the cluster's.")
	}
	if c.Exists && !password.IsUnknown() {
		prior := types.StringNull()
		if c.PriorCredentials != nil {
			prior = c.PriorCredentials.Password
		}
		switch {
		case prior.IsNull() && !password.IsNull():
			// An imported endpoint has no password in state, since it is never read back.
			diags.AddAttributeWarning(path.Root("credentials").AtName("password"), "Password is only recorded",
				"The password of an existing endpoint cannot be set, so this password is only stored in state. "+
					"Make sure it is the endpoint's current password.")
		case password.IsNull() && c.Branch != ampDefaultBranch:
			// On a branch other than main the password may always be dropped from state, whether or
			// not the endpoint took it. A new read_write endpoint there refuses one where the
			// branch shares the cluster's, so a configuration that still has one could otherwise
			// neither keep it nor remove it.
			if !prior.IsNull() {
				diags.AddAttributeWarning(path.Root("credentials"), "Password is only removed from state",
					"Removing the password does not change the endpoint or the password it accepts. It is only removed from the Terraform state.")
			}
		case !prior.Equal(password):
			diags.AddAttributeError(path.Root("credentials").AtName("password"), "Password cannot be changed",
				"Passwords cannot be rotated yet, so the password cannot be changed or removed after creation.")
		}
	}
	return diags
}

// ampPlanCheckFrom reads the attributes an endpoint's plan-time checks need. Values that are not
// known yet are skipped; Terraform plans again with them known before it applies.
func ampPlanCheckFrom(ctx context.Context, req resource.ModifyPlanRequest, role string) (ampEndpointPlanCheck, bool) {
	c := ampEndpointPlanCheck{Role: role, Exists: !req.State.Raw.IsNull()}
	if req.Plan.Raw.IsNull() {
		return c, false
	}
	var branch types.String
	if diags := req.Plan.GetAttribute(ctx, path.Root("branch_name"), &branch); diags.HasError() {
		return c, false
	}
	c.Branch = stringOr(branch, ampDefaultBranch)
	if diags := req.Plan.GetAttribute(ctx, path.Root("credentials"), &c.Credentials); diags.HasError() {
		return c, false
	}
	if diags := req.Plan.GetAttribute(ctx, path.Root("suspend_timeout_seconds"), &c.SuspendTimeout); diags.HasError() {
		return c, false
	}
	if diags := req.Plan.GetAttribute(ctx, path.Root("connectivity_mode"), &c.ConnectivityMode); diags.HasError() {
		return c, false
	}
	if diags := req.Plan.GetAttribute(ctx, path.Root("allowed_cidrs"), &c.AllowedCidrs); diags.HasError() {
		return c, false
	}
	if c.Exists {
		if diags := req.State.GetAttribute(ctx, path.Root("credentials"), &c.PriorCredentials); diags.HasError() {
			return c, false
		}
	}
	return c, true
}

// checkExtensionsKept returns an error for each extension the plan removes from a branch, which
// AMP cannot do. An unset attribute removes none: Terraform stops managing the extensions, and the
// branch keeps them. An imported branch is not checked until its first apply: its state has every
// extension the branch has, including those it inherited or its engine added, which the
// configuration need not list. An apply never removes them, as it declares the configured ones
// together with those the branch has.
func checkExtensionsKept(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, private ampPrivate, attribute path.Path) diag.Diagnostics {
	var diags diag.Diagnostics
	if state.Raw.IsNull() || plan.Raw.IsNull() || ampImported(ctx, private) {
		return diags
	}
	var planned, prior types.Set
	diags.Append(plan.GetAttribute(ctx, attribute, &planned)...)
	diags.Append(state.GetAttribute(ctx, attribute, &prior)...)
	if diags.HasError() || planned.IsUnknown() || planned.IsNull() {
		return diags
	}
	for _, old := range prior.Elements() {
		if !setContains(planned, old) {
			diags.AddAttributeError(attribute, "Extensions cannot be removed",
				fmt.Sprintf("Extension %s cannot be removed from a branch; extensions can only be added.", old.(types.String).ValueString()))
		}
	}
	return diags
}

func setContains(s types.Set, v attr.Value) bool {
	for _, e := range s.Elements() {
		if e.Equal(v) {
			return true
		}
	}
	return false
}

// modifyAmpClusterPlan runs the plan-time checks of a cluster resource.
// placement names the attributes that say where this kind of cluster is created.
func modifyAmpClusterPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, placement ...string) {
	resp.Diagnostics.Append(ampRefuseReplacement(ctx, req, "cluster", "data, branches or endpoints", append(ampClusterFixedAttributes(), placement...))...)
	resp.Diagnostics.Append(planAmpMainBranchRemoved(ctx, req, resp)...)
	resp.Diagnostics.Append(checkExtensionsKept(ctx, resp.Plan, req.State, req.Private, path.Root("main_branch").AtName("extensions"))...)
}

// ampMainBranchAttrTypes are the attribute types of main_branch.
var ampMainBranchAttrTypes = map[string]attr.Type{
	"pg_settings": types.MapType{ElemType: types.StringType},
	"write_lease": types.ObjectType{AttrTypes: ampWriteLeaseAttrTypes},
	"extensions":  types.SetType{ElemType: types.StringType},
	"id":          types.StringType,
	"state":       types.StringType,
}

// ampMainBranchOf returns a cluster's main_branch. One that is null or not known yet manages
// neither settings nor extensions.
func ampMainBranchOf(o types.Object) AmpMainBranch {
	b := AmpMainBranch{PgSettings: types.MapNull(types.StringType), ID: types.StringNull(), State: types.StringNull()}
	if !known(o.IsNull(), o.IsUnknown()) {
		return b
	}
	_ = o.As(context.Background(), &b, basetypes.ObjectAsOptions{})
	return b
}

func (b AmpMainBranch) object() types.Object {
	o, _ := types.ObjectValueFrom(context.Background(), ampMainBranchAttrTypes, b)
	return o
}

// ampMainBranchToTf returns the main_branch to store: what the service has, of what Terraform
// manages.
func ampMainBranchToTf(status ampClusterStatus, prior types.Object) types.Object {
	p := ampMainBranchOf(prior)
	return AmpMainBranch{
		PgSettings: mapToTf(derefMap(status.Config.BranchPgSettings), p.PgSettings),
		WriteLease: ampWriteLeaseToTf(status.Config.BranchWriteLease, p.WriteLease),
		Extensions: stringsToTf(ampKeptExtensions(status.Config.BranchExtensions, p.Extensions), p.Extensions),
		ID:         tfString(status.BranchID),
		State:      tfString(status.BranchState),
	}.object()
}

// planAmpMainBranchRemoved plans a main_branch removed from the configuration as one that manages
// neither settings nor extensions, as removing them one by one would. main_branch is computed, so
// Terraform would otherwise plan the prior one and keep managing them.
func planAmpMainBranchRemoved(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) diag.Diagnostics {
	var diags diag.Diagnostics
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return diags
	}
	var configured, prior types.Object
	diags.Append(req.Config.GetAttribute(ctx, path.Root("main_branch"), &configured)...)
	diags.Append(req.State.GetAttribute(ctx, path.Root("main_branch"), &prior)...)
	if diags.HasError() || !configured.IsNull() {
		return diags
	}
	b := ampMainBranchOf(prior)
	if b.PgSettings.IsNull() && b.WriteLease == nil && b.Extensions == nil {
		return diags
	}
	b.PgSettings, b.WriteLease, b.Extensions, b.State = types.MapNull(types.StringType), nil, nil, types.StringUnknown()
	diags.Append(resp.Plan.SetAttribute(ctx, path.Root("main_branch"), b.object())...)
	return diags
}

// ampClusterFixedAttributes are the attributes of a cluster that cannot be changed in place, apart
// from where it is created, which differs between shared and BYOC clusters.
func ampClusterFixedAttributes() []string {
	return []string{"cluster_name", "pg_version", "engine"}
}

// ampBranchFixedAttributes are the attributes of a branch that cannot be changed in place.
var ampBranchFixedAttributes = []string{"environment_id", "storage_pool", "cluster_name", "cluster_id", "branch_name", "parent_branch", "fork_point_lsn"}

// ampRefuseReplacement returns an error for each of the attributes the plan changes on an existing
// cluster or branch. AMP cannot change them in place, so Terraform would replace the resource:
// destroy it and create a new, empty one. With force_destroy the destroy takes everything under
// the resource with it, and only what is itself planned for replacement comes back; without it
// the destroy is refused, part way through the apply. One edited line should do neither, so the
// edit is refused, and replacing is left to an explicit destroy and create.
//
// A value that is not known yet is let through, and still replaces the resource. The provider
// cannot tell why it is not known. Most often it is the ID or name of a parent that is itself
// being replaced, by terraform apply -replace or by an edit of the parent, and the resource
// follows it.
//
// terraform apply -replace together with such an edit is refused too: Terraform plans the edit
// against the existing resource before it replaces it. Destroying the resource first, with
// terraform destroy -target, is what lets the edit through.
func ampRefuseReplacement(ctx context.Context, req resource.ModifyPlanRequest, what, lost string, attributes []string) diag.Diagnostics {
	var diags diag.Diagnostics
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return diags
	}
	var planned, prior map[string]tftypes.Value
	if req.Plan.Raw.As(&planned) != nil || req.State.Raw.As(&prior) != nil {
		return diags
	}
	for _, name := range attributes {
		value, ok := planned[name]
		if !ok || !value.IsFullyKnown() || value.Equal(prior[name]) {
			continue
		}
		diags.AddAttributeError(path.Root(name), "Cannot be changed",
			fmt.Sprintf("%s of an existing %s cannot be changed, from %s to %s. It would mean a new %s in place of this one, without its %s. "+
				"To change it, destroy the %s, for example with terraform destroy -target, and create it again.",
				name, what, ampPlanValueString(ctx, req, name, prior[name]), ampPlanValueString(ctx, req, name, value), what, lost, what))
	}
	return diags
}

// ampPlanValueString returns a value of a resource's attribute as Terraform shows it.
func ampPlanValueString(ctx context.Context, req resource.ModifyPlanRequest, name string, value tftypes.Value) string {
	if value.IsNull() {
		return "unset"
	}
	typ, diags := req.Plan.Schema.TypeAtPath(ctx, path.Root(name))
	if diags.HasError() {
		return value.String()
	}
	v, err := typ.ValueFromTerraform(ctx, value)
	if err != nil {
		return value.String()
	}
	return v.String()
}

// ampEndpointStatus is what the provider reads back for an endpoint: its configuration from the
// desired state and its status and connection details from the observed state.
type ampEndpointStatus struct {
	Config           ampEndpointConfig
	EndpointID       string
	State            string
	Host             string
	Port             string
	TlsCaCertificate string
}

func readAmpEndpoint(desired []ampResource, observed []ampObserved, path string) (ampEndpointStatus, bool, error) {
	var s ampEndpointStatus
	res, ok := findAmpDesired(desired, ampKindEndpoint, path)
	if !ok {
		return s, false, nil
	}
	if len(res.Spec) > 0 {
		var es ampEndpointSpec
		if err := json.Unmarshal(res.Spec, &es); err != nil {
			return s, true, fmt.Errorf("unable to parse the spec of endpoint %s: %v", path, err)
		}
		s.Config.Role = es.Role
		if es.Resources != nil {
			s.Config.Cpu = es.Resources.CPU
			s.Config.Memory = es.Resources.Memory
		}
		if es.Connectivity != nil {
			s.Config.ConnectivityMode = es.Connectivity.Mode
			s.Config.AllowedCidrs = es.Connectivity.AllowedCidrs
		}
		s.Config.PgSettings = es.PgSettings
		s.Config.PageserverSettings, s.Config.SafekeeperSettings = es.PageserverSettings, es.SafekeeperSettings
		s.Config.Tolerations, s.Config.TopologySpread = es.Tolerations, es.TopologySpreadConstraints
	}
	s.State = "creating"
	if o, ok := findAmpObserved(observed, ampKindEndpoint, path); ok {
		s.EndpointID = o.Attrs["id"]
		s.State = o.State
		s.Host, s.Port = splitHostPort(o.Attrs["address"])
		s.TlsCaCertificate = o.Attrs["tls_ca_crt"]
		// What AMP applied fills in what the desired spec left to it.
		if s.Config.Role == "" {
			s.Config.Role = o.Attrs["role"]
		}
		if s.Config.Cpu == "" {
			s.Config.Cpu = o.Attrs["cpu"]
		}
		if s.Config.Memory == "" {
			s.Config.Memory = o.Attrs["memory"]
		}
		if s.Config.ConnectivityMode == "" {
			s.Config.ConnectivityMode = o.Attrs["connectivity_mode"]
		}
	}
	if s.Config.Role == "" {
		s.Config.Role = ampRoleReadOnly
	}
	return s, true, nil
}

// ampClusterStatus is what the provider reads back for a cluster and its main branch.
type ampClusterStatus struct {
	Config      ampClusterConfig
	ClusterID   string
	State       string
	BranchID    string
	BranchState string
}

// readAmpCluster finds the cluster in a storage pool's desired and observed state.
func readAmpCluster(desired []ampResource, observed []ampObserved, pool, cluster string) (ampClusterStatus, bool, error) {
	var s ampClusterStatus
	clusterRes, ok := findAmpDesired(desired, ampKindCluster, ampClusterName(pool, cluster))
	if !ok {
		return s, false, nil
	}
	var cs ampClusterSpec
	if len(clusterRes.Spec) > 0 {
		if err := json.Unmarshal(clusterRes.Spec, &cs); err != nil {
			return s, true, fmt.Errorf("unable to parse the spec of cluster %s: %v", cluster, err)
		}
	}
	s.Config.PgVersion = cs.PgVersion
	s.Config.Engine = cs.Engine
	env := ampEnvironmentResources{Desired: desired, Observed: observed}
	s.Config.BranchExtensions = ampBranchExtensions(env, pool, cluster, ampDefaultBranch, !ampBranchRefused(env, ampBranchName(pool, cluster, ampDefaultBranch)))
	s.State = "creating"
	if o, ok := findAmpObserved(observed, ampKindCluster, ampClusterName(pool, cluster)); ok {
		s.ClusterID = o.Attrs["id"]
		s.State = o.State
		// What AMP applied fills in what the desired spec left to it.
		if s.Config.PgVersion == 0 {
			s.Config.PgVersion, _ = strconv.ParseInt(o.Attrs["pg_version"], 10, 64)
		}
		if s.Config.Engine == "" {
			s.Config.Engine = o.Attrs["engine"]
		}
	}
	if main, ok := findAmpDesired(desired, ampKindBranch, ampBranchName(pool, cluster, ampDefaultBranch)); ok && len(main.Spec) > 0 {
		var bs ampBranchSpec
		if err := json.Unmarshal(main.Spec, &bs); err != nil {
			return s, true, fmt.Errorf("unable to parse the spec of the main branch of cluster %s: %v", cluster, err)
		}
		s.Config.BranchPgSettings, s.Config.BranchWriteLease = bs.PgSettings, bs.WriteTokenSettings
	}
	// Until the agent reports the main branch, it has no ID.
	s.BranchState = "creating"
	if o, ok := findAmpObserved(observed, ampKindBranch, ampBranchName(pool, cluster, ampDefaultBranch)); ok {
		s.BranchID = o.Attrs["id"]
		s.BranchState = o.State
	}
	return s, true, nil
}

func derefMap(m *map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	return *m
}

func derefStrings(s *[]string) []string {
	if s == nil {
		return nil
	}
	return *s
}

func tfInt64(v int64) types.Int64 {
	if v == 0 {
		return types.Int64Null()
	}
	return types.Int64Value(v)
}

// ampCreateClusterItems are the resources a cluster resource creates: the cluster and its main
// branch.
func ampCreateClusterItems(pool, clusterName string, config ampClusterConfig) []ampPatchItem {
	return []ampPatchItem{
		{Kind: ampKindCluster, Name: ampClusterName(pool, clusterName), Spec: config.clusterSpec()},
		{Kind: ampKindBranch, Name: ampBranchName(pool, clusterName, ampDefaultBranch), Spec: config.mainBranchSpec(false)},
	}
}

func ampClusterTargets(pool, clusterName string) []ampTarget {
	return []ampTarget{
		{Kind: ampKindCluster, Name: ampClusterName(pool, clusterName)},
		{Kind: ampKindBranch, Name: ampBranchName(pool, clusterName, ampDefaultBranch)},
	}
}

// createAmpCluster creates a cluster with its main branch. The main branch's extensions go in the
// cluster's spec, so the branch has them from the start.
func createAmpCluster(ctx context.Context, scope ampScope, region, clusterName string, config ampClusterConfig) (created bool, err error) {
	pool := scope.pool()
	if err := scope.apply(ctx, region, ampIntentCreate, ampCreateClusterItems(pool, clusterName, config)); err != nil {
		return false, err
	}
	if err := waitForAmp(ctx, scope, ampClusterTargets(pool, clusterName)); err != nil {
		return true, fmt.Errorf("the cluster did not become ready: %v", err)
	}
	// AMP takes a write lease only on a branch that exists.
	if config.BranchWriteLease != nil {
		mainPath := ampBranchName(pool, clusterName, ampDefaultBranch)
		items := []ampPatchItem{{Kind: ampKindBranch, Name: mainPath, Spec: ampBranchSpec{WriteTokenSettings: config.BranchWriteLease}}}
		if err := scope.apply(ctx, region, ampIntentUpdate, items); err != nil {
			return true, fmt.Errorf("unable to set the write lease of the main branch: %v", err)
		}
		if err := waitForAmp(ctx, scope, []ampTarget{{Kind: ampKindBranch, Name: mainPath}}); err != nil {
			return true, fmt.Errorf("the write lease of the main branch was not applied: %v", err)
		}
	}
	return true, nil
}

// updateAmpCluster applies the in-place changes of a cluster resource, which are all its main
// branch's: every cluster-level attribute forces a replacement.
func updateAmpCluster(ctx context.Context, scope ampScope, region, clusterName string, config ampClusterConfig) error {
	mainPath := ampBranchName(scope.pool(), clusterName, ampDefaultBranch)
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return err
	}
	// A cluster created outside Terraform may not declare its main branch.
	if _, ok := ampEnvDeclaring(snap, ampKindBranch, mainPath); !ok {
		if err := scope.apply(ctx, region, ampIntentCreate, []ampPatchItem{{Kind: ampKindBranch, Name: mainPath, Spec: config.mainBranchSpec(false)}}); err != nil {
			return err
		}
		if err := waitForAmp(ctx, scope, []ampTarget{{Kind: ampKindBranch, Name: mainPath}}); err != nil {
			return err
		}
	}
	spec := config.mainBranchSpec(true)
	if spec.Extensions != nil {
		snap, err := scope.snapshot(ctx)
		if err != nil {
			return err
		}
		if env, ok := ampEnvDeclaring(snap, ampKindCluster, ampClusterName(scope.pool(), clusterName)); ok {
			spec.Extensions = ampWithExtensions(spec.Extensions, ampBranchExtensions(env, scope.pool(), clusterName, ampDefaultBranch, false))
		}
	}
	if spec.PgSettings == nil && spec.WriteTokenSettings == nil && spec.Extensions == nil {
		return nil
	}
	return scope.apply(ctx, region, ampIntentUpdate, []ampPatchItem{{Kind: ampKindBranch, Name: mainPath, Spec: spec}})
}

// ampBranchExtensions returns the extensions a branch has, sorted: those the agent reports for it,
// which include those AMP added on its own (a cluster's engine brings its own to main, and a fork
// starts with its parent's), and for main those its cluster was created with. With declared, also
// those declared on the branch, which AMP may not have added yet.
//
// What to declare is built without declared: a name declared before that AMP refused, such as a
// misspelt one, would otherwise be declared again on every write, and the branch would never
// converge, even after the configuration is corrected.
func ampBranchExtensions(env ampEnvironmentResources, pool, cluster, branch string, declared bool) []string {
	has := map[string]bool{}
	add := func(names []string) {
		for _, name := range names {
			if name = strings.TrimSpace(name); name != "" {
				has[name] = true
			}
		}
	}
	branchPath := ampBranchName(pool, cluster, branch)
	if branch == ampDefaultBranch {
		if r, ok := findAmpDesired(env.Desired, ampKindCluster, ampClusterName(pool, cluster)); ok && len(r.Spec) > 0 {
			var cs ampClusterSpec
			if json.Unmarshal(r.Spec, &cs) == nil {
				add(cs.Extensions)
			}
		}
	}
	if r, ok := findAmpDesired(env.Desired, ampKindBranch, branchPath); declared && ok && len(r.Spec) > 0 {
		var bs ampBranchSpec
		if json.Unmarshal(r.Spec, &bs) == nil {
			add(bs.Extensions)
		}
	}
	if o, ok := findAmpObserved(env.Observed, ampKindBranch, branchPath); ok {
		add(strings.Split(o.Attrs["extensions"], ","))
	}
	names := make([]string, 0, len(has))
	for name := range has {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ampBranchRefused reports whether AMP has stopped applying what the branch declares, such as an
// extension its catalog lacks. What the branch declares then is not what it has: its extensions
// are only those the agent reports.
func ampBranchRefused(env ampEnvironmentResources, branchPath string) bool {
	o, ok := findAmpObserved(env.Observed, ampKindBranch, branchPath)
	return ok && ampTerminalStates[o.State]
}

// ampWithdrawRefused declares a branch's extensions back to those it has, when AMP refused the ones
// last declared, such as a name its catalog lacks. A refused declaration would otherwise stay, and
// the branch would stay refused once the configuration drops the name: the configuration then
// matches the state, so Terraform plans nothing that would declare the branch again. It is called
// when a write that declared extensions did not converge, and is best effort: its own failure is
// added to the error already reported.
func ampWithdrawRefused(ctx context.Context, scope ampScope, region, cluster, branch string, cause error) error {
	pool := scope.pool()
	branchPath := ampBranchName(pool, cluster, branch)
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return fmt.Errorf("%v; the extensions AMP refused could not be withdrawn: %v", cause, err)
	}
	env, ok := ampEnvDeclaring(snap, ampKindBranch, branchPath)
	if !ok || !ampBranchRefused(env, branchPath) {
		return cause
	}
	has := ampBranchExtensions(env, pool, cluster, branch, false)
	if len(ampBranchExtensions(env, pool, cluster, branch, true)) == len(has) {
		return cause
	}
	if has == nil {
		has = []string{}
	}
	items := []ampPatchItem{{Kind: ampKindBranch, Name: branchPath, Spec: map[string][]string{"extensions": has}}}
	if err := scope.apply(ctx, region, ampIntentUpdate, items); err != nil {
		return fmt.Errorf("%v; the extensions AMP refused could not be withdrawn: %v", cause, err)
	}
	return fmt.Errorf("%v; the extensions it refused are no longer declared, so correcting the configuration and applying again adds the others", cause)
}

// ampWithExtensions returns what to declare on a branch to add extensions to it: those it has as
// well. AMP cannot remove an extension, and does not converge a branch that declares fewer than
// it has, which would be the case for those it added on its own.
func ampWithExtensions(added, has []string) []string {
	out := append([]string{}, has...)
	seen := map[string]bool{}
	for _, name := range has {
		seen[name] = true
	}
	for _, name := range added {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ampKeptExtensions returns, of the extensions configured before, those the branch has. Terraform
// manages only those: the ones AMP added on its own are not in the configuration, and leaving
// them out of the state keeps them out of the plan.
func ampKeptExtensions(has []string, configured []types.String) []string {
	if ampTakesAllExtensions(configured) {
		return has
	}
	present := map[string]bool{}
	for _, name := range has {
		present[name] = true
	}
	var kept []string
	for _, v := range configured {
		if present[v.ValueString()] {
			kept = append(kept, v.ValueString())
		}
	}
	return kept
}

// deleteAmpCluster deletes a cluster with its branches and endpoints. Unless forced, it refuses
// while the cluster has endpoints or branches besides main, so Terraform state never keeps
// resources the deletion took with it.
func deleteAmpCluster(ctx context.Context, scope ampScope, region, clusterName string, force bool) error {
	pool := scope.pool()
	clusterPath := ampClusterName(pool, clusterName)
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return err
	}
	env, ok := ampEnvDeclaring(snap, ampKindCluster, clusterPath)
	if !ok {
		return nil
	}
	// The delete takes everything under the cluster with it, so the check is also made on the
	// desired state the delete is applied to: another client may declare an endpoint or a branch
	// after the snapshot.
	var check func(desired []ampResource) error
	if !force {
		owned := map[string]bool{
			ampKindCluster + " " + clusterPath:                                       true,
			ampKindBranch + " " + ampBranchName(pool, clusterName, ampDefaultBranch): true,
		}
		check = func(desired []ampResource) error {
			if dependents := ampDependents(ampEnvironmentResources{Desired: desired}, []string{clusterPath}, owned); len(dependents) > 0 {
				return fmt.Errorf("cluster %s still has %s. Delete them first, or set force_destroy = true and apply "+
					"before destroying the cluster to delete them with it", clusterName, strings.Join(dependents, ", "))
			}
			return nil
		}
		if err := check(env.Desired); err != nil {
			return err
		}
	}
	if err := scope.applyIf(ctx, region, ampIntentDelete, []ampPatchItem{{Kind: ampKindCluster, Name: clusterPath}}, check); err != nil && !isYcpNotFound(err) {
		return err
	}
	return waitForAmpGone(ctx, scope, []ampTarget{{Kind: ampKindCluster, Name: clusterPath}})
}

func tfString(v string) types.String {
	if v == "" {
		return types.StringNull()
	}
	return types.StringValue(v)
}

// ampImportedKey marks, in private state, an AMP resource that was imported. A read follows
// settings and extensions only when they are in state, so that a configuration that leaves them
// out does not see the service's values as drift. An imported resource has nothing in state yet,
// so while it is marked, a read takes them from the service.
const ampImportedKey = "imported"

// ampPrivate is the private state of a request or response.
type ampPrivate interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

func ampImported(ctx context.Context, private ampPrivate) bool {
	if private == nil {
		return false
	}
	value, _ := private.GetKey(ctx, ampImportedKey)
	return len(value) > 0
}

// ampAllExtensions, as the prior extensions of a read, takes every extension the branch has.
var ampAllExtensions = []types.String{types.StringUnknown()}

func ampTakesAllExtensions(configured []types.String) bool {
	return len(configured) == 1 && configured[0].IsUnknown()
}

// ampEmptyMap is a known map with no elements: as the prior value of a read, it takes the
// service's values.
func ampEmptyMap() types.Map {
	return types.MapValueMust(types.StringType, map[string]attr.Value{})
}

// ampImportedMap and ampImportedStrings leave out of state what an imported resource does not
// have, the same as a configuration that does not set it.
func ampImportedMap(m types.Map) types.Map {
	if m.IsNull() || m.IsUnknown() || len(m.Elements()) == 0 {
		return types.MapNull(types.StringType)
	}
	return m
}

func ampImportedStrings(values []types.String) []types.String {
	if len(values) == 0 {
		return nil
	}
	return values
}

// ampImportedMainBranch is the prior main_branch of a read of an imported cluster: it takes main's
// settings and all its extensions from AMP.
func ampImportedMainBranch() types.Object {
	return AmpMainBranch{PgSettings: ampEmptyMap(), WriteLease: ampImportedWriteLease(), Extensions: ampAllExtensions, ID: types.StringNull(), State: types.StringNull()}.object()
}

// ampImportedMainBranchOf leaves out of an imported cluster's main_branch what main does not have.
func ampImportedMainBranchOf(o types.Object) types.Object {
	b := ampMainBranchOf(o)
	b.PgSettings, b.Extensions = ampImportedMap(b.PgSettings), ampImportedStrings(b.Extensions)
	return b.object()
}
