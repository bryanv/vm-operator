// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	"github.com/vmware-tanzu/vm-operator/pkg/conditions"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
)

// Reasons of the VirtualMachineConditionNetworkResourcesCleanedUp condition.
const (
	// ResourcesCleanedUpReasonFailed is used when the cleanup of at least one
	// unused provider resource failed. It is retried.
	ResourcesCleanedUpReasonFailed = "CleanupFailed"

	// ResourcesCleanedUpReasonPending is used when an unused provider
	// resource is retained because an adapter may still use its attachment.
	ResourcesCleanedUpReasonPending = "CleanupPending"
)

// ProviderResourceKind returns the kind of the provider resource of a
// network provider type.
func ProviderResourceKind(t pkgcfg.NetworkProviderType) string {
	switch t {
	case pkgcfg.NetworkProviderTypeVDS:
		return "NetworkInterface"
	case pkgcfg.NetworkProviderTypeNSXT:
		return "VirtualNetworkInterface"
	case pkgcfg.NetworkProviderTypeVPC:
		return "SubnetPort"
	case pkgcfg.NetworkProviderTypeNamed:
		return "network"
	}
	return "network provider resource"
}

// SetResourcesCleanedUpCondition sets the VM's
// VirtualMachineConditionNetworkResourcesCleanedUp condition from the
// results of RetireProviderResources:
//
//   - False with ResourcesCleanedUpReasonFailed when any cleanup failed.
//   - Otherwise, False with ResourcesCleanedUpReasonPending when any unused
//     resource is retained because an adapter may still use its attachment,
//     e.g. a removed interface's adapter that is removed only once the VM is
//     powered off.
//   - Otherwise, unchanged when a resource is retained only until a later
//     pass can decide, e.g. because this pass submitted device changes or
//     its observation is incomplete.
//   - Otherwise, removed when complete is true: nothing is left to clean
//     up. When complete is false, e.g. because the VM-owned provider
//     resources could not be listed, an absence of results does not show
//     that nothing is left, so the condition is left unchanged.
//
// The message names each affected resource, in a stable order: failed ones
// first, then retained ones, each by provider type, namespace, and name. It returns
// the condition when it is newly False or its reason changed, so the caller
// can emit an Event only on that transition, and nil otherwise.
func SetResourcesCleanedUpCondition(
	vm *vmopv1.VirtualMachine,
	results []RetireResult,
	complete bool) *metav1.Condition {

	const t = vmopv1.VirtualMachineConditionNetworkResourcesCleanedUp

	var failed, retained []RetireResult
	transient := false
	for _, r := range results {
		switch r.Outcome {
		case RetireOutcomeFailed:
			failed = append(failed, r)
		case RetireOutcomeRetained:
			switch r.Reason {
			case RetireReasonAttachmentInUse,
				RetireReasonAttachmentAmbiguous,
				RetireReasonAttachmentUnknown:
				retained = append(retained, r)
			default:
				transient = true
			}
		case RetireOutcomeDeleted, RetireOutcomeReleased:
		}
	}

	var c *metav1.Condition
	switch {
	case len(failed) > 0:
		c = conditions.FalseCondition(t, ResourcesCleanedUpReasonFailed,
			"%s", retireMessage(failed, retained))
	case len(retained) > 0:
		c = conditions.FalseCondition(t, ResourcesCleanedUpReasonPending,
			"%s", retireMessage(nil, retained))
	case transient, !complete:
		return nil
	default:
		conditions.Delete(vm, t)
		return nil
	}

	prev := conditions.Get(vm, t)
	conditions.Set(vm, c)
	if prev == nil || prev.Status != c.Status || prev.Reason != c.Reason {
		return c
	}
	return nil
}

// retireMessage describes the failed and retained resources, each group in
// the order of their provider type, namespace, and name.
func retireMessage(failed, retained []RetireResult) string {
	var parts []string
	for _, group := range [][]RetireResult{failed, retained} {
		group = slices.Clone(group)
		slices.SortStableFunc(group, func(a, b RetireResult) int {
			return cmp.Or(
				cmp.Compare(a.Ref.Type, b.Ref.Type),
				cmp.Compare(a.Ref.Namespace, b.Ref.Namespace),
				cmp.Compare(a.Ref.Name, b.Ref.Name))
		})
		for _, r := range group {
			what := "is retained"
			if r.Outcome == RetireOutcomeFailed {
				what = "could not be cleaned up"
			}
			msg := fmt.Sprintf("%s %s/%s %s (%s)",
				ProviderResourceKind(r.Ref.Type), r.Ref.Namespace, r.Ref.Name, what, r.Reason)
			if r.Message != "" {
				msg += ": " + r.Message
			}
			parts = append(parts, msg)
		}
	}
	return strings.Join(parts, "; ")
}
