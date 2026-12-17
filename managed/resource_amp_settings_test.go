/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func lease(ttlMs, renewSeconds int) map[string]interface{} {
	return map[string]interface{}{"ttl_ms": ttlMs, "renew_seconds": renewSeconds}
}

func specJSON(spec map[string]interface{}, key string) string {
	b, _ := json.Marshal(spec[key])
	return string(b)
}

// A write lease is set on main through its cluster and on a branch through ybm_amp_branch. It is
// managed like pg_settings: unset leaves it alone, and removing it resets it.
func TestAmpWriteLease(t *testing.T) {
	h := newTfHarness(t)
	pool := testAccountID
	mainLease := func() string {
		return specJSON(managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main"), "write_token_settings")
	}
	clusterConfig := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1", "main_branch.write_lease": lease(15000, 5)}
	cluster := mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, clusterConfig)
	if got := mainLease(); got != `{"renew_seconds":5,"ttl_ms":15000}` {
		t.Errorf("write lease of main = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), clusterConfig)
	imported := h.importState("ybm_amp_cluster", "orders")
	requirePlanNoop(t, h, "ybm_amp_cluster", imported, clusterConfig)

	clusterConfig["main_branch.write_lease"] = lease(20000, 10)
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, clusterConfig)
	if got := mainLease(); got != `{"renew_seconds":10,"ttl_ms":20000}` {
		t.Errorf("write lease of main after a change = %s", got)
	}
	// Removing main_branch resets the lease.
	removed := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"}
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, removed)
	if got := mainLease(); got != `{}` {
		t.Errorf("write lease of main after removing main_branch = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), removed)

	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
	})
	branchLease := func() string {
		return specJSON(managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/dev"), "write_token_settings")
	}
	branchConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev", "write_lease": lease(15000, 5)}
	branch := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, branchConfig)
	if got := branchLease(); got != `{"renew_seconds":5,"ttl_ms":15000}` {
		t.Errorf("write lease of the branch = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", branch), branchConfig)
	requirePlanNoop(t, h, "ybm_amp_branch", h.importState("ybm_amp_branch", "orders/dev"), branchConfig)
	// AMP takes a lease only on a branch that exists, so it is declared after the branch is created.
	for _, body := range sentBodies(h, "POST", "write_token_settings") {
		t.Errorf("a create declared a write lease: %s", body)
	}

	// A lease set outside Terraform shows as a change to put back.
	setManagedSpec(h, "us-east-1", ampKindBranch, pool+"/orders/dev", map[string]interface{}{
		"write_token_settings": map[string]interface{}{"ttl_ms": 30000, "renew_seconds": 5}})
	if p := h.plan("ybm_amp_branch", h.read("ybm_amp_branch", branch), branchConfig); hasErrors(p.diags) || p.planned.Equal(h.read("ybm_amp_branch", branch)) {
		t.Errorf("a lease changed outside Terraform plans no change: %s", diagText(p.diags))
	}
	branch = mustApply(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", branch), branchConfig)
	if got := branchLease(); got != `{"renew_seconds":5,"ttl_ms":15000}` {
		t.Errorf("write lease of the branch after putting it back = %s", got)
	}

	bare := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev"}
	branch = mustApply(t, h, "ybm_amp_branch", branch, bare)
	if got := branchLease(); got != `{}` {
		t.Errorf("write lease of the branch after removing it = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", branch), bare)

	// A branch that never set one sends none, and one set outside Terraform is left alone.
	other := map[string]interface{}{"cluster_name": "orders", "branch_name": "qa"}
	qa := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, other)
	if spec := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/qa"); spec["write_token_settings"] != nil {
		t.Errorf("a branch without write_lease declared one: %v", spec)
	}
	setManagedSpec(h, "us-east-1", ampKindBranch, pool+"/orders/qa", map[string]interface{}{
		"write_token_settings": map[string]interface{}{"ttl_ms": 30000, "renew_seconds": 5}})
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", qa), other)

	for want, l := range map[string]map[string]interface{}{
		"must be shorter than ttl_ms": lease(5000, 5),
		"at least 1":                  lease(0, 5),
		"renew_seconds":               {"ttl_ms": 15000},
	} {
		requirePlanError(t, h, "ybm_amp_branch", tftypes.Value{}, withAttrs(other, map[string]interface{}{"branch_name": "x", "write_lease": l}), want)
		requirePlanError(t, h, "ybm_amp_cluster", tftypes.Value{},
			map[string]interface{}{"cluster_name": "x", "region": "us-east-1", "main_branch.write_lease": l}, want)
	}
}

