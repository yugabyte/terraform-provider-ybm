/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
)

// fakeReplicaAPI is a stateful fake of the API routes that ybm_read_replicas uses, for a primary
// cluster c1 in cloud. The name of VPC x is name-of-x.
type fakeReplicaAPI struct {
	mu       sync.Mutex
	cloud    string
	replicas []fakeReplica
	// extraEndpoints gives every region a second endpoint, listed after its first.
	extraEndpoints bool
	// sent holds the regions of the last create or edit request.
	sent []fakeReplica
}

type fakeReplica struct {
	Placement struct {
		Cloud struct {
			Code   string `json:"code"`
			Region string `json:"region"`
		} `json:"cloud_info"`
		NumNodes    int    `json:"num_nodes"`
		NumReplicas int    `json:"num_replicas"`
		VpcID       string `json:"vpc_id"`
		MultiZone   bool   `json:"multi_zone"`
	} `json:"placement_info"`
	Node struct {
		NumCores   int  `json:"num_cores"`
		MemoryMb   int  `json:"memory_mb"`
		DiskSizeGb int  `json:"disk_size_gb"`
		DiskIops   *int `json:"disk_iops"`
	} `json:"region_node_info"`
}

// edit applies a create or edit request, or returns why the API refuses it.
func (f *fakeReplicaAPI) edit(replicas []fakeReplica) string {
	before := map[string]fakeReplica{}
	for _, r := range f.replicas {
		before[r.Placement.Cloud.Region] = r
	}
	after := append([]fakeReplica{}, replicas...)
	for i, r := range after {
		region := r.Placement.Cloud.Region
		old, exists := before[region]
		switch {
		case r.Placement.Cloud.Code != f.cloud:
			return "Cloud type for read replica cannot be different from the primary cluster, mismatch found in the region: " + region
		case exists && r.Placement.VpcID != old.Placement.VpcID:
			return "Editing of vpc_id is not supported, mismatch found in the region: " + region
		case exists && r.Placement.MultiZone != old.Placement.MultiZone:
			return "Editing of multi zone is not supported, mismatch found in the region: " + region
		case r.Node.DiskIops != nil && f.cloud != "AWS":
			return "Custom disk IOPS are only supported on AWS"
		}
		if r.Node.DiskIops == nil && f.cloud == "AWS" {
			iops := 3000
			after[i].Node.DiskIops = &iops
			if exists {
				after[i].Node.DiskIops = old.Node.DiskIops
			}
		}
	}
	f.replicas = after
	return ""
}

func (f *fakeReplicaAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	type object = map[string]interface{}
	reply := func(status int, body interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	data := func(v interface{}) { reply(http.StatusOK, object{"data": v}) }
	refuse := func(status int, detail string) {
		reply(status, object{"error": object{"detail": detail, "status": status}})
	}
	vpc := func(id string) object {
		return object{"spec": object{"name": "name-of-" + id, "cloud": f.cloud, "region_specs": []object{}}, "info": object{"id": id}}
	}

	path, query := r.URL.Path, r.URL.Query()
	switch {
	case strings.HasSuffix(path, "/account"):
		data(object{"info": object{"id": "acc", "projects": []object{{"info": object{"id": "proj"}}}}})
	case strings.HasSuffix(path, "/supported-node-configurations"):
		if query.Get("cloud") != f.cloud {
			refuse(http.StatusBadRequest, "unexpected cloud: "+r.URL.RawQuery)
			return
		}
		data(object{query.Get("regions"): []object{{"num_cores": 4, "memory_mb": 16384, "included_disk_size_gb": 200}}})
	case strings.HasSuffix(path, "/vpcs"):
		data([]object{vpc(strings.TrimPrefix(query.Get("name"), "name-of-"))})
	case strings.Contains(path, "/vpcs/"):
		data(vpc(path[strings.LastIndex(path, "/")+1:]))
	case strings.HasSuffix(path, "/clusters/c1"):
		node := object{"num_cores": 4, "memory_mb": 16384, "disk_size_gb": 100}
		data(object{
			"spec": object{
				"name":          "c",
				"software_info": object{"track_id": "t1"},
				"cluster_info": object{"cluster_tier": "PAID", "cluster_type": "SYNCHRONOUS", "num_nodes": 1,
					"fault_tolerance": "NONE", "num_faults_to_tolerate": 0, "is_production": true, "version": 1, "node_info": node},
				"cluster_region_info": []object{{"placement_info": object{"cloud_info": object{"code": f.cloud, "region": "primary"},
					"num_nodes": 1, "vpc_id": "vpc-1"}, "node_info": node}},
			},
			"info": object{"id": "c1", "state": "ACTIVE", "project_id": "proj", "is_asymmetric_geo": false,
				"cluster_region_info_details": []object{}, "endpoints": object{}, "pg_parity_status": "DISABLED",
				"metadata": object{"created_on": "", "updated_on": ""}},
		})
	case strings.HasSuffix(path, "/read-replicas"):
		if r.Method != http.MethodGet {
			f.sent = nil
			if err := json.NewDecoder(r.Body).Decode(&f.sent); err != nil {
				refuse(http.StatusBadRequest, err.Error())
				return
			}
			if refusal := f.edit(f.sent); refusal != "" {
				refuse(http.StatusBadRequest, refusal)
				return
			}
		}
		endpoints := []object{}
		for _, replica := range f.replicas {
			region := replica.Placement.Cloud.Region
			endpoints = append(endpoints, object{"id": region, "region": region, "host": "host-" + region, "accessibility_type": "PRIVATE"})
			if f.extraEndpoints {
				endpoints = append(endpoints, object{"id": region + "-public", "region": region, "host": "public-" + region, "accessibility_type": "PUBLIC"})
			}
		}
		data(object{"spec": f.replicas, "info": object{"endpoints": endpoints}})
	default:
		refuse(http.StatusNotFound, "no route "+r.Method+" "+path)
	}
}
