/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// fakeDiskAPI is a stateful fake of the YBM cluster and read replica routes. It applies the API's
// disk IOPS rules: a region that sends no IOPS keeps the IOPS it has, IOPS that do not change are
// not checked, and GCP and Azure take IOPS only on disks that support them.
type fakeDiskAPI struct {
	mu    sync.Mutex
	cloud string
	// customIops is the server setting that lets customers set IOPS on GCP and Azure.
	customIops bool
	// ignoresIops makes the API keep the IOPS of an existing node without refusing other ones, while
	// customIops is off, as older versions of the API do.
	ignoresIops bool
	// newIops is the IOPS recorded for a node that has none: nil for disks without configurable
	// IOPS (GCP PD-SSD, Azure Premium SSD v1).
	newIops  *int
	regions  []fakeDiskRegion
	replicas []fakeDiskRegion
	// writes holds the body of each create and edit request.
	writes []string
}

type fakeDiskRegion struct {
	name                   string
	nodes, cores, disk     int
	iops                   *int
	isDefault, isPreferred bool
}

func iopsOf(v int) *int { return &v }

// recordIops does what the server's migration does: every node without IOPS gets newIops.
func (f *fakeDiskAPI) recordIops(v int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.newIops = iopsOf(v)
	for _, list := range [][]fakeDiskRegion{f.regions, f.replicas} {
		for i := range list {
			if list[i].iops == nil {
				list[i].iops = iopsOf(v)
			}
		}
	}
}

func (f *fakeDiskAPI) lastWrite() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.writes) == 0 {
		return ""
	}
	return f.writes[len(f.writes)-1]
}

// resolveIops returns the IOPS a region gets, or why the API refuses the request.
func (f *fakeDiskAPI) resolveIops(requested, existing *int) (*int, string) {
	if f.cloud == "AWS" {
		if requested != nil {
			return requested, ""
		}
		if existing != nil {
			return existing, ""
		}
		return iopsOf(3000), ""
	}
	if !f.customIops {
		if requested != nil && (existing == nil || *existing != *requested) && !(existing != nil && f.ignoresIops) {
			name := map[string]string{"GCP": "GCP", "AZURE": "Azure"}[f.cloud]
			return nil, fmt.Sprintf("Custom disk IOPS on %s are not enabled for this account", name)
		}
		if existing != nil {
			return existing, ""
		}
		return f.newIops, ""
	}
	if existing == nil && f.newIops == nil {
		if requested != nil {
			return nil, "Disk IOPS can only be set on instance types that use Hyperdisk Balanced disks; n2-standard-4 does not"
		}
		return nil, ""
	}
	if requested == nil {
		if existing != nil {
			return existing, ""
		}
		return f.newIops, ""
	}
	if (existing == nil || *existing != *requested) && *requested%1000 != 0 {
		return nil, "Disk IOPS must be a multiple of 1000"
	}
	return requested, ""
}

type fakeNodeInfo struct {
	NumCores   int  `json:"num_cores"`
	MemoryMb   int  `json:"memory_mb"`
	DiskSizeGb int  `json:"disk_size_gb"`
	DiskIops   *int `json:"disk_iops"`
}

type fakeRegionSpec struct {
	PlacementInfo struct {
		CloudInfo struct {
			Region string `json:"region"`
		} `json:"cloud_info"`
		NumNodes int `json:"num_nodes"`
	} `json:"placement_info"`
	NodeInfo       *fakeNodeInfo `json:"node_info"`
	RegionNodeInfo *fakeNodeInfo `json:"region_node_info"`
	IsDefault      bool          `json:"is_default"`
	IsAffinitized  bool          `json:"is_affinitized"`
}

// store applies the regions of a create or edit request.
func (f *fakeDiskAPI) store(specs []fakeRegionSpec, before []fakeDiskRegion) ([]fakeDiskRegion, string) {
	var after []fakeDiskRegion
	for _, s := range specs {
		node := s.NodeInfo
		if node == nil {
			node = s.RegionNodeInfo
		}
		name := s.PlacementInfo.CloudInfo.Region
		var existing *int
		for _, r := range before {
			if r.name == name {
				existing = r.iops
			}
		}
		iops, refusal := f.resolveIops(node.DiskIops, existing)
		if refusal != "" {
			return nil, refusal
		}
		after = append(after, fakeDiskRegion{name: name, nodes: s.PlacementInfo.NumNodes, cores: node.NumCores,
			disk: node.DiskSizeGb, iops: iops, isDefault: s.IsDefault, isPreferred: s.IsAffinitized})
	}
	return after, ""
}

type fakeJSON = map[string]interface{}

func (f *fakeDiskAPI) placement(r fakeDiskRegion) fakeJSON {
	return fakeJSON{"cloud_info": fakeJSON{"code": f.cloud, "region": r.name}, "num_nodes": r.nodes,
		"num_replicas": r.nodes, "multi_zone": true, "vpc_id": "vpc-1"}
}

func (r fakeDiskRegion) nodeInfo() fakeNodeInfo {
	return fakeNodeInfo{NumCores: r.cores, MemoryMb: r.cores * 4096, DiskSizeGb: r.disk, DiskIops: r.iops}
}

