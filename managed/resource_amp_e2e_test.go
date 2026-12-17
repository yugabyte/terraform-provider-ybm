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
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// These tests drive the Aeon PG resources through the provider protocol, as Terraform does,
// against a stateful fake of the YBM /ycp routes.

func managedSpec(t *testing.T, h *tfHarness, region, kind, name string) map[string]interface{} {
	t.Helper()
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	r, ok := findAmpDesired(h.fake.managed[region], kind, name)
	if !ok {
		t.Fatalf("%s %s is not declared", kind, name)
	}
	var spec map[string]interface{}
	_ = json.Unmarshal(r.Spec, &spec)
	return spec
}

func setManagedSpec(h *tfHarness, region, kind, name string, spec map[string]interface{}) {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	for i, r := range h.fake.managed[region] {
		if r.Kind == kind && r.Name == name {
			h.fake.managed[region][i].Spec = mustMarshal(spec)
		}
	}
}

func managedDeclared(h *tfHarness, region, kind, name string) bool {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	_, ok := findAmpDesired(h.fake.managed[region], kind, name)
	return ok
}

func byocSpec(t *testing.T, h *tfHarness, env, kind, name string) (map[string]interface{}, bool) {
	t.Helper()
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	r, ok := findAmpDesired(h.fake.byoc[env].desired, kind, name)
	var spec map[string]interface{}
	_ = json.Unmarshal(r.Spec, &spec)
	return spec, ok
}

// sentBodies returns the bodies of the requests with the given method that mention name.
func sentBodies(h *tfHarness, method, name string) []string {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	var out []string
	for i, req := range h.fake.requests {
		if body := h.fake.bodies[i]; body != nil && strings.HasPrefix(req, method+" ") {
			b, _ := json.Marshal(body)
			if strings.Contains(string(b), name) {
				out = append(out, string(b))
			}
		}
	}
	return out
}

func mustApply(t *testing.T, h *tfHarness, name string, prior tftypes.Value, config map[string]interface{}) tftypes.Value {
	t.Helper()
	state, diags := h.apply(name, prior, config)
	if hasErrors(diags) {
		t.Fatalf("apply %s: %s", name, diagText(diags))
	}
	return state
}

func requirePlanNoop(t *testing.T, h *tfHarness, name string, state tftypes.Value, config map[string]interface{}) {
	t.Helper()
	p := h.plan(name, state, config)
	if hasErrors(p.diags) {
		t.Fatalf("plan %s: %s", name, diagText(p.diags))
	}
	if p.requiresReplace || !p.planned.Equal(state) {
		diffs, _ := state.Diff(p.planned)
		t.Errorf("plan %s is not empty: %v", name, diffs)
	}
}

func requirePlanError(t *testing.T, h *tfHarness, name string, state tftypes.Value, config map[string]interface{}, want string) {
	t.Helper()
	if state.Type() == nil {
		state = tftypes.NewValue(h.resourceType(name), nil)
	}
	if p := h.plan(name, state, config); !strings.Contains(diagText(p.diags), want) {
		t.Errorf("plan %s: want an error containing %q, got %q", name, want, diagText(p.diags))
	}
}

// plannedKnown reports whether the plan knows the attribute's value.
func plannedKnown(t *testing.T, p tfPlanResult, attr string) bool {
	var attrs map[string]tftypes.Value
	if err := p.planned.As(&attrs); err != nil {
		t.Fatal(err)
	}
	return attrs[attr].IsKnown()
}

func withAttrs(config map[string]interface{}, changes map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range config {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

func creds(password string) map[string]interface{} {
	return map[string]interface{}{"password": password}
}

func sorted(values []string) []string {
	sort.Strings(values)
	return values
}

func TestAeonPgClusterLifecycle(t *testing.T) {
	h := newTfHarness(t)
	pool := testAccountID
	config := map[string]interface{}{
		"cluster_name":            "orders",
		"region":                  "us-east-1",
		"main_branch.pg_settings": map[string]string{"work_mem": "32MB"},
		"main_branch.extensions":  []string{"vector"},
	}
	cluster := mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, config)
	for attr, want := range map[string]string{
		"state": "ready", "engine": "postgres", "environment_id": "managed-us-east-1", "cluster_id": fakeID(pool + "/orders"), "account_id": pool,
		"main_branch.id": fakeID(pool + "/orders/main"), "main_branch.state": "ready",
	} {
		if got := attrString(t, cluster, attr); got != want {
			t.Errorf("%s = %q, want %q", attr, got, want)
		}
	}
	// Unset values are left to the service and read back from what it applied. The main branch's
	// extensions go in the cluster's spec, which gives them to the branch from the start: a new
	// branch takes none of its own, and nothing is written after the create.
	if spec := managedSpec(t, h, "us-east-1", ampKindCluster, pool+"/orders"); fmt.Sprint(spec) != "map[extensions:[vector]]" {
		t.Errorf("cluster spec = %v", spec)
	}
	if spec := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main"); fmt.Sprint(spec) != "map[pg_settings:map[work_mem:32MB]]" {
		t.Errorf("main branch spec = %v", spec)
	}
	if posts, puts := sentBodies(h, "POST", "orders/main"), sentBodies(h, "PUT", "orders/main"); len(posts) != 1 || len(puts) != 0 {
		t.Errorf("the cluster was not created in one write: %d creates, %d updates %v", len(posts), len(puts), puts)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", cluster, config)
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), config)

	// The read-write endpoint on main is an ordinary endpoint resource.
	primaryConfig := map[string]interface{}{
		"cluster_name": "orders", "cluster_id": attrString(t, cluster, "cluster_id"), "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write",
		"credentials": creds("S3cretPassw0rd"), "pg_settings": map[string]string{"work_mem": "64MB"},
	}
	primary := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, primaryConfig)
	for attr, want := range map[string]string{
		"host": "primary.amp.example.com", "port": "5432", "state": "ready", "username": "cloud_admin", "database": "postgres",
		"cpu": "2", "memory": "16384Mi", "connectivity_mode": "nlb_external", "branch_name": "main",
	} {
		if got := attrString(t, primary, attr); got != want {
			t.Errorf("%s = %q, want %q", attr, got, want)
		}
	}
	spec := managedSpec(t, h, "us-east-1", ampKindEndpoint, pool+"/orders/main/primary")
	if fmt.Sprint(spec) != "map[connectivity:map[mode:nlb_external] password:S3cretPassw0rd pg_settings:map[work_mem:64MB] role:read_write]" {
		t.Errorf("endpoint spec = %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", primary), primaryConfig)

	// A settings change keeps memory and the connection details known in the plan.
	primaryConfig["pg_settings"] = map[string]string{"work_mem": "128MB", "max_connections": "200"}
	p := h.plan("ybm_amp_endpoint", primary, primaryConfig)
	for _, attr := range []string{"memory", "host", "port", "tls_ca_certificate"} {
		if !plannedKnown(t, p, attr) {
			t.Errorf("%s is unknown in a plan that does not change it", attr)
		}
	}
	primary = mustApply(t, h, "ybm_amp_endpoint", primary, primaryConfig)

	// Resize in place; memory follows cpu when it is not set.
	primaryConfig["cpu"] = "4"
	if p := h.plan("ybm_amp_endpoint", primary, primaryConfig); p.requiresReplace || plannedKnown(t, p, "memory") {
		t.Fatalf("a resize replaces the endpoint or keeps its memory: %v", p.planned)
	}
	primary = mustApply(t, h, "ybm_amp_endpoint", primary, primaryConfig)
	if attrString(t, primary, "memory") != "32768Mi" {
		t.Errorf("memory = %s", attrString(t, primary, "memory"))
	}
	spec = managedSpec(t, h, "us-east-1", ampKindEndpoint, pool+"/orders/main/primary")
	if fmt.Sprint(spec["resources"]) != "map[cpu:4 memory:32768Mi]" || spec["password"] != "S3cretPassw0rd" || spec["role"] != "read_write" {
		t.Errorf("endpoint spec = %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", primary, primaryConfig)

	// The password is never read back, so a server that stops returning it, or returns a
	// verifier instead, changes nothing.
	spec["password"] = "SCRAM-SHA-256$4096:c2FsdA==$a2V5:a2V5"
	setManagedSpec(h, "us-east-1", ampKindEndpoint, pool+"/orders/main/primary", spec)
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", primary), primaryConfig)
	requirePlanError(t, h, "ybm_amp_endpoint", primary, withAttrs(primaryConfig, map[string]interface{}{"credentials": creds("AnotherPassw0rd")}),
		"Password cannot be changed")
	requirePlanError(t, h, "ybm_amp_endpoint", primary, withAttrs(primaryConfig, map[string]interface{}{"credentials": nil}),
		"Password cannot be changed")

	// Settings: an emptied map clears them and reads back empty; removing the attribute after
	// managing it clears them too; never setting it leaves them alone.
	config["main_branch.pg_settings"] = map[string]string{}
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, config)
	if spec := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main"); fmt.Sprint(spec["pg_settings"]) != "map[]" {
		t.Errorf("branch pg_settings were not cleared: %v", spec["pg_settings"])
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), config)
	delete(primaryConfig, "pg_settings")
	primary = mustApply(t, h, "ybm_amp_endpoint", primary, primaryConfig)
	if spec := managedSpec(t, h, "us-east-1", ampKindEndpoint, pool+"/orders/main/primary"); fmt.Sprint(spec["pg_settings"]) != "map[]" {
		t.Errorf("endpoint pg_settings were not cleared: %v", spec["pg_settings"])
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", primary), primaryConfig)

	// Extensions are a set, and can be added but not removed. Adding one never replaces the cluster.
	clusterID := attrString(t, cluster, "cluster_id")
	config["main_branch.extensions"] = []string{"postgis", "vector"}
	if p := h.plan("ybm_amp_cluster", cluster, config); hasErrors(p.diags) || p.requiresReplace {
		t.Errorf("adding an extension: replace = %v, %s", p.requiresReplace, diagText(p.diags))
	}
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, config)
	if got := attrString(t, cluster, "cluster_id"); got != clusterID {
		t.Errorf("adding an extension changed the cluster: cluster_id %s became %s", clusterID, got)
	}
	// It is declared on the main branch, with those it has. The cluster's spec is not touched.
	if got := fmt.Sprint(managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main")["extensions"]); got != "[postgis vector]" && got != "[vector postgis]" {
		t.Errorf("main branch extensions = %s", got)
	}
	if spec := managedSpec(t, h, "us-east-1", ampKindCluster, pool+"/orders"); fmt.Sprint(spec) != "map[extensions:[vector]]" {
		t.Errorf("the cluster's spec was rewritten: %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{"main_branch.extensions": []string{"vector", "postgis"}}))
	requirePlanError(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{"main_branch.extensions": []string{"vector"}}),
		"Extension postgis cannot be removed")
	// What cannot be changed in place is refused. It would replace the cluster with a new, empty one.
	for attr, v := range map[string]interface{}{
		"pg_version": 17, "engine": "oracle", "cluster_name": "orders2", "region": "us-west-2",
	} {
		requirePlanError(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{attr: v}),
			attr+" of an existing cluster cannot be changed")
	}
	// Setting what the cluster already has is no change.
	requirePlanNoop(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{"pg_version": 18, "engine": "postgres"}))
	// The error names the two values, and how to make the change.
	requirePlanError(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{"pg_version": 17}),
		"pg_version of an existing cluster cannot be changed, from 18 to 17")
	requirePlanError(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{"pg_version": 17}), "terraform destroy -target")

	// Replacing the cluster gives it an unknown cluster_id, which replaces its endpoints too.
	if p := h.plan("ybm_amp_endpoint", primary, withAttrs(primaryConfig, map[string]interface{}{"cluster_id": unknown{}})); !p.requiresReplace {
		t.Error("an endpoint is not replaced with its cluster")
	}

	// A cluster with endpoints refuses deletion unless forced; without them it deletes.
	if diags := h.destroy("ybm_amp_cluster", cluster); !strings.Contains(diagText(diags), "endpoint "+pool+"/orders/main/primary") {
		t.Errorf("a cluster with an endpoint was deleted: %s", diagText(diags))
	}
	if diags := h.destroy("ybm_amp_endpoint", primary); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	if diags := h.destroy("ybm_amp_cluster", cluster); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	if managedDeclared(h, "us-east-1", ampKindCluster, pool+"/orders") || managedDeclared(h, "us-east-1", ampKindBranch, pool+"/orders/main") {
		t.Error("the cluster was not deleted")
	}
}