// Pageserver and safekeeper settings are sent as the console sends them, a number or a boolean
// where the value reads as one, and only when they change, since sending them restarts the
// endpoint.
func TestAmpEndpointDaemonSettings(t *testing.T) {
	h := newTfHarness(t)
	path := testAccountID + "/orders/main/primary"
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	config := map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"), "cpu": "2",
		"pageserver_settings": map[string]string{"tenant_config.pitr_interval": "1h", "max_size": "1.50", "eager": "true"},
		"safekeeper_settings": map[string]string{"wal_backup": "false", "count": "3"},
	}
	endpoint := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, config)
	spec := managedSpec(t, h, "us-east-1", ampKindEndpoint, path)
	if got := specJSON(spec, "pageserver_settings"); got != `{"eager":true,"max_size":1.5,"tenant_config.pitr_interval":"1h"}` {
		t.Errorf("pageserver_settings = %s", got)
	}
	if got := specJSON(spec, "safekeeper_settings"); got != `{"count":3,"wal_backup":false}` {
		t.Errorf("safekeeper_settings = %s", got)
	}
	// The values stay in state as they are configured.
	if got := attrStringMap(t, endpoint, "pageserver_settings")["max_size"]; got != "1.50" {
		t.Errorf("max_size in state = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", endpoint), config)

	// An import reads them, as text.
	imported := h.importState("ybm_amp_endpoint", "orders/main/primary")
	if got := attrStringMap(t, imported, "pageserver_settings"); fmt.Sprint(got) != "map[eager:true max_size:1.5 tenant_config.pitr_interval:1h]" {
		t.Errorf("imported pageserver_settings = %v", got)
	}
	if got := attrStringMap(t, imported, "safekeeper_settings"); fmt.Sprint(got) != "map[count:3 wal_backup:false]" {
		t.Errorf("imported safekeeper_settings = %v", got)
	}

	// A resize does not send them again.
	config["cpu"] = "4"
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, config)
	bodies := sentBodies(h, "PUT", path)
	if last := bodies[len(bodies)-1]; strings.Contains(last, "pageserver_settings") || strings.Contains(last, "safekeeper_settings") || !strings.Contains(last, `"cpu":"4"`) {
		t.Errorf("a resize sent the daemon settings: %s", last)
	}

	// A change sends only the map that changed, whole.
	config["pageserver_settings"] = map[string]string{"tenant_config.pitr_interval": "2h"}
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, config)
	bodies = sentBodies(h, "PUT", path)
	if last := bodies[len(bodies)-1]; !strings.Contains(last, `"pageserver_settings":{"tenant_config.pitr_interval":"2h"}`) || strings.Contains(last, "safekeeper_settings") {
		t.Errorf("a change of pageserver_settings sent %s", last)
	}

	// One changed outside Terraform is put back.
	spec = managedSpec(t, h, "us-east-1", ampKindEndpoint, path)
	spec["safekeeper_settings"] = map[string]interface{}{"count": 5}
	setManagedSpec(h, "us-east-1", ampKindEndpoint, path, spec)
	endpoint = h.read("ybm_amp_endpoint", endpoint)
	if got := attrStringMap(t, endpoint, "safekeeper_settings"); fmt.Sprint(got) != "map[count:5]" {
		t.Errorf("safekeeper_settings read after a change outside Terraform = %v", got)
	}
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, config)
	if got := specJSON(managedSpec(t, h, "us-east-1", ampKindEndpoint, path), "safekeeper_settings"); got != `{"count":3,"wal_backup":false}` {
		t.Errorf("safekeeper_settings after putting them back = %s", got)
	}

	// Removing them clears them, and {} does too.
	delete(config, "pageserver_settings")
	config["safekeeper_settings"] = map[string]string{}
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, config)
	spec = managedSpec(t, h, "us-east-1", ampKindEndpoint, path)
	if specJSON(spec, "pageserver_settings") != `{}` || specJSON(spec, "safekeeper_settings") != `{}` {
		t.Errorf("the daemon settings were not cleared: %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", endpoint), config)

	// An endpoint that never set them sends none, and leaves alone those set outside Terraform.
	bare := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "replica", "connectivity_mode": "nlb_external"}
	replica := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, bare)
	replicaPath := testAccountID + "/orders/main/replica"
	spec = managedSpec(t, h, "us-east-1", ampKindEndpoint, replicaPath)
	if spec["pageserver_settings"] != nil || spec["safekeeper_settings"] != nil {
		t.Errorf("an endpoint without daemon settings declared some: %v", spec)
	}
	spec["pageserver_settings"] = map[string]interface{}{"eager": true}
	setManagedSpec(h, "us-east-1", ampKindEndpoint, replicaPath, spec)
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", replica), bare)

	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{},
		withAttrs(bare, map[string]interface{}{"endpoint_name": "x", "pageserver_settings": map[string]string{"eager": " "}}), "must not be empty")
}

