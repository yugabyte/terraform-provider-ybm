/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

// The settings of a branch and an endpoint beyond pg_settings: a branch's write lease, an
// endpoint's pageserver and safekeeper settings, and where a BYOC endpoint's pod is scheduled.
// Each is managed like pg_settings: unset leaves what is there alone, and removing it from the
// configuration clears it. The checks are those the console makes, so that what AMP would refuse
// shows at plan time.

// The controller's limits; it refuses more.
const (
	ampMaxTolerations       = 32
	ampMaxSpreadConstraints = 16
)

var (
	ampTolerationOperators  = []string{"Exists", "Equal"}
	ampTaintEffects         = []string{"NoSchedule", "PreferNoSchedule", "NoExecute"}
	ampWhenUnsatisfiable    = []string{"DoNotSchedule", "ScheduleAnyway"}
	ampSelectorOperators    = []string{"In", "NotIn", "Exists", "DoesNotExist"}
	ampSchedulingPolicies   = []string{"Honor", "Ignore"}
	ampNotBlank             = regexp.MustCompile(`\S`)
	ampDNSSubdomain         = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	ampLabelName            = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)
	ampPlainNumber          = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
	ampWriteLeaseAttrTypes  = map[string]attr.Type{"ttl_ms": types.Int64Type, "renew_seconds": types.Int64Type}
	ampSchedulingAttributes = []string{"tolerations", "topology_spread_constraints"}
)

// AMP spec fragments. The scheduling ones keep the Kubernetes field names, which the agent passes
// to the controller as they are.
type ampWriteTokenSettings struct {
	TtlMs        int64 `json:"ttl_ms,omitempty"`
	RenewSeconds int64 `json:"renew_seconds,omitempty"`
}

type ampToleration struct {
	Key               string `json:"key,omitempty"`
	Operator          string `json:"operator,omitempty"`
	Value             string `json:"value,omitempty"`
	Effect            string `json:"effect,omitempty"`
	TolerationSeconds *int64 `json:"tolerationSeconds,omitempty"`
}

type ampLabelExpression struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

type ampLabelSelector struct {
	MatchLabels      map[string]string    `json:"matchLabels,omitempty"`
	MatchExpressions []ampLabelExpression `json:"matchExpressions,omitempty"`
}

type ampTopologySpread struct {
	MaxSkew            int64            `json:"maxSkew"`
	TopologyKey        string           `json:"topologyKey"`
	WhenUnsatisfiable  string           `json:"whenUnsatisfiable"`
	LabelSelector      ampLabelSelector `json:"labelSelector"`
	MinDomains         *int64           `json:"minDomains,omitempty"`
	NodeAffinityPolicy string           `json:"nodeAffinityPolicy,omitempty"`
	NodeTaintsPolicy   string           `json:"nodeTaintsPolicy,omitempty"`
	MatchLabelKeys     []string         `json:"matchLabelKeys,omitempty"`
}

