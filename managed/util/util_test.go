/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package util

import (
	"fmt"
	"testing"
)

func TestAreListsEqual(t *testing.T) {
	testCases := []struct {
		TestName         string
		FirstList        []string
		SecondList       []string
		ExpectedResponse bool
	}{
		{
			TestName:         "Equal lists",
			FirstList:        []string{"id1", "id2"},
			SecondList:       []string{"id1", "id2"},
			ExpectedResponse: true,
		},
		{
			TestName:         "Unequal lists of same size",
			FirstList:        []string{"id1", "id2"},
			SecondList:       []string{"id2", "id1"},
			ExpectedResponse: false,
		},
		{
			TestName:         "Unequal lists of different size",
			FirstList:        []string{"id1", "id2"},
			SecondList:       []string{"id1"},
			ExpectedResponse: false,
		},
		{
			TestName:         "Empty lists",
			FirstList:        []string{},
			SecondList:       []string{},
			ExpectedResponse: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.TestName, func(t *testing.T) {
			gotResponse := AreListsEqual(testCase.FirstList, testCase.SecondList)
			if gotResponse != testCase.ExpectedResponse {
				t.Errorf("AreListsEqual(%v,%v) = %v; want %v", testCase.FirstList, testCase.SecondList, gotResponse, testCase.ExpectedResponse)
			}
		})
	}
}

func TestIsDiskSizeValid(t *testing.T) {
	testCases := []struct {
		TestName         string
		ClusterTier      string
		DiskSize         int64
		ExpectedResponse bool
	}{
		{
			TestName:         "Paid Cluster - Disk size great than 50",
			ClusterTier:      "PAID",
			DiskSize:         60,
			ExpectedResponse: true,
		},
		{
			TestName:         "Paid Cluster - Disk size less than 50",
			ClusterTier:      "PAID",
			DiskSize:         40,
			ExpectedResponse: false,
		},
		{
			TestName:         "FREE Cluster",
			ClusterTier:      "FREE",
			DiskSize:         40,
			ExpectedResponse: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.TestName, func(t *testing.T) {
			gotResponse := IsDiskSizeValid(testCase.ClusterTier, testCase.DiskSize)
			if gotResponse != testCase.ExpectedResponse {
				t.Errorf("IsDiskSizeValid(%v,%v) = %v; want %v", testCase.ClusterTier, testCase.DiskSize, gotResponse, testCase.ExpectedResponse)
			}
		})
	}
}

func TestIsDiskIopsValid(t *testing.T) {
	const (
		step  = "Disk IOPS must be a multiple of 1000"
		aws   = "Disk IOPS must be between 3000 and 16000 (inclusive)"
		gcp   = "Disk IOPS must be between 3000 and 160000 (inclusive)"
		azure = "Disk IOPS must be between 3000 and 80000 (inclusive)"
		paid  = "Custom Disk IOPS is only supported for PAID tier"
	)
	testCases := []struct {
		Cloud, Tier string
		DiskIops    int64
		Want        string // the error, or "" when valid
	}{
		{"AWS", "PAID", 3000, ""},
		{"AWS", "PAID", 16000, ""},
		{"AWS", "PAID", 0, aws},
		{"AWS", "PAID", 2000, aws},
		{"AWS", "PAID", 17000, aws},
		{"AWS", "PAID", 4500, step},
		{"AWS", "FREE", 3000, ""},
		{"AWS", "FREE", 4000, paid},
		{"AWS", "FREE", 0, paid},

		{"GCP", "PAID", 0, ""},
		{"GCP", "PAID", 3000, ""},
		{"GCP", "PAID", 160000, ""},
		{"GCP", "PAID", 161000, gcp},
		{"GCP", "PAID", 2000, gcp},
		{"GCP", "PAID", -1000, gcp},
		{"GCP", "PAID", 4500, step},
		{"GCP", "FREE", 0, ""},
		{"GCP", "FREE", 3000, paid},

		{"AZURE", "PAID", 0, ""},
		{"AZURE", "PAID", 3000, ""},
		{"AZURE", "PAID", 80000, ""},
		{"AZURE", "PAID", 81000, azure},
		{"AZURE", "PAID", 4500, step},

		{"", "PAID", 0, ""},
		{"", "PAID", 3000, "Custom Disk IOPS is only supported for AWS, GCP and AZURE"},
	}
	for _, testCase := range testCases {
		t.Run(fmt.Sprintf("%s %s %d", testCase.Cloud, testCase.Tier, testCase.DiskIops), func(t *testing.T) {
			valid, message := IsDiskIopsValid(testCase.Cloud, testCase.Tier, testCase.DiskIops)
			if message != testCase.Want || valid != (testCase.Want == "") {
				t.Errorf("got %v %q; want %q", valid, message, testCase.Want)
			}
		})
	}
}
