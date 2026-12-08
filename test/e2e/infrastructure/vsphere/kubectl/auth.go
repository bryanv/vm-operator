// Copyright (c) 2020 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package kubectl

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/gomega"

	"github.com/vmware-tanzu/vm-operator/test/e2e/framework"
)

const (
	// userCanTimeout bounds how long AssertKubectlUserCan waits for the
	// allowed answer, covering API server and RBAC propagation delays.
	userCanTimeout = 1 * time.Minute
	// userCannotTimeout bounds how long AssertKubectlUserCannot waits for
	// the denied answer to hold.
	userCannotTimeout = 2 * time.Minute
	// authCanIPollInterval is the interval between kubectl auth can-i probes.
	authCanIPollInterval = 5 * time.Second
)

// AssertKubectlUserCan uses kubectl auth can-i to verify a user's privileges.
func AssertKubectlUserCan(ctx context.Context, kubeconfigPath string, args ...string) {
	Eventually(func() bool {
		// We ignore errors as they can come from two possible sources-
		// 1) RBAC rules do not allow resource access.
		// 2) kubectl command failed for some reason. (eg. network blip)
		// In either case, the result will not be 'yes', and the
		// Eventually() means it'll be retried.
		kubectlArgs := []string{"can-i"}
		kubectlArgs = append(kubectlArgs, args...)
		result, _ := framework.KubectlAuth(ctx, kubeconfigPath, kubectlArgs...)

		return strings.TrimSpace(string(result)) == "yes"
	}, userCanTimeout, authCanIPollInterval).Should(BeTrue(), "User should eventually be able to %v", args)
}

// AssertKubectlUserCannot uses kubectl auth can-i to verify the absence of a user's privileges.
func AssertKubectlUserCannot(ctx context.Context, kubeconfigPath string, args ...string) {
	Eventually(func() bool {
		// We ignore errors as they can come from two possible sources-
		// 1) RBAC rules do not allow resource access. kubectl auth can-i
		//    prints 'no' but exits non-zero in that case, and KubectlAuth
		//    returns stdout even with an error, so this is the expected path.
		// 2) kubectl command failed for some reason. (eg. network blip)
		// Only 2) yields a result that is not 'no', and the Eventually()
		// means it'll be retried.
		kubectlArgs := []string{"can-i"}
		kubectlArgs = append(kubectlArgs, args...)
		result, _ := framework.KubectlAuth(ctx, kubeconfigPath, kubectlArgs...)
		// Don't use an Expect() inside this function as that will prematurely fail the test.
		//  The assertion is that this function should eventually return true.
		return strings.TrimSpace(string(result)) == "no"
	}, userCannotTimeout, authCanIPollInterval).Should(BeTrue(), "User should not be able to %v", args)
}
