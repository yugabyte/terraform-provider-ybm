/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// These tests drive ybm_cluster and ybm_read_replicas through the provider protocol, as Terraform
// does, against a fake of the API that applies its disk IOPS rules.

// diskKind configures one of the two resources that have disk IOPS.
type diskKind struct {
	resource, list string
	config         func(cloud string, regions ...diskRegion) map[string]interface{}
}

// diskRegion is a configured region: iops is nil when disk_iops is not set.
type diskRegion struct {
	name  string
	nodes int
	cores int
	iops  interface{}
}

var diskKinds = map[string]diskKind{
	"cluster": {"ybm_cluster", "cluster_region_info", func(cloud string, regions ...diskRegion) map[string]interface{} {
		infos := []map[string]interface{}{}
		for _, r := range regions {
			infos = append(infos, map[string]interface{}{"region": r.name, "num_nodes": r.nodes, "num_cores": r.cores,
				"disk_size_gb": 100, "disk_iops": r.iops, "vpc_id": "vpc-1"})
		}
		return map[string]interface{}{"cluster_name": "c", "cloud_type": cloud, "cluster_type": "SYNCHRONOUS",
			"cluster_tier": "PAID", "fault_tolerance": "NONE", "cluster_region_info": infos,
			"credentials": map[string]interface{}{"username": "u", "password": "p"}}
	}},
	"read replicas": {"ybm_read_replicas", "read_replicas_info", func(cloud string, regions ...diskRegion) map[string]interface{} {
		infos := []map[string]interface{}{}
		for _, r := range regions {
			infos = append(infos, map[string]interface{}{"cloud_type": cloud, "region": r.name, "num_nodes": r.nodes,
				"num_replicas": r.nodes, "vpc_id": "vpc-1",
				"node_config": map[string]interface{}{"num_cores": r.cores, "disk_size_gb": 100, "disk_iops": r.iops}})
		}
		return map[string]interface{}{"primary_cluster_id": "c1", "read_replicas_info": infos}
	}},
}

// eachDiskKind runs a test for clusters and read replicas on each of the clouds.
func eachDiskKind(t *testing.T, clouds []string, test func(t *testing.T, k diskKind, cloud string)) {
	for name, k := range diskKinds {
		for _, cloud := range clouds {
			t.Run(name+" "+cloud, func(t *testing.T) { test(t, k, cloud) })
		}
	}
}

var gcpAndAzure = []string{"GCP", "AZURE"}

// iopsValues returns the disk_iops of each region of a plan or state, in order.
func (k diskKind) iopsValues(t *testing.T, value tftypes.Value) []tftypes.Value {
	t.Helper()
	as := func(v tftypes.Value, target interface{}) {
		t.Helper()
		if err := v.As(target); err != nil {
			t.Fatal(err)
		}
	}
	var attrs map[string]tftypes.Value
	var items, out []tftypes.Value
	as(value, &attrs)
	as(attrs[k.list], &items)
	for _, item := range items {
		var region map[string]tftypes.Value
		as(item, &region)
		if node, ok := region["node_config"]; ok {
			as(node, &region)
		}
		out = append(out, region["disk_iops"])
	}
	return out
}

// stateIops returns the disk IOPS in state for each region, in order.
func (k diskKind) stateIops(t *testing.T, state tftypes.Value) []int64 {
	t.Helper()
	var out []int64
	for _, v := range k.iopsValues(t, state) {
		if v.IsNull() || !v.IsKnown() {
			t.Fatalf("disk_iops = %v, want a known value", v)
		}
		var iops big.Float
		if err := v.As(&iops); err != nil {
			t.Fatal(err)
		}
		n, _ := iops.Int64()
		out = append(out, n)
	}
	return out
}

func (k diskKind) requireIops(t *testing.T, state tftypes.Value, want ...int64) {
	t.Helper()
	if got := k.stateIops(t, state); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("disk_iops in state = %v, want %v", got, want)
	}
}

// requireSent checks the disk IOPS in the last create or edit request, "" for none.
func requireSent(t *testing.T, api *fakeDiskAPI, want string) {
	t.Helper()
	sent := api.lastWrite()
	if want == "" {
		if strings.Contains(sent, "disk_iops") {
			t.Fatalf("request has disk IOPS: %s", sent)
		}
		return
	}
	if !strings.Contains(sent, `"disk_iops":`+want) {
		t.Fatalf("request lacks disk IOPS %s: %s", want, sent)
	}
}

