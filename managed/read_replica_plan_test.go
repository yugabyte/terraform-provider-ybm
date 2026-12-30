/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// These tests change which regions ybm_read_replicas lists, and their order. Each region has its
// own VPC, zones, endpoint and, on AWS, IOPS, so a value taken from another region shows.

type testReplica struct {
	region, vpc string
	singleZone  bool
	// iops applies to AWS. On the other clouds the API reports none, which is 0 in state.
	iops int
}

var (
	replicaA = testReplica{"ra", "vpc-1", true, 5000}
	replicaB = testReplica{"rb", "vpc-2", false, 7000}
	// replicaNew has the defaults: several zones, and the IOPS the API picks.
	replicaNew = testReplica{"rc", "vpc-3", false, 3000}
)

// replicaConfig configures replicas. Unless full is set, it leaves out every attribute that is
// optional, as a user who relies on the values in state does; vpc is "vpc_id" or "vpc_name".
func replicaConfig(cloud, vpc string, full bool, replicas ...testReplica) map[string]interface{} {
	infos := []map[string]interface{}{}
	for _, r := range replicas {
		node := map[string]interface{}{"num_cores": 4, "disk_size_gb": 100}
		info := map[string]interface{}{"region": r.region, "num_nodes": 1, "num_replicas": 1, "node_config": node}
		if vpc == "vpc_id" {
			info["vpc_id"] = r.vpc
		} else {
			info["vpc_name"] = "name-of-" + r.vpc
		}
		if full {
			info["cloud_type"] = cloud
			info["multi_zone"] = !r.singleZone
			if cloud == "AWS" {
				node["disk_iops"] = r.iops
			}
		}
		infos = append(infos, info)
	}
	return map[string]interface{}{"primary_cluster_id": "c1", "read_replicas_info": infos}
}

// replicaItems returns the attributes of each region, those of node_config included.
func replicaItems(t *testing.T, state tftypes.Value) []map[string]tftypes.Value {
	t.Helper()
	var attrs map[string]tftypes.Value
	var items []tftypes.Value
	if err := state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["read_replicas_info"].As(&items); err != nil {
		t.Fatal(err)
	}
	var out []map[string]tftypes.Value
	for _, item := range items {
		all, node := map[string]tftypes.Value{}, map[string]tftypes.Value{}
		_ = item.As(&all)
		_ = all["node_config"].As(&node)
		merged := map[string]tftypes.Value{}
		for _, m := range []map[string]tftypes.Value{all, node} {
			for k, v := range m {
				merged[k] = v
			}
		}
		out = append(out, merged)
	}
	return out
}

func requireReplicas(t *testing.T, cloud string, state tftypes.Value, want ...testReplica) {
	t.Helper()
	items := replicaItems(t, state)
	if len(items) != len(want) {
		t.Fatalf("%d regions in state, want %d", len(items), len(want))
	}
	for i, r := range want {
		if cloud != "AWS" {
			r.iops = 0
		}
		for name, v := range map[string]interface{}{"region": r.region, "cloud_type": cloud, "vpc_id": r.vpc,
			"vpc_name": "name-of-" + r.vpc, "endpoint": "host-" + r.region, "multi_zone": !r.singleZone, "disk_iops": r.iops} {
			if want := tfValue(t, items[i][name].Type(), v); !items[i][name].Equal(want) {
				t.Errorf("region %d: %s = %v, want %v", i, name, items[i][name], want)
			}
		}
	}
}

func TestReadReplicaRegionChanges(t *testing.T) {
	changes := []struct {
		name          string
		before, after []testReplica
	}{
		{"add first", []testReplica{replicaA}, []testReplica{replicaNew, replicaA}},
		{"add first of three", []testReplica{replicaA, replicaB}, []testReplica{replicaNew, replicaA, replicaB}},
		{"add last", []testReplica{replicaA}, []testReplica{replicaA, replicaNew}},
		{"remove first", []testReplica{replicaA, replicaB}, []testReplica{replicaB}},
		{"remove last", []testReplica{replicaA, replicaB}, []testReplica{replicaA}},
		{"swap", []testReplica{replicaA, replicaB}, []testReplica{replicaB, replicaA}},
		{"replace", []testReplica{replicaA}, []testReplica{replicaNew}},
	}
	for _, cloud := range []string{"AWS", "GCP", "AZURE"} {
		for _, vpc := range []string{"vpc_id", "vpc_name"} {
			for _, extraEndpoints := range []bool{false, true} {
				for _, c := range changes {
					t.Run(fmt.Sprintf("%s %s extra endpoints %v %s", cloud, vpc, extraEndpoints, c.name), func(t *testing.T) {
						api := &fakeReplicaAPI{cloud: cloud, extraEndpoints: extraEndpoints}
						h := newTfHarnessFor(t, api)
						const name = "ybm_read_replicas"
						state := mustApply(t, h, name, tftypes.Value{}, replicaConfig(cloud, vpc, true, c.before...))
						requireReplicas(t, cloud, state, c.before...)
						requirePlanNoop(t, h, name, h.read(name, state), replicaConfig(cloud, vpc, false, c.before...))

						// mustApply fails on an inconsistent result.
						config := replicaConfig(cloud, vpc, false, c.after...)
						state = mustApply(t, h, name, state, config)
						requireReplicas(t, cloud, state, c.after...)
						requirePlanNoop(t, h, name, state, config)
						requirePlanNoop(t, h, name, h.read(name, state), config)

						// The request has IOPS only for the AWS regions that had them.
						for i, r := range c.after {
							iops := api.sent[i].Node.DiskIops
							if cloud != "AWS" || r == replicaNew {
								if iops != nil {
									t.Errorf("%s: sent %d IOPS, want none", r.region, *iops)
								}
							} else if iops == nil || *iops != r.iops {
								t.Errorf("%s: sent IOPS %v, want %d", r.region, iops, r.iops)
							}
						}
					})
				}
			}
		}
	}
}