func TestAeonPgInvalidConfigurationFailsAtPlanTime(t *testing.T) {
	h := newTfHarness(t)
	endpoint := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("S3cretPassw0rd")}

	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(endpoint, map[string]interface{}{"suspend_timeout_seconds": 300}), "cannot suspend")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(endpoint, map[string]interface{}{
		"credentials": map[string]interface{}{"password_wo": "S3cretPassw0rd", "password_wo_version": 1},
	}), "Write-only passwords")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(endpoint, map[string]interface{}{
		"credentials": map[string]interface{}{"username": "app", "password": "S3cretPassw0rd"},
	}), "Only the cloud_admin user")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(endpoint, map[string]interface{}{"role": nil}), "does not take a password")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(endpoint, map[string]interface{}{"cpu": "two"}), "CPU quantity")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(endpoint, map[string]interface{}{"memory": "16 GB"}), "memory quantity")
	requirePlanError(t, h, "ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "dev", "ttl": "24h"}, "cannot expire")
	requirePlanError(t, h, "ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "main"}, "main")
	requirePlanError(t, h, "ybm_amp_branch", tftypes.Value{}, map[string]interface{}{
		"environment_id": "acme", "cluster_name": "orders", "branch_name": "dev",
	}, "need its storage_pool")
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"storage_pool": "payments", "cluster_name": "orders", "endpoint_name": "replica",
	}, "only with environment_id")

	// Naming the default user explicitly is fine, and a read_write endpoint may have no password,
	// as a branch's does.
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	config := withAttrs(endpoint, map[string]interface{}{
		"credentials": map[string]interface{}{"username": "cloud_admin", "password": "S3cretPassw0rd"},
	})
	state := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, config)
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", state), config)
	if p := h.plan("ybm_amp_endpoint", tftypes.NewValue(h.resourceType("ybm_amp_endpoint"), nil),
		withAttrs(endpoint, map[string]interface{}{"endpoint_name": "other", "credentials": nil})); hasErrors(p.diags) {
		t.Errorf("a read_write endpoint without a password was refused: %s", diagText(p.diags))
	}
}

func TestAeonPgBranchesAndEndpoints(t *testing.T) {
	h := newTfHarness(t)
	pool := testAccountID
	cluster := mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	clusterID := attrString(t, cluster, "cluster_id")

	// A branch is forked from its parent's read_write endpoint, which on main also sets the
	// cluster's password.
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
	})
	// A cluster_id that is not the cluster's fails.
	if _, diags := h.apply("ybm_amp_branch", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "cluster_id": "another-cluster", "branch_name": "dev",
	}); !strings.Contains(diagText(diags), "is not the ID of cluster orders") {
		t.Errorf("a branch was created with another cluster's ID: %s", diagText(diags))
	}

	branchConfig := map[string]interface{}{
		"cluster_name": "orders",
		"cluster_id":   clusterID,
		"branch_name":  "dev",
		"pg_settings":  map[string]string{"work_mem": "64MB"},
		"extensions":   []string{"vector"},
	}
	branch := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, branchConfig)
	if attrString(t, branch, "branch_id") != fakeID(pool+"/orders/dev") || attrString(t, branch, "parent_branch") != "main" {
		t.Errorf("branch = %v", branch)
	}
	spec := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/dev")
	if fmt.Sprint(spec["extensions"]) != "[vector]" || fmt.Sprint(spec["pg_settings"]) != "map[work_mem:64MB]" {
		t.Errorf("branch spec = %v", spec)
	}
	// AMP refuses extensions on a new branch, so they must have been sent as a separate update.
	if posts, puts := sentBodies(h, "POST", "orders/dev"), sentBodies(h, "PUT", "orders/dev"); len(posts) != 1 || len(puts) != 1 ||
		strings.Contains(posts[0], "vector") {
		t.Errorf("creates = %v, updates = %v", posts, puts)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", branch, branchConfig)

	// A branch is not replaced by an edit: the new branch would have none of its endpoints or forks.
	// It still follows a cluster that is replaced, whose new ID is not known in the plan.
	for attr, v := range map[string]interface{}{
		"fork_point_lsn": "0/16B3748", "parent_branch": "staging", "branch_name": "dev2", "cluster_name": "orders2", "cluster_id": "another-cluster",
	} {
		requirePlanError(t, h, "ybm_amp_branch", branch, withAttrs(branchConfig, map[string]interface{}{attr: v}),
			attr+" of an existing branch cannot be changed")
	}
	// The new cluster has no endpoint yet, so the branch gives the one its configuration creates.
	if p := h.plan("ybm_amp_branch", branch, withAttrs(branchConfig, map[string]interface{}{"cluster_id": unknown{}, "parent_endpoint_id": unknown{}})); hasErrors(p.diags) || !p.requiresReplace {
		t.Errorf("a branch of a cluster that is replaced: replace = %v, %s", p.requiresReplace, diagText(p.diags))
	}

	branchConfig["pg_settings"] = map[string]string{}
	branchConfig["extensions"] = []string{"vector", "postgis"}
	branch = mustApply(t, h, "ybm_amp_branch", branch, branchConfig)
	if got := sorted(attrStrings(t, branch, "extensions")); fmt.Sprint(got) != "[postgis vector]" {
		t.Errorf("extensions = %v", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", branch), branchConfig)
	requirePlanError(t, h, "ybm_amp_branch", branch, withAttrs(branchConfig, map[string]interface{}{"extensions": []string{"postgis"}}),
		"Extension vector cannot be removed")

	// A fork resolves its parent's ID and reads it back from the spec. It never set pg_settings,
	// so adding an extension must not send any, which would wipe those it inherited.
	// dev has no read_write endpoint, so the fork point is given.
	childConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "feature", "parent_branch": "dev", "fork_point_lsn": "0/16B3748"}
	// Removing a fork point is a change of it too: the branch would be forked at the parent's latest.
	pinned := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, withAttrs(childConfig, map[string]interface{}{"branch_name": "pinned"}))
	requirePlanError(t, h, "ybm_amp_branch", pinned, withAttrs(childConfig, map[string]interface{}{"branch_name": "pinned", "fork_point_lsn": nil}),
		"fork_point_lsn of an existing branch cannot be changed, from \"0/16B3748\" to unset")
	if diags := h.destroy("ybm_amp_branch", pinned); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	child := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, childConfig)
	if spec := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/feature"); spec["parent_branch_id"] != fakeID(pool+"/orders/dev") {
		t.Errorf("child spec = %v", spec)
	}
	if attrString(t, child, "cluster_id") != clusterID {
		t.Errorf("an unset cluster_id read back as %q", attrString(t, child, "cluster_id"))
	}
	childConfig["extensions"] = []string{"vector"}
	child = mustApply(t, h, "ybm_amp_branch", child, childConfig)
	for _, body := range sentBodies(h, "PUT", "orders/feature") {
		if strings.Contains(body, "pg_settings") {
			t.Errorf("an update of a fork sent pg_settings: %s", body)
		}
	}
	imported := h.read("ybm_amp_branch", tfObject(t, h.resourceType("ybm_amp_branch"), map[string]interface{}{"cluster_name": "orders", "branch_name": "feature"}))
	if attrString(t, imported, "parent_branch") != "dev" {
		t.Errorf("imported parent_branch = %s", attrString(t, imported, "parent_branch"))
	}

	// A read-only replica of main, and the read-write endpoint of dev, which inherits the cluster's
	// password and so takes none.
	replicaConfig := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "replica", "cpu": "1", "connectivity_mode": "nlb_external",
		"allowed_cidrs": []string{}}
	replica := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, replicaConfig)
	if attrString(t, replica, "role") != "read_only" || attrString(t, replica, "branch_name") != "main" ||
		attrString(t, replica, "host") != "replica.amp.example.com" || attrString(t, replica, "memory") != "8192Mi" {
		t.Errorf("replica = %v", replica)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", replica, replicaConfig)
	requirePlanError(t, h, "ybm_amp_endpoint", replica, withAttrs(replicaConfig, map[string]interface{}{"credentials": creds("S3cretPassw0rd")}),
		"does not take a password")
	replicaConfig["cpu"] = "2"
	replicaConfig["memory"] = "32Gi"
	replicaConfig["allowed_cidrs"] = []string{"10.0.0.0/16", "10.1.0.0/16"}
	replica = mustApply(t, h, "ybm_amp_endpoint", replica, replicaConfig)
	spec = managedSpec(t, h, "us-east-1", ampKindEndpoint, pool+"/orders/main/replica")
	if fmt.Sprint(spec["resources"]) != "map[cpu:2 memory:32Gi]" || fmt.Sprint(spec["connectivity"]) != "map[allowed_cidrs:[10.0.0.0/16 10.1.0.0/16] mode:nlb_external]" {
		t.Errorf("replica spec = %v", spec)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", replica, withAttrs(replicaConfig, map[string]interface{}{"allowed_cidrs": []string{"10.1.0.0/16", "10.0.0.0/16"}}))
	// A bare address is refused at plan time, for a new endpoint and for a change to one: AMP
	// would refuse it only after the endpoint is declared.
	bareAddress := map[string]interface{}{"allowed_cidrs": []string{"10.0.0.0/16", "49.36.48.170"}}
	requirePlanError(t, h, "ybm_amp_endpoint", replica, withAttrs(replicaConfig, bareAddress), `"49.36.48.170" is not a valid CIDR block`)
	if _, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, withAttrs(replicaConfig, withAttrs(bareAddress, map[string]interface{}{"endpoint_name": "replica2"}))); !strings.Contains(diagText(diags), "such as 49.36.48.170/32") {
		t.Errorf("a new endpoint with a bare address: %s", diagText(diags))
	}
	if managedDeclared(h, "us-east-1", ampKindEndpoint, pool+"/orders/main/replica2") {
		t.Error("an endpoint with an invalid CIDR block was declared")
	}

	// An endpoint of a shared cluster runs in the service's own network, so it must ask for a public
	// mode: one left to the service would be cluster_ip.
	sharedReplica := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "private"}
	requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, sharedReplica, "Missing connectivity_mode")
	for _, mode := range []string{"cluster_ip", "nlb_internal", "ingress_internal"} {
		requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(sharedReplica, map[string]interface{}{"connectivity_mode": mode}),
			"connectivity_mode "+mode+" is not available on a shared cluster")
		// Changing an existing endpoint to it is refused too, before the replacement it would force.
		requirePlanError(t, h, "ybm_amp_endpoint", replica, withAttrs(replicaConfig, map[string]interface{}{"connectivity_mode": mode}),
			"connectivity_mode "+mode+" is not available on a shared cluster")
	}
	if p := h.plan("ybm_amp_endpoint", tftypes.NewValue(h.resourceType("ybm_amp_endpoint"), nil),
		withAttrs(sharedReplica, map[string]interface{}{"connectivity_mode": "ingress_external"})); hasErrors(p.diags) {
		t.Errorf("an ingress_external endpoint of a shared cluster was refused: %s", diagText(p.diags))
	}
	// An endpoint the service made cluster_ip before this check is left as it is.
	spec = managedSpec(t, h, "us-east-1", ampKindEndpoint, pool+"/orders/main/replica")
	delete(spec, "connectivity")
	setManagedSpec(h, "us-east-1", ampKindEndpoint, pool+"/orders/main/replica", spec)
	legacy := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "replica", "cpu": "2", "memory": "32Gi"}
	if state := h.read("ybm_amp_endpoint", replica); attrString(t, state, "connectivity_mode") != "cluster_ip" {
		t.Errorf("connectivity_mode read = %s", attrString(t, state, "connectivity_mode"))
	} else if p := h.plan("ybm_amp_endpoint", state, legacy); hasErrors(p.diags) {
		t.Errorf("an existing cluster_ip endpoint of a shared cluster was refused: %s", diagText(p.diags))
	}
	spec["connectivity"] = map[string]interface{}{"mode": "nlb_external", "allowed_cidrs": []string{"10.0.0.0/16", "10.1.0.0/16"}}
	setManagedSpec(h, "us-east-1", ampKindEndpoint, pool+"/orders/main/replica", spec)

	// An endpoint reachable only inside its Kubernetes cluster, as one of a BYOC cluster may be,
	// takes no allowed CIDRs. AMP refuses them only after the endpoint is declared, so it is refused
	// at plan time: for a new endpoint that asks for cluster_ip, and for an existing one that has
	// it, whether it asked for it or not.
	h.fake.addByocEnv("acme", "READY")
	mustApply(t, h, "ybm_amp_byoc_storage_pool", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "name": "payments"})
	mustApply(t, h, "ybm_amp_byoc_cluster", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders"})
	byocEndpoint := map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders", "endpoint_name": "internal"}
	internalConfig := withAttrs(byocEndpoint, map[string]interface{}{"connectivity_mode": "cluster_ip"})
	withCidrs := map[string]interface{}{"allowed_cidrs": []string{"10.0.0.0/16"}}
	if _, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, withAttrs(internalConfig, withCidrs)); !strings.Contains(diagText(diags), "allowed_cidrs does not apply to connectivity_mode cluster_ip") {
		t.Errorf("a cluster_ip endpoint with allowed CIDRs: %s", diagText(diags))
	}
	if _, declared := byocSpec(t, h, "acme", ampKindEndpoint, "payments/orders/main/internal"); declared {
		t.Error("a cluster_ip endpoint with allowed CIDRs was declared")
	}
	// A new endpoint that leaves the mode to the service is not checked at plan time, since the mode
	// is not known there. AMP's own refusal fails the apply.
	if _, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, withAttrs(withCidrs, withAttrs(byocEndpoint, map[string]interface{}{"endpoint_name": "defaulted"}))); !strings.Contains(diagText(diags), "connectivity.allowed_cidrs does not apply to cluster_ip") {
		t.Errorf("an endpoint with allowed CIDRs and the default mode: %s", diagText(diags))
	}
	for _, config := range []map[string]interface{}{internalConfig, byocEndpoint} {
		internal := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, config)
		if attrString(t, internal, "connectivity_mode") != "cluster_ip" {
			t.Fatalf("connectivity_mode = %s", attrString(t, internal, "connectivity_mode"))
		}
		requirePlanError(t, h, "ybm_amp_endpoint", internal, withAttrs(config, withCidrs), "allowed_cidrs does not apply to connectivity_mode cluster_ip")
		// An empty list asks for none, and is fine.
		if p := h.plan("ybm_amp_endpoint", internal, withAttrs(config, map[string]interface{}{"allowed_cidrs": []string{}})); hasErrors(p.diags) {
			t.Errorf("a cluster_ip endpoint with an empty allowed_cidrs: %s", diagText(p.diags))
		}
		if diags := h.destroy("ybm_amp_endpoint", internal); hasErrors(diags) {
			t.Fatal(diagText(diags))
		}
	}

	rwConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev", "endpoint_name": "rw", "connectivity_mode": "nlb_external", "role": "read_write"}
	rw := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, rwConfig)
	if attrString(t, rw, "host") != "rw.amp.example.com" {
		t.Errorf("rw = %v", rw)
	}
	if spec := managedSpec(t, h, "us-east-1", ampKindEndpoint, pool+"/orders/dev/rw"); spec["password"] != nil {
		t.Errorf("rw spec = %v", spec)
	}

	// A branch with endpoints or forks, and a cluster with branches, refuse deletion unless forced.
	if diags := h.destroy("ybm_amp_branch", branch); !strings.Contains(diagText(diags), "endpoint "+pool+"/orders/dev/rw") ||
		!strings.Contains(diagText(diags), "branch "+pool+"/orders/feature") {
		t.Errorf("a branch with endpoints and forks was deleted: %s", diagText(diags))
	}
	if diags := h.destroy("ybm_amp_cluster", cluster); !strings.Contains(diagText(diags), "force_destroy") {
		t.Errorf("a cluster with branches was deleted: %s", diagText(diags))
	}
	if !managedDeclared(h, "us-east-1", ampKindBranch, pool+"/orders/dev") {
		t.Fatal("a refused deletion deleted the branch")
	}

	// Forced, deleting a branch takes its endpoints and forks with it.
	branchConfig["force_destroy"] = true
	branch = mustApply(t, h, "ybm_amp_branch", branch, branchConfig)
	if diags := h.destroy("ybm_amp_branch", branch); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	for _, name := range []string{pool + "/orders/dev/rw", pool + "/orders/feature"} {
		if managedDeclared(h, "us-east-1", ampKindEndpoint, name) || managedDeclared(h, "us-east-1", ampKindBranch, name) {
			t.Errorf("%s survived its branch's deletion", name)
		}
	}
	for _, r := range []struct {
		name  string
		state tftypes.Value
	}{{"ybm_amp_endpoint", rw}, {"ybm_amp_branch", child}} {
		if diags := h.destroy(r.name, r.state); hasErrors(diags) {
			t.Fatalf("destroying a %s already gone: %s", r.name, diagText(diags))
		}
	}

	// Forced, deleting a cluster takes what is left with it.
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1", "force_destroy": true})
	if diags := h.destroy("ybm_amp_cluster", cluster); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	if managedDeclared(h, "us-east-1", ampKindEndpoint, pool+"/orders/main/replica") {
		t.Error("the replica survived its cluster's deletion")
	}
	if diags := h.destroy("ybm_amp_endpoint", replica); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
}

