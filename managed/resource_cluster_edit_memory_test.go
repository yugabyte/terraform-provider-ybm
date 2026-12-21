/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

// fakeNodeSizes serves the cluster and node size routes that createClusterSpec calls. The cluster
// runs on n2-standard-8 in us-east1, while the account's sizes for new clusters in us-east1 are
// c4, as with a regional instance type override.
type fakeNodeSizes struct {
	mu       sync.Mutex
	requests []string
}

const (
	n2Standard8MemoryMb  = 32768
	n2Standard16MemoryMb = 65536
	c4Standard8MemoryMb  = 30720
	c4Standard16MemoryMb = 61440
)

func (f *fakeNodeSizes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.URL.Path)
	f.mu.Unlock()

	sizes := func(eight, sixteen int32) map[string]interface{} {
		return map[string]interface{}{"data": map[string]interface{}{
			"us-east1": []map[string]interface{}{
				{"num_cores": 8, "memory_mb": eight, "included_disk_size_gb": 50},
				{"num_cores": 16, "memory_mb": sixteen, "included_disk_size_gb": 50},
			},
		}}
	}
	var body interface{}
	switch {
	case strings.HasSuffix(r.URL.Path, "/clusters/cluster-1/supported-node-configurations"):
		body = sizes(n2Standard8MemoryMb, n2Standard16MemoryMb)
	case strings.HasSuffix(r.URL.Path, "/clusters/supported-node-configurations"):
		body = sizes(c4Standard8MemoryMb, c4Standard16MemoryMb)
	case strings.HasSuffix(r.URL.Path, "/clusters/cluster-1"):
		nodeInfo := map[string]interface{}{"num_cores": 8, "memory_mb": n2Standard8MemoryMb, "disk_size_gb": 200}
		body = map[string]interface{}{"data": map[string]interface{}{
			"spec": map[string]interface{}{
				"name":          "gprd",
				"cluster_info":  map[string]interface{}{"cluster_tier": "PAID", "num_nodes": 3, "fault_tolerance": "ZONE", "is_production": true, "node_info": nodeInfo},
				"software_info": map[string]interface{}{},
				"cluster_region_info": []map[string]interface{}{{
					"placement_info": map[string]interface{}{"cloud_info": map[string]interface{}{"code": "GCP", "region": "us-east1"}, "num_nodes": 3},
					"node_info":      nodeInfo,
				}},
			},
			"info": map[string]interface{}{},
		}}
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeNodeSizes) called(suffix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.requests {
		if strings.HasSuffix(p, suffix) {
			return true
		}
	}
	return false
}