// An existing region keeps its known values in the plan, except disk_iops on GCP and Azure. A new
// one shows them as unknown.
func TestReadReplicaPlannedValues(t *testing.T) {
	for _, cloud := range []string{"AWS", "GCP", "AZURE"} {
		t.Run(cloud, func(t *testing.T) {
			h := newTfHarnessFor(t, &fakeReplicaAPI{cloud: cloud})
			const name = "ybm_read_replicas"
			state := mustApply(t, h, name, tftypes.Value{}, replicaConfig(cloud, "vpc_id", true, replicaA))
			p := h.plan(name, state, replicaConfig(cloud, "vpc_id", false, replicaNew, replicaA))
			if hasErrors(p.diags) {
				t.Fatal(diagText(p.diags))
			}
			items := replicaItems(t, p.planned)
			for _, attribute := range []string{"vpc_name", "multi_zone", "endpoint", "disk_iops"} {
				if items[0][attribute].IsKnown() {
					t.Errorf("new region: %s is planned as %v, want unknown", attribute, items[0][attribute])
				}
				// The API may choose other IOPS for an existing GCP or Azure region.
				wantKnown := attribute != "disk_iops" || cloud == "AWS"
				if items[1][attribute].IsKnown() != wantKnown {
					t.Errorf("existing region: %s is planned as %v, want known: %v", attribute, items[1][attribute], wantKnown)
				}
			}
		})
	}
}

// A region whose name is not known until apply must not take the values of any region.
func TestReadReplicaUnknownRegion(t *testing.T) {
	h := newTfHarnessFor(t, &fakeReplicaAPI{cloud: "AWS"})
	const name = "ybm_read_replicas"
	state := mustApply(t, h, name, tftypes.Value{}, replicaConfig("AWS", "vpc_id", true, replicaA))
	config := replicaConfig("AWS", "vpc_id", false, replicaA)
	config["read_replicas_info"].([]map[string]interface{})[0]["region"] = unknown{}
	p := h.plan(name, state, config)
	if hasErrors(p.diags) {
		t.Fatal(diagText(p.diags))
	}
	if endpoint := replicaItems(t, p.planned)[0]["endpoint"]; endpoint.IsKnown() {
		t.Errorf("endpoint is planned as %v, want unknown", endpoint)
	}
}

// The API refuses a new VPC for an existing region. The new vpc_id or vpc_name has to reach it, so
// that the user sees why, and the other of the two must not be planned with the old VPC's value.
func TestReadReplicaVpcChange(t *testing.T) {
	const name = "ybm_read_replicas"
	moved := replicaA
	moved.vpc = "vpc-2"
	for _, vpc := range []string{"vpc_id", "vpc_name"} {
		t.Run(vpc, func(t *testing.T) {
			api := &fakeReplicaAPI{cloud: "AWS"}
			h := newTfHarnessFor(t, api)
			state := mustApply(t, h, name, tftypes.Value{}, replicaConfig("AWS", vpc, true, replicaA, replicaB))
			config := replicaConfig("AWS", vpc, true, moved, replicaB)

			p := h.plan(name, state, config)
			if hasErrors(p.diags) {
				t.Fatal(diagText(p.diags))
			}
			other := map[string]string{"vpc_id": "vpc_name", "vpc_name": "vpc_id"}[vpc]
			items := replicaItems(t, p.planned)
			if items[0][other].IsKnown() {
				t.Errorf("%s of the changed region is planned as %v, want unknown", other, items[0][other])
			}
			if !items[1][other].IsKnown() {
				t.Errorf("%s of the unchanged region is planned as unknown", other)
			}

			state, diags := h.apply(name, state, config)
			if !strings.Contains(diagText(diags), "Editing of vpc_id is not supported") {
				t.Errorf("want the API's error, got %q", diagText(diags))
			}
			if sent := api.sent[0].Placement.VpcID; sent != "vpc-2" {
				t.Errorf("sent VPC %s, want vpc-2", sent)
			}
			requireReplicas(t, "AWS", state, replicaA, replicaB)
		})
	}

	// Naming the same VPC the other way changes nothing.
	h := newTfHarnessFor(t, &fakeReplicaAPI{cloud: "AWS"})
	state := mustApply(t, h, name, tftypes.Value{}, replicaConfig("AWS", "vpc_id", true, replicaA))
	requirePlanNoop(t, h, name, state, replicaConfig("AWS", "vpc_name", true, replicaA))
}

// Without cloud_type, read replicas are created in the primary cluster's cloud, the only one the
// API accepts.
func TestReadReplicaCloudTypeUnset(t *testing.T) {
	for _, cloud := range []string{"AWS", "GCP", "AZURE"} {
		t.Run(cloud, func(t *testing.T) {
			h := newTfHarnessFor(t, &fakeReplicaAPI{cloud: cloud})
			const name = "ybm_read_replicas"
			var state tftypes.Value
			for _, replicas := range [][]testReplica{{replicaNew}, {replicaNew, {"rd", "vpc-2", false, 3000}}} {
				config := replicaConfig(cloud, "vpc_id", false, replicas...)
				state = mustApply(t, h, name, state, config)
				requireReplicas(t, cloud, state, replicas...)
				requirePlanNoop(t, h, name, h.read(name, state), config)
			}
		})
	}
}
