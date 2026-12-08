// Copyright (c) 2020 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vcenter

import (
	"context"
	"fmt"
	"net/url"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi/fault"
	vapirest "github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/vmware-tanzu/vm-operator/test/e2e/infrastructure/vsphere/testbed"
)

// NewVimClientFromKubeconfig uses a kubeconfig pointed at a supervisor cluster
// context with an administrator user to determine the vCenter instance and set
// up an authenticated vim client.
func NewVimClientFromKubeconfig(ctx context.Context, path string) *vim25.Client {
	return NewVimClientFromKubeconfigFile(ctx, path)
}

// NewVimClientFromKubeconfigWithLogout is NewVimClientFromKubeconfig that also
// registers a DeferCleanup which logs the client out when the enclosing spec or
// setup node finishes, regardless of assertion failures. Use it from spec bodies,
// BeforeEach/BeforeAll blocks, and helpers called from them. Do not use it at
// tree-construction time or in suite-level setup.
func NewVimClientFromKubeconfigWithLogout(ctx context.Context, path string) *vim25.Client {
	client := NewVimClientFromKubeconfig(ctx, path)
	ginkgo.DeferCleanup(LogoutVimClient, client)
	return client
}

// NewVimClientFromKubeconfigFile is NewVimClientFromKubeconfig for a kubeconfig
// given by file path rather than the framework's current context.
func NewVimClientFromKubeconfigFile(ctx context.Context, path string) *vim25.Client {
	vCenterHostname := GetVCPNIDFromKubeconfigFile(ctx, path)
	Expect(vCenterHostname).NotTo(Equal(""), "Unable to determine VC PNID")

	vCenterAdminUser := testbed.AdminUsername
	vCenterAdminPassword := testbed.AdminPassword

	vimClient, err := NewVimClient(vCenterHostname, vCenterAdminUser, vCenterAdminPassword)
	Expect(err).NotTo(HaveOccurred(), "should be able to create a vim client for vCenter %s", vCenterHostname)

	return vimClient
}

// NewVimClient constructs a new vim client authenticated with the given user
// credentials.
func NewVimClient(vCenterHost string, username string, password string) (*vim25.Client, error) {
	clientURL := url.URL{
		Scheme: "https",
		Host:   vCenterHost,
		Path:   "sdk",
	}
	ctx := context.Background()
	sc := soap.NewClient(&clientURL, true)

	client, err := vim25.NewClient(ctx, sc)
	if err != nil {
		return nil, fmt.Errorf("failed to create vim client for vCenter %q: %w", vCenterHost, err)
	}

	loginRequest := types.Login{
		This:     *client.ServiceContent.SessionManager,
		UserName: username,
		Password: password,
	}

	_, err = methods.Login(ctx, sc, &loginRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to log in to vCenter %q as %q: %w", vCenterHost, username, err)
	}

	return client, nil
}

// NewVimClientWithLogout is NewVimClient that registers a DeferCleanup which
// logs the client out when the enclosing spec or setup node finishes. It has
// the same tree-construction and suite-level restrictions as
// NewVimClientFromKubeconfigWithLogout.
func NewVimClientWithLogout(vCenterHost string, username string, password string) (*vim25.Client, error) {
	client, err := NewVimClient(vCenterHost, username, password)
	if err != nil {
		return nil, err
	}
	ginkgo.DeferCleanup(LogoutVimClient, client)
	return client, nil
}

// LogoutVimClient sends a logout request using the given client.
//
// A session that vCenter has already terminated — for example one that
// idle-expired while its spec or Ordered container ran — reports
// NotAuthenticated on logout. That is exactly what this cleanup wants to be
// true, so it is logged and treated as success rather than failing the
// enclosing spec from DeferCleanup. Any other error still fails the spec.
func LogoutVimClient(client *vim25.Client) {
	if client == nil || client.RoundTripper == nil {
		return
	}

	logoutRequest := types.Logout{
		This: *client.ServiceContent.SessionManager,
	}
	_, err := methods.Logout(context.Background(), client.RoundTripper, &logoutRequest)
	if err != nil && fault.Is(err, &types.NotAuthenticated{}) {
		ginkgo.GinkgoWriter.Printf(
			"vCenter session was already terminated before logout: %v\n", err)
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

// NewRestClient constructs a new rest client authenticated with the given user
// credentials.
func NewRestClient(ctx context.Context, c *vim25.Client, userName string, password string) (*vapirest.Client, error) {
	restClient := vapirest.NewClient(c)
	userInfo := url.UserPassword(userName, password)
	err := restClient.Login(ctx, userInfo)

	return restClient, err
}
