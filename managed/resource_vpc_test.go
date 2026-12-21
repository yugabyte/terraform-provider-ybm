/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

func vpcRegionSpec(region, cidr string) openapiclient.VpcRegionSpec {
	spec := *openapiclient.NewVpcRegionSpecWithDefaults()
	spec.SetRegion(region)
	spec.SetCidr(cidr)
	return spec
}

func requireRegions(t *testing.T, got []VPCRegionInfo, want []VPCRegionInfo) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d regions %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if !got[i].Region.Equal(want[i].Region) || !got[i].CIDR.Equal(want[i].CIDR) {
			t.Errorf("region %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

// A read maps the region and the cidr of each region spec the API returns.
func TestVPCRegionInfoFromSpec(t *testing.T) {
	got := vpcRegionInfoFromSpec(vpcRegionSpec("us-east-1", "10.231.0.0/24"))
	requireRegions(t, []VPCRegionInfo{got}, []VPCRegionInfo{{
		Region: types.StringValue("us-east-1"),
		CIDR:   types.StringValue("10.231.0.0/24"),
	}})
}
