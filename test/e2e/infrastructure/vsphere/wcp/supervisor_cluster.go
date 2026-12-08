// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package wcp

// SupervisorSummaryList is the list of supervisor clusters reported by WCP.
type SupervisorSummaryList struct {
	Supervisors []SupervisorSummary `json:"items"`
}

// SupervisorSummary is a summary of a single supervisor cluster.
type SupervisorSummary struct {
	Supervisor string         `json:"supervisor"`
	Info       SupervisorInfo `json:"info"`
}

// SupervisorInfo describes the status and name of a supervisor cluster.
type SupervisorInfo struct {
	Stats            Stats  `json:"stats"`
	KubernetesStatus string `json:"kubernetes_status"`
	Name             string `json:"name"`
	Messages         any    `json:"messages"`
	ConfigStatus     string `json:"config_status"`
}

// Stats holds the aggregate resource usage and capacity of a supervisor cluster.
type Stats struct {
	CPUUsed         int64 `json:"cpu_used"`
	StorageCapacity int64 `json:"storage_capacity"`
	MemoryUsed      int64 `json:"memory_used"`
	CPUCapacity     int64 `json:"cpu_capacity"`
	MemoryCapacity  int64 `json:"memory_capacity"`
	StorageUsed     int64 `json:"storage_used"`
}