// A cluster that never set disk_iops must keep working when the API starts to report 4500 IOPS,
// which no user could set, whether or not customers may set IOPS.
func TestDiskIopsUnsetWhenTheAPIRecords4500(t *testing.T) {
	for _, customIops := range []bool{false, true} {
		eachDiskKind(t, gcpAndAzure, func(t *testing.T, k diskKind, cloud string) {
			api := &fakeDiskAPI{cloud: cloud, customIops: customIops}
			h := newTfHarnessFor(t, api)
			config := k.config(cloud, diskRegion{"ra", 1, 4, nil})
			state := mustApply(t, h, k.resource, tftypes.Value{}, config)
			k.requireIops(t, state, 0)
			requireSent(t, api, "")

			api.recordIops(4500)
			state = h.read(k.resource, state)
			k.requireIops(t, state, 4500)
			requirePlanNoop(t, h, k.resource, state, config)

			scaled := k.config(cloud, diskRegion{"ra", 2, 4, nil})
			state = mustApply(t, h, k.resource, state, scaled)
			k.requireIops(t, state, 4500)
			requireSent(t, api, "")
			requirePlanNoop(t, h, k.resource, state, scaled)

			// A region added after another is planned without its IOPS.
			two := k.config(cloud, diskRegion{"ra", 2, 4, nil}, diskRegion{"rb", 1, 4, nil})
			state = mustApply(t, h, k.resource, state, two)
			k.requireIops(t, state, 4500, 4500)
			requireSent(t, api, "")
			requirePlanNoop(t, h, k.resource, state, two)
		})
	}
}

// A region added in front of another must not request the other region's IOPS.
func TestDiskIopsOfARegionAddedFirst(t *testing.T) {
	eachDiskKind(t, gcpAndAzure, func(t *testing.T, k diskKind, cloud string) {
		api := &fakeDiskAPI{cloud: cloud, customIops: true, newIops: iopsOf(4500)}
		h := newTfHarnessFor(t, api)
		state := mustApply(t, h, k.resource, tftypes.Value{}, k.config(cloud, diskRegion{"ra", 1, 4, 5000}))
		p := h.plan(k.resource, state, k.config(cloud, diskRegion{"rb", 1, 4, nil}, diskRegion{"ra", 1, 4, 5000}))
		if hasErrors(p.diags) {
			t.Fatal(diagText(p.diags))
		}
		if iops := k.iopsValues(t, p.planned)[0]; iops.IsKnown() {
			t.Fatalf("disk_iops of the new region is planned as %v, want unknown", iops)
		}
	})
}

// Disks without configurable IOPS report none, which state keeps as 0 and requests leave out.
func TestDiskIopsNull(t *testing.T) {
	eachDiskKind(t, gcpAndAzure, func(t *testing.T, k diskKind, cloud string) {
		api := &fakeDiskAPI{cloud: cloud, customIops: true}
		h := newTfHarnessFor(t, api)
		var state tftypes.Value
		// disk_iops = 0 is what a configuration generated by an import has.
		for i, iops := range []interface{}{nil, nil, 0, 0} {
			config := k.config(cloud, diskRegion{"ra", i + 1, 4, iops})
			state = mustApply(t, h, k.resource, state, config)
			k.requireIops(t, state, 0)
			requireSent(t, api, "")
			requirePlanNoop(t, h, k.resource, h.read(k.resource, state), config)
		}
		// A resize can move the node to a disk that has IOPS.
		api.newIops = iopsOf(4500)
		config := k.config(cloud, diskRegion{"ra", 4, 8, nil})
		state = mustApply(t, h, k.resource, state, config)
		k.requireIops(t, state, 4500)
		requirePlanNoop(t, h, k.resource, state, config)

	})
}

// disk_iops = 0 cannot hold once the API reports IOPS. The apply has to say so, not fail.
func TestDiskIopsConfiguredAsZeroWarns(t *testing.T) {
	eachDiskKind(t, gcpAndAzure, func(t *testing.T, k diskKind, cloud string) {
		api := &fakeDiskAPI{cloud: cloud, newIops: iopsOf(4500)}
		h := newTfHarnessFor(t, api)
		config := k.config(cloud, diskRegion{"ra", 1, 4, 0})
		var state tftypes.Value
		for _, step := range []string{"create", "update"} {
			applied, diags := h.apply(k.resource, state, config)
			if hasErrors(diags) || !strings.Contains(diagText(diags), "Remove disk_iops from the configuration") {
				t.Fatalf("%s: want only a warning, got %s", step, diagText(diags))
			}
			state = h.read(k.resource, applied)
			k.requireIops(t, state, 4500)
		}
		requirePlanNoop(t, h, k.resource, state, k.config(cloud, diskRegion{"ra", 1, 4, nil}))
	})
}

