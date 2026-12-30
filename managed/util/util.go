/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package util

import (
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func AreListsEqual(l1 []string, l2 []string) bool {
	if len(l1) != len(l2) {
		return false
	}
	for i := range l1 {
		if l1[i] != l2[i] {
			return false
		}
	}
	return true
}

func IsDiskSizeValid(clusterTier string, diskSize int64) bool {
	if clusterTier == "PAID" && diskSize < 50 {
		return false
	}
	return true
}

const (
	diskIopsStep = 1000
	minDiskIops  = 3000
)

// maxDiskIops is the most disk IOPS each cloud's disks allow. Lower limits that depend on the disk
// size, vCPUs, disk type and region are left to the API, which can change them.
var maxDiskIops = map[string]int64{
	"AWS":   16000,  // gp3
	"GCP":   160000, // Hyperdisk Balanced
	"AZURE": 80000,  // Premium SSD v2
}

func IsDiskIopsValid(cloudType string, clusterTier string, diskIops int64) (bool, string) {
	err := ""
	if cloudType != "AWS" {
		if diskIops == 0 {
			return true, err // diskIops = 0 is a default value in stateFile for cloud != AWS
		}
		if _, ok := maxDiskIops[cloudType]; !ok {
			err = "Custom Disk IOPS is only supported for AWS, GCP and AZURE"
			return false, err
		}
		if clusterTier != "PAID" {
			err = "Custom Disk IOPS is only supported for PAID tier"
			return false, err
		}
	}

	if clusterTier != "PAID" {
		if diskIops != 3000 {
			err = "Custom Disk IOPS is only supported for PAID tier"
			return false, err
		}
	} else {
		if diskIops%diskIopsStep != 0 {
			err = fmt.Sprintf("Disk IOPS must be a multiple of %d", diskIopsStep)
			return false, err
		}
		if maxIops := maxDiskIops[cloudType]; diskIops < minDiskIops || diskIops > maxIops {
			err = fmt.Sprintf("Disk IOPS must be between %d and %d (inclusive)", minDiskIops, maxIops)
			return false, err
		}
	}
	return true, err
}

// Inspired from here:
// https://stackoverflow.com/questions/37562873/most-idiomatic-way-to-select-elements-from-an-array-in-golang
// This allows us to filter a slice of any type using a function that returns a bool
func Filter[T any](ss []T, test func(T) bool) (ret []T) {
	for _, s := range ss {
		if test(s) {
			ret = append(ret, s)
		}
	}
	return
}

func SliceTypesStringToSliceString(slice []types.String) []string {
	var result []string
	for _, s := range slice {
		result = append(result, s.ValueString())
	}
	return result
}

func SliceStringToSliceTypesString(slice []string) []types.String {
	var result []types.String
	for _, s := range slice {
		result = append(result, types.StringValue(s))
	}
	return result
}

func ObfuscateString(s string) string {
	return ObfuscateStringLenght(s, 2)
}

func ObfuscateStringLenght(s string, l int) string {
	if len(s) < 6 {
		return "X"
	}
	substring := s[l : len(s)-l]
	replaced := strings.Replace(s, substring, strings.Repeat("X", len(substring)), 1)
	return replaced
}