func TestByocEnvironment(t *testing.T) {
	h := newTfHarness(t)
	config := map[string]interface{}{"name": "Acme Prod", "placement": "onprem"}
	env := mustApply(t, h, "ybm_amp_byoc_environment", tftypes.Value{}, config)
	if attrString(t, env, "environment_id") != "acme-prod" || attrString(t, env, "agent_api_key") != "key-acme-prod" {
		t.Errorf("environment = %v", env)
	}
	if attrString(t, env, "environment_uuid") != "uuid-acme-prod" {
		t.Errorf("environment_uuid = %q", attrString(t, env, "environment_uuid"))
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_environment", env, config)

	// A registered environment keeps its placement: another one is refused, not recorded. Leaving it
	// out keeps the registered one, and a new environment is registered with a new one.
	p := h.plan("ybm_amp_byoc_environment", env, withAttrs(config, map[string]interface{}{"placement": "cloud"}))
	if !strings.Contains(diagText(p.diags), "Placement cannot be changed") || p.requiresReplace {
		t.Errorf("another placement: replace = %v, %s", p.requiresReplace, diagText(p.diags))
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_environment", env, map[string]interface{}{"name": "Acme Prod"})
	if p := h.plan("ybm_amp_byoc_environment", env, map[string]interface{}{"name": "acme-staging", "placement": "cloud"}); len(p.diags) != 0 || !p.requiresReplace {
		t.Errorf("a new environment with another placement: replace = %v, %s", p.requiresReplace, diagText(p.diags))
	}

	// YCP keeps only the ID derived from the name: a name that derives the same ID, such as another
	// case, is recorded in place with a warning, and one that derives another ID is a new environment.
	for name, replace := range map[string]bool{"acme-prod": false, "ACME PROD": false, "acme-staging": true} {
		p := h.plan("ybm_amp_byoc_environment", env, withAttrs(config, map[string]interface{}{"name": name}))
		if replace {
			if len(p.diags) != 0 || !p.requiresReplace {
				t.Errorf("renaming to %q: replace = %v, %s", name, p.requiresReplace, diagText(p.diags))
			}
		} else if hasErrors(p.diags) || !strings.Contains(diagText(p.diags), "Only the recorded name changes") || p.requiresReplace {
			t.Errorf("renaming to %q: replace = %v, %s", name, p.requiresReplace, diagText(p.diags))
		}
	}
	// The apply records the name and nothing else: the same environment, and no plan after it.
	lower := mustApply(t, h, "ybm_amp_byoc_environment", tftypes.Value{}, map[string]interface{}{"name": "acme-dev"})
	upper := mustApply(t, h, "ybm_amp_byoc_environment", lower, map[string]interface{}{"name": "acme-DEV"})
	if attrString(t, upper, "name") != "acme-DEV" || attrString(t, upper, "environment_id") != "acme-dev" ||
		attrString(t, upper, "environment_uuid") != attrString(t, lower, "environment_uuid") ||
		attrString(t, upper, "agent_api_key") != attrString(t, lower, "agent_api_key") {
		t.Errorf("renaming acme-dev to acme-DEV: %v", upper)
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_environment", upper, map[string]interface{}{"name": "acme-DEV"})

	// The state has the placement the environment reports, which is the agent's once it enrolls, so
	// a configuration that says otherwise is refused until it says the same.
	h.fake.mu.Lock()
	h.fake.byoc["acme-prod"].state, h.fake.byoc["acme-prod"].region, h.fake.byoc["acme-prod"].placement = "READY", "us-east1", "cloud"
	h.fake.mu.Unlock()
	env = h.read("ybm_amp_byoc_environment", env)
	if attrString(t, env, "region") != "us-east1" || attrString(t, env, "placement") != "cloud" {
		t.Errorf("environment = %v", env)
	}
	if p := h.plan("ybm_amp_byoc_environment", env, config); !strings.Contains(diagText(p.diags), "Placement cannot be changed") {
		t.Errorf("the registered placement after the agent's: %s", diagText(p.diags))
	}
	enrolled := map[string]interface{}{"name": "Acme Prod", "placement": "cloud"}
	requirePlanNoop(t, h, "ybm_amp_byoc_environment", env, enrolled)

	// An import knows only the ID, so it records that as the name, and the next apply records the
	// configured one.
	imported := h.importState("ybm_amp_byoc_environment", "acme-prod")
	if attrString(t, imported, "name") != "acme-prod" || attrString(t, imported, "environment_uuid") != "uuid-acme-prod" ||
		attrString(t, imported, "placement") != "cloud" {
		t.Errorf("imported environment = %v", imported)
	}
	state := mustApply(t, h, "ybm_amp_byoc_environment", imported, enrolled)
	if attrString(t, state, "name") != "Acme Prod" || attrString(t, state, "environment_id") != "acme-prod" || attrString(t, state, "placement") != "cloud" {
		t.Errorf("imported environment = %v", state)
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_environment", state, enrolled)

	if diags := h.destroy("ybm_amp_byoc_environment", env); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
}

// TestRefuseByocEnvironmentEdits covers what Update checks again: values unknown at plan time.
func TestRefuseByocEnvironmentEdits(t *testing.T) {
	registered := ByocEnvironment{EnvironmentID: types.StringValue("acme-prod"), Name: types.StringValue("acme-prod"), Placement: types.StringValue("cloud")}
	cases := []struct {
		about           string
		name, placement types.String
		refused         []string
	}{
		{"the same", types.StringValue("acme-prod"), types.StringValue("cloud"), nil},
		{"placement left out", types.StringValue("acme-prod"), types.StringNull(), nil},
		{"placement unknown", types.StringValue("acme-prod"), types.StringUnknown(), nil},
		{"another placement", types.StringValue("acme-prod"), types.StringValue("onprem"), []string{"Placement cannot be changed"}},
		{"another case", types.StringValue("Acme-Prod"), types.StringValue("cloud"), nil},
		{"another case and placement", types.StringValue("ACME-PROD"), types.StringValue("onprem"), []string{"Placement cannot be changed"}},
	}
	for _, c := range cases {
		var diags diag.Diagnostics
		plan := registered
		plan.Name, plan.Placement = c.name, c.placement
		refuseByocEnvironmentEdits(&diags, registered, plan)
		var got []string
		for _, d := range diags.Errors() {
			got = append(got, d.Summary())
		}
		if strings.Join(got, ", ") != strings.Join(c.refused, ", ") {
			t.Errorf("%s: refused %v, want %v", c.about, got, c.refused)
		}
	}
	// A state without a placement, as before the environment reports one, refuses none.
	var diags diag.Diagnostics
	unregistered := registered
	unregistered.Placement = types.StringNull()
	plan := registered
	plan.Placement = types.StringValue("onprem")
	if refuseByocEnvironmentEdits(&diags, unregistered, plan); diags.HasError() {
		t.Errorf("no placement in state: %v", diags)
	}
}

func TestByocStoragePoolsAndClusters(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")

	poolConfig := map[string]interface{}{"environment_id": "acme", "name": "payments"}
	pool := mustApply(t, h, "ybm_amp_byoc_storage_pool", tftypes.Value{}, poolConfig)
	if spec, ok := byocSpec(t, h, "acme", ampKindStoragePool, "payments"); !ok || spec["owner_user_id"] != testAccountID {
		t.Errorf("pool spec = %v", spec)
	}
	if attrString(t, pool, "owner_user_id") != testAccountID || attrString(t, pool, "state") != "ready" {
		t.Errorf("pool = %v", pool)
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_storage_pool", pool, poolConfig)
	// The owner is always the account, so it is not configurable.
	requirePlanError(t, h, "ybm_amp_byoc_storage_pool", tftypes.NewValue(h.resourceType("ybm_amp_byoc_storage_pool"), nil),
		withAttrs(poolConfig, map[string]interface{}{"owner_user_id": "11111111-2222-3333-4444-555555555555"}), "Read-Only")

	// A cluster in a pool that does not exist fails, and points at ybm_amp_byoc_storage_pool.
	if _, diags := h.apply("ybm_amp_byoc_cluster", tftypes.Value{}, map[string]interface{}{
		"environment_id": "acme", "storage_pool": "missing", "cluster_name": "orders",
	}); !strings.Contains(diagText(diags), "ybm_amp_byoc_storage_pool") {
		t.Errorf("a cluster was created in a missing pool: %s", diagText(diags))
	}

	// Parallel creates in one environment must not drop each other's clusters.
	names := []string{"a", "b", "c", "d", "e", "f"}
	states := make([]tftypes.Value, len(names))
	t.Run("parallel", func(t *testing.T) {
		for i, name := range names {
			i, name := i, name
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				states[i] = mustApply(t, h.with(t), "ybm_amp_byoc_cluster", tftypes.Value{}, map[string]interface{}{
					"environment_id": "acme", "storage_pool": "payments", "cluster_name": name,
					"main_branch.pg_settings": map[string]string{"work_mem": "64MB"},
				})
			})
		}
	})
	for _, name := range names {
		if _, ok := byocSpec(t, h, "acme", ampKindCluster, "payments/"+name); !ok {
			t.Errorf("cluster %s was lost", name)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	clusterConfig := map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "a",
		"main_branch.pg_settings": map[string]string{"work_mem": "64MB"}}
	if attrString(t, states[0], "state") != "ready" || attrString(t, states[0], "storage_pool") != "payments" {
		t.Errorf("cluster = %v", states[0])
	}
	if attrString(t, states[0], "main_branch.id") != fakeID("payments/a/main") || attrString(t, states[0], "main_branch.state") != "ready" {
		t.Errorf("main branch of cluster = %v", states[0])
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_cluster", h.read("ybm_amp_byoc_cluster", states[0]), clusterConfig)
	// Where a BYOC cluster is cannot be edited either. An environment that is replaced
	// has an ID that is not known in the plan, and the cluster follows it.
	for attr, v := range map[string]interface{}{"environment_id": "other", "storage_pool": "billing", "cluster_name": "b2"} {
		requirePlanError(t, h, "ybm_amp_byoc_cluster", states[0], withAttrs(clusterConfig, map[string]interface{}{attr: v}),
			attr+" of an existing cluster cannot be changed")
	}
	if p := h.plan("ybm_amp_byoc_cluster", states[0], withAttrs(clusterConfig, map[string]interface{}{"environment_id": unknown{}})); hasErrors(p.diags) || !p.requiresReplace {
		t.Errorf("a cluster of an environment that is replaced: replace = %v, %s", p.requiresReplace, diagText(p.diags))
	}

	child := map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "a"}
	primary := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(child, map[string]interface{}{
		"endpoint_name": "primary", "role": "read_write", "credentials": creds("S3cretPassw0rd"), "cpu": "4", "memory": "64Gi",
	}))
	branch := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, withAttrs(child, map[string]interface{}{"branch_name": "dev", "extensions": []string{"vector"}}))
	for attr, v := range map[string]interface{}{"environment_id": "other", "storage_pool": "billing"} {
		requirePlanError(t, h, "ybm_amp_branch", branch, withAttrs(child, map[string]interface{}{"branch_name": "dev", "extensions": []string{"vector"}, attr: v}),
			attr+" of an existing branch cannot be changed")
	}
	if spec, _ := byocSpec(t, h, "acme", ampKindBranch, "payments/a/dev"); fmt.Sprint(spec["extensions"]) != "[vector]" {
		t.Errorf("branch spec = %v", spec)
	}
	if spec, _ := byocSpec(t, h, "acme", ampKindEndpoint, "payments/a/main/primary"); fmt.Sprint(spec["resources"]) != "map[cpu:4 memory:64Gi]" ||
		spec["password"] != "S3cretPassw0rd" {
		t.Errorf("endpoint spec = %v", spec)
	}
	if attrString(t, primary, "host") != "primary.amp.example.com" {
		t.Errorf("endpoint = %v", primary)
	}

	// Change the main branch in place.
	clusterConfig["main_branch.pg_settings"] = map[string]string{"work_mem": "128MB"}
	state := mustApply(t, h, "ybm_amp_byoc_cluster", states[0], clusterConfig)
	if spec, _ := byocSpec(t, h, "acme", ampKindBranch, "payments/a/main"); fmt.Sprint(spec["pg_settings"]) != "map[work_mem:128MB]" {
		t.Errorf("main branch spec = %v", spec)
	}

	// Deleting a cluster with endpoints and branches needs force_destroy; then they go too.
	if diags := h.destroy("ybm_amp_byoc_cluster", state); !strings.Contains(diagText(diags), "force_destroy") {
		t.Errorf("a cluster with branches was deleted: %s", diagText(diags))
	}
	state = mustApply(t, h, "ybm_amp_byoc_cluster", state, withAttrs(clusterConfig, map[string]interface{}{"force_destroy": true}))
	if diags := h.destroy("ybm_amp_byoc_cluster", state); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	for _, name := range []string{"payments/a", "payments/a/dev", "payments/a/main/primary"} {
		for _, kind := range []string{ampKindCluster, ampKindBranch, ampKindEndpoint} {
			if _, ok := byocSpec(t, h, "acme", kind, name); ok {
				t.Errorf("%s %s survived the cluster's deletion", kind, name)
			}
		}
	}
	if diags := h.destroy("ybm_amp_endpoint", primary); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	if diags := h.destroy("ybm_amp_branch", branch); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}
	for i := 1; i < len(names); i++ {
		if diags := h.destroy("ybm_amp_byoc_cluster", states[i]); hasErrors(diags) {
			t.Fatal(diagText(diags))
		}
	}

	// Destroying the pool leaves it declared, as pools cannot be deleted, and creating it again
	// fails and points at import.
	diags := h.destroy("ybm_amp_byoc_storage_pool", pool)
	if hasErrors(diags) || !strings.Contains(diagText(diags), "was not deleted") {
		t.Errorf("destroy pool: %s", diagText(diags))
	}
	h.fake.mu.Lock()
	left := desiredNames(h.fake.byoc["acme"].desired)
	h.fake.mu.Unlock()
	if strings.Join(left, ",") != "storage-pool:payments" {
		t.Errorf("desired state after destroying everything: %v", left)
	}
	if _, diags := h.apply("ybm_amp_byoc_storage_pool", tftypes.Value{}, poolConfig); !strings.Contains(diagText(diags), "import it") ||
		strings.Contains(diagText(diags), "kept changing") {
		t.Errorf("an existing pool was adopted, or reported as a conflict with another writer: %s", diagText(diags))
	}
	imported := h.read("ybm_amp_byoc_storage_pool", tfObject(t, h.resourceType("ybm_amp_byoc_storage_pool"), map[string]interface{}{"environment_id": "acme", "name": "payments"}))
	requirePlanNoop(t, h, "ybm_amp_byoc_storage_pool", imported, poolConfig)
}

func TestByocClusterWaitsForTheAgent(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("fresh", "PENDING")
	h.fake.addByocPool("fresh", "payments")
	h.fake.addByocEnv("paused", "SUSPENDED")
	h.fake.addByocPool("paused", "payments")

	// The agent enrolls while the cluster waits, as when helm_release installs it in the same apply.
	go func() {
		time.Sleep(20 * time.Millisecond)
		h.fake.setByocState("fresh", "ENROLLING")
		time.Sleep(20 * time.Millisecond)
		h.fake.setByocState("fresh", "READY")
	}()
	config := map[string]interface{}{"environment_id": "fresh", "storage_pool": "payments", "cluster_name": "orders"}
	state := mustApply(t, h, "ybm_amp_byoc_cluster", tftypes.Value{}, config)
	if attrString(t, state, "state") != "ready" {
		t.Errorf("cluster = %v", state)
	}

	// An environment whose agent will never act fails at once, for a create or an update.
	if _, diags := h.apply("ybm_amp_byoc_cluster", tftypes.Value{}, map[string]interface{}{
		"environment_id": "paused", "storage_pool": "payments", "cluster_name": "orders",
	}); !strings.Contains(diagText(diags), "SUSPENDED") {
		t.Errorf("a cluster was created in a suspended environment: %s", diagText(diags))
	}
	h.fake.setByocState("fresh", "DRAINING")
	if _, diags := h.apply("ybm_amp_byoc_cluster", state, withAttrs(config, map[string]interface{}{
		"main_branch.pg_settings": map[string]string{"work_mem": "64MB"},
	})); !strings.Contains(diagText(diags), "DRAINING") {
		t.Errorf("a cluster was updated in a draining environment: %s", diagText(diags))
	}
}

// A cluster has one set of extensions, its main branch's, declared as main_branch.extensions. A new
// cluster gets them in the one write that creates it, in the cluster's spec, and adding one later
// is an update in place of the main branch that never replaces the cluster.
func TestAmpClusterExtensionsAreTheMainBranchs(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")
	h.fake.addByocPool("acme", "payments")

	for name, config := range map[string]map[string]interface{}{
		"ybm_amp_cluster":      {"cluster_name": "orders", "region": "us-east-1", "main_branch.extensions": []string{"vector"}},
		"ybm_amp_byoc_cluster": {"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders", "main_branch.extensions": []string{"vector"}},
	} {
		for _, a := range h.schema(name).Block.Attributes {
			if a.Name == "extensions" {
				t.Errorf("%s still has extensions, which forces a new cluster when one is added", name)
			}
		}
		specs := func() (cluster, main map[string]interface{}) {
			if name == "ybm_amp_byoc_cluster" {
				cluster, _ = byocSpec(t, h, "acme", ampKindCluster, "payments/orders")
				main, _ = byocSpec(t, h, "acme", ampKindBranch, "payments/orders/main")
				return cluster, main
			}
			return managedSpec(t, h, "us-east-1", ampKindCluster, testAccountID+"/orders"),
				managedSpec(t, h, "us-east-1", ampKindBranch, testAccountID+"/orders/main")
		}

		cluster := mustApply(t, h, name, tftypes.Value{}, config)
		clusterID := attrString(t, cluster, "cluster_id")
		if clusterSpec, mainSpec := specs(); fmt.Sprint(clusterSpec["extensions"]) != "[vector]" || mainSpec["extensions"] != nil {
			t.Errorf("%s: a new cluster's extensions: cluster spec %v, main branch spec %v", name, clusterSpec, mainSpec)
		}
		requirePlanNoop(t, h, name, h.read(name, cluster), config)

		// An imported cluster has no extensions in its state, so the plan cannot tell that a set
		// leaves one out. The main branch is declared with those it has as well, which AMP needs,
		// and the state keeps only those configured.
		identity := withAttrs(config, map[string]interface{}{"main_branch.extensions": nil})
		imported := h.read(name, tfObject(t, h.resourceType(name), identity))
		for _, fewer := range [][]string{{}, {"postgis"}} {
			withFewer := withAttrs(config, map[string]interface{}{"main_branch.extensions": fewer})
			state := mustApply(t, h, name, imported, withFewer)
			if _, mainSpec := specs(); !strings.Contains(fmt.Sprint(mainSpec["extensions"]), "vector") {
				t.Errorf("%s: an imported cluster declared with %v: main branch spec %v", name, fewer, mainSpec)
			}
			if got := attrStrings(t, state, "main_branch.extensions"); fmt.Sprint(got) != fmt.Sprint(fewer) {
				t.Errorf("%s: main_branch.extensions = %v, want %v", name, got, fewer)
			}
			requirePlanNoop(t, h, name, h.read(name, state), withFewer)
		}

		added := withAttrs(config, map[string]interface{}{"main_branch.extensions": []string{"vector", "postgis"}})
		if p := h.plan(name, cluster, added); hasErrors(p.diags) || p.requiresReplace {
			t.Errorf("%s: adding an extension: replace = %v, %s", name, p.requiresReplace, diagText(p.diags))
		}
		cluster = mustApply(t, h, name, cluster, added)
		if got := attrString(t, cluster, "cluster_id"); got != clusterID {
			t.Errorf("%s: adding an extension changed the cluster: cluster_id %s became %s", name, clusterID, got)
		}
		clusterSpec, mainSpec := specs()
		if got := fmt.Sprint(mainSpec["extensions"]); got != "[vector postgis]" && got != "[postgis vector]" {
			t.Errorf("%s: main branch extensions = %s", name, got)
		}
		if got := fmt.Sprint(clusterSpec["extensions"]); got != "[vector]" {
			t.Errorf("%s: the cluster's spec was rewritten: extensions = %s", name, got)
		}
		requirePlanNoop(t, h, name, h.read(name, cluster), added)

		// A later change of something else keeps the set the main branch declares.
		resized := withAttrs(added, map[string]interface{}{"main_branch.pg_settings": map[string]string{"work_mem": "64MB"}})
		cluster = mustApply(t, h, name, cluster, resized)
		if _, mainSpec := specs(); len(mainSpec["extensions"].([]interface{})) != 2 || fmt.Sprint(mainSpec["pg_settings"]) != "map[work_mem:64MB]" {
			t.Errorf("%s: main branch spec after a change of its settings: %v", name, mainSpec)
		}
		requirePlanNoop(t, h, name, h.read(name, cluster), resized)

		// A cluster created with no extensions gets its first one the same way, in place.
		plain := withAttrs(config, map[string]interface{}{"cluster_name": "billing", "main_branch.extensions": nil})
		billing := mustApply(t, h, name, tftypes.Value{}, plain)
		billingID := attrString(t, billing, "cluster_id")
		withFirst := withAttrs(plain, map[string]interface{}{"main_branch.extensions": []string{"vector"}})
		if p := h.plan(name, billing, withFirst); hasErrors(p.diags) || p.requiresReplace {
			t.Errorf("%s: a first extension: replace = %v, %s", name, p.requiresReplace, diagText(p.diags))
		}
		billing = mustApply(t, h, name, billing, withFirst)
		if got := attrString(t, billing, "cluster_id"); got != billingID {
			t.Errorf("%s: a first extension changed the cluster: cluster_id %s became %s", name, billingID, got)
		}
		requirePlanNoop(t, h, name, h.read(name, billing), withFirst)
	}
}

// A branch or endpoint without environment_id is looked for among the account's shared clusters,
// which an account for BYOC clusters is refused. A new one is refused at plan time there.
func TestAmpChildOfAByocClusterNeedsItsEnvironment(t *testing.T) {
	h := newTfHarness(t)
	h.fake.mu.Lock()
	h.fake.noSharedClusters = true
	h.fake.mu.Unlock()
	for name, config := range map[string]map[string]interface{}{
		"ybm_amp_branch": {"cluster_name": "orders", "branch_name": "dev"},
		// cluster_ip is fine on the BYOC cluster this endpoint is meant for, so the only error is
		// the missing environment_id, not one that tells it to go public.
		"ybm_amp_endpoint": {"cluster_name": "orders", "endpoint_name": "replica", "connectivity_mode": "cluster_ip"},
	} {
		p := h.plan(name, tftypes.NewValue(h.resourceType(name), nil), config)
		if !strings.Contains(diagText(p.diags), "Missing environment_id") || !strings.Contains(diagText(p.diags), "HTTP 403: Operation is not available for this account") ||
			!strings.Contains(diagText(p.diags), "set environment_id and storage_pool") {
			t.Errorf("%s without environment_id on a BYOC account: plan %s", name, diagText(p.diags))
		}
		for _, d := range p.diags {
			if d.Attribute == nil || d.Attribute.String() != tftypes.NewAttributePath().WithAttributeName("environment_id").String() {
				t.Errorf("%s: the error is not on environment_id: %v", name, d.Attribute)
			}
		}
		// With the environment, the check makes way for the usual ones.
		byoc := withAttrs(config, map[string]interface{}{"environment_id": "acme", "storage_pool": "payments"})
		if p := h.plan(name, tftypes.NewValue(h.resourceType(name), nil), byoc); strings.Contains(diagText(p.diags), "Missing environment_id") {
			t.Errorf("%s with environment_id: %s", name, diagText(p.diags))
		}
	}
}

// A shared account passes the check.
func TestAmpByocAccountCheckOnASharedAccount(t *testing.T) {
	h := newTfHarness(t)
	config := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev"}
	if p := h.plan("ybm_amp_branch", tftypes.NewValue(h.resourceType("ybm_amp_branch"), nil), config); strings.Contains(diagText(p.diags), "Missing environment_id") {
		t.Errorf("shared account: %s", diagText(p.diags))
	}
}

// environment_id and storage_pool place a branch or endpoint in a BYOC environment, which an
// account for shared clusters is refused. Both then fail at plan time, with what to remove.
func TestAmpChildOfASharedClusterTakesNoEnvironment(t *testing.T) {
	h := newTfHarness(t)
	h.fake.mu.Lock()
	h.fake.noByocEnvironments = true
	h.fake.mu.Unlock()
	for name, config := range map[string]map[string]interface{}{
		"ybm_amp_branch":   {"cluster_name": "orders", "branch_name": "dev"},
		"ybm_amp_endpoint": {"cluster_name": "orders", "endpoint_name": "replica", "connectivity_mode": "nlb_external"},
	} {
		byoc := withAttrs(config, map[string]interface{}{"environment_id": "acme", "storage_pool": "payments"})
		p := h.plan(name, tftypes.NewValue(h.resourceType(name), nil), byoc)
		if !strings.Contains(diagText(p.diags), "Only for BYOC clusters") || !strings.Contains(diagText(p.diags), "HTTP 403: Operation is not available for this account") ||
			!strings.Contains(diagText(p.diags), "remove environment_id and storage_pool") {
			t.Errorf("%s with environment_id on a shared account: plan %s", name, diagText(p.diags))
		}
		for _, d := range p.diags {
			if d.Attribute == nil || d.Attribute.String() != tftypes.NewAttributePath().WithAttributeName("environment_id").String() {
				t.Errorf("%s: the error is not on environment_id: %v", name, d.Attribute)
			}
		}
		// Without them the check makes way, and one not known yet is left to the apply.
		if p := h.plan(name, tftypes.NewValue(h.resourceType(name), nil), config); strings.Contains(diagText(p.diags), "Only for BYOC clusters") {
			t.Errorf("%s without environment_id: %s", name, diagText(p.diags))
		}
		if p := h.plan(name, tftypes.NewValue(h.resourceType(name), nil), withAttrs(byoc, map[string]interface{}{"environment_id": unknown{}})); strings.Contains(diagText(p.diags), "Only for BYOC clusters") {
			t.Errorf("%s with an environment_id not known yet: %s", name, diagText(p.diags))
		}
	}
}

// A branch is forked from its parent's read_write endpoint, which on main also sets the cluster's
// password. A branch whose parent has none is refused when it is planned, unless it gives the
// endpoint the configuration creates with parent_endpoint_id; an endpoint that is declared is
// waited for.
func TestAmpBranchWaitsForItsParentsWriter(t *testing.T) {
	h := newTfHarness(t)
	pool := testAccountID
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	declared := func(branch string) bool {
		return managedDeclared(h, "us-east-1", ampKindBranch, pool+"/orders/"+branch)
	}
	setHook := func(hook func([]ampObserved)) {
		h.fake.mu.Lock()
		defer h.fake.mu.Unlock()
		h.fake.observedHook = hook
	}
	newBranch := tftypes.NewValue(h.resourceType("ybm_amp_branch"), nil)

	// main has no read_write endpoint, so the cluster has no password, and a fork point does not
	// help. The plan refuses it, on the attribute that would say an endpoint is coming.
	dev := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev"}
	for _, config := range []map[string]interface{}{dev, withAttrs(dev, map[string]interface{}{"fork_point_lsn": "0/16B3748"})} {
		p := h.plan("ybm_amp_branch", newBranch, config)
		for _, want := range []string{"Missing parent_endpoint_id", "branch main of cluster orders has no read_write endpoint, so the cluster has no password yet",
			"set parent_endpoint_id of this branch to its endpoint_id"} {
			if !strings.Contains(diagText(p.diags), want) {
				t.Errorf("the plan of a branch of main without a read_write endpoint: want %q in: %s", want, diagText(p.diags))
			}
		}
		if strings.Contains(diagText(p.diags), "fork_point_lsn") {
			t.Errorf("a fork point was suggested for a cluster without a password: %s", diagText(p.diags))
		}
		if _, diags := h.apply("ybm_amp_branch", tftypes.Value{}, config); !hasErrors(diags) || declared("dev") {
			t.Fatal("a branch was declared though main has no read_write endpoint")
		}
	}

	// An agent that does not report whether main has a password: without a fork point the branch
	// still needs main's read_write endpoint, for the fork point.
	h.fake.mu.Lock()
	h.fake.noPasswordRequired = true
	h.fake.mu.Unlock()
	if p := h.plan("ybm_amp_branch", newBranch, dev); !strings.Contains(diagText(p.diags), "which AMP reads the fork point from") {
		t.Errorf("a branch of main without a read_write endpoint, on an agent that does not report passwords: %s", diagText(p.diags))
	}
	h.fake.mu.Lock()
	h.fake.noPasswordRequired = false
	h.fake.mu.Unlock()

	// A parent that does not exist may be one the configuration creates, with its endpoint, so the
	// plan asks for the endpoint. Given one, the apply reports the missing parent, at once.
	dve := withAttrs(dev, map[string]interface{}{"parent_branch": "dve"})
	if p := h.plan("ybm_amp_branch", newBranch, dve); !strings.Contains(diagText(p.diags), "branch dve of cluster orders does not exist yet") {
		t.Errorf("the plan of a fork of a branch that does not exist: %s", diagText(p.diags))
	}
	// An endpoint ID that is known cannot be that of a branch that is not there, so it is refused.
	if p := h.plan("ybm_amp_branch", newBranch, withAttrs(dve, map[string]interface{}{"parent_endpoint_id": "ep-1"})); !strings.Contains(diagText(p.diags), "parent_endpoint_id ep-1 is not the ID of an endpoint of cluster orders") {
		t.Errorf("the plan of a fork of a branch that does not exist, with an endpoint ID: %s", diagText(p.diags))
	}
	if p := h.plan("ybm_amp_branch", newBranch, withAttrs(dve, map[string]interface{}{"parent_endpoint_id": unknown{}})); hasErrors(p.diags) {
		t.Errorf("the plan of a fork of a branch this apply creates with its endpoint: %s", diagText(p.diags))
	}

	// A configuration that creates the endpoint with the branch refers to it. Its ID is not known
	// when the branch is planned, which is what tells the provider that it is coming.
	coming := withAttrs(dev, map[string]interface{}{"parent_endpoint_id": unknown{}})
	if p := h.plan("ybm_amp_branch", newBranch, coming); hasErrors(p.diags) {
		t.Fatalf("the plan of a branch whose parent's endpoint this apply creates: %s", diagText(p.diags))
	}
	// So does a branch in a cluster that this apply creates or replaces, which has no ID yet. It
	// is planned without looking at the cluster of that name, which is the one being replaced.
	inNewCluster := withAttrs(dev, map[string]interface{}{"cluster_id": unknown{}})
	if p := h.plan("ybm_amp_branch", newBranch, inNewCluster); !strings.Contains(diagText(p.diags), "branch main of cluster orders does not exist yet") {
		t.Errorf("the plan of a branch of a cluster that does not exist yet: %s", diagText(p.diags))
	}
	if p := h.plan("ybm_amp_branch", newBranch, withAttrs(inNewCluster, map[string]interface{}{"parent_endpoint_id": unknown{}})); hasErrors(p.diags) {
		t.Errorf("the plan of a branch of a new cluster that gives its parent's endpoint: %s", diagText(p.diags))
	}
	// A new cluster has no password, so a fork point does not make up for main's endpoint there.
	withLsn := withAttrs(inNewCluster, map[string]interface{}{"fork_point_lsn": "0/16B3748"})
	if p := h.plan("ybm_amp_branch", newBranch, withLsn); !strings.Contains(diagText(p.diags), "Missing parent_endpoint_id") ||
		!strings.Contains(diagText(p.diags), "so the cluster has no password yet") {
		t.Errorf("the plan of a branch of a new cluster with a fork point: %s", diagText(p.diags))
	}
	if p := h.plan("ybm_amp_branch", newBranch, withAttrs(withLsn, map[string]interface{}{"parent_endpoint_id": unknown{}})); hasErrors(p.diags) {
		t.Errorf("the plan of a branch of a new cluster with a fork point and its parent's endpoint: %s", diagText(p.diags))
	}
	// A fork of another branch of a new cluster needs only the fork point.
	if p := h.plan("ybm_amp_branch", newBranch, withAttrs(withLsn, map[string]interface{}{"parent_branch": "dev"})); hasErrors(p.diags) {
		t.Errorf("the plan of a fork of another branch of a new cluster with a fork point: %s", diagText(p.diags))
	}

	// The endpoint is created first, since the branch refers to it. It is declared and still
	// coming up when a branch that does not refer to it is created, as one made outside this
	// configuration can be: that branch waits for it, and is declared only once it is up.
	writerUp := time.Now().Add(time.Hour)
	declaredEarly := false
	setHook(func(observed []ampObserved) {
		for i := range observed {
			if observed[i].ID == ampKindEndpoint+"/"+pool+"/orders/main/primary" && time.Now().Before(writerUp) {
				observed[i].State = "creating"
			}
			if observed[i].ID == ampKindBranch+"/"+pool+"/orders/dev" && time.Now().Before(writerUp) {
				declaredEarly = true
			}
		}
	})
	primaryUp := make(chan tftypes.Value, 1)
	go func() {
		state, diags := h.with(t).apply("ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
			"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
		})
		if hasErrors(diags) {
			t.Errorf("main's read_write endpoint: %s", diagText(diags))
		}
		primaryUp <- state
	}()
	for !managedDeclared(h, "us-east-1", ampKindEndpoint, pool+"/orders/main/primary") {
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan []*tfprotov6.Diagnostic, 1)
	go func() {
		_, diags := h.with(t).apply("ybm_amp_branch", tftypes.Value{}, dev)
		done <- diags
	}()
	time.Sleep(200 * time.Millisecond)
	if declared("dev") {
		t.Error("the branch did not wait for main's read_write endpoint to come up")
	}
	h.fake.mu.Lock()
	writerUp = time.Now()
	h.fake.mu.Unlock()
	select {
	case diags := <-done:
		if hasErrors(diags) {
			t.Fatalf("a branch created with main's read_write endpoint: %s", diagText(diags))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the branch is still waiting")
	}
	h.fake.mu.Lock()
	early := declaredEarly
	h.fake.mu.Unlock()
	if early {
		t.Error("the branch was declared before main's read_write endpoint was up")
	}
	if !declared("dev") {
		t.Fatal("the branch was not declared")
	}
	setHook(nil)
	primaryID := attrString(t, <-primaryUp, "endpoint_id")

	// A parent_endpoint_id that is known is checked, when the branch is planned and again when it
	// is created: it has to be the parent's read_write endpoint.
	replica := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "endpoint_name": "replica", "connectivity_mode": "nlb_external"})
	devWriter := mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "branch_name": "dev", "endpoint_name": "rw", "connectivity_mode": "nlb_external", "role": "read_write",
	})
	qa := map[string]interface{}{"cluster_name": "orders", "branch_name": "qa"}
	for id, want := range map[string]string{
		"ep-none":                               "parent_endpoint_id ep-none is not the ID of an endpoint of cluster orders",
		attrString(t, replica, "endpoint_id"):   "is endpoint replica of branch main, which is not read_write",
		attrString(t, devWriter, "endpoint_id"): "is endpoint rw of branch dev, not of main, which this branch is forked from",
	} {
		p := h.plan("ybm_amp_branch", newBranch, withAttrs(qa, map[string]interface{}{"parent_endpoint_id": id}))
		if !strings.Contains(diagText(p.diags), want) {
			t.Errorf("the plan of a branch with a wrong parent_endpoint_id: want %q in: %s", want, diagText(p.diags))
		}
		// With a fork point too, which needs no endpoint: what is given is still checked.
		p = h.plan("ybm_amp_branch", newBranch, withAttrs(qa, map[string]interface{}{"parent_endpoint_id": id, "fork_point_lsn": "0/16B3748"}))
		if !strings.Contains(diagText(p.diags), want) {
			t.Errorf("the plan of a branch with a fork point and a wrong parent_endpoint_id: want %q in: %s", want, diagText(p.diags))
		}
	}
	// The ID of main's endpoint on a fork of a branch that does not exist, as with a mistyped
	// parent_branch, is refused too.
	if p := h.plan("ybm_amp_branch", newBranch, withAttrs(qa, map[string]interface{}{"parent_branch": "dve", "parent_endpoint_id": primaryID})); !strings.Contains(diagText(p.diags), "is endpoint primary of branch main, not of dve") {
		t.Errorf("the plan of a fork of a missing branch with main's endpoint: %s", diagText(p.diags))
	}
	// A read_write endpoint that is being deleted is still reported but no longer declared.
	h.fake.mu.Lock()
	all := copyResources(h.fake.managed["us-east-1"])
	h.fake.mu.Unlock()
	deleting := ampForkParentOf([]ampEnvironmentResources{{Desired: withoutAmpSubtree(copyResources(all), pool+"/orders/dev/rw"), Observed: fakeObserved(all)}}, pool, "orders", "dev")
	if err := checkAmpParentEndpointID(deleting, pool, "orders", "dev", attrString(t, devWriter, "endpoint_id")); err == nil || !strings.Contains(err.Error(), "which is being deleted") {
		t.Errorf("a parent_endpoint_id of an endpoint that is being deleted: %v", err)
	}
	if err := waitForAmpParentWriter(context.Background(), newAmpScope(h.client(), testAccountID, "", ""), "orders", "main", false, attrString(t, replica, "endpoint_id")); err == nil ||
		!strings.Contains(err.Error(), "which is not read_write") {
		t.Errorf("the create of a branch with a wrong parent_endpoint_id: %v", err)
	}
	// The right one is kept in the state. It matters only to the create: a later change to it, as
	// when the parent's endpoint is replaced or removed, is no change to the branch.
	qaState := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, withAttrs(qa, map[string]interface{}{"parent_endpoint_id": primaryID}))
	if got := attrString(t, qaState, "parent_endpoint_id"); got != primaryID {
		t.Errorf("parent_endpoint_id in state = %q, want %q", got, primaryID)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", qaState, withAttrs(qa, map[string]interface{}{"parent_endpoint_id": primaryID}))
	before := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/qa")
	for _, id := range []interface{}{"ep-gone", unknown{}, nil} {
		p := h.plan("ybm_amp_branch", qaState, withAttrs(qa, map[string]interface{}{"parent_endpoint_id": id}))
		if hasErrors(p.diags) || p.requiresReplace {
			t.Fatalf("a change of parent_endpoint_id to %v on an existing branch: replace %v, %s", id, p.requiresReplace, diagText(p.diags))
		}
	}
	qaState = mustApply(t, h, "ybm_amp_branch", qaState, qa)
	if got := attrString(t, qaState, "parent_endpoint_id"); got != "" {
		t.Errorf("parent_endpoint_id in state after it was removed = %q", got)
	}
	if after := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/qa"); !reflect.DeepEqual(before, after) {
		t.Errorf("removing parent_endpoint_id changed the branch: %v, was %v", after, before)
	}
	// A branch that is created again with its cluster, which shows as a cluster_id not known yet,
	// is planned like a new one: the new cluster has no endpoint until the apply creates one.
	replaced := h.plan("ybm_amp_branch", qaState, withAttrs(qa, map[string]interface{}{"cluster_id": unknown{}}))
	if !strings.Contains(diagText(replaced.diags), "Missing parent_endpoint_id") {
		t.Errorf("the plan of a branch created again with its cluster: %s", diagText(replaced.diags))
	}
	replaced = h.plan("ybm_amp_branch", qaState, withAttrs(qa, map[string]interface{}{"cluster_id": unknown{}, "parent_endpoint_id": unknown{}}))
	if hasErrors(replaced.diags) {
		t.Errorf("the plan of a branch created again with its cluster and its parent's endpoint: %s", diagText(replaced.diags))
	}

	// AMP answers 503 to a fork it expects to accept shortly, and the agent retries it, so the
	// resource reads error for a while. That is waited out.
	retried := 0
	setHook(func(observed []ampObserved) {
		for i := range observed {
			if observed[i].ID == ampKindBranch+"/"+pool+"/orders/staging" && retried < 3 {
				retried++
				observed[i].State, observed[i].Error = ampStateError, "HTTP 503: the parent branch has no password yet, so a fork of it "+
					"would have none: retry once its first read_write endpoint, created with a password, is up (service_unavailable)"
			}
		}
	})
	mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "staging"})
	if retried != 3 {
		t.Errorf("the branch was reported as retried %d times, want 3", retried)
	}
	// One that AMP keeps refusing is given up on.
	ampRetryLimit = 100 * time.Millisecond
	t.Cleanup(func() { ampRetryLimit = 10 * time.Minute })
	setHook(func(observed []ampObserved) {
		for i := range observed {
			if observed[i].ID == ampKindBranch+"/"+pool+"/orders/stuck" {
				observed[i].State, observed[i].Error = ampStateError, "HTTP 503: the parent branch has no password yet (service_unavailable)"
			}
		}
	})
	_, diags := h.apply("ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "stuck"})
	if !strings.Contains(diagText(diags), "is still refused after being retried for 100ms: HTTP 503") {
		t.Errorf("a branch AMP keeps refusing: %s", diagText(diags))
	}
	// So is a parent's read_write endpoint that AMP keeps refusing.
	h.fake.mu.Lock()
	h.fake.managed["us-east-1"] = append(h.fake.managed["us-east-1"],
		ampResource{Kind: ampKindEndpoint, Name: pool + "/orders/staging/writer", Spec: json.RawMessage(`{"role":"read_write"}`), Generation: 1})
	h.fake.mu.Unlock()
	setHook(func(observed []ampObserved) {
		for i := range observed {
			if observed[i].ID == ampKindEndpoint+"/"+pool+"/orders/staging/writer" {
				observed[i].State, observed[i].Error = ampStateError, "HTTP 503: the controller is busy (service_unavailable)"
			}
		}
	})
	_, diags = h.apply("ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "waits", "parent_branch": "staging"})
	for _, want := range []string{"the read_write endpoint of branch staging", "is still refused after being retried for 100ms: HTTP 503"} {
		if !strings.Contains(diagText(diags), want) {
			t.Errorf("a fork of a branch whose read_write endpoint AMP keeps refusing: want %q in: %s", want, diagText(diags))
		}
	}
	h.fake.mu.Lock()
	h.fake.managed["us-east-1"] = withoutAmpSubtree(h.fake.managed["us-east-1"], pool+"/orders/staging/writer")
	h.fake.mu.Unlock()
	setHook(nil)

	// A fork of a branch with no read_write endpoint needs its fork point given. A parent that
	// lost its endpoint after the plan fails the create at once, with the same message.
	feature := map[string]interface{}{"cluster_name": "orders", "branch_name": "feature", "parent_branch": "staging"}
	if err := waitForAmpParentWriter(context.Background(), newAmpScope(h.client(), testAccountID, "", ""), "orders", "staging", false, ""); err == nil ||
		!strings.Contains(err.Error(), "branch staging of cluster orders has no read_write endpoint, which AMP reads the fork point from") {
		t.Errorf("the create of a fork of a branch without a read_write endpoint: %v", err)
	}
	_, diags = h.apply("ybm_amp_branch", tftypes.Value{}, feature)
	for _, want := range []string{"Missing parent_endpoint_id", "branch staging of cluster orders has no read_write endpoint, which AMP reads the fork point from", "set fork_point_lsn"} {
		if !strings.Contains(diagText(diags), want) {
			t.Errorf("a fork of a branch without a read_write endpoint: want %q in: %s", want, diagText(diags))
		}
	}
	mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, withAttrs(feature, map[string]interface{}{"fork_point_lsn": "0/16B3748"}))

	// A read_write endpoint that does not come up fails the branch, with why.
	h.fake.mu.Lock()
	h.fake.managed["us-east-1"] = append(h.fake.managed["us-east-1"],
		ampResource{Kind: ampKindEndpoint, Name: pool + "/orders/staging/rw", Spec: json.RawMessage(`{"role":"read_write"}`), Generation: 1})
	h.fake.mu.Unlock()
	setHook(func(observed []ampObserved) {
		for i := range observed {
			if observed[i].ID == ampKindEndpoint+"/"+pool+"/orders/staging/rw" {
				observed[i].State, observed[i].Error = "rejected", "HTTP 400: connectivity.allowed_cidrs does not apply to cluster_ip (invalid_request)"
			}
		}
	})
	_, diags = h.apply("ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "hotfix", "parent_branch": "staging"})
	for _, want := range []string{"the read_write endpoint of branch staging, which this branch is forked from, did not become ready", "is rejected"} {
		if !strings.Contains(diagText(diags), want) {
			t.Errorf("a fork of a branch whose read_write endpoint failed: want %q in: %s", want, diagText(diags))
		}
	}
	if declared("hotfix") {
		t.Error("a branch was declared though its parent's read_write endpoint failed")
	}
}

// AMP adds extensions to a branch on its own: a cluster's engine brings its own to main, and a fork
// starts with its parent's. AMP cannot remove one, and does not converge a branch that declares
// fewer than it has, so the provider declares those with the ones configured. The state keeps
// only those configured, so the ones AMP added are no change to plan.
func TestAmpExtensionsAMPAddedAreKept(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")
	h.fake.addByocPool("acme", "payments")
	extensionsOf := func(spec map[string]interface{}) string {
		var names []string
		for _, e := range spec["extensions"].([]interface{}) {
			names = append(names, e.(string))
		}
		return fmt.Sprint(sorted(names))
	}

	// An engine's extensions, with ones configured on top, for a shared and a BYOC cluster.
	for name, config := range map[string]map[string]interface{}{
		"ybm_amp_cluster":      {"cluster_name": "ai", "region": "us-east-1", "engine": "aidb", "main_branch.extensions": []string{"pgaudit"}},
		"ybm_amp_byoc_cluster": {"environment_id": "acme", "storage_pool": "payments", "cluster_name": "ai", "engine": "aidb", "main_branch.extensions": []string{"pgaudit"}},
	} {
		mainSpec := func() map[string]interface{} {
			if name == "ybm_amp_byoc_cluster" {
				spec, _ := byocSpec(t, h, "acme", ampKindBranch, "payments/ai/main")
				return spec
			}
			return managedSpec(t, h, "us-east-1", ampKindBranch, testAccountID+"/ai/main")
		}
		cluster := mustApply(t, h, name, tftypes.Value{}, config)
		if got := fmt.Sprint(attrStrings(t, cluster, "main_branch.extensions")); got != "[pgaudit]" {
			t.Errorf("%s: main_branch.extensions = %s", name, got)
		}
		requirePlanNoop(t, h, name, h.read(name, cluster), config)

		added := withAttrs(config, map[string]interface{}{"main_branch.extensions": []string{"pgaudit", "postgis"}})
		cluster = mustApply(t, h, name, cluster, added)
		if got := extensionsOf(mainSpec()); got != "[age pg_cron pgaudit pgvector postgis]" {
			t.Errorf("%s: main branch declares %s", name, got)
		}
		if got := sorted(attrStrings(t, cluster, "main_branch.extensions")); fmt.Sprint(got) != "[pgaudit postgis]" {
			t.Errorf("%s: main_branch.extensions = %v", name, got)
		}
		requirePlanNoop(t, h, name, h.read(name, cluster), added)
		// A change of something else keeps them.
		resized := withAttrs(added, map[string]interface{}{"main_branch.pg_settings": map[string]string{"work_mem": "64MB"}})
		cluster = mustApply(t, h, name, cluster, resized)
		requirePlanNoop(t, h, name, h.read(name, cluster), resized)

		// A name AMP refuses fails the apply. Once the configuration drops it, it is not declared
		// again, and the cluster converges.
		// The refused name is withdrawn, so the corrected configuration has nothing left to do.
		misspelt := withAttrs(resized, map[string]interface{}{"main_branch.extensions": []string{"pgaudit", "postgis", "missing_pgtrgm"}})
		failed, diags := h.apply(name, cluster, misspelt)
		if !strings.Contains(diagText(diags), "missing_pgtrgm are not in the catalog") || !strings.Contains(diagText(diags), "are no longer declared") {
			t.Errorf("%s: an extension AMP refuses: %s", name, diagText(diags))
		}
		if got := extensionsOf(mainSpec()); got != "[age pg_cron pgaudit pgvector postgis]" {
			t.Errorf("%s: after a refused name, main branch declares %s", name, got)
		}
		cluster = h.read(name, failed)
		requirePlanNoop(t, h, name, cluster, resized)

		// A fork of main starts with all it has, the engine's included.
		fork := map[string]interface{}{"cluster_name": "ai", "branch_name": "dev", "extensions": []string{"pg_trgm"}}
		if name == "ybm_amp_byoc_cluster" {
			fork = withAttrs(fork, map[string]interface{}{"environment_id": "acme", "storage_pool": "payments"})
		}
		// A fork waits for main's read_write endpoint, which gives the cluster its password.
		writer := withAttrs(fork, map[string]interface{}{"endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#")})
		delete(writer, "branch_name")
		delete(writer, "extensions")
		mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, writer)
		branch := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, fork)
		var devSpec map[string]interface{}
		if name == "ybm_amp_byoc_cluster" {
			devSpec, _ = byocSpec(t, h, "acme", ampKindBranch, "payments/ai/dev")
		} else {
			devSpec = managedSpec(t, h, "us-east-1", ampKindBranch, testAccountID+"/ai/dev")
		}
		if got := extensionsOf(devSpec); got != "[age pg_cron pg_trgm pgaudit pgvector postgis]" {
			t.Errorf("%s: a fork of main declares %s", name, got)
		}
		requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", branch), fork)
	}

	// A fork's extensions from its parent, with ones configured on top.
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1", "main_branch.extensions": []string{"vector"}})
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
	})
	branchSpec := func(branch string) map[string]interface{} {
		return managedSpec(t, h, "us-east-1", ampKindBranch, testAccountID+"/orders/"+branch)
	}
	devConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev", "extensions": []string{"postgis"}}
	dev := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, devConfig)
	if got := extensionsOf(branchSpec("dev")); got != "[postgis vector]" {
		t.Errorf("dev declares %s", got)
	}
	if got := fmt.Sprint(attrStrings(t, dev, "extensions")); got != "[postgis]" {
		t.Errorf("dev extensions = %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", dev), devConfig)
	devConfig["extensions"] = []string{"postgis", "pg_trgm"}
	dev = mustApply(t, h, "ybm_amp_branch", dev, devConfig)
	if got := extensionsOf(branchSpec("dev")); got != "[pg_trgm postgis vector]" {
		t.Errorf("dev declares %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", dev), devConfig)

	// A fork of a fork, and a fork that configures none, which leaves its extensions alone.
	featureConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "feature", "parent_branch": "dev", "fork_point_lsn": "0/16B3748", "extensions": []string{"age"}}
	feature := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, featureConfig)
	if got := extensionsOf(branchSpec("feature")); got != "[age pg_trgm postgis vector]" {
		t.Errorf("feature declares %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", feature), featureConfig)
	plainConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "plain"}
	plain := mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, plainConfig)
	if spec := branchSpec("plain"); spec["extensions"] != nil {
		t.Errorf("a fork that configures no extensions declares %v", spec["extensions"])
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", plain), plainConfig)

	// What the parent gets after the fork is not the fork's, so the fork is not declared with it.
	devConfig["extensions"] = []string{"postgis", "pg_trgm", "pg_cron"}
	dev = mustApply(t, h, "ybm_amp_branch", dev, devConfig)
	featureConfig["extensions"] = []string{"age", "hstore"}
	feature = mustApply(t, h, "ybm_amp_branch", feature, featureConfig)
	if got := extensionsOf(branchSpec("feature")); got != "[age hstore pg_trgm postgis vector]" {
		t.Errorf("after its parent got pg_cron, feature declares %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", feature), featureConfig)

	// A branch's name AMP refuses is not declared again once it is out of the configuration.
	devConfig["extensions"] = []string{"postgis", "pg_trgm", "pg_cron", "missing_x"}
	failed, diags := h.apply("ybm_amp_branch", dev, devConfig)
	if !strings.Contains(diagText(diags), "missing_x are not in the catalog") || !strings.Contains(diagText(diags), "are no longer declared") {
		t.Errorf("an extension AMP refuses: %s", diagText(diags))
	}
	if got := extensionsOf(branchSpec("dev")); got != "[pg_cron pg_trgm postgis vector]" {
		t.Errorf("after a refused name, dev declares %s", got)
	}
	devConfig["extensions"] = []string{"postgis", "pg_trgm", "pg_cron"}
	dev = h.read("ybm_amp_branch", failed)
	requirePlanNoop(t, h, "ybm_amp_branch", dev, devConfig)

	// A branch created with a name AMP refuses is saved, which Terraform marks tainted, and the name
	// is withdrawn and not in its state, before or after a refresh. So the name can be dropped from
	// the configuration.
	typoConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "typo", "extensions": []string{"postgis", "missing_y"}}
	typo, diags := h.apply("ybm_amp_branch", tftypes.Value{}, typoConfig)
	if !strings.Contains(diagText(diags), "missing_y are not in the catalog") || typo.IsNull() {
		t.Fatalf("a branch created with an extension AMP refuses: state %v, %s", typo, diagText(diags))
	}
	for _, state := range []tftypes.Value{typo, h.read("ybm_amp_branch", typo)} {
		if got := fmt.Sprint(attrStrings(t, state, "extensions")); strings.Contains(got, "missing_y") {
			t.Errorf("a refused name is in the state: %s", got)
		}
	}
	if got := extensionsOf(branchSpec("typo")); got != "[vector]" {
		t.Errorf("after a refused name, typo declares %s", got)
	}
	typoConfig["extensions"] = []string{"postgis"}
	if p := h.plan("ybm_amp_branch", h.read("ybm_amp_branch", typo), typoConfig); hasErrors(p.diags) {
		t.Errorf("dropping a refused name: %s", diagText(p.diags))
	}
}