func TestDiskIopsSetOnGcpAndAzure(t *testing.T) {
	eachDiskKind(t, gcpAndAzure, func(t *testing.T, k diskKind, cloud string) {
		api := &fakeDiskAPI{cloud: cloud, customIops: true, newIops: iopsOf(4500)}
		h := newTfHarnessFor(t, api)
		state := mustApply(t, h, k.resource, tftypes.Value{}, k.config(cloud, diskRegion{"ra", 1, 4, nil}))

		// The 4500 the API reports is accepted back, here from a generated configuration.
		state = mustApply(t, h, k.resource, state, k.config(cloud, diskRegion{"ra", 2, 4, 4500}))
		requireSent(t, api, "4500")

		config := k.config(cloud, diskRegion{"ra", 2, 4, 6000})
		state = mustApply(t, h, k.resource, state, config)
		k.requireIops(t, state, 6000)
		requireSent(t, api, "6000")
		requirePlanNoop(t, h, k.resource, h.read(k.resource, state), config)

		writes := len(api.writes)
		for _, bad := range []int{4500, 6500, 2000, 161000} {
			_, diags := h.apply(k.resource, state, k.config(cloud, diskRegion{"ra", 2, 4, bad}))
			if !hasErrors(diags) || !strings.Contains(diagText(diags), "Invalid disk IOPS in ra") {
				t.Errorf("disk_iops = %d: got %q", bad, diagText(diags))
			}
		}
		if len(api.writes) != writes {
			t.Error("invalid disk IOPS were sent to the API")
		}

		// Removing disk_iops keeps the IOPS.
		config = k.config(cloud, diskRegion{"ra", 3, 4, nil})
		state = mustApply(t, h, k.resource, state, config)
		k.requireIops(t, state, 6000)
		requireSent(t, api, "")
		requirePlanNoop(t, h, k.resource, state, config)
	})
}

// While custom IOPS are off, the API refuses any IOPS but the ones a node has. Older versions of it
// ignore them for existing nodes instead. Both must reach the user.
func TestDiskIopsNotEnabled(t *testing.T) {
	eachDiskKind(t, gcpAndAzure, func(t *testing.T, k diskKind, cloud string) {
		api := &fakeDiskAPI{cloud: cloud, newIops: iopsOf(4500)}
		h := newTfHarnessFor(t, api)
		custom := k.config(cloud, diskRegion{"ra", 1, 4, 5000})
		if _, diags := h.apply(k.resource, tftypes.Value{}, custom); !hasErrors(diags) || !strings.Contains(diagText(diags), "are not enabled for this account") {
			t.Fatalf("create: want the API's error, got %q", diagText(diags))
		}
		unset := k.config(cloud, diskRegion{"ra", 1, 4, nil})
		state := mustApply(t, h, k.resource, tftypes.Value{}, unset)
		mustApply(t, h, k.resource, state, k.config(cloud, diskRegion{"ra", 1, 4, 4500}))

		// The API refuses the whole edit, so the node count does not change either.
		_, diags := h.apply(k.resource, state, k.config(cloud, diskRegion{"ra", 2, 4, 5000}))
		if !hasErrors(diags) || !strings.Contains(diagText(diags), "are not enabled for this account") {
			t.Fatalf("update: want the API's error, got %q", diagText(diags))
		}
		requirePlanNoop(t, h, k.resource, h.read(k.resource, state), unset)

		api.ignoresIops = true
		state, diags = h.apply(k.resource, state, custom)
		if !hasErrors(diags) || !strings.Contains(diagText(diags), "5000 was requested, but YugabyteDB Aeon kept 4500") {
			t.Fatalf("update: got %q", diagText(diags))
		}
		k.requireIops(t, state, 4500)
		requirePlanNoop(t, h, k.resource, state, unset)
	})
}

