// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vimtypes "github.com/vmware/govmomi/vim25/types"

	"github.com/vmware-tanzu/vm-operator/pkg/constants/testlabels"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/network"
)

const (
	eligPhoton = "vmwarePhoton64Guest"
	eligWinNT  = "winNTGuest"
)

func eligDevice(typ string, plugAndPlay, hotRemove bool) vimtypes.BaseVirtualDeviceOption {
	return &vimtypes.VirtualEthernetCardOption{
		VirtualDeviceOption: vimtypes.VirtualDeviceOption{
			Type:               typ,
			PlugAndPlay:        plugAndPlay,
			HotRemoveSupported: hotRemove,
		},
	}
}

func eligOption() *vimtypes.VirtualMachineConfigOption {
	return &vimtypes.VirtualMachineConfigOption{
		GuestOSDescriptor: []vimtypes.GuestOsDescriptor{
			// Research R14: Photon's descriptor lists these adapter types.
			{Id: eligPhoton, SupportsHotPlugPCI: true, SupportedEthernetCard: []string{
				"VirtualE1000e", "VirtualSriovEthernetCard", "VirtualVmxnet3", "VirtualVmxnet3Vrdma",
			}},
			{Id: eligWinNT, SupportsHotPlugPCI: false, SupportedEthernetCard: []string{
				"VirtualE1000", "VirtualVmxnet3",
			}},
		},
		HardwareOptions: vimtypes.VirtualHardwareOption{
			VirtualDeviceOption: []vimtypes.BaseVirtualDeviceOption{
				nil,
				eligDevice("VirtualVmxnet3", true, true),
				eligDevice("VirtualE1000e", true, false),
				eligDevice("VirtualSriovEthernetCard", false, true),
			},
		},
	}
}