// sameJSON reports whether two values are sent as the same JSON.
func sameJSON(a, b interface{}) bool {
	var x, y interface{}
	if json.Unmarshal(mustMarshal(a), &x) != nil || json.Unmarshal(mustMarshal(b), &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// ampQualifiedName checks a Kubernetes qualified name, as a label, taint or topology key is: an
// optional DNS subdomain prefix and a name of at most 63 characters. The controller refuses others.
func ampQualifiedName(key string) error {
	name := key
	if prefix, rest, ok := strings.Cut(key, "/"); ok {
		if len(prefix) > 253 || !ampDNSSubdomain.MatchString(prefix) {
			return fmt.Errorf("the prefix before the slash must be a lowercase DNS subdomain of at most 253 characters")
		}
		name = rest
	}
	if len(name) > 63 || !ampLabelName.MatchString(name) {
		return fmt.Errorf("the name must be 1 to 63 letters, digits, '-', '_' or '.', starting and ending with a letter or digit")
	}
	return nil
}

// ampLabelValue checks a Kubernetes label value, which may be empty.
func ampLabelValue(value string) error {
	if len(value) > 63 || (value != "" && !ampLabelName.MatchString(value)) {
		return fmt.Errorf("must be at most 63 letters, digits, '-', '_' or '.', starting and ending with a letter or digit")
	}
	return nil
}

// ampLabelValidator checks a string as a Kubernetes label key or value. An empty key is left to
// the checks that know whether one is needed.
type ampLabelValidator struct{ value bool }

func (v ampLabelValidator) Description(context.Context) string {
	if v.value {
		return "must be a valid Kubernetes label value"
	}
	return "must be a valid Kubernetes label key"
}

func (v ampLabelValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v ampLabelValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	text := req.ConfigValue.ValueString()
	if v.value {
		if err := ampLabelValue(text); err != nil {
			resp.Diagnostics.AddAttributeError(req.Path, "Invalid label value", fmt.Sprintf("%q %v.", text, err))
		}
		return
	}
	if text == "" {
		return
	}
	if err := ampQualifiedName(text); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid label key", fmt.Sprintf("%q is not a valid Kubernetes label key: %v.", text, err))
	}
}

// ampDistinctSpreadValidator refuses two constraints with the same topology_key and
// when_unsatisfiable, as Kubernetes does.
type ampDistinctSpreadValidator struct{}

func (ampDistinctSpreadValidator) Description(context.Context) string {
	return "must not have two constraints with the same topology_key and when_unsatisfiable"
}

func (v ampDistinctSpreadValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ampDistinctSpreadValidator) ValidateList(_ context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	seen := map[[2]string]bool{}
	for i, elem := range req.ConfigValue.Elements() {
		o, ok := elem.(types.Object)
		if !ok || !known(o.IsNull(), o.IsUnknown()) {
			continue
		}
		key, _ := o.Attributes()["topology_key"].(types.String)
		when, _ := o.Attributes()["when_unsatisfiable"].(types.String)
		if !known(key.IsNull(), key.IsUnknown()) || !known(when.IsNull(), when.IsUnknown()) {
			continue
		}
		pair := [2]string{key.ValueString(), when.ValueString()}
		if seen[pair] {
			resp.Diagnostics.AddAttributeError(req.Path.AtListIndex(i), "Duplicate constraint",
				fmt.Sprintf("Another constraint already has topology_key %s with when_unsatisfiable %s. Kubernetes takes one constraint for each such pair.",
					pair[0], pair[1]))
		}
		seen[pair] = true
	}
}

// Write lease.

func ampWriteLeaseAttribute(what string) schema.Attribute {
	return schema.SingleNestedAttribute{
		Description: "The write lease of " + what + ": how long it holds the right to write, and how often that is renewed. " +
			"Can be changed in place. Leave it unset to leave the lease as it is; removing it resets the lease to the service's default.",
		Optional:   true,
		Validators: []validator.Object{ampWriteLeaseValidator{}},
		Attributes: map[string]schema.Attribute{
			"ttl_ms": schema.Int64Attribute{
				Description: "How long the lease lasts, in milliseconds.",
				Required:    true,
				Validators:  []validator.Int64{int64validator.AtLeast(1)},
			},
			"renew_seconds": schema.Int64Attribute{
				Description: "How often the lease is renewed, in seconds. Must be shorter than ttl_ms, so that a failed renewal can be retried before writes stop.",
				Required:    true,
				Validators:  []validator.Int64{int64validator.AtLeast(1)},
			},
		},
	}
}

type ampWriteLeaseValidator struct{}

func (ampWriteLeaseValidator) Description(context.Context) string {
	return "renew_seconds must be shorter than ttl_ms"
}

func (v ampWriteLeaseValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ampWriteLeaseValidator) ValidateObject(ctx context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	var lease AmpWriteLease
	if !ampObjectAs(ctx, req.ConfigValue, &lease) {
		return
	}
	ttl, renew := lease.TtlMs, lease.RenewSeconds
	// A value below 1 is refused on its own.
	if ttl.ValueInt64() >= 1 && renew.ValueInt64() >= 1 && renew.ValueInt64()*1000 >= ttl.ValueInt64() {
		resp.Diagnostics.AddAttributeError(req.Path.AtName("renew_seconds"), "Renewal not shorter than the lease",
			fmt.Sprintf("renew_seconds (%d) must be shorter than ttl_ms (%d), so that a failed renewal can be retried before writes stop.",
				renew.ValueInt64(), ttl.ValueInt64()))
	}
}

// ampObjectAs reads a configured object into a model. It returns false for one that is null or
// not known yet; parts of it that are not known yet are read as unset.
func ampObjectAs(ctx context.Context, o types.Object, target interface{}) bool {
	if !known(o.IsNull(), o.IsUnknown()) {
		return false
	}
	return !o.As(ctx, target, basetypes.ObjectAsOptions{UnhandledNullAsEmpty: true, UnhandledUnknownAsEmpty: true}).HasError()
}

// ampImportedWriteLease, as the prior write lease of a read, takes the one the branch has.
func ampImportedWriteLease() *AmpWriteLease {
	return &AmpWriteLease{}
}

// managedWriteLease is managedMap for a write lease.
func managedWriteLease(lease, prior *AmpWriteLease) *ampWriteTokenSettings {
	switch {
	case lease != nil:
		return &ampWriteTokenSettings{TtlMs: lease.TtlMs.ValueInt64(), RenewSeconds: lease.RenewSeconds.ValueInt64()}
	case prior != nil:
		return &ampWriteTokenSettings{}
	}
	return nil
}

// ampWriteLeaseToTf is mapToTf for a write lease. A branch without one stores none.
func ampWriteLeaseToTf(spec *ampWriteTokenSettings, prior *AmpWriteLease) *AmpWriteLease {
	if prior == nil || spec == nil || *spec == (ampWriteTokenSettings{}) {
		return nil
	}
	return &AmpWriteLease{TtlMs: tfInt64(spec.TtlMs), RenewSeconds: tfInt64(spec.RenewSeconds)}
}

// Pageserver and safekeeper settings.

func ampDaemonSettingsAttribute(daemon string) schema.Attribute {
	return schema.MapAttribute{
		Description: "Advanced " + daemon + " settings of the endpoint. Use a dot in the name to reach a grouped setting, such as tenant_config.pitr_interval. " +
			"Each value is a single number, true or false, or text, and is sent as that type. Changing a setting restarts the endpoint, " +
			"which disconnects its clients. Leave it unset to leave the settings as they are; set it to {} to clear them.",
		ElementType: types.StringType,
		Optional:    true,
		Validators: []validator.Map{
			mapvalidator.KeysAre(stringvalidator.RegexMatches(ampNotBlank, "must not be empty")),
			mapvalidator.ValueStringsAre(stringvalidator.RegexMatches(ampNotBlank, "must not be empty")),
		},
	}
}

// ampDaemonValue returns a setting's value as it is sent: a number or a boolean where it reads
// as one, as the console sends it.
func ampDaemonValue(value string) interface{} {
	value = strings.TrimSpace(value)
	switch value {
	case "true":
		return true
	case "false":
		return false
	}
	if ampPlainNumber.MatchString(value) {
		if number, err := strconv.ParseFloat(value, 64); err == nil {
			return number
		}
	}
	return value
}

func ampDaemonText(value interface{}) string {
	switch v := value.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return string(mustMarshal(value))
}

func ampDaemonFromTf(m types.Map) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range mapFromTf(m) {
		out[strings.TrimSpace(k)] = ampDaemonValue(v)
	}
	return out
}

