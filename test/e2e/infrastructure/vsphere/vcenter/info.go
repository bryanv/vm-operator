// Copyright (c) 2020 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vcenter

import (
	"context"
	"os"
	"time"

	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v2"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"

	"github.com/vmware-tanzu/vm-operator/test/e2e/framework"
	"github.com/vmware-tanzu/vm-operator/test/e2e/infrastructure/vsphere/dcli"
	e2essh "github.com/vmware-tanzu/vm-operator/test/e2e/infrastructure/vsphere/ssh"
	"github.com/vmware-tanzu/vm-operator/test/e2e/infrastructure/vsphere/testbed"
)

const (
	vCenterIPKey                = "VCSA_IP"
	clusterConfigMapName        = "wcp-cluster-config"
	kubeSystemNamespace         = "kube-system"
	clusterConfigJSONPathFilter = "jsonpath={.data.wcp-cluster-config\\.yaml}"
	// VCSSHPort is the TCP port the vCenter Server Appliance listens on for
	// SSH. It is used to reach the appliance for dcli and dir-cli commands.
	VCSSHPort = 22
)

// wcpClusterConfig holds the fields of the WCP cluster config that the E2E
// tests consume. Other keys in the config, including non-string values such as
// lists, are ignored.
type wcpClusterConfig struct {
	ClusterMoID   string `yaml:"vc_cluster"`
	FullClusterID string `yaml:"cluster_id_full"`
	SupervisorID  string `yaml:"supervisor_id"`
	VCPNID        string `yaml:"vc_pnid"`
}

// GetClusterMoIDFromKubeconfig uses the framework's current kubeconfig context to determine the MoID of the WCP enabled cluster.
// This relies on the presence of the wcp-cluster-config ConfigMap in kube-system
// Only users in the Administrators@<domain> group can access this.
func GetClusterMoIDFromKubeconfig(ctx context.Context, path string) string {
	return getWCPClusterConfig(ctx, path).ClusterMoID
}

// GetSupervisorIDFromKubeconfig uses the framework's current kubeconfig context to determine the supervisor ID.
// This relies on the presence of the wcp-cluster-config ConfigMap in kube-system
// Only users in the Administrators@<domain> group can access this.
func GetSupervisorIDFromKubeconfig(ctx context.Context, path string) string {
	return getWCPClusterConfig(ctx, path).SupervisorID
}

// GetVCPNIDFromKubeconfig uses the framework's current kubeconfig context to determine the PNID of the VC that the WCP enabled cluster was deployed by.
// This primarily relies on the VCSA_IP env variable that is setup during the gce2e runs
// As a fallback strategy it relies on the vc_pnid key present in the wcp-cluster-config ConfigMap in kube-system
// Only users in the Administrators@<domain> group can access this.
func GetVCPNIDFromKubeconfig(ctx context.Context, path string) string {
	val, ok := os.LookupEnv(vCenterIPKey)
	if !ok {
		// Useful when the current context does not point to a kubeconfig, eg. during GC app tests.
		return getWCPClusterConfig(ctx, path).VCPNID
	}

	return val
}

// GetVCPNIDFromKubeconfigFile (See [GetVCPNIDFromKubeconfig]).
func GetVCPNIDFromKubeconfigFile(ctx context.Context, path string) string {
	return GetVCPNIDFromKubeconfig(ctx, path)
}

// GetClusterMoIDFromKubeconfigFile returns the clusterMoID from a kubeconfig file currently pointing to a supervisor cluster.
func GetClusterMoIDFromKubeconfigFile(ctx context.Context, path string) string {
	// Useful when the current context does not point to a kubeconfig, eg. during GC app tests.
	return getWCPClusterConfig(ctx, path).ClusterMoID
}

// CreateUserAndAssignToGrp creates user with given username and password, and assigns it to the given group.
func CreateUserAndAssignToGrp(ctx context.Context, vimClient *vim25.Client, sshCommandRunner e2essh.SSHCommandRunner, userName, password, group string) (*User, error) {
	// Create the non-admin VC user via admin
	user := NewUser(userName, password).
		WithAdminCreds(dcli.VCenterUserCredentials{
			Username: testbed.AdminUsername,
			Password: testbed.AdminPassword,
		}).
		WithSSHCommandRunner(sshCommandRunner)

	CreateUserOrFail(user)

	// Add user to SupervisorProviderAdministrators via admin vimClient
	err := AddToGroup(ctx, vimClient, user.Credentials.Username, group)
	if err != nil {
		return nil, err
	}

	return user, err
}

// getWCPClusterConfig is helper method to get the WCP cluster config.
//
// Failures cite only the kubeconfig path: a supervisor kubeconfig can embed
// bearer tokens, so neither its contents nor the raw ConfigMap payload is ever
// copied into a log line or assertion message.
func getWCPClusterConfig(ctx context.Context, path string) wcpClusterConfig {
	var configYAML []byte

	Eventually(func() error {
		var err error
		configYAML, err = framework.KubectlGet(ctx, path, "configmap", clusterConfigMapName, "-n", kubeSystemNamespace, "-o", clusterConfigJSONPathFilter)
		return err
	}, 5*time.Minute, 10*time.Second).ShouldNot(HaveOccurred(),
		"failed to get configmap %q/%q with jsonpath=%q using the kubeconfig at %s",
		kubeSystemNamespace, clusterConfigMapName, clusterConfigJSONPathFilter, path)

	var cfg wcpClusterConfig
	err := yaml.Unmarshal(configYAML, &cfg)
	Expect(err).NotTo(HaveOccurred(),
		"should be able to parse the WCP cluster config in configmap %q/%q (fetched with the kubeconfig at %s) as YAML",
		kubeSystemNamespace, clusterConfigMapName, path)

	return cfg
}

// DeleteFolder deletes a folder and all its contents (VMs/templates/folders).
func DeleteFolder(ctx context.Context, folder *object.Folder) {
	task, err := folder.Destroy(ctx)
	Expect(err).ToNot(HaveOccurred())

	// Wait for task completion
	err = task.Wait(ctx)
	Expect(err).ToNot(HaveOccurred())
}