var _ = Describe("Eligibility", Label(testlabels.API), func() {

	DescribeTable("Spec 021 T031: HotAdd",
		func(e network.Eligibility, deviceType string, supported bool, msg string) {
			v := e.HotAdd(deviceType)
			Expect(v.Supported).To(Equal(supported))
			if supported {
				Expect(v.Message).To(BeEmpty())
			} else {
				Expect(v.Message).To(ContainSubstring(msg))
			}
		},
		Entry("plugAndPlay device on a PCI hot plug guest",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualVmxnet3", true, ""),
		Entry("device that is not plugAndPlay",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualSriovEthernetCard", false,
			"VirtualSriovEthernetCard devices cannot be hot-added"),
		Entry("guest without PCI hot plug",
			network.NewEligibility(eligOption(), eligWinNT), "VirtualVmxnet3", false,
			"guest ID winNTGuest does not support PCI hot plug"),
		Entry("device type not described",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualPCNet32", false,
			"do not describe VirtualPCNet32 devices"),
		Entry("guest ID not described",
			network.NewEligibility(eligOption(), "otherGuest"), "VirtualVmxnet3", false,
			"do not describe guest ID otherGuest"),
		Entry("empty guest ID",
			network.NewEligibility(eligOption(), ""), "VirtualVmxnet3", false,
			"guest ID is not known"),
		Entry("nil option",
			network.NewEligibility(nil, eligPhoton), "VirtualVmxnet3", false,
			"configuration options are not known"),
		Entry("resolution error",
			network.UnknownEligibility(errors.New("boom")), "VirtualVmxnet3", false,
			"could not be read: boom"),
		Entry("zero value",
			network.Eligibility{}, "VirtualVmxnet3", false,
			"configuration options are not known"),
	)

	DescribeTable("Spec 021 T031: HotRemove",
		func(e network.Eligibility, deviceType string, supported bool, msg string) {
			v := e.HotRemove(deviceType)
			Expect(v.Supported).To(Equal(supported))
			if supported {
				Expect(v.Message).To(BeEmpty())
			} else {
				Expect(v.Message).To(ContainSubstring(msg))
			}
		},
		Entry("hot-removable device",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualVmxnet3", true, ""),
		Entry("hot-removable device that is not plugAndPlay",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualSriovEthernetCard", true, ""),
		Entry("device that is not hot-removable",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualE1000e", false,
			"VirtualE1000e devices cannot be hot-removed"),
		Entry("guest without PCI hot plug",
			network.NewEligibility(eligOption(), eligWinNT), "VirtualVmxnet3", false,
			"does not support PCI hot plug"),
		Entry("device type not described",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualPCNet32", false,
			"do not describe VirtualPCNet32 devices"),
		Entry("guest ID not described",
			network.NewEligibility(eligOption(), "otherGuest"), "VirtualVmxnet3", false,
			"do not describe guest ID otherGuest"),
		Entry("empty guest ID",
			network.NewEligibility(eligOption(), ""), "VirtualVmxnet3", false,
			"guest ID is not known"),
		Entry("nil option",
			network.NewEligibility(nil, eligPhoton), "VirtualVmxnet3", false,
			"configuration options are not known"),
		Entry("resolution error",
			network.UnknownEligibility(errors.New("boom")), "VirtualVmxnet3", false,
			"could not be read: boom"),
		Entry("zero value",
			network.Eligibility{}, "VirtualVmxnet3", false,
			"configuration options are not known"),
	)

	DescribeTable("Spec 021 T037: EthernetCard",
		func(e network.Eligibility, deviceType string, supported bool, msg string) {
			v := e.EthernetCard(deviceType)
			Expect(v.Supported).To(Equal(supported))
			if supported {
				Expect(v.Message).To(BeEmpty())
			} else {
				Expect(v.Message).To(ContainSubstring(msg))
			}
		},
		Entry("type the guest supports",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualE1000e", true, ""),
		Entry("type the guest does not support",
			network.NewEligibility(eligOption(), eligPhoton), "VirtualPCNet32", false,
			"guest ID vmwarePhoton64Guest does not support VirtualPCNet32 adapters"),
		Entry("supported on a guest without PCI hot plug, since it applies in every power state",
			network.NewEligibility(eligOption(), eligWinNT), "VirtualE1000", true, ""),
		Entry("guest ID not described",
			network.NewEligibility(eligOption(), "otherGuest"), "VirtualE1000e", false,
			"do not describe guest ID otherGuest"),
		Entry("resolution error",
			network.UnknownEligibility(errors.New("boom")), "VirtualE1000e", false,
			"could not be read: boom"),
	)

	DescribeTable("Spec 021 T031: DeviceTypeName",
		func(dev vimtypes.BaseVirtualDevice, expected string) {
			Expect(network.DeviceTypeName(dev)).To(Equal(expected))
		},
		Entry("vmxnet3", &vimtypes.VirtualVmxnet3{}, "VirtualVmxnet3"),
		Entry("e1000e", &vimtypes.VirtualE1000e{}, "VirtualE1000e"),
		Entry("nil", nil, ""),
	)
})

var _ = Describe("ReconcileState eligibility", Label(testlabels.API), func() {

	It("Spec 021 T031: a nil state yields unsupported verdicts", func() {
		var st *network.ReconcileState
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeFalse())
		Expect(st.Eligibility().HotRemove("VirtualVmxnet3").Supported).To(BeFalse())
	})

	It("Spec 021 T031: a state without a resolver yields unsupported verdicts", func() {
		st := &network.ReconcileState{}
		v := st.Eligibility().HotAdd("VirtualVmxnet3")
		Expect(v.Supported).To(BeFalse())
		Expect(v.Message).ToNot(BeEmpty())
	})

	It("Spec 021 T031: memoizes a successful resolution", func() {
		calls := 0
		st := &network.ReconcileState{}
		st.SetEligibilityResolver(func() network.Eligibility {
			calls++
			return network.NewEligibility(eligOption(), eligPhoton)
		})
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeTrue())
		Expect(st.Eligibility().HotRemove("VirtualVmxnet3").Supported).To(BeTrue())
		Expect(calls).To(Equal(1))
	})

	It("Spec 021 T031: does not memoize a failed resolution", func() {
		calls := 0
		st := &network.ReconcileState{}
		st.SetEligibilityResolver(func() network.Eligibility {
			calls++
			if calls == 1 {
				return network.UnknownEligibility(errors.New("boom"))
			}
			return network.NewEligibility(eligOption(), eligPhoton)
		})
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeFalse())
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeTrue())
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeTrue())
		Expect(calls).To(Equal(2))
	})

	It("Spec 021 T031: replacing the resolver discards a memoized resolution", func() {
		st := &network.ReconcileState{}
		st.SetEligibilityResolver(func() network.Eligibility {
			return network.NewEligibility(eligOption(), eligPhoton)
		})
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeTrue())
		st.SetEligibilityResolver(func() network.Eligibility {
			return network.NewEligibility(eligOption(), eligWinNT)
		})
		Expect(st.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeFalse())
	})
})