// The password belongs to the cluster: the read_write endpoint on main sets it, and a branch's
// read_write endpoint shares it. A password that would not be applied is refused rather than stored.
func TestAmpWriterPasswordIsTheClusters(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")
	h.fake.addByocPool("acme", "payments")
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	mustApply(t, h, "ybm_amp_byoc_cluster", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders"})

	for name, parent := range map[string]map[string]interface{}{
		"shared": {"cluster_name": "orders"},
		"byoc":   {"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders"},
	} {
		declared := func(endpoint string) bool {
			if name == "byoc" {
				_, ok := byocSpec(t, h, "acme", ampKindEndpoint, "payments/orders/"+endpoint)
				return ok
			}
			return managedDeclared(h, "us-east-1", ampKindEndpoint, testAccountID+"/orders/"+endpoint)
		}
		primaryConfig := withAttrs(parent, map[string]interface{}{"endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write"})

		// The cluster has no password yet, so the read_write endpoint on main must set it.
		requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, primaryConfig, "Password required")
		if _, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, primaryConfig); !strings.Contains(diagText(diags), "Password required") {
			t.Errorf("%s: the first read_write endpoint was created without a password: %s", name, diagText(diags))
		}
		if declared("main/primary") {
			t.Errorf("%s: a refused endpoint was declared", name)
		}
		primaryConfig["credentials"] = creds("Password123#")
		primary, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, primaryConfig)
		if len(diags) != 0 {
			t.Fatalf("%s: the read_write endpoint on main: %s", name, diagText(diags))
		}

		// A branch shares the cluster's password, so another one on its endpoint is refused.
		devConfig := withAttrs(parent, map[string]interface{}{"branch_name": "dev", "endpoint_name": "rw", "connectivity_mode": "nlb_external", "role": "read_write"})
		// Until the branch exists there is nothing to go by, so the plan says nothing.
		if p := h.plan("ybm_amp_endpoint", tftypes.NewValue(h.resourceType("ybm_amp_endpoint"), nil),
			withAttrs(devConfig, map[string]interface{}{"credentials": creds("Password#123")})); len(p.diags) != 0 {
			t.Errorf("%s: the plan of an endpoint on a branch that does not exist yet: %s", name, diagText(p.diags))
		}
		mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, withAttrs(parent, map[string]interface{}{"branch_name": "dev"}))
		// It is refused at plan time. A cluster this apply replaces is not the one that reports now.
		requirePlanError(t, h, "ybm_amp_endpoint", tftypes.Value{}, withAttrs(devConfig, map[string]interface{}{"credentials": creds("Password#123")}),
			"Unexpected password")
		if p := h.plan("ybm_amp_endpoint", tftypes.NewValue(h.resourceType("ybm_amp_endpoint"), nil),
			withAttrs(devConfig, map[string]interface{}{"credentials": creds("Password#123"), "cluster_id": unknown{}})); len(p.diags) != 0 {
			t.Errorf("%s: the plan of an endpoint of a cluster that is not created yet: %s", name, diagText(p.diags))
		}
		_, diags = h.apply("ybm_amp_endpoint", tftypes.Value{}, withAttrs(devConfig, map[string]interface{}{"credentials": creds("Password#123")}))
		if !strings.Contains(diagText(diags), "Unexpected password") || !strings.Contains(diagText(diags), "takes no password on its read_write endpoint") {
			t.Errorf("%s: a branch's read_write endpoint took its own password: %s", name, diagText(diags))
		}
		if declared("dev/rw") {
			t.Errorf("%s: a refused endpoint was declared", name)
		}
		if _, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, devConfig); len(diags) != 0 {
			t.Errorf("%s: a branch's read_write endpoint without a password: %s", name, diagText(diags))
		}

		// Replacing the read_write endpoint on main keeps the password in its configuration. The
		// cluster's is already set, so it is only recorded, with a warning.
		if diags := h.destroy("ybm_amp_endpoint", primary); hasErrors(diags) {
			t.Fatalf("%s: %s", name, diagText(diags))
		}
		primary, diags = h.apply("ybm_amp_endpoint", tftypes.Value{}, primaryConfig)
		if hasErrors(diags) || !strings.Contains(diagText(diags), "Password is only recorded") {
			t.Errorf("%s: replacing the read_write endpoint on main: %s", name, diagText(diags))
		}
		requirePlanNoop(t, h, "ybm_amp_endpoint", primary, primaryConfig)
		// It is not sent again: AMP ignores it now and will come to reject it.
		writes := sentBodies(h, "POST", testAccountID+"/orders/main/primary")
		if name == "byoc" {
			writes = sentBodies(h, "POST", "payments/orders/main/primary")
		}
		if len(writes) == 0 || strings.Contains(writes[len(writes)-1], "Password123#") {
			t.Errorf("%s: the replaced endpoint was declared with a password again: %v", name, writes)
		}
	}
}

