// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"strings"

	"github.com/vmware/govmomi/object"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	netopv1alpha1 "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vpcv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"

	ncpv1alpha1 "github.com/vmware-tanzu/vm-operator/external/ncp/api/v1alpha1"

	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
	pkgctx "github.com/vmware-tanzu/vm-operator/pkg/context"
)

// The provider-dispatched matcher below is retained only for the NIC unit
// number schema-upgrade backfill until that backfill uses MatchInterfaces.
// Status, boot options, and device reconciliation use MatchInterfaces.

// FindMatchingEthCardForInterfaceSpec resolves a spec interface to the index
// of its matching ethernet device in ethCards via provider-dispatched
// MAC/ExternalID/backing matching, returning -1 when no device satisfies the
// network provider's criteria. It dispatches on the configured
// NetworkProviderType: VDS, NSXT, VPC, or Named. The matcher compares the MAC
// only when the interface specifies one, the ExternalID only when non-empty,
// and the backing per provider — mirroring FindMatchingEthCard's predicate.
// It is used by the schema-upgrade backfill.
func FindMatchingEthCardForInterfaceSpec(
	vmCtx pkgctx.VirtualMachineContext,
	client ctrlclient.Client,
	interfaceSpec vmopv1.VirtualMachineNetworkInterfaceSpec,
	ethCards object.VirtualDeviceList) int {

	if !pkgcfg.FromContext(vmCtx).Features.PerNamespaceNetworkProvider {
		if pkgcfg.FromContext(vmCtx).NetworkProviderType == pkgcfg.NetworkProviderTypeNamed {
			return findMatchingEthCardNamed(vmCtx, client, interfaceSpec, ethCards)
		}
	}

	if interfaceSpec.ExternalRef != nil {
		return findMatchingEthCardExternal(vmCtx, client, interfaceSpec, ethCards)
	}

	matchingIdx := -1

	// For this interface spec, try to find the Ethernet card that it most likely
	// maps to. For an added/removed/changed interface, the device might not have
	// been added yet so we have to use something derived from the interface spec
	// to match it with a present device.
	if group, err := getNetworkInterfaceAPIGroup(interfaceSpec); err == nil {
		switch group {
		case netopv1alpha1.SchemeGroupVersion.Group:
			matchingIdx = findMatchingEthCardVDS(vmCtx, client, interfaceSpec, ethCards)
		case ncpv1alpha1.SchemeGroupVersion.Group:
			matchingIdx = findMatchingEthCardNSXT(vmCtx, client, interfaceSpec, ethCards)
		case vpcv1alpha1.GroupVersion.Group:
			matchingIdx = findMatchingEthCardVPC(vmCtx, client, interfaceSpec, ethCards)
		}
	}

	return matchingIdx
}

func findMatchingEthCardVDS(
	vmCtx pkgctx.VirtualMachineContext,
	client ctrlclient.Client,
	interfaceSpec vmopv1.VirtualMachineNetworkInterfaceSpec,
	ethCards object.VirtualDeviceList) int {

	networkName := interfaceSpec.Network.Name

	netIf := &netopv1alpha1.NetworkInterface{}
	netIfKey := types.NamespacedName{
		Namespace: vmCtx.VM.Namespace,
		Name:      NetOPCRName(vmCtx.VM.Name, networkName, interfaceSpec.Name, true),
	}

	// Check if a networkIf object exists with the older (v1a1) naming convention.
	if err := client.Get(vmCtx, netIfKey, netIf); err != nil {
		if !apierrors.IsNotFound(err) {
			return -1
		}

		// If NotFound set the netIf to the new v1a2 naming convention.
		netIf.ObjectMeta = metav1.ObjectMeta{
			Name:      NetOPCRName(vmCtx.VM.Name, networkName, interfaceSpec.Name, false),
			Namespace: vmCtx.VM.Namespace,
		}

		if err := client.Get(vmCtx, ctrlclient.ObjectKeyFromObject(netIf), netIf); err != nil {
			return -1
		}
	}

	// The NetworkInterface does not have a Spec field for a MAC address, but if our
	// interface spec has one, then we would have used that to create the EthCard so
	// match on that too.
	macAddress := interfaceSpec.MACAddr

	return findMatchingEthCardNetOpNetIf(netIf, ethCards, macAddress)
}