// ampDaemonToTf is mapToTf for daemon settings. A value is stored as it is configured as long as
// it is sent as what the service has, so that 1.50 does not come back as 1.5.
func ampDaemonToTf(settings *map[string]interface{}, prior types.Map) types.Map {
	if !known(prior.IsNull(), prior.IsUnknown()) {
		return types.MapNull(types.StringType)
	}
	configured := mapFromTf(prior)
	elems := map[string]attr.Value{}
	if settings != nil {
		for k, v := range *settings {
			text := ampDaemonText(v)
			for name, value := range configured {
				if strings.TrimSpace(name) == k && reflect.DeepEqual(ampDaemonValue(value), v) {
					k, text = name, value
					break
				}
			}
			elems[k] = types.StringValue(text)
		}
	}
	return types.MapValueMust(types.StringType, elems)
}

// managedDaemonSettings returns the settings to send: the configured ones, none to clear them
// when the configuration was removed, or nil to leave them alone. An update sends them only when
// they change, since sending them restarts the endpoint.
func managedDaemonSettings(m types.Map, prior *types.Map) *map[string]interface{} {
	var next map[string]interface{}
	switch {
	case known(m.IsNull(), m.IsUnknown()):
		next = ampDaemonFromTf(m)
	case prior != nil && known(prior.IsNull(), prior.IsUnknown()):
		next = map[string]interface{}{}
	default:
		return nil
	}
	if prior != nil && known(prior.IsNull(), prior.IsUnknown()) && sameJSON(next, ampDaemonFromTf(*prior)) {
		return nil
	}
	return &next
}

