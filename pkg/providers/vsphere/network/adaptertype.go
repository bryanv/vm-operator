// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
)

// adapterType describes an adapter type that an interface's spec.type can
// request and that VM Operator can build.
type adapterType struct {
	// api is the interface type that requests the adapter type.
	api vmopv1.VirtualMachineNetworkInterfaceType

	// card is the govmomi name of the card type, as used by
	// object.EthernetCardTypes().CreateEthernetCard.
	card string

	// device is the concrete vSphere type name of the card, e.g.
	// "VirtualVmxnet3", as reported by DeviceTypeName.
	device string
}

// adapterTypes lists the adapter types VM Operator builds. SRIOV is not
// listed: an SR-IOV card needs a physical function backing that the
// interface spec cannot express, so it cannot be built yet.
var adapterTypes = []adapterType{
	{vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3, "vmxnet3", "VirtualVmxnet3"},
	{vmopv1.VirtualMachineNetworkInterfaceTypeE1000, "e1000", "VirtualE1000"},
	{vmopv1.VirtualMachineNetworkInterfaceTypeE1000e, "e1000e", "VirtualE1000e"},
	{vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet2, "vmxnet2", "VirtualVmxnet2"},
	{vmopv1.VirtualMachineNetworkInterfaceTypePCNet32, "pcnet32", "VirtualPCNet32"},
}

// CardTypeForInterfaceType returns the govmomi name of the card type that is
// built for a new adapter of an interface of type t. VMXNet3, SRIOV, an
// unset type, and an unrecognized type build a VMXNET3 card, the default the
// API documents for a new interface. SRIOV keeps the VMXNET3 fallback until
// SR-IOV support lands (spec 021 G16).
func CardTypeForInterfaceType(t vmopv1.VirtualMachineNetworkInterfaceType) string {
	for _, a := range adapterTypes {
		if a.api == t {
			return a.card
		}
	}
	return "vmxnet3"
}

// cardDeviceTypeName returns the concrete vSphere type name of the card type
// with the given govmomi name, e.g. "VirtualE1000e" for "e1000e". An unknown
// or empty name is the VMXNET3 card that BuildAdd builds for it.
func cardDeviceTypeName(card string) string {
	for _, a := range adapterTypes {
		if a.card == card {
			return a.device
		}
	}
	return "VirtualVmxnet3"
}

// interfaceTypeOfDevice returns the interface type of an adapter of the given
// concrete vSphere type, and false when VM Operator does not build adapters
// of that type, e.g. an SR-IOV or VMXNET3 VRDMA card.
func interfaceTypeOfDevice(
	deviceType string) (vmopv1.VirtualMachineNetworkInterfaceType, bool) {

	for _, a := range adapterTypes {
		if a.device == deviceType {
			return a.api, true
		}
	}
	return "", false
}

// adapterTypeMismatch reports whether an interface of type t requests a
// different adapter type than the observed adapter's concrete type, so that
// with Policy.AdapterTypes the adapter is replaced (spec 021 G16):
//
//   - An omitted type accepts the observed type.
//   - SR-IOV is excluded from type changes until SR-IOV support lands: an
//     interface of type SRIOV, which VM Operator builds as a VMXNET3 card,
//     and an SR-IOV adapter never mismatch.
//   - An adapter of a type that VM Operator does not build, e.g. a VMXNET3
//     VRDMA card, accepts VMXNet3, which is what the NIC config backfill
//     records for it. Any other requested type is a mismatch, which the
//     planner cannot carry out because it cannot replace such an adapter.
func adapterTypeMismatch(
	t vmopv1.VirtualMachineNetworkInterfaceType,
	deviceType string) bool {

	if t == "" || t == vmopv1.VirtualMachineNetworkInterfaceTypeSRIOV ||
		deviceType == "VirtualSriovEthernetCard" {
		return false
	}
	if observed, ok := interfaceTypeOfDevice(deviceType); ok {
		return observed != t
	}
	return t != vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3
}