// What a branch reports decides, not its name: an AMP controller that predates shared passwords
// wants one on every read_write endpoint, and an agent that reports nothing is not second-guessed.
func TestAmpWriterPasswordFollowsWhatTheBranchReports(t *testing.T) {
	h := newTfHarness(t)
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
	})
	mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "branch_name": "dev"})
	devConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev", "endpoint_name": "rw", "connectivity_mode": "nlb_external", "role": "read_write"}

	h.fake.mu.Lock()
	h.fake.passwordOnEveryWriter = true
	h.fake.mu.Unlock()
	if _, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, devConfig); !strings.Contains(diagText(diags), "Password required") {
		t.Errorf("a read_write endpoint was created without the password its branch requires: %s", diagText(diags))
	}
	dev, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, withAttrs(devConfig, map[string]interface{}{"credentials": creds("Password#123")}))
	if len(diags) != 0 {
		t.Fatalf("a read_write endpoint with the password its branch requires: %s", diagText(diags))
	}
	if diags := h.destroy("ybm_amp_endpoint", dev); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}

	// An endpoint that was given a password its branch does not take, as before this check, would
	// be refused when it is replaced. So the password can be removed from it, which only drops it
	// from state; on main it still cannot.
	withPassword := withAttrs(devConfig, map[string]interface{}{"credentials": creds("Password#123")})
	dev = mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, withPassword)
	h.fake.mu.Lock()
	h.fake.passwordOnEveryWriter = false
	h.fake.mu.Unlock()
	requirePlanNoop(t, h, "ybm_amp_endpoint", dev, withPassword)
	// Replacing it would destroy it before the new one's password is refused, so the plan fails.
	// Without the password the same replacement plans.
	renamed := map[string]interface{}{"endpoint_name": "rw2"}
	requirePlanError(t, h, "ybm_amp_endpoint", dev, withAttrs(withPassword, renamed), "Unexpected password")
	if p := h.plan("ybm_amp_endpoint", dev, withAttrs(devConfig, renamed)); hasErrors(p.diags) || !p.requiresReplace {
		t.Errorf("replacing a branch's read_write endpoint without its password: replace = %v, %s", p.requiresReplace, diagText(p.diags))
	}
	dev, diags = h.apply("ybm_amp_endpoint", dev, devConfig)
	if hasErrors(diags) || !strings.Contains(diagText(diags), "Password is only removed from state") {
		t.Fatalf("removing the password of a branch's read_write endpoint: %s", diagText(diags))
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", dev, devConfig)
	if diags := h.destroy("ybm_amp_endpoint", dev); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}

	h.fake.mu.Lock()
	h.fake.passwordOnEveryWriter, h.fake.noPasswordRequired = false, true
	h.fake.mu.Unlock()
	for _, config := range []map[string]interface{}{devConfig, withAttrs(devConfig, map[string]interface{}{"endpoint_name": "rw2", "credentials": creds("Password#123")})} {
		state, diags := h.apply("ybm_amp_endpoint", tftypes.Value{}, config)
		if len(diags) != 0 {
			t.Fatalf("an endpoint of a branch that reports nothing about its password: %s", diagText(diags))
		}
		if diags := h.destroy("ybm_amp_endpoint", state); hasErrors(diags) {
			t.Fatal(diagText(diags))
		}
	}
}