// A setting AMP refuses, such as a name it does not know, does not stay declared: the endpoint
// goes back to what it declared before, so it is not left refused with nothing in the plan to fix it.
func TestAmpEndpointRefusedSettingsArePutBack(t *testing.T) {
	h := newTfHarness(t)
	path := testAccountID + "/orders/main/primary"
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	config := map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"), "cpu": "2",
	}
	endpoint := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, config)

	// An endpoint that had no settings: the refused ones are cleared.
	bad := withAttrs(config, map[string]interface{}{"pageserver_settings": map[string]string{"unknown_setting": "1"}})
	_, diags := h.apply("ybm_amp_endpoint", endpoint, bad)
	for _, want := range []string{`unknown key "unknown_setting"`, "pageserver_settings is declared as it was before this apply", "Correct the configuration and apply again"} {
		if !strings.Contains(diagText(diags), want) {
			t.Errorf("a refused setting: want %q in: %s", want, diagText(diags))
		}
	}
	if got := specJSON(managedSpec(t, h, "us-east-1", ampKindEndpoint, path), "pageserver_settings"); got != `{}` {
		t.Errorf("pageserver_settings after a refused update = %s", got)
	}
	// The state is still the one before the update, so dropping the setting plans nothing, and
	// the endpoint is ready: a later change goes through.
	endpoint = h.read("ybm_amp_endpoint", endpoint)
	if attrString(t, endpoint, "state") != "ready" {
		t.Errorf("state after a refused update = %s", attrString(t, endpoint, "state"))
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", endpoint, config)
	config["cpu"] = "4"
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, config)

	// An endpoint that had settings gets them back, and only the map that was sent.
	config["pageserver_settings"] = map[string]string{"tenant_config.pitr_interval": "1h"}
	config["safekeeper_settings"] = map[string]string{"heartbeat_timeout": "10s"}
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, config)
	bad = withAttrs(config, map[string]interface{}{"pageserver_settings": map[string]string{"tenant_config.pitr_interval": "2h", "unknown_setting": "1"}})
	if _, diags := h.apply("ybm_amp_endpoint", endpoint, bad); !strings.Contains(diagText(diags), "pageserver_settings is declared as it was before this apply") ||
		strings.Contains(diagText(diags), "safekeeper_settings is declared") {
		t.Errorf("a refused change of settings: %s", diagText(diags))
	}
	spec := managedSpec(t, h, "us-east-1", ampKindEndpoint, path)
	if specJSON(spec, "pageserver_settings") != `{"tenant_config.pitr_interval":"1h"}` || specJSON(spec, "safekeeper_settings") != `{"heartbeat_timeout":"10s"}` {
		t.Errorf("settings after a refused change = %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", endpoint), config)

	// An endpoint that AMP refused before the update is left as the update declares it: what it
	// declared before is what was refused.
	spec["safekeeper_settings"] = map[string]interface{}{"unknown_other": true}
	setManagedSpec(h, "us-east-1", ampKindEndpoint, path, spec)
	fixed := withAttrs(config, map[string]interface{}{"safekeeper_settings": map[string]string{"heartbeat_timeout": "20s"}})
	mustApply(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", endpoint), fixed)
	if got := specJSON(managedSpec(t, h, "us-east-1", ampKindEndpoint, path), "safekeeper_settings"); got != `{"heartbeat_timeout":"20s"}` {
		t.Errorf("safekeeper_settings after correcting a refused endpoint = %s", got)
	}
}

