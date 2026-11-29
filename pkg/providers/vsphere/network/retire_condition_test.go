// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	"github.com/vmware-tanzu/vm-operator/pkg/conditions"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
	"github.com/vmware-tanzu/vm-operator/pkg/constants/testlabels"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/network"
)

var _ = Describe("ProviderResourceKind", Label(testlabels.API), func() {
	DescribeTable("Spec 021 T025: returns the kind of the provider resource",
		func(t pkgcfg.NetworkProviderType, expected string) {
			Expect(network.ProviderResourceKind(t)).To(Equal(expected))
		},
		Entry("VDS", pkgcfg.NetworkProviderTypeVDS, "NetworkInterface"),
		Entry("NSX-T", pkgcfg.NetworkProviderTypeNSXT, "VirtualNetworkInterface"),
		Entry("VPC", pkgcfg.NetworkProviderTypeVPC, "SubnetPort"),
		Entry("named", pkgcfg.NetworkProviderTypeNamed, "network"),
		Entry("unknown", pkgcfg.NetworkProviderType("bogus"), "network provider resource"),
	)
})

var _ = Describe("SetResourcesCleanedUpCondition", Label(testlabels.API), func() {

	const condType = vmopv1.VirtualMachineConditionNetworkResourcesCleanedUp

	var (
		vm *vmopv1.VirtualMachine
	)

	ref := func(t pkgcfg.NetworkProviderType, ns, name string) network.ProviderRef {
		return network.ProviderRef{Type: t, Namespace: ns, Name: name}
	}

	failed := func(r network.ProviderRef, msg string) network.RetireResult {
		return network.RetireResult{
			Ref:     r,
			Outcome: network.RetireOutcomeFailed,
			Reason:  network.RetireReasonDeleteFailed,
			Message: msg,
		}
	}

	retained := func(r network.ProviderRef, reason, msg string) network.RetireResult {
		return network.RetireResult{
			Ref:     r,
			Outcome: network.RetireOutcomeRetained,
			Reason:  reason,
			Message: msg,
		}
	}

	deleted := func(r network.ProviderRef) network.RetireResult {
		return network.RetireResult{
			Ref:     r,
			Outcome: network.RetireOutcomeDeleted,
			Reason:  network.RetireReasonDeleted,
		}
	}

	released := func(r network.ProviderRef) network.RetireResult {
		return network.RetireResult{
			Ref:     r,
			Outcome: network.RetireOutcomeReleased,
			Reason:  network.RetireReasonReleased,
		}
	}

	vds := func(name string) network.ProviderRef {
		return ref(pkgcfg.NetworkProviderTypeVDS, "ns", name)
	}

	BeforeEach(func() {
		vm = &vmopv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "vm"},
		}
	})

	setExisting := func(reason, msg string) {
		conditions.Set(vm, conditions.FalseCondition(condType, reason, "%s", msg))
	}

	DescribeTable("Spec 021 T025: sets the condition from the results",
		func(
			results []network.RetireResult,
			expectedReason string,
			expectedMsg string) {

			c := network.SetResourcesCleanedUpCondition(vm, results, true)
			Expect(c).ToNot(BeNil())
			Expect(c.Type).To(Equal(condType))
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(expectedReason))
			Expect(c.Message).To(Equal(expectedMsg))

			got := conditions.Get(vm, condType)
			Expect(got).ToNot(BeNil())
			Expect(got.Status).To(Equal(metav1.ConditionFalse))
			Expect(got.Reason).To(Equal(expectedReason))
			Expect(got.Message).To(Equal(expectedMsg))
		},
		Entry("one failed with a message",
			[]network.RetireResult{failed(vds("a"), "boom")},
			network.ResourcesCleanedUpReasonFailed,
			"NetworkInterface ns/a could not be cleaned up (DeleteFailed): boom"),
		Entry("one failed without a message",
			[]network.RetireResult{failed(vds("a"), "")},
			network.ResourcesCleanedUpReasonFailed,
			"NetworkInterface ns/a could not be cleaned up (DeleteFailed)"),
		Entry("failed wins over retained and lists failed first",
			[]network.RetireResult{
				retained(vds("a"), network.RetireReasonAttachmentInUse, ""),
				failed(vds("b"), "boom"),
			},
			network.ResourcesCleanedUpReasonFailed,
			"NetworkInterface ns/b could not be cleaned up (DeleteFailed): boom; "+
				"NetworkInterface ns/a is retained (AttachmentInUse)"),
		Entry("failed wins over a transient retained result, which is not listed",
			[]network.RetireResult{
				retained(vds("a"), network.RetireReasonHardwareChangeSubmitted, ""),
				failed(vds("b"), "boom"),
			},
			network.ResourcesCleanedUpReasonFailed,
			"NetworkInterface ns/b could not be cleaned up (DeleteFailed): boom"),
		Entry("retained because the attachment is in use",
			[]network.RetireResult{retained(vds("a"), network.RetireReasonAttachmentInUse, "adapter 4000")},
			network.ResourcesCleanedUpReasonPending,
			"NetworkInterface ns/a is retained (AttachmentInUse): adapter 4000"),
		Entry("retained because the attachment is ambiguous",
			[]network.RetireResult{retained(vds("a"), network.RetireReasonAttachmentAmbiguous, "")},
			network.ResourcesCleanedUpReasonPending,
			"NetworkInterface ns/a is retained (AttachmentAmbiguous)"),
		Entry("retained because the attachment is unknown",
			[]network.RetireResult{retained(vds("a"), network.RetireReasonAttachmentUnknown, "")},
			network.ResourcesCleanedUpReasonPending,
			"NetworkInterface ns/a is retained (AttachmentUnknown)"),
		Entry("pending ignores deleted, released, and transient results",
			[]network.RetireResult{
				deleted(vds("d")),
				released(vds("r")),
				retained(vds("t"), network.RetireReasonDesiredChanged, ""),
				retained(vds("a"), network.RetireReasonAttachmentInUse, ""),
			},
			network.ResourcesCleanedUpReasonPending,
			"NetworkInterface ns/a is retained (AttachmentInUse)"),
		Entry("each group is sorted by provider type (not kind), namespace, and name",
			[]network.RetireResult{
				failed(ref(pkgcfg.NetworkProviderTypeVPC, "ns", "z"), ""),
				failed(ref(pkgcfg.NetworkProviderTypeVDS, "ns2", "a"), ""),
				failed(ref(pkgcfg.NetworkProviderTypeVDS, "ns1", "b"), ""),
				failed(ref(pkgcfg.NetworkProviderTypeVDS, "ns1", "a"), ""),
				retained(ref(pkgcfg.NetworkProviderTypeNSXT, "ns", "y"), network.RetireReasonAttachmentInUse, ""),
				retained(ref(pkgcfg.NetworkProviderTypeNSXT, "ns", "x"), network.RetireReasonAttachmentUnknown, ""),
			},
			network.ResourcesCleanedUpReasonFailed,
			"SubnetPort ns/z could not be cleaned up (DeleteFailed); "+
				"NetworkInterface ns1/a could not be cleaned up (DeleteFailed); "+
				"NetworkInterface ns1/b could not be cleaned up (DeleteFailed); "+
				"NetworkInterface ns2/a could not be cleaned up (DeleteFailed); "+
				"VirtualNetworkInterface ns/x is retained (AttachmentUnknown); "+
				"VirtualNetworkInterface ns/y is retained (AttachmentInUse)"),
	)

	It("Spec 021 T025: does not reorder the caller's results", func() {
		results := []network.RetireResult{
			failed(vds("b"), ""),
			failed(vds("a"), ""),
		}
		Expect(network.SetResourcesCleanedUpCondition(vm, results, true)).ToNot(BeNil())
		Expect(results[0].Ref.Name).To(Equal("b"))
		Expect(results[1].Ref.Name).To(Equal("a"))
	})

	DescribeTable("Spec 021 T025: removes the condition when nothing is left to clean up",
		func(results []network.RetireResult) {
			setExisting(network.ResourcesCleanedUpReasonFailed, "old")
			Expect(network.SetResourcesCleanedUpCondition(vm, results, true)).To(BeNil())
			Expect(conditions.Get(vm, condType)).To(BeNil())
		},
		Entry("no results", nil),
		Entry("only deleted", []network.RetireResult{deleted(vds("a"))}),
		Entry("only released", []network.RetireResult{released(vds("a"))}),
		Entry("deleted and released", []network.RetireResult{deleted(vds("a")), released(vds("b"))}),
	)

	It("Spec 021 T025: keeps an existing condition when nothing is reported and the observation is incomplete", func() {
		setExisting(network.ResourcesCleanedUpReasonFailed, "old")
		Expect(network.SetResourcesCleanedUpCondition(vm, nil, false)).To(BeNil())
		c := conditions.Get(vm, condType)
		Expect(c).ToNot(BeNil())
		Expect(c.Reason).To(Equal(network.ResourcesCleanedUpReasonFailed))
		Expect(c.Message).To(Equal("old"))
	})

	It("Spec 021 T025: leaves an absent condition absent when the observation is incomplete", func() {
		Expect(network.SetResourcesCleanedUpCondition(vm, nil, false)).To(BeNil())
		Expect(conditions.Get(vm, condType)).To(BeNil())
	})

	It("Spec 021 T025: removes an existing condition when nothing is reported and the observation is complete", func() {
		setExisting(network.ResourcesCleanedUpReasonFailed, "old")
		Expect(network.SetResourcesCleanedUpCondition(vm, nil, true)).To(BeNil())
		Expect(conditions.Get(vm, condType)).To(BeNil())
	})

	It("Spec 021 T025: leaves an absent condition absent when there are no results", func() {
		Expect(network.SetResourcesCleanedUpCondition(vm, nil, true)).To(BeNil())
		Expect(conditions.Get(vm, condType)).To(BeNil())
	})

	DescribeTable("Spec 021 T025: leaves the condition untouched for a transient retained reason",
		func(reason string) {
			results := []network.RetireResult{
				deleted(vds("d")),
				retained(vds("a"), reason, "later"),
			}

			By("the condition being absent")
			Expect(network.SetResourcesCleanedUpCondition(vm, results, true)).To(BeNil())
			Expect(conditions.Get(vm, condType)).To(BeNil())

			By("the condition being present")
			setExisting(network.ResourcesCleanedUpReasonPending, "old message")
			Expect(network.SetResourcesCleanedUpCondition(vm, results, true)).To(BeNil())
			c := conditions.Get(vm, condType)
			Expect(c).ToNot(BeNil())
			Expect(c.Reason).To(Equal(network.ResourcesCleanedUpReasonPending))
			Expect(c.Message).To(Equal("old message"))
		},
		Entry("HardwareChangeSubmitted", network.RetireReasonHardwareChangeSubmitted),
		Entry("DesiredChanged", network.RetireReasonDesiredChanged),
		Entry("ObservationIncomplete", network.RetireReasonObservationIncomplete),
	)

	Context("Spec 021 T025: return value", func() {
		It("returns the condition when it was absent", func() {
			c := network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("a"), "x")}, true)
			Expect(c).ToNot(BeNil())
		})

		It("returns nil for the same reason even if the message changed", func() {
			Expect(network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("a"), "x")}, true)).ToNot(BeNil())

			Expect(network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("b"), "y")}, true)).To(BeNil())

			c := conditions.Get(vm, condType)
			Expect(c).ToNot(BeNil())
			Expect(c.Message).To(Equal("NetworkInterface ns/b could not be cleaned up (DeleteFailed): y"))
		})

		It("returns the condition when the reason changes from pending to failed", func() {
			Expect(network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{retained(vds("a"), network.RetireReasonAttachmentInUse, "")}, true)).ToNot(BeNil())

			c := network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("a"), "x")}, true)
			Expect(c).ToNot(BeNil())
			Expect(c.Reason).To(Equal(network.ResourcesCleanedUpReasonFailed))
		})

		It("returns the condition when the reason changes from failed to pending", func() {
			Expect(network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("a"), "x")}, true)).ToNot(BeNil())

			c := network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{retained(vds("a"), network.RetireReasonAttachmentInUse, "")}, true)
			Expect(c).ToNot(BeNil())
			Expect(c.Reason).To(Equal(network.ResourcesCleanedUpReasonPending))
		})

		It("returns the condition again after it was removed", func() {
			Expect(network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("a"), "x")}, true)).ToNot(BeNil())
			Expect(network.SetResourcesCleanedUpCondition(vm, nil, true)).To(BeNil())
			Expect(network.SetResourcesCleanedUpCondition(vm,
				[]network.RetireResult{failed(vds("a"), "x")}, true)).ToNot(BeNil())
		})
	})
})