func (f *fakeDiskAPI) clusterData() fakeJSON {
	primary := f.regions
	if len(primary) == 0 {
		// Read replicas need a primary cluster, whatever it looks like.
		primary = []fakeDiskRegion{{name: "primary", nodes: 1, cores: 4, disk: 100}}
	}
	regions, details, total := []fakeJSON{}, []fakeJSON{}, 0
	for _, r := range primary {
		total += r.nodes
		regions = append(regions, fakeJSON{"placement_info": f.placement(r), "node_info": r.nodeInfo(),
			"is_default": r.isDefault, "is_affinitized": r.isPreferred, "accessibility_types": []string{"PRIVATE"}})
		details = append(details, fakeJSON{"region": r.name, "id": r.name, "backup_region": false})
	}
	return fakeJSON{
		"spec": fakeJSON{
			"name":          "c",
			"software_info": fakeJSON{"track_id": "t1"},
			"cluster_info": fakeJSON{"cluster_tier": "PAID", "cluster_type": "SYNCHRONOUS", "num_nodes": total,
				"fault_tolerance": "NONE", "num_faults_to_tolerate": 0, "is_production": true, "version": 1,
				"node_info": primary[0].nodeInfo()},
			"cluster_region_info": regions,
		},
		"info": fakeJSON{"id": "c1", "state": "ACTIVE", "project_id": "proj", "is_asymmetric_geo": false,
			"cluster_region_info_details": details, "endpoints": fakeJSON{}, "pg_parity_status": "DISABLED",
			"metadata": fakeJSON{"created_on": "", "updated_on": ""}},
	}
}

func (f *fakeDiskAPI) replicaData() fakeJSON {
	specs, endpoints := []fakeJSON{}, []fakeJSON{}
	for _, r := range f.replicas {
		specs = append(specs, fakeJSON{"placement_info": f.placement(r), "region_node_info": r.nodeInfo()})
		endpoints = append(endpoints, fakeJSON{"id": r.name, "region": r.name, "host": "host-" + r.name, "accessibility_type": "PRIVATE"})
	}
	return fakeJSON{"spec": specs, "info": fakeJSON{"endpoints": endpoints}}
}

func (f *fakeDiskAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, body interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	data := func(v interface{}) { reply(http.StatusOK, fakeJSON{"data": v}) }
	refuse := func(status int, detail string) {
		reply(status, fakeJSON{"error": fakeJSON{"detail": detail, "status": status}})
	}
	// write stores the regions a create or edit request asks for in dst.
	write := func(dst *[]fakeDiskRegion, regions func(raw json.RawMessage) ([]fakeRegionSpec, error)) bool {
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			refuse(http.StatusBadRequest, err.Error())
			return false
		}
		f.writes = append(f.writes, string(raw))
		specs, err := regions(raw)
		if err != nil {
			refuse(http.StatusBadRequest, err.Error())
			return false
		}
		after, refusal := f.store(specs, *dst)
		if refusal != "" {
			refuse(http.StatusBadRequest, refusal)
			return false
		}
		*dst = after
		return true
	}

	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/account"):
		data(fakeJSON{"info": fakeJSON{"id": "acc", "projects": []fakeJSON{{"info": fakeJSON{"id": "proj"}}}}})
	case strings.HasSuffix(path, "/supported-node-configurations"):
		configs := []fakeJSON{}
		for _, cores := range []int{2, 4, 8} {
			configs = append(configs, fakeJSON{"num_cores": cores, "memory_mb": cores * 4096, "included_disk_size_gb": 50 * cores})
		}
		data(fakeJSON{r.URL.Query().Get("regions"): configs})
	case strings.HasSuffix(path, "/software-tracks"):
		data([]fakeJSON{{"spec": fakeJSON{"name": "Stable"}, "info": fakeJSON{"id": "t1"}}})
	case strings.Contains(path, "/software-tracks/"):
		data(fakeJSON{"spec": fakeJSON{"name": "Stable"}, "info": fakeJSON{"id": "t1"}})
	case strings.HasSuffix(path, "/connection-certificate"):
		data("cert")
	case strings.HasSuffix(path, "/cmks"):
		reply(http.StatusOK, fakeJSON{})
	case strings.HasSuffix(path, "/tasks"):
		data([]fakeJSON{{"info": fakeJSON{"id": "task", "state": "SUCCEEDED"}}})
	case strings.HasSuffix(path, "/backup-schedules"):
		data([]fakeJSON{{"info": fakeJSON{"id": "sched"}, "spec": fakeJSON{"description": "", "retention_period_in_days": 8, "state": "ACTIVE"}}})
	case strings.Contains(path, "/vpcs"):
		vpc := fakeJSON{"spec": fakeJSON{"name": "vpc", "cloud": f.cloud, "region_specs": []fakeJSON{}}, "info": fakeJSON{"id": "vpc-1"}}
		if strings.HasSuffix(path, "/vpcs") {
			data([]fakeJSON{vpc})
			return
		}
		data(vpc)
	case strings.HasSuffix(path, "/read-replicas"):
		if r.Method != http.MethodGet && !write(&f.replicas, func(raw json.RawMessage) (specs []fakeRegionSpec, err error) {
			return specs, json.Unmarshal(raw, &specs)
		}) {
			return
		}
		data(f.replicaData())
	case strings.HasSuffix(path, "/clusters"), strings.HasSuffix(path, "/clusters/c1"):
		if r.Method != http.MethodGet && !write(&f.regions, func(raw json.RawMessage) ([]fakeRegionSpec, error) {
			// A create request nests the spec that an edit request sends directly.
			var body struct {
				ClusterSpec struct {
					Regions []fakeRegionSpec `json:"cluster_region_info"`
				} `json:"cluster_spec"`
				Regions []fakeRegionSpec `json:"cluster_region_info"`
			}
			err := json.Unmarshal(raw, &body)
			return append(body.ClusterSpec.Regions, body.Regions...), err
		}) {
			return
		}
		data(f.clusterData())
	default:
		refuse(http.StatusNotFound, fmt.Sprintf("no route %s %s", r.Method, path))
	}
}