func tolerations(items ...map[string]interface{}) []map[string]interface{} { return items }

func zoneSpread(changes map[string]interface{}) map[string]interface{} {
	return withAttrs(map[string]interface{}{
		"max_skew": 1, "topology_key": "topology.kubernetes.io/zone", "when_unsatisfiable": "ScheduleAnyway",
		"label_selector": map[string]interface{}{"match_labels": map[string]string{"amp.yugabyte.com/cluster-id": "c1"}},
	}, changes)
}

// A BYOC cluster and its branches take a write lease the same way.
func TestAmpByocWriteLease(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")
	mustApply(t, h, "ybm_amp_byoc_storage_pool", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "name": "payments"})
	clusterConfig := map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders", "main_branch.write_lease": lease(15000, 5)}
	cluster := mustApply(t, h, "ybm_amp_byoc_cluster", tftypes.Value{}, clusterConfig)
	if spec, _ := byocSpec(t, h, "acme", ampKindBranch, "payments/orders/main"); specJSON(spec, "write_token_settings") != `{"renew_seconds":5,"ttl_ms":15000}` {
		t.Errorf("main branch spec = %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_cluster", h.read("ybm_amp_byoc_cluster", cluster), clusterConfig)
	requirePlanNoop(t, h, "ybm_amp_byoc_cluster", h.importState("ybm_amp_byoc_cluster", "acme/payments/orders"), clusterConfig)

	child := map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders"}
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(child, map[string]interface{}{
		"endpoint_name": "primary", "role": "read_write", "credentials": creds("Password123#")}))
	branchConfig := withAttrs(child, map[string]interface{}{"branch_name": "dev", "write_lease": lease(20000, 10), "extensions": []string{"vector"}})
	branch := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, branchConfig)
	if spec, _ := byocSpec(t, h, "acme", ampKindBranch, "payments/orders/dev"); specJSON(spec, "write_token_settings") != `{"renew_seconds":10,"ttl_ms":20000}` ||
		fmt.Sprint(spec["extensions"]) != "[vector]" {
		t.Errorf("branch spec = %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", branch), branchConfig)
}