// Scheduling.

func ampTolerationsAttribute() schema.Attribute {
	return schema.ListNestedAttribute{
		Description: "Tolerations of the endpoint's pod, as in Kubernetes, so that it can run on tainted nodes. For an endpoint of a BYOC cluster only. " +
			fmt.Sprintf("At most %d. Can be changed in place. Leave it unset to leave them as they are; set it to [] to clear them.", ampMaxTolerations),
		Optional:   true,
		Validators: []validator.List{listvalidator.SizeAtMost(ampMaxTolerations)},
		NestedObject: schema.NestedAttributeObject{
			Validators: []validator.Object{ampTolerationValidator{}},
			Attributes: map[string]schema.Attribute{
				"key": schema.StringAttribute{
					Description: "The taint key to tolerate. Leave it unset, with operator Exists, to tolerate every taint.",
					Optional:    true,
					Validators:  []validator.String{ampLabelValidator{}},
				},
				"operator": schema.StringAttribute{
					Description: "Equal or Exists. Defaults to Equal.",
					Optional:    true,
					Validators:  []validator.String{stringvalidator.OneOf(ampTolerationOperators...)},
				},
				"value": schema.StringAttribute{
					Description: "The taint value to match. Not allowed with operator Exists.",
					Optional:    true,
					Validators:  []validator.String{ampLabelValidator{value: true}},
				},
				"effect": schema.StringAttribute{
					Description: "The taint effect to match: " + strings.Join(ampTaintEffects, ", ") + ". Leave it unset to match every effect.",
					Optional:    true,
					Validators:  []validator.String{stringvalidator.OneOf(ampTaintEffects...)},
				},
				"toleration_seconds": schema.Int64Attribute{
					Description: "How long the pod stays on the node after the taint is added. Only with effect NoExecute.",
					Optional:    true,
					Validators:  []validator.Int64{int64validator.AtLeast(0)},
				},
			},
		},
	}
}

type ampTolerationValidator struct{}

func (ampTolerationValidator) Description(context.Context) string {
	return "must be a valid Kubernetes toleration"
}

func (v ampTolerationValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ampTolerationValidator) ValidateObject(ctx context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	var t AmpToleration
	if !ampObjectAs(ctx, req.ConfigValue, &t) {
		return
	}
	exists := t.Operator.ValueString() == "Exists"
	if exists && strings.TrimSpace(t.Value.ValueString()) != "" {
		resp.Diagnostics.AddAttributeError(req.Path.AtName("value"), "Value with operator Exists",
			"A toleration with operator Exists matches every value, so it takes no value. Remove value, or use operator Equal.")
	}
	if !t.Key.IsUnknown() && !t.Operator.IsUnknown() && strings.TrimSpace(t.Key.ValueString()) == "" && !exists {
		resp.Diagnostics.AddAttributeError(req.Path.AtName("key"), "Missing key",
			"A toleration without a key must have operator Exists, which tolerates every taint.")
	}
	if known(t.TolerationSeconds.IsNull(), t.TolerationSeconds.IsUnknown()) && !t.Effect.IsUnknown() && t.Effect.ValueString() != "NoExecute" {
		resp.Diagnostics.AddAttributeError(req.Path.AtName("toleration_seconds"), "Only with effect NoExecute",
			"toleration_seconds applies only to a toleration with effect NoExecute.")
	}
}