// An environment whose agent was never installed fails the apply after a short wait, with what to
// do about it, and nothing is declared in it.
func TestByocResourcesFailWhenTheAgentNeverEnrolls(t *testing.T) {
	h := newTfHarness(t)
	byocEnvironmentPendingTimeout = 20 * time.Millisecond
	t.Cleanup(func() { byocEnvironmentPendingTimeout = 10 * time.Minute })
	h.fake.addByocEnv("fresh", "PENDING")

	for name, config := range map[string]map[string]interface{}{
		"ybm_amp_byoc_storage_pool": {"environment_id": "fresh", "name": "payments"},
		"ybm_amp_byoc_cluster":      {"environment_id": "fresh", "storage_pool": "payments", "cluster_name": "orders"},
	} {
		_, diags := h.apply(name, tftypes.Value{}, config)
		for _, want := range []string{"timed out after 20ms", "fresh is PENDING", "install_hint"} {
			if !strings.Contains(diagText(diags), want) {
				t.Errorf("%s in a PENDING environment: want %q in: %s", name, want, diagText(diags))
			}
		}
	}
	if desired := h.fake.byoc["fresh"].desired; len(desired) != 0 {
		t.Errorf("resources were declared in an environment without an agent: %v", desiredNames(desired))
	}

	// The short limit is only for PENDING. An environment its agent is bringing up is waited on
	// for as long as an AMP operation may take, here well past the short limit.
	pool := map[string]interface{}{"environment_id": "fresh", "name": "payments"}
	h.fake.setByocState("fresh", "ENROLLING")
	go func() {
		time.Sleep(50 * time.Millisecond)
		h.fake.setByocState("fresh", "PROVISIONING")
		time.Sleep(50 * time.Millisecond)
		h.fake.setByocState("fresh", "READY")
	}()
	state := mustApply(t, h, "ybm_amp_byoc_storage_pool", tftypes.Value{}, pool)
	if diags := h.destroy("ybm_amp_byoc_storage_pool", state); hasErrors(diags) {
		t.Fatal(diagText(diags))
	}

	// One that never becomes READY fails with its state, and is not reported as missing an agent.
	ampOperationTimeout = 150 * time.Millisecond
	t.Cleanup(func() { ampOperationTimeout = 60 * time.Minute })
	h.fake.setByocState("fresh", "ATTESTING")
	_, diags := h.apply("ybm_amp_byoc_storage_pool", tftypes.Value{}, withAttrs(pool, map[string]interface{}{"name": "orders"}))
	for _, want := range []string{"timed out after 150ms", "fresh is ATTESTING, not READY"} {
		if !strings.Contains(diagText(diags), want) {
			t.Errorf("a storage pool in an ATTESTING environment: want %q in: %s", want, diagText(diags))
		}
	}
	if strings.Contains(diagText(diags), "install_hint") || strings.Contains(diagText(diags), "enrolled") {
		t.Errorf("an ATTESTING environment was reported as missing its agent: %s", diagText(diags))
	}
}

