// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/vmware/govmomi/task"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"

	"github.com/vmware-tanzu/vm-operator/pkg/constants/testlabels"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/network"
)

// taskFault returns the error a failed reconfigure task returns for f.
func taskFault(f vimtypes.BaseMethodFault, msg string) error {
	return fmt.Errorf("reconfigure VM task failed: %w", task.Error{
		LocalizedMethodFault: &vimtypes.LocalizedMethodFault{
			Fault:            f,
			LocalizedMessage: msg,
		},
	})
}

// diskSpec is a device change another contributor to the reconfigure adds
// ahead of the network changes.
func diskSpec() vimtypes.BaseVirtualDeviceConfigSpec {
	return &vimtypes.VirtualDeviceConfigSpec{
		Operation: vimtypes.VirtualDeviceConfigSpecOperationEdit,
		Device: &vimtypes.VirtualDisk{
			VirtualDevice: vimtypes.VirtualDevice{Key: 2000},
		},
	}
}

var _ = Describe("AttributeDeviceFaults", Label(testlabels.API), func() {
	It("Spec 021 T027: attributes an InvalidDeviceSpec on an added card to its interface", func() {
		info := matchInfo([]network.InterfaceState{
			readyIface("eth0", dvpgTarget(matchPGA)),
			readyIface("eth1", dvpgTarget(matchPGB)),
		}, dvpgCard(4000, 7, matchPGA))
		p := matchAndPlan(matchContext(false), info, poweredOffInput("eth0", "eth1"))
		Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "eth1=Add"}))

		// The disk change comes first, so the card's index in the submitted
		// device changes differs from its index in the plan.
		changes := append([]vimtypes.BaseVirtualDeviceConfigSpec{diskSpec()},
			p.DeviceChanges().Specs()...)
		err := taskFault(&vimtypes.InvalidDeviceSpec{DeviceIndex: 1},
			"Invalid configuration for device '1'.")

		faults := network.AttributeDeviceFaults(info, p, changes, err)
		Expect(faults).To(HaveLen(1))
		Expect(faults[0].Interface).To(Equal("eth1"))
		Expect(faults[0].Adapter).To(BeZero())
		Expect(faults[0].Message).To(Equal(
			"add an adapter for network interface \"eth1\" failed: " +
				"Invalid configuration for device '1'."))
	})

	It("Spec 021 T027: attributes a fault derived from InvalidDeviceSpec on a removal", func() {
		info := matchInfo(nil, dvpgCard(4000, 7, matchPGA))
		p := matchAndPlan(matchContext(false), info, poweredOffInput())
		Expect(actionKinds(p)).To(Equal([]string{"adapter-4000=Remove"}))

		err := taskFault(&vimtypes.InvalidDeviceOperation{
			InvalidDeviceSpec: vimtypes.InvalidDeviceSpec{DeviceIndex: 0},
		}, "Invalid operation for device '0'.")

		faults := network.AttributeDeviceFaults(info, p, p.DeviceChanges().Specs(), err)
		Expect(faults).To(Equal([]network.DeviceFault{{
			Adapter: 4000,
			Message: "remove adapter 4000 that no network interface owns failed: " +
				"Invalid operation for device '0'.",
		}}))
	})

	It("Spec 021 T027: attributes an Edit of a claimed adapter that the plan does not change", func() {
		info := matchInfo(
			[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))},
			dvpgCard(4000, 7, matchPGA))
		p := matchAndPlan(matchContext(false), info, poweredOffInput("eth0"))
		Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp"}))

		// E.g. a NIC tuning Edit of the unchanged adapter.
		changes := []vimtypes.BaseVirtualDeviceConfigSpec{
			&vimtypes.VirtualDeviceConfigSpec{
				Operation: vimtypes.VirtualDeviceConfigSpecOperationEdit,
				Device:    dvpgCard(4000, 7, matchPGA),
			},
		}
		err := soap.WrapVimFault(&vimtypes.InvalidDeviceSpec{DeviceIndex: 0})

		faults := network.AttributeDeviceFaults(info, p, changes, err)
		Expect(faults).To(HaveLen(1))
		Expect(faults[0].Interface).To(Equal("eth0"))
		Expect(faults[0].Adapter).To(Equal(int32(4000)))
		Expect(faults[0].Message).To(HavePrefix(
			"change adapter 4000 of network interface \"eth0\" failed: "))
	})

	It("Spec 021 T027: finds the fault in a fault cause", func() {
		info := matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))})
		p := matchAndPlan(matchContext(false), info, poweredOffInput("eth0"))

		outer := &vimtypes.GenericVmConfigFault{}
		outer.FaultCause = &vimtypes.LocalizedMethodFault{
			Fault:            &vimtypes.InvalidDeviceSpec{DeviceIndex: 0},
			LocalizedMessage: "Invalid configuration for device '0'.",
		}

		faults := network.AttributeDeviceFaults(info, p, p.DeviceChanges().Specs(),
			taskFault(outer, "A general system error occurred."))
		Expect(faults).To(HaveLen(1))
		Expect(faults[0].Interface).To(Equal("eth0"))
		Expect(faults[0].Message).To(HaveSuffix("failed: Invalid configuration for device '0'."))
	})

	DescribeTable("Spec 021 T027: attributes nothing",
		func(errFn func(changes []vimtypes.BaseVirtualDeviceConfigSpec) error) {
			info := matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))})
			p := matchAndPlan(matchContext(false), info, poweredOffInput("eth0"))
			changes := append([]vimtypes.BaseVirtualDeviceConfigSpec{diskSpec()},
				p.DeviceChanges().Specs()...)

			Expect(network.AttributeDeviceFaults(info, p, changes, errFn(changes))).To(BeEmpty())
		},
		Entry("without an error", func([]vimtypes.BaseVirtualDeviceConfigSpec) error {
			return nil
		}),
		Entry("for an error without a fault", func([]vimtypes.BaseVirtualDeviceConfigSpec) error {
			return errors.New("connection reset")
		}),
		Entry("for a fault without a device index", func([]vimtypes.BaseVirtualDeviceConfigSpec) error {
			return taskFault(&vimtypes.GenericVmConfigFault{}, "msg.vigor.hotRemoveStillExists")
		}),
		Entry("for a fault on another device", func([]vimtypes.BaseVirtualDeviceConfigSpec) error {
			return taskFault(&vimtypes.InvalidDeviceSpec{DeviceIndex: 0}, "disk")
		}),
		Entry("for a device index out of range", func(changes []vimtypes.BaseVirtualDeviceConfigSpec) error {
			return taskFault(&vimtypes.InvalidDeviceSpec{DeviceIndex: int32(len(changes))}, "out of range")
		}),
	)

	It("Spec 021 T027: attributes nothing without a plan", func() {
		Expect(network.AttributeDeviceFaults(nil, nil, nil,
			taskFault(&vimtypes.InvalidDeviceSpec{}, "x"))).To(BeEmpty())
	})
})