func ampTopologySpreadAttribute() schema.Attribute {
	notBlank := stringvalidator.RegexMatches(ampNotBlank, "must not be empty")
	return schema.ListNestedAttribute{
		Description: "Topology spread constraints of the endpoint's pod, as in Kubernetes, to spread a cluster's endpoints over zones or nodes. " +
			"For an endpoint of a BYOC cluster only. Every endpoint pod carries the label amp.yugabyte.com/cluster-id with its cluster's ID, " +
			fmt.Sprintf("which selects the cluster's other endpoints. At most %d. Can be changed in place. ", ampMaxSpreadConstraints) +
			"Leave it unset to leave them as they are; set it to [] to clear them.",
		Optional:   true,
		Validators: []validator.List{listvalidator.SizeAtMost(ampMaxSpreadConstraints), ampDistinctSpreadValidator{}},
		NestedObject: schema.NestedAttributeObject{
			Validators: []validator.Object{ampTopologySpreadValidator{}},
			Attributes: map[string]schema.Attribute{
				"max_skew": schema.Int64Attribute{
					Description: "The most the number of matching pods may differ between two domains. At least 1.",
					Required:    true,
					Validators:  []validator.Int64{int64validator.AtLeast(1)},
				},
				"topology_key": schema.StringAttribute{
					Description: "The node label that defines a domain, such as topology.kubernetes.io/zone.",
					Required:    true,
					Validators:  []validator.String{notBlank, ampLabelValidator{}},
				},
				"when_unsatisfiable": schema.StringAttribute{
					Description: "What to do with a pod that does not satisfy the constraint: " + strings.Join(ampWhenUnsatisfiable, " or ") + ".",
					Required:    true,
					Validators:  []validator.String{stringvalidator.OneOf(ampWhenUnsatisfiable...)},
				},
				"label_selector": schema.SingleNestedAttribute{
					Description: "The pods the constraint counts. It must select something: an endpoint is a single pod, " +
						"so a constraint means something only when it selects other endpoints' pods.",
					Required: true,
					Attributes: map[string]schema.Attribute{
						"match_labels": schema.MapAttribute{
							Description: "Labels a pod must have.",
							ElementType: types.StringType,
							Optional:    true,
							Validators: []validator.Map{
								mapvalidator.KeysAre(notBlank, ampLabelValidator{}),
								mapvalidator.ValueStringsAre(ampLabelValidator{value: true}),
							},
						},
						"match_expressions": schema.ListNestedAttribute{
							Description: "Label requirements a pod must meet.",
							Optional:    true,
							NestedObject: schema.NestedAttributeObject{
								Validators: []validator.Object{ampLabelExpressionValidator{}},
								Attributes: map[string]schema.Attribute{
									"key": schema.StringAttribute{
										Description: "The label key.",
										Required:    true,
										Validators:  []validator.String{notBlank, ampLabelValidator{}},
									},
									"operator": schema.StringAttribute{
										Description: strings.Join(ampSelectorOperators, ", ") + ".",
										Required:    true,
										Validators:  []validator.String{stringvalidator.OneOf(ampSelectorOperators...)},
									},
									"values": schema.ListAttribute{
										Description: "The values. Required with In and NotIn, and not allowed with Exists and DoesNotExist.",
										ElementType: types.StringType,
										Optional:    true,
										Validators:  []validator.List{listvalidator.ValueStringsAre(ampLabelValidator{value: true})},
									},
								},
							},
						},
					},
				},
				"min_domains": schema.Int64Attribute{
					Description: "The least number of domains to spread over. At least 1, and only with when_unsatisfiable DoNotSchedule.",
					Optional:    true,
					Validators:  []validator.Int64{int64validator.AtLeast(1)},
				},
				"node_affinity_policy": schema.StringAttribute{
					Description: "Whether the pod's node affinity is taken into account: " + strings.Join(ampSchedulingPolicies, " or ") + ".",
					Optional:    true,
					Validators:  []validator.String{stringvalidator.OneOf(ampSchedulingPolicies...)},
				},
				"node_taints_policy": schema.StringAttribute{
					Description: "Whether node taints are taken into account: " + strings.Join(ampSchedulingPolicies, " or ") + ".",
					Optional:    true,
					Validators:  []validator.String{stringvalidator.OneOf(ampSchedulingPolicies...)},
				},
				"match_label_keys": schema.ListAttribute{
					Description: "Pod label keys whose values, taken from the pod, are added to the selector. Not a key that label_selector already names.",
					ElementType: types.StringType,
					Optional:    true,
					Validators:  []validator.List{listvalidator.ValueStringsAre(notBlank, ampLabelValidator{})},
				},
			},
		},
	}
}

type ampTopologySpreadValidator struct{}

func (ampTopologySpreadValidator) Description(context.Context) string {
	return "must be a valid Kubernetes topology spread constraint"
}