// Tolerations and topology spread constraints of a BYOC endpoint are declared with the Kubernetes
// field names, and checked at plan time as the console checks them.
func TestAmpEndpointScheduling(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")
	mustApply(t, h, "ybm_amp_byoc_storage_pool", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "name": "payments"})
	mustApply(t, h, "ybm_amp_byoc_cluster", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders"})
	base := map[string]interface{}{
		"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders",
		"endpoint_name": "primary", "role": "read_write", "credentials": creds("Password123#"),
	}
	config := withAttrs(base, map[string]interface{}{
		"tolerations": tolerations(
			map[string]interface{}{"key": "dedicated", "operator": "Equal", "value": "amp", "effect": "NoSchedule"},
			map[string]interface{}{"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "toleration_seconds": 300},
			map[string]interface{}{"operator": "Exists"},
		),
		"topology_spread_constraints": []map[string]interface{}{
			zoneSpread(nil),
			zoneSpread(map[string]interface{}{
				"topology_key": "kubernetes.io/hostname", "when_unsatisfiable": "DoNotSchedule", "min_domains": 2,
				"node_affinity_policy": "Honor", "node_taints_policy": "Ignore", "match_label_keys": []string{"pod-template-hash"},
				"label_selector": map[string]interface{}{"match_expressions": []map[string]interface{}{
					{"key": "role", "operator": "In", "values": []string{"read_write", "read_only"}},
					{"key": "canary", "operator": "DoesNotExist"},
				}},
			}),
		},
	})
	endpoint := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, config)
	spec, _ := byocSpec(t, h, "acme", ampKindEndpoint, "payments/orders/main/primary")
	if got := specJSON(spec, "tolerations"); got != `[{"effect":"NoSchedule","key":"dedicated","operator":"Equal","value":"amp"},`+
		`{"effect":"NoExecute","key":"node.kubernetes.io/unreachable","operator":"Exists","tolerationSeconds":300},{"operator":"Exists"}]` {
		t.Errorf("tolerations = %s", got)
	}
	if got := specJSON(spec, "topology_spread_constraints"); got != `[{"labelSelector":{"matchLabels":{"amp.yugabyte.com/cluster-id":"c1"}},`+
		`"maxSkew":1,"topologyKey":"topology.kubernetes.io/zone","whenUnsatisfiable":"ScheduleAnyway"},`+
		`{"labelSelector":{"matchExpressions":[{"key":"role","operator":"In","values":["read_write","read_only"]},{"key":"canary","operator":"DoesNotExist"}]},`+
		`"matchLabelKeys":["pod-template-hash"],"maxSkew":1,"minDomains":2,"nodeAffinityPolicy":"Honor","nodeTaintsPolicy":"Ignore",`+
		`"topologyKey":"kubernetes.io/hostname","whenUnsatisfiable":"DoNotSchedule"}]` {
		t.Errorf("topology_spread_constraints = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", endpoint), config)
	// An import reads them, so the same configuration plans no change.
	reader := withAttrs(config, map[string]interface{}{"endpoint_name": "reader", "role": nil, "credentials": nil})
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, reader)
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.importState("ybm_amp_endpoint", "acme/payments/orders/main/reader"), reader)

	// One set outside Terraform is read, and put back.
	spec["tolerations"] = []interface{}{map[string]interface{}{"key": "spot", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 0}}
	h.fake.mu.Lock()
	for i, r := range h.fake.byoc["acme"].desired {
		if r.Name == "payments/orders/main/primary" {
			h.fake.byoc["acme"].desired[i].Spec = mustMarshal(spec)
		}
	}
	h.fake.mu.Unlock()
	drifted := h.read("ybm_amp_endpoint", endpoint)
	if p := h.plan("ybm_amp_endpoint", drifted, config); hasErrors(p.diags) || p.planned.Equal(drifted) {
		t.Errorf("tolerations changed outside Terraform plan no change: %s", diagText(p.diags))
	}
	endpoint = mustApply(t, h, "ybm_amp_endpoint", drifted, config)
	if spec, _ := byocSpec(t, h, "acme", ampKindEndpoint, "payments/orders/main/primary"); !strings.Contains(specJSON(spec, "tolerations"), "dedicated") {
		t.Errorf("tolerations were not put back: %v", spec["tolerations"])
	}

	// [] clears a list, and so does removing it.
	cleared := withAttrs(base, map[string]interface{}{"tolerations": tolerations()})
	endpoint = mustApply(t, h, "ybm_amp_endpoint", endpoint, cleared)
	spec, _ = byocSpec(t, h, "acme", ampKindEndpoint, "payments/orders/main/primary")
	if specJSON(spec, "tolerations") != `[]` || specJSON(spec, "topology_spread_constraints") != `[]` {
		t.Errorf("scheduling was not cleared: %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", endpoint), cleared)

	// An endpoint that never set them declares none.
	replica := withAttrs(base, map[string]interface{}{"endpoint_name": "replica", "role": nil, "credentials": nil})
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, replica)
	if spec, _ := byocSpec(t, h, "acme", ampKindEndpoint, "payments/orders/main/replica"); spec["tolerations"] != nil || spec["topology_spread_constraints"] != nil {
		t.Errorf("an endpoint without scheduling declared some: %v", spec)
	}

	other := withAttrs(replica, map[string]interface{}{"endpoint_name": "x"})
	many := make([]map[string]interface{}, ampMaxTolerations+1)
	for i := range many {
		many[i] = map[string]interface{}{"key": fmt.Sprintf("k%d", i), "operator": "Exists"}
	}
	for want, attrs := range map[string]map[string]interface{}{
		"takes no value":                                   {"tolerations": tolerations(map[string]interface{}{"key": "a", "operator": "Exists", "value": "b"})},
		"must have operator Exists":                        {"tolerations": tolerations(map[string]interface{}{"value": "b"})},
		"only to a toleration with":                        {"tolerations": tolerations(map[string]interface{}{"key": "a", "effect": "NoSchedule", "toleration_seconds": 5})},
		"value must be one of":                             {"tolerations": tolerations(map[string]interface{}{"key": "a", "effect": "Never"})},
		"at most 32":                                       {"tolerations": many},
		"must select something":                            {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"label_selector": map[string]interface{}{}})}},
		"at least 1":                                       {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"max_skew": 0})}},
		"only to a constraint with":                        {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"min_domains": 2})}},
		"values is required":                               {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"label_selector": map[string]interface{}{"match_expressions": []map[string]interface{}{{"key": "a", "operator": "In"}}}})}},
		"values is not allowed":                            {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"label_selector": map[string]interface{}{"match_expressions": []map[string]interface{}{{"key": "a", "operator": "Exists", "values": []string{"b"}}}}})}},
		"Duplicate constraint":                             {"topology_spread_constraints": []map[string]interface{}{zoneSpread(nil), zoneSpread(map[string]interface{}{"max_skew": 2})}},
		"is already a key of label_selector":               {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"match_label_keys": []string{"amp.yugabyte.com/cluster-id"}})}},
		`"not a key!" is not a valid Kubernetes label key`: {"topology_spread_constraints": []map[string]interface{}{zoneSpread(map[string]interface{}{"topology_key": "not a key!"})}},
		`"Bad/Prefix/x" is not a valid`:                    {"tolerations": tolerations(map[string]interface{}{"key": "Bad/Prefix/x", "operator": "Exists"})},
		"Invalid label value":                              {"tolerations": tolerations(map[string]interface{}{"key": "a", "value": "not a value"})},
		"topology_key attribute":                           {"topology_spread_constraints": []map[string]interface{}{{"max_skew": 1, "when_unsatisfiable": "DoNotSchedule", "label_selector": map[string]interface{}{"match_labels": map[string]string{"a": "b"}}}}},
	} {
		requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(other, attrs), want)
	}

	// A shared cluster's endpoints run on nodes the service manages.
	shared := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "replica", "connectivity_mode": "nlb_external"}
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{},
		withAttrs(shared, map[string]interface{}{"tolerations": tolerations(map[string]interface{}{"operator": "Exists"})}), "Only for BYOC clusters")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{},
		withAttrs(shared, map[string]interface{}{"topology_spread_constraints": []map[string]interface{}{zoneSpread(nil)}}), "Only for BYOC clusters")
}

// An update sends scheduling only when it changes.
func TestAmpEndpointSchedulingIsSentOnlyWhenItChanges(t *testing.T) {
	toleration := AmpToleration{Operator: tfString("Exists")}
	prior := AmpEndpoint{Tolerations: []AmpToleration{toleration}}
	plan := AmpEndpoint{Tolerations: []AmpToleration{toleration}, Cpu: tfString("4")}
	c, err := newAmpEndpointConfig(ampRoleReadOnly, plan, &prior)
	if b, _ := json.Marshal(c.spec(false)); err != nil || strings.Contains(string(b), "tolerations") || strings.Contains(string(b), "topology") {
		t.Errorf("an unchanged update sent %s (%v)", b, err)
	}
	plan.Tolerations = nil
	c, _ = newAmpEndpointConfig(ampRoleReadOnly, plan, &prior)
	if b, _ := json.Marshal(c.spec(false)); !strings.Contains(string(b), `"tolerations":[]`) {
		t.Errorf("removing tolerations sent %s", b)
	}
}