func TestAeonPgCreateFailsWhenTheClusterDisappears(t *testing.T) {
	h := newTfHarness(t)
	h.fake.addByocEnv("acme", "READY")
	h.fake.addByocPool("acme", "payments")
	// Another client deletes every cluster as soon as it is written.
	h.fake.afterWrite = func(f *fakeYcp) {
		f.managed["us-east-1"] = withoutAmpSubtree(f.managed["us-east-1"], testAccountID+"/orders")
		f.byoc["acme"].desired = withoutAmpSubtree(f.byoc["acme"].desired, "payments/orders")
	}
	for name, config := range map[string]map[string]interface{}{
		"ybm_amp_cluster":      {"cluster_name": "orders", "region": "us-east-1"},
		"ybm_amp_byoc_cluster": {"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders"},
	} {
		typ := h.resourceType(name)
		p := h.plan(name, tftypes.NewValue(typ, nil), config)
		resp, err := h.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
			TypeName: name, PriorState: dynamic(t, typ, tftypes.NewValue(typ, nil)), PlannedState: dynamic(t, typ, p.planned),
			Config: dynamic(t, typ, tfObject(t, typ, config)),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diagText(resp.Diagnostics), "no longer declared") {
			t.Errorf("%s: create of a cluster that disappeared: %s", name, diagText(resp.Diagnostics))
		}
		if state, _ := resp.NewState.Unmarshal(typ); !state.IsNull() {
			t.Errorf("%s: saved state for a cluster that does not exist: %v", name, state)
		}
	}
}