func (v ampTopologySpreadValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ampTopologySpreadValidator) ValidateObject(ctx context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if !known(req.ConfigValue.IsNull(), req.ConfigValue.IsUnknown()) {
		return
	}
	attrs := req.ConfigValue.Attributes()
	labelSelector, _ := attrs["label_selector"].(types.Object)
	whenUnsatisfiable, _ := attrs["when_unsatisfiable"].(types.String)
	minDomains, _ := attrs["min_domains"].(types.Int64)
	if known(labelSelector.IsNull(), labelSelector.IsUnknown()) {
		selector := labelSelector.Attributes()
		labels, _ := selector["match_labels"].(types.Map)
		expressions, _ := selector["match_expressions"].(types.List)
		// Kubernetes refuses a match_label_keys entry that the selector already names.
		named := map[string]bool{}
		for key := range labels.Elements() {
			named[key] = true
		}
		for _, e := range expressions.Elements() {
			if o, ok := e.(types.Object); ok {
				if key, ok := o.Attributes()["key"].(types.String); ok {
					named[key.ValueString()] = true
				}
			}
		}
		matchLabelKeys, _ := attrs["match_label_keys"].(types.List)
		for i, e := range matchLabelKeys.Elements() {
			if key, ok := e.(types.String); ok && known(key.IsNull(), key.IsUnknown()) && named[key.ValueString()] {
				resp.Diagnostics.AddAttributeError(req.Path.AtName("match_label_keys").AtListIndex(i), "Key already in label_selector",
					fmt.Sprintf("match_label_keys entry %s is already a key of label_selector. Remove it from one of the two.", key.ValueString()))
			}
		}
		if !labels.IsUnknown() && !expressions.IsUnknown() && len(labels.Elements()) == 0 && len(expressions.Elements()) == 0 {
			resp.Diagnostics.AddAttributeError(req.Path.AtName("label_selector"), "Empty selector",
				"label_selector must select something: set match_labels or match_expressions. "+
					"The label amp.yugabyte.com/cluster-id, with the cluster's ID, selects the cluster's other endpoints.")
		}
	}
	if known(minDomains.IsNull(), minDomains.IsUnknown()) && !whenUnsatisfiable.IsUnknown() && whenUnsatisfiable.ValueString() != "DoNotSchedule" {
		resp.Diagnostics.AddAttributeError(req.Path.AtName("min_domains"), "Only with DoNotSchedule",
			"min_domains applies only to a constraint with when_unsatisfiable DoNotSchedule.")
	}
}

type ampLabelExpressionValidator struct{}

func (ampLabelExpressionValidator) Description(context.Context) string {
	return "must be a valid Kubernetes label selector requirement"
}

func (v ampLabelExpressionValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ampLabelExpressionValidator) ValidateObject(_ context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if !known(req.ConfigValue.IsNull(), req.ConfigValue.IsUnknown()) {
		return
	}
	attrs := req.ConfigValue.Attributes()
	operator, _ := attrs["operator"].(types.String)
	values, _ := attrs["values"].(types.List)
	if !known(operator.IsNull(), operator.IsUnknown()) || values.IsUnknown() {
		return
	}
	hasValues := len(values.Elements()) > 0
	switch op := operator.ValueString(); {
	case (op == "In" || op == "NotIn") && !hasValues:
		resp.Diagnostics.AddAttributeError(req.Path.AtName("values"), "Missing values", "values is required with operator "+op+".")
	case (op == "Exists" || op == "DoesNotExist") && hasValues:
		resp.Diagnostics.AddAttributeError(req.Path.AtName("values"), "Values not allowed", "values is not allowed with operator "+op+".")
	}
}

// checkAmpSchedulingPlan refuses scheduling on an endpoint of a shared cluster, whose pods run on
// nodes the service manages.
func checkAmpSchedulingPlan(ctx context.Context, req resource.ModifyPlanRequest) diag.Diagnostics {
	var diags diag.Diagnostics
	var environmentId types.String
	if req.Config.GetAttribute(ctx, path.Root("environment_id"), &environmentId).HasError() || !environmentId.IsNull() {
		return diags
	}
	for _, name := range ampSchedulingAttributes {
		var configured types.List
		if req.Config.GetAttribute(ctx, path.Root(name), &configured).HasError() || configured.IsNull() {
			continue
		}
		diags.AddAttributeError(path.Root(name), "Only for BYOC clusters",
			name+" applies only to an endpoint of a BYOC cluster, which runs on your own nodes. Remove it, or set environment_id and storage_pool.")
	}
	return diags
}

func ampTolerationsFromTf(tolerations []AmpToleration) []ampToleration {
	out := make([]ampToleration, 0, len(tolerations))
	for _, t := range tolerations {
		item := ampToleration{
			Key:      strings.TrimSpace(t.Key.ValueString()),
			Operator: t.Operator.ValueString(),
			Value:    strings.TrimSpace(t.Value.ValueString()),
			Effect:   t.Effect.ValueString(),
		}
		if known(t.TolerationSeconds.IsNull(), t.TolerationSeconds.IsUnknown()) {
			seconds := t.TolerationSeconds.ValueInt64()
			item.TolerationSeconds = &seconds
		}
		out = append(out, item)
	}
	return out
}