func findMatchingEthCardExternal(
	vmCtx pkgctx.VirtualMachineContext,
	client ctrlclient.Client,
	interfaceSpec vmopv1.VirtualMachineNetworkInterfaceSpec,
	ethCards object.VirtualDeviceList) int {

	group, err := getNetworkInterfaceAPIGroup(interfaceSpec)
	if err != nil {
		return -1
	}

	obj, err := newExternalNetworkInterfaceObject(group)
	if err != nil {
		return -1
	}

	key := ctrlclient.ObjectKey{Namespace: vmCtx.VM.Namespace, Name: interfaceSpec.ExternalRef.Name}
	if err := client.Get(vmCtx, key, obj); err != nil {
		return -1
	}

	switch netIf := obj.(type) {
	case *netopv1alpha1.NetworkInterface:
		return findMatchingEthCardNetOpNetIf(netIf, ethCards, interfaceSpec.MACAddr)
	case *ncpv1alpha1.VirtualNetworkInterface:
		return findMatchingEthCardNCPNetIf(netIf, ethCards)
	case *vpcv1alpha1.SubnetPort:
		return findMatchingEthCardVPCSubnetPort(netIf, ethCards)
	}

	return -1
}

func findMatchingEthCardNSXT(
	vmCtx pkgctx.VirtualMachineContext,
	client ctrlclient.Client,
	interfaceSpec vmopv1.VirtualMachineNetworkInterfaceSpec,
	ethCards object.VirtualDeviceList) int {

	networkName := interfaceSpec.Network.Name

	vnetIf := &ncpv1alpha1.VirtualNetworkInterface{}
	vnetIfKey := types.NamespacedName{
		Namespace: vmCtx.VM.Namespace,
		Name:      NCPCRName(vmCtx.VM.Name, networkName, interfaceSpec.Name, true),
	}

	// Check if a networkIf object exists with the older (v1a1) naming convention.
	if err := client.Get(vmCtx, vnetIfKey, vnetIf); err != nil {
		if !apierrors.IsNotFound(err) {
			return -1
		}

		// If NotFound set the vnetIf to use the new v1a2 naming convention.
		vnetIf.ObjectMeta = metav1.ObjectMeta{
			Name:      NCPCRName(vmCtx.VM.Name, networkName, interfaceSpec.Name, false),
			Namespace: vmCtx.VM.Namespace,
		}

		if err := client.Get(vmCtx, ctrlclient.ObjectKeyFromObject(vnetIf), vnetIf); err != nil {
			return -1
		}
	}

	return findMatchingEthCardNCPNetIf(vnetIf, ethCards)
}

func findMatchingEthCardVPC(
	vmCtx pkgctx.VirtualMachineContext,
	client ctrlclient.Client,
	interfaceSpec vmopv1.VirtualMachineNetworkInterfaceSpec,
	ethCards object.VirtualDeviceList) int {

	subnetPort := &vpcv1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: vmCtx.VM.Namespace,
			Name:      VPCCRName(vmCtx.VM.Name, interfaceSpec.Network.Name, interfaceSpec.Name),
		},
	}

	if err := client.Get(vmCtx, ctrlclient.ObjectKeyFromObject(subnetPort), subnetPort); err != nil {
		return -1
	}

	return findMatchingEthCardVPCSubnetPort(subnetPort, ethCards)
}

func findMatchingEthCardNamed(
	_ pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	interfaceSpec vmopv1.VirtualMachineNetworkInterfaceSpec,
	ethCards object.VirtualDeviceList) int {

	if interfaceSpec.Network == nil || interfaceSpec.Network.Name == "" {
		return -1
	}

	for i, dev := range ethCards {
		bEthCard, ok := dev.(vimtypes.BaseVirtualEthernetCard)
		if !ok {
			continue
		}

		if mac := interfaceSpec.MACAddr; mac != "" {
			if !strings.EqualFold(mac, bEthCard.GetVirtualEthernetCard().MacAddress) {
				continue
			}
		}

		network, ok := dev.GetVirtualDevice().Backing.(*vimtypes.VirtualEthernetCardNetworkBackingInfo)
		if ok && network.DeviceName == interfaceSpec.Network.Name {
			return i
		}
	}

	return -1
}