// An imported endpoint takes allowed_cidrs and pg_settings from the endpoint, so the configuration
// it was created with plans no changes. Later reads follow the state as before.
func TestAmpEndpointImportReadsCidrsAndSettings(t *testing.T) {
	h := newTfHarness(t)
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"})
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
	})
	config := map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "replica", "connectivity_mode": "nlb_external",
		"allowed_cidrs": []string{"10.0.0.0/32", "49.36.48.170/32"},
		"pg_settings":   map[string]string{"statement_timeout": "60s"},
	}
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, config)

	imported := h.importState("ybm_amp_endpoint", "orders/main/replica")
	if got := attrStrings(t, imported, "allowed_cidrs"); fmt.Sprint(got) != "[10.0.0.0/32 49.36.48.170/32]" {
		t.Errorf("imported allowed_cidrs = %v", got)
	}
	if got := attrStringMap(t, imported, "pg_settings"); fmt.Sprint(got) != "map[statement_timeout:60s]" {
		t.Errorf("imported pg_settings = %v", got)
	}
	if strings.Contains(string(h.privateOf(imported)), ampImportedKey) {
		t.Errorf("the import mark is kept after the first read: %s", h.privateOf(imported))
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", imported, config)
	requirePlanNoop(t, h, "ybm_amp_endpoint", h.read("ybm_amp_endpoint", imported), config)

	// An endpoint with neither imports with neither, like a configuration that sets neither.
	bare := map[string]interface{}{"cluster_name": "orders", "endpoint_name": "bare", "connectivity_mode": "nlb_external"}
	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, bare)
	imported = h.importState("ybm_amp_endpoint", "orders/main/bare")
	if got, settings := attrStrings(t, imported, "allowed_cidrs"), attrStringMap(t, imported, "pg_settings"); got != nil || settings != nil {
		t.Errorf("imported allowed_cidrs = %v, pg_settings = %v", got, settings)
	}
	requirePlanNoop(t, h, "ybm_amp_endpoint", imported, bare)
}

// An imported cluster or branch takes its settings and extensions from AMP, so the configuration it
// was created with plans no changes. Until its first apply, the plan does not refuse a configuration
// that lists fewer extensions than the branch has, such as those a fork inherited: an apply keeps them.
func TestAmpImportReadsSettingsAndExtensions(t *testing.T) {
	h := newTfHarness(t)
	clusterConfig := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1",
		"main_branch.pg_settings": map[string]string{"work_mem": "64MB"}, "main_branch.extensions": []string{"vector"}}
	mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, clusterConfig)
	cluster := h.importState("ybm_amp_cluster", "orders")
	if got := attrStringMap(t, cluster, "main_branch.pg_settings"); fmt.Sprint(got) != "map[work_mem:64MB]" {
		t.Errorf("imported main_branch.pg_settings = %v", got)
	}
	if got := attrStrings(t, cluster, "main_branch.extensions"); fmt.Sprint(got) != "[vector]" {
		t.Errorf("imported main_branch.extensions = %v", got)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", cluster, clusterConfig)

	mustApply(t, h, "ybm_amp_endpoint", tftypes.Value{}, map[string]interface{}{
		"cluster_name": "orders", "endpoint_name": "primary", "connectivity_mode": "nlb_external", "role": "read_write", "credentials": creds("Password123#"),
	})
	branchConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "dev",
		"pg_settings": map[string]string{"statement_timeout": "60s"}, "extensions": []string{"postgis", "vector"}}
	mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, branchConfig)
	branch := h.importState("ybm_amp_branch", "orders/dev")
	if got := attrStringMap(t, branch, "pg_settings"); fmt.Sprint(got) != "map[statement_timeout:60s]" {
		t.Errorf("imported pg_settings = %v", got)
	}
	if got := sorted(attrStrings(t, branch, "extensions")); fmt.Sprint(got) != "[postgis vector]" {
		t.Errorf("imported extensions = %v", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", branch, branchConfig)

	// A fork that lists no extensions imports with none, not with those it inherited from its
	// parent, so the plan after the import has no change for them.
	forkConfig := map[string]interface{}{"cluster_name": "orders", "branch_name": "feature", "parent_branch": "dev", "fork_point_lsn": "0/16B3748"}
	mustApply(t, h, "ybm_amp_branch", tftypes.Value{}, forkConfig)
	fork := h.importState("ybm_amp_branch", "orders/feature")
	if got := attrStrings(t, fork, "extensions"); got != nil {
		t.Errorf("imported extensions of a fork that lists none = %v, want unset", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", fork, forkConfig)

	// Listing extensions on it after the import manages them: the apply keeps all the fork's
	// extensions and clears the import mark.
	withVector := withAttrs(forkConfig, map[string]interface{}{"extensions": []string{"vector"}})
	if p := h.plan("ybm_amp_branch", fork, withVector); hasErrors(p.diags) {
		t.Fatalf("plan of an imported fork: %s", diagText(p.diags))
	}
	fork = mustApply(t, h, "ybm_amp_branch", fork, withVector)
	if strings.Contains(string(h.privateOf(fork)), ampImportedKey) {
		t.Errorf("the import mark is kept after an apply: %s", h.privateOf(fork))
	}
	if got := sorted(attrStrings(t, fork, "extensions")); fmt.Sprint(got) != "[vector]" {
		t.Errorf("extensions of the fork after the apply = %v", got)
	}
	if got := fmt.Sprint(managedSpec(t, h, "us-east-1", ampKindBranch, testAccountID+"/orders/feature")["extensions"]); got != "[postgis vector]" && got != "[vector postgis]" {
		t.Errorf("the apply dropped extensions of the fork: %v", got)
	}
	requirePlanNoop(t, h, "ybm_amp_branch", h.read("ybm_amp_branch", fork), withVector)

	// A BYOC cluster, imported by environment, pool and name.
	h.fake.addByocEnv("acme", "READY")
	mustApply(t, h, "ybm_amp_byoc_storage_pool", tftypes.Value{}, map[string]interface{}{"environment_id": "acme", "name": "payments"})
	byocConfig := map[string]interface{}{"environment_id": "acme", "storage_pool": "payments", "cluster_name": "orders",
		"main_branch.pg_settings": map[string]string{"work_mem": "64MB"}}
	mustApply(t, h, "ybm_amp_byoc_cluster", tftypes.Value{}, byocConfig)
	byoc := h.importState("ybm_amp_byoc_cluster", "acme/payments/orders")
	if got := attrStringMap(t, byoc, "main_branch.pg_settings"); fmt.Sprint(got) != "map[work_mem:64MB]" {
		t.Errorf("imported main_branch.pg_settings of the BYOC cluster = %v", got)
	}
	requirePlanNoop(t, h, "ybm_amp_byoc_cluster", byoc, byocConfig)
}

// main_branch is computed, so Terraform alone would keep the prior one when it is removed from the
// configuration. Removing it stops managing the main branch's settings, as removing pg_settings
// does, and a cluster that never set it plans no change.
func TestAmpMainBranchRemoved(t *testing.T) {
	h := newTfHarness(t)
	pool := testAccountID
	config := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1", "main_branch.pg_settings": map[string]string{"work_mem": "32MB"}}
	cluster := mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, config)
	mainID := attrString(t, cluster, "main_branch.id")
	removed := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"}
	p := h.plan("ybm_amp_cluster", cluster, removed)
	if hasErrors(p.diags) || p.requiresReplace || attrString(t, p.planned, "main_branch.id") != mainID ||
		attrStringMap(t, p.planned, "main_branch.pg_settings") != nil {
		t.Errorf("removing main_branch: replace = %v, planned %v, %s", p.requiresReplace, p.planned, diagText(p.diags))
	}
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, removed)
	if spec := managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main"); fmt.Sprint(spec["pg_settings"]) != "map[]" {
		t.Errorf("removing main_branch did not clear its pg_settings: %v", spec["pg_settings"])
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), removed)

	plain := mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, map[string]interface{}{"cluster_name": "billing", "region": "us-east-1"})
	if attrString(t, plain, "main_branch.id") == "" {
		t.Errorf("a cluster without main_branch has no main branch ID: %v", plain)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", plain), map[string]interface{}{"cluster_name": "billing", "region": "us-east-1"})
}

// Leaving extensions unset stops managing them: AMP cannot remove an extension, so the branch keeps
// them, and nothing is refused. This is what removing main_branch, or a branch's extensions, does.
func TestAmpExtensionsUnsetStopsManagingThem(t *testing.T) {
	h := newTfHarness(t)
	pool := testAccountID
	config := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1", "main_branch.extensions": []string{"vector"}}
	cluster := mustApply(t, h, "ybm_amp_cluster", tftypes.Value{}, config)
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, withAttrs(config, map[string]interface{}{"main_branch.extensions": []string{"vector", "postgis"}}))
	removed := map[string]interface{}{"cluster_name": "orders", "region": "us-east-1"}
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, removed)
	if got := attrStrings(t, cluster, "main_branch.extensions"); got != nil {
		t.Errorf("main_branch.extensions after removing main_branch = %v, want unset", got)
	}
	if got := fmt.Sprint(managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main")["extensions"]); got != "[postgis vector]" && got != "[vector postgis]" {
		t.Errorf("the main branch lost its extensions: %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), removed)
	// Setting some again manages those again, and the branch keeps the others.
	again := withAttrs(removed, map[string]interface{}{"main_branch.extensions": []string{"vector"}})
	cluster = mustApply(t, h, "ybm_amp_cluster", cluster, again)
	if got := fmt.Sprint(attrStrings(t, cluster, "main_branch.extensions")); got != "[vector]" {
		t.Errorf("main_branch.extensions = %s, want [vector]", got)
	}
	if got := fmt.Sprint(managedSpec(t, h, "us-east-1", ampKindBranch, pool+"/orders/main")["extensions"]); got != "[postgis vector]" && got != "[vector postgis]" {
		t.Errorf("the main branch lost an extension: %s", got)
	}
	requirePlanNoop(t, h, "ybm_amp_cluster", h.read("ybm_amp_cluster", cluster), again)
}