func tfOptionalInt64(v *int64) types.Int64 {
	if v == nil {
		return types.Int64Null()
	}
	return types.Int64Value(*v)
}

// ampTolerationsToTf is stringsToTf for tolerations. They are stored as configured as long as
// that is sent as what the service has, so that a value left empty does not come back unset.
func ampTolerationsToTf(tolerations *[]ampToleration, prior []AmpToleration) []AmpToleration {
	if prior == nil {
		return nil
	}
	var has []ampToleration
	if tolerations != nil {
		has = *tolerations
	}
	if sameJSON(ampTolerationsFromTf(prior), append([]ampToleration{}, has...)) {
		return prior
	}
	out := make([]AmpToleration, 0, len(has))
	for _, t := range has {
		out = append(out, AmpToleration{
			Key: tfString(t.Key), Operator: tfString(t.Operator), Value: tfString(t.Value), Effect: tfString(t.Effect),
			TolerationSeconds: tfOptionalInt64(t.TolerationSeconds),
		})
	}
	return out
}

func ampTopologySpreadFromTf(constraints []AmpTopologySpread) []ampTopologySpread {
	out := make([]ampTopologySpread, 0, len(constraints))
	for _, c := range constraints {
		item := ampTopologySpread{
			MaxSkew:            c.MaxSkew.ValueInt64(),
			TopologyKey:        strings.TrimSpace(c.TopologyKey.ValueString()),
			WhenUnsatisfiable:  c.WhenUnsatisfiable.ValueString(),
			NodeAffinityPolicy: c.NodeAffinityPolicy.ValueString(),
			NodeTaintsPolicy:   c.NodeTaintsPolicy.ValueString(),
			MatchLabelKeys:     stringsFromTf(c.MatchLabelKeys),
		}
		if known(c.MinDomains.IsNull(), c.MinDomains.IsUnknown()) {
			domains := c.MinDomains.ValueInt64()
			item.MinDomains = &domains
		}
		if c.LabelSelector != nil {
			if known(c.LabelSelector.MatchLabels.IsNull(), c.LabelSelector.MatchLabels.IsUnknown()) {
				item.LabelSelector.MatchLabels = mapFromTf(c.LabelSelector.MatchLabels)
			}
			for _, e := range c.LabelSelector.MatchExpressions {
				item.LabelSelector.MatchExpressions = append(item.LabelSelector.MatchExpressions,
					ampLabelExpression{Key: strings.TrimSpace(e.Key.ValueString()), Operator: e.Operator.ValueString(), Values: stringsFromTf(e.Values)})
			}
		}
		out = append(out, item)
	}
	return out
}

// tfStrings returns the values as a list, or none where there are none.
func tfStrings(values []string) []types.String {
	if len(values) == 0 {
		return nil
	}
	return stringsToTf(values, []types.String{})
}

// ampTopologySpreadToTf is ampTolerationsToTf for topology spread constraints.
func ampTopologySpreadToTf(constraints *[]ampTopologySpread, prior []AmpTopologySpread) []AmpTopologySpread {
	if prior == nil {
		return nil
	}
	var has []ampTopologySpread
	if constraints != nil {
		has = *constraints
	}
	if sameJSON(ampTopologySpreadFromTf(prior), append([]ampTopologySpread{}, has...)) {
		return prior
	}
	out := make([]AmpTopologySpread, 0, len(has))
	for _, c := range has {
		selector := &AmpLabelSelector{MatchLabels: types.MapNull(types.StringType)}
		if len(c.LabelSelector.MatchLabels) > 0 {
			selector.MatchLabels = mapToTf(c.LabelSelector.MatchLabels, ampEmptyMap())
		}
		for _, e := range c.LabelSelector.MatchExpressions {
			selector.MatchExpressions = append(selector.MatchExpressions,
				AmpLabelExpression{Key: types.StringValue(e.Key), Operator: types.StringValue(e.Operator), Values: tfStrings(e.Values)})
		}
		out = append(out, AmpTopologySpread{
			MaxSkew:            types.Int64Value(c.MaxSkew),
			TopologyKey:        types.StringValue(c.TopologyKey),
			WhenUnsatisfiable:  types.StringValue(c.WhenUnsatisfiable),
			LabelSelector:      selector,
			MinDomains:         tfOptionalInt64(c.MinDomains),
			NodeAffinityPolicy: tfString(c.NodeAffinityPolicy),
			NodeTaintsPolicy:   tfString(c.NodeTaintsPolicy),
			MatchLabelKeys:     tfStrings(c.MatchLabelKeys),
		})
	}
	return out
}