// A read replica without cloud_type is in the primary cluster's cloud, whose rules apply.
func TestDiskIopsWithoutCloudType(t *testing.T) {
	k := diskKinds["read replicas"]
	for _, cloud := range gcpAndAzure {
		t.Run(cloud, func(t *testing.T) {
			api := &fakeDiskAPI{cloud: cloud, customIops: true, newIops: iopsOf(4500)}
			h := newTfHarnessFor(t, api)
			config := func(regions ...diskRegion) map[string]interface{} {
				c := k.config(cloud, regions...)
				for _, info := range c["read_replicas_info"].([]map[string]interface{}) {
					delete(info, "cloud_type")
				}
				return c
			}
			requireRefused := func(state tftypes.Value, c map[string]interface{}, region string) {
				t.Helper()
				writes := len(api.writes)
				if _, diags := h.apply(k.resource, state, c); !strings.Contains(diagText(diags), "Invalid disk IOPS in "+region) {
					t.Errorf("got %q", diagText(diags))
				}
				if len(api.writes) != writes {
					t.Errorf("sent %s", api.lastWrite())
				}
			}
			ra := diskRegion{"ra", 1, 4, 5000}
			for _, bad := range []int{4500, 161000} {
				requireRefused(tftypes.Value{}, config(diskRegion{"ra", 1, 4, bad}), "ra")
			}
			state := mustApply(t, h, k.resource, tftypes.Value{}, config(ra))
			for _, bad := range []int{4500, 161000} {
				requireRefused(state, config(ra, diskRegion{"rb", 1, 4, bad}), "rb")
			}
			k.requireIops(t, state, 5000)
		})
	}
}

// AWS keeps its rules: IOPS are always reported, and read replicas are checked only by the API.
func TestDiskIopsOnAws(t *testing.T) {
	eachDiskKind(t, []string{"AWS"}, func(t *testing.T, k diskKind, cloud string) {
		api := &fakeDiskAPI{cloud: cloud}
		h := newTfHarnessFor(t, api)
		state := mustApply(t, h, k.resource, tftypes.Value{}, k.config(cloud, diskRegion{"ra", 1, 4, nil}))
		k.requireIops(t, state, 3000)
		requireSent(t, api, "")
		state = mustApply(t, h, k.resource, state, k.config(cloud, diskRegion{"ra", 1, 4, 5000}))
		k.requireIops(t, state, 5000)

		config := k.config(cloud, diskRegion{"ra", 2, 4, nil})
		state = mustApply(t, h, k.resource, state, config)
		k.requireIops(t, state, 5000)
		requirePlanNoop(t, h, k.resource, state, config)
		if k.resource == "ybm_read_replicas" {
			// planReadReplicasByRegion plans the prior value, so it is sent again.
			requireSent(t, api, "5000")
			return
		}
		requireSent(t, api, "")
		for _, bad := range []int{0, 4500, 17000} {
			if _, diags := h.apply(k.resource, state, k.config(cloud, diskRegion{"ra", 2, 4, bad})); !strings.Contains(diagText(diags), "Invalid disk IOPS in ra") {
				t.Errorf("disk_iops = %d: got %q", bad, diagText(diags))
			}
		}
	})
}

// The deprecated node_config sets the disk IOPS of every region.
func TestDiskIopsInNodeConfig(t *testing.T) {
	api := &fakeDiskAPI{cloud: "GCP", customIops: true, newIops: iopsOf(4500)}
	h := newTfHarnessFor(t, api)
	k := diskKinds["cluster"]
	config := func(iops interface{}, nodes int) map[string]interface{} {
		c := k.config("GCP")
		c["cluster_region_info"] = []map[string]interface{}{{"region": "ra", "num_nodes": nodes, "vpc_id": "vpc-1"}}
		c["node_config"] = map[string]interface{}{"num_cores": 4, "disk_size_gb": 100, "disk_iops": iops}
		return c
	}
	state := mustApply(t, h, k.resource, tftypes.Value{}, config(nil, 1))
	k.requireIops(t, state, 4500)
	requireSent(t, api, "")
	state = mustApply(t, h, k.resource, state, config(4500, 2))
	state = mustApply(t, h, k.resource, state, config(5000, 2))
	k.requireIops(t, state, 5000)
	requireSent(t, api, "5000")
	if _, diags := h.apply(k.resource, state, config(4500, 2)); !strings.Contains(diagText(diags), "Invalid disk IOPS") {
		t.Errorf("disk_iops = 4500: got %q", diagText(diags))
	}
}
