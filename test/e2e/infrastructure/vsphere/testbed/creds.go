// Copyright (c) 2020 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package testbed

import (
	"os"
)

var (
	// GatewayUsername is the SSH user for the gateway VM. Read once at
	// process init from GATEWAY_VM_USERNAME; default is the lab default
	// credential.
	GatewayUsername = getFromEnvWithDefault("GATEWAY_VM_USERNAME", "root")
	// GatewayPassword is the SSH password for the gateway VM. Read once at
	// process init from GATEWAY_VM_PASSWORD; default is the lab default
	// credential.
	GatewayPassword = getFromEnvWithDefault("GATEWAY_VM_PASSWORD", "vmware")
	// RootUsername is the SSH root user for the vCenter appliance. Read once
	// at process init from SSH_USERNAME; default is the lab default
	// credential.
	RootUsername = getFromEnvWithDefault("SSH_USERNAME", "root")
	// RootPassword is the SSH root password for the vCenter appliance. Read
	// once at process init from SSH_PASSWORD; default is the lab default
	// credential.
	RootPassword = getFromEnvWithDefault("SSH_PASSWORD", "vmware")
	// AdminUsername is the vSphere SSO admin for VC API and kubectl plugin
	// interactions. Read once at process init from VCSA_USERNAME; default is
	// the lab default credential.
	AdminUsername = getFromEnvWithDefault("VCSA_USERNAME", "Administrator@vsphere.local")
	// AdminPassword is the vSphere SSO admin password. Read once at process
	// init from VCSA_PASSWORD; default is the lab default credential.
	AdminPassword = getFromEnvWithDefault("VCSA_PASSWORD", "Admin!23")
)

func getFromEnvWithDefault(key, defaultVal string) string {
	val, ok := os.LookupEnv(key)
	if !ok {
		return defaultVal
	}

	return val
}