// managedScheduling returns the list to send: the configured one, an empty one to clear it when
// the configuration was removed, or nil to leave it alone, and also when an update does not
// change it. managed is whether the prior state has the list; next and current are the lists as
// they are sent.
func managedScheduling[T any](configured bool, next []T, update, managed bool, current []T) *[]T {
	switch {
	case !configured && !managed:
		return nil
	case !configured:
		next = []T{}
	}
	if update && managed && sameJSON(next, current) {
		return nil
	}
	return &next
}

// ampSettingsKeys are the spec keys of an endpoint's settings and scheduling, with what clears each.
var ampSettingsKeys = map[string]string{
	"pageserver_settings": "{}", "safekeeper_settings": "{}", "tolerations": "[]", "topology_spread_constraints": "[]",
}

// ampDeclaredSpec returns the top-level keys of the spec a resource declares now, or nil when AMP
// already refuses the resource: what it declares is then not something to go back to.
func ampDeclaredSpec(ctx context.Context, scope ampScope, kind, name string) (map[string]json.RawMessage, error) {
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	declared := map[string]json.RawMessage{}
	if env, ok := ampEnvDeclaring(snap, kind, name); ok {
		if o, reported := findAmpObserved(env.Observed, kind, name); reported && o.State == ampStateRejected {
			return nil, nil
		}
		if r, _ := findAmpDesired(env.Desired, kind, name); len(r.Spec) > 0 {
			if err := json.Unmarshal(r.Spec, &declared); err != nil {
				return nil, fmt.Errorf("unable to parse the spec of %s %s: %v", kind, name, err)
			}
		}
	}
	return declared, nil
}

// ampWithdrawRefusedSettings declares an endpoint's settings and scheduling back to what they
// were before an update that AMP refused, such as one with a setting name it does not know. The
// refused ones would otherwise stay declared and keep the endpoint refused: the update failed, so
// the state still has the earlier values, and a configuration that goes back to them plans
// nothing that would declare the endpoint again. Only what the update sent is put back, and a
// key the endpoint did not declare before is cleared, which is the same. An endpoint that AMP
// already refused before the update (before is nil) is left as the update declared it. It is best
// effort: its own failure is added to the error already reported.
func ampWithdrawRefusedSettings(ctx context.Context, scope ampScope, region, endpointPath string, sent ampEndpointSpec, before map[string]json.RawMessage, cause error) error {
	var sentKeys map[string]json.RawMessage
	if before == nil || json.Unmarshal(mustMarshal(sent), &sentKeys) != nil {
		return cause
	}
	back := map[string]json.RawMessage{}
	var names []string
	for key, empty := range ampSettingsKeys {
		if _, ok := sentKeys[key]; !ok {
			continue
		}
		back[key] = json.RawMessage(empty)
		if prior, ok := before[key]; ok {
			back[key] = prior
		}
		names = append(names, key)
	}
	if len(back) == 0 {
		return cause
	}
	sort.Strings(names)
	what := strings.Join(names, ", ")
	snap, err := scope.snapshot(ctx)
	if err != nil {
		return fmt.Errorf("%v; %s could not be put back to what it was: %v", cause, what, err)
	}
	env, ok := ampEnvDeclaring(snap, ampKindEndpoint, endpointPath)
	if !ok {
		return cause
	}
	if o, reported := findAmpObserved(env.Observed, ampKindEndpoint, endpointPath); !reported || o.State != ampStateRejected {
		return cause
	}
	if err := scope.apply(ctx, region, ampIntentUpdate, []ampPatchItem{{Kind: ampKindEndpoint, Name: endpointPath, Spec: back}}); err != nil {
		return fmt.Errorf("%v; %s could not be put back to what it was: %v", cause, what, err)
	}
	return fmt.Errorf("%v; %s is declared as it was before this apply, so the endpoint is no longer refused. Correct the configuration and apply again", cause, what)
}