func newFakeNodeSizesClient(t *testing.T) (*fakeNodeSizes, *openapiclient.APIClient) {
	t.Helper()
	fake := &fakeNodeSizes{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	cfg := openapiclient.NewConfiguration()
	cfg.Host = u.Host
	cfg.Scheme = "http"
	return fake, openapiclient.NewAPIClient(cfg)
}

// gcpCluster returns a one-region GCP cluster in us-east1 with numCores cores per node.
func gcpCluster(numCores int64) Cluster {
	return Cluster{
		ClusterID:           types.StringValue("cluster-1"),
		ClusterName:         types.StringValue("gprd"),
		CloudType:           types.StringValue("GCP"),
		ClusterType:         types.StringValue("SYNCHRONOUS"),
		ClusterTier:         types.StringValue("PAID"),
		FaultTolerance:      types.StringValue("ZONE"),
		NumFaultsToTolerate: types.Int64Unknown(),
		DatabaseTrack:       types.StringUnknown(),
		ClusterVersion:      types.StringValue("3"),
		ClusterRegionInfo: []RegionInfo{{
			Region:       types.StringValue("us-east1"),
			NumNodes:     types.Int64Value(3),
			NumCores:     types.Int64Value(numCores),
			DiskSizeGb:   types.Int64Value(200),
			DiskIops:     types.Int64Null(),
			PublicAccess: types.BoolValue(true),
			IsDefault:    types.BoolValue(true),
		}},
	}
}

func specMemoryMb(t *testing.T, spec *openapiclient.ClusterSpec) int32 {
	t.Helper()
	regions := spec.GetClusterRegionInfo()
	if len(regions) != 1 {
		t.Fatalf("spec has %d regions, want 1", len(regions))
	}
	return regions[0].GetNodeInfo().MemoryMb
}

func TestEditKeepsClusterMemoryWhenCoresDoNotChange(t *testing.T) {
	fake, client := newFakeNodeSizesClient(t)
	spec, ok, msg := createClusterSpec(context.Background(), client, "account-1", "project-1", gcpCluster(8), gcpCluster(8), true)
	if !ok {
		t.Fatalf("createClusterSpec failed: %s", msg)
	}
	if got := specMemoryMb(t, spec); got != n2Standard8MemoryMb {
		t.Errorf("memory = %d, want the cluster's current %d, not the account's c4 size", got, n2Standard8MemoryMb)
	}
	if fake.called("/clusters/supported-node-configurations") {
		t.Error("edit asked for the account's sizes for new clusters")
	}
}

func TestEditTakesNewSizeFromClusterFamily(t *testing.T) {
	fake, client := newFakeNodeSizesClient(t)
	spec, ok, msg := createClusterSpec(context.Background(), client, "account-1", "project-1", gcpCluster(16), gcpCluster(8), true)
	if !ok {
		t.Fatalf("createClusterSpec failed: %s", msg)
	}
	if got := specMemoryMb(t, spec); got != n2Standard16MemoryMb {
		t.Errorf("memory = %d, want n2-standard-16's %d from the cluster's edit sizes", got, n2Standard16MemoryMb)
	}
	if !fake.called("/clusters/cluster-1/supported-node-configurations") {
		t.Error("edit did not ask for the cluster's edit sizes")
	}
}

func TestCreateTakesSizeFromAccount(t *testing.T) {
	_, client := newFakeNodeSizesClient(t)
	spec, ok, msg := createClusterSpec(context.Background(), client, "account-1", "project-1", gcpCluster(8), Cluster{}, false)
	if !ok {
		t.Fatalf("createClusterSpec failed: %s", msg)
	}
	if got := specMemoryMb(t, spec); got != c4Standard8MemoryMb {
		t.Errorf("memory = %d, want the account's %d for a new cluster", got, c4Standard8MemoryMb)
	}
}

func TestCurrentNodeInfoByRegionFallsBackToClusterNodeInfo(t *testing.T) {
	clusterInfo := openapiclient.ClusterInfo{}
	clusterInfo.SetNodeInfo(openapiclient.ClusterNodeInfo{NumCores: 4, MemoryMb: 16384})
	withOwn := openapiclient.ClusterRegionInfo{PlacementInfo: openapiclient.PlacementInfo{CloudInfo: openapiclient.CloudInfo{Region: "us-east1"}}}
	withOwn.SetNodeInfo(openapiclient.OptionalClusterNodeInfo{NumCores: 8, MemoryMb: 32768})
	withoutOwn := openapiclient.ClusterRegionInfo{PlacementInfo: openapiclient.PlacementInfo{CloudInfo: openapiclient.CloudInfo{Region: "us-central1"}}}

	got := currentNodeInfoByRegion(openapiclient.ClusterSpec{ClusterInfo: clusterInfo, ClusterRegionInfo: []openapiclient.ClusterRegionInfo{withOwn, withoutOwn}})

	if n := got["us-east1"]; n.NumCores != 8 || n.MemoryMb != 32768 {
		t.Errorf("us-east1 = %d cores %d MB, want its own 8 cores 32768 MB", n.NumCores, n.MemoryMb)
	}
	if n := got["us-central1"]; n.NumCores != 4 || n.MemoryMb != 16384 {
		t.Errorf("us-central1 = %d cores %d MB, want the cluster's 4 cores 16384 MB", n.NumCores, n.MemoryMb)
	}
}
