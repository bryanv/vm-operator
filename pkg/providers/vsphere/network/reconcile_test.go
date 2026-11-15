// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/vmware/govmomi/object"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	netopv1alpha1 "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vpcv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	ncpv1alpha1 "github.com/vmware-tanzu/vm-operator/external/ncp/api/v1alpha1"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/network"
	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
	"github.com/vmware-tanzu/vm-operator/test/builder"
)

var _ = Describe("ReconcileNetworkInterfaces", func() {

	var (
		ctx             context.Context
		results         *network.NetworkInterfaceResults
		currentEthCards object.VirtualDeviceList

		deviceChanges []vimtypes.BaseVirtualDeviceConfigSpec
		err           error
	)

	BeforeEach(func() {
		ctx = pkgcfg.NewContextWithDefaultConfig()
		results = &network.NetworkInterfaceResults{}
	})

	JustBeforeEach(func() {
		deviceChanges, err = network.ReconcileNetworkInterfaces(
			ctx,
			results,
			currentEthCards)
	})

	DescribeTableSubtree("NetworkConfig",
		func(networkCfg builder.VCSimNetworkConfig) {
			const (
				interfaceName0 = "eth0"
			)

			var (
				ethCard vimtypes.BaseVirtualEthernetCard
				obj     ctrlclient.Object
			)

			BeforeEach(func() {
				ethCard = &vimtypes.VirtualVmxnet3{}

				switch networkCfg.Provider {
				case pkgcfg.NetworkProviderTypeVDS:
					ethCard.GetVirtualEthernetCard().AddressType = string(vimtypes.VirtualEthernetCardMacTypeGenerated)
					ethCard.GetVirtualEthernetCard().MacAddress = ""
					ethCard.GetVirtualEthernetCard().ExternalId = ""
					ethCard.GetVirtualEthernetCard().Backing = &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
						Port: vimtypes.DistributedVirtualSwitchPortConnection{
							PortgroupKey: "pg-1",
						},
					}
				case pkgcfg.NetworkProviderTypeNSXT:
					ethCard.GetVirtualEthernetCard().MacAddress = "my-mac"
					ethCard.GetVirtualEthernetCard().AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
					ethCard.GetVirtualEthernetCard().ExternalId = "my-ext-id"
					ethCard.GetVirtualEthernetCard().Backing = &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
						Port: vimtypes.DistributedVirtualSwitchPortConnection{
							PortgroupKey: "pg-1",
						},
					}
				case pkgcfg.NetworkProviderTypeVPC:
					ethCard.GetVirtualEthernetCard().MacAddress = "my-mac"
					ethCard.GetVirtualEthernetCard().AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
					ethCard.GetVirtualEthernetCard().ExternalId = "my-ext-id"
					ethCard.GetVirtualEthernetCard().SubnetId = "/projects/my-project/vpcs/foo/subnets/old-subnet"
					ethCard.GetVirtualEthernetCard().Backing = &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
						Port: vimtypes.DistributedVirtualSwitchPortConnection{
							PortgroupKey: "pg-1",
						},
					}
				default:
					// The named network environment requires no setup.
				}

				switch networkCfg.Provider {
				case pkgcfg.NetworkProviderTypeVDS:
					obj = &netopv1alpha1.NetworkInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-vds-interface",
							Labels: map[string]string{
								network.VMInterfaceNameLabel: interfaceName0,
							},
						},
						Status: netopv1alpha1.NetworkInterfaceStatus{
							NetworkID: "pg-1",
						},
					}
				case pkgcfg.NetworkProviderTypeNSXT:
					obj = &ncpv1alpha1.VirtualNetworkInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-ncp-interface",
							Labels: map[string]string{
								network.VMInterfaceNameLabel: interfaceName0,
							},
						},
						Status: ncpv1alpha1.VirtualNetworkInterfaceStatus{
							InterfaceID: ethCard.GetVirtualEthernetCard().ExternalId,
							MacAddress:  ethCard.GetVirtualEthernetCard().MacAddress,
						},
					}
				case pkgcfg.NetworkProviderTypeVPC:
					obj = &vpcv1alpha1.SubnetPort{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-vpc-interface",
							Labels: map[string]string{
								network.VMInterfaceNameLabel: interfaceName0,
							},
						},
						Status: vpcv1alpha1.SubnetPortStatus{
							Attachment: vpcv1alpha1.PortAttachment{
								ID: ethCard.GetVirtualEthernetCard().ExternalId,
							},
							NetworkInterfaceConfig: vpcv1alpha1.NetworkInterfaceConfig{
								MACAddress: ethCard.GetVirtualEthernetCard().MacAddress,
							},
						},
					}
				default:
					// The named network environment requires no setup.
				}
			})

			AfterEach(func() {
				ethCard = nil
				obj = nil
				currentEthCards = nil
			})

			It("Returns success for empty input", func() {
				Expect(err).ToNot(HaveOccurred())
				Expect(deviceChanges).To(BeEmpty())
			})

			When("Add", func() {
				BeforeEach(func() {
					results.Devices = append(results.Devices, network.Device{
						InterfaceName: interfaceName0,
						EthCard:       ethCard.(vimtypes.BaseVirtualDevice),
					})

				})

				It("Returns Add Operation", func() {
					Expect(err).ToNot(HaveOccurred())

					Expect(deviceChanges).To(HaveLen(1))
					dc0 := deviceChanges[0].GetVirtualDeviceConfigSpec()
					Expect(dc0.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationAdd))
					Expect(dc0.Device).To(Equal(ethCard.(vimtypes.BaseVirtualDevice)))
				})
			})

			When("Edit", func() {
				BeforeEach(func() {
					curEthCard := *ethCard.GetVirtualEthernetCard()

					ethCard.GetVirtualEthernetCard().Backing = &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
						Port: vimtypes.DistributedVirtualSwitchPortConnection{
							PortgroupKey: "pg-new-42",
						},
					}

					results.Devices = append(results.Devices, network.Device{
						InterfaceName: interfaceName0,
						EthCard:       ethCard.(vimtypes.BaseVirtualDevice),
					})

					results.OrphanedNetworkInterfaces = append(results.OrphanedNetworkInterfaces, obj)

					currentEthCards = append(currentEthCards, &curEthCard)
				})

				It("Returns Edit Operation", func() {
					Expect(err).ToNot(HaveOccurred())

					Expect(deviceChanges).To(HaveLen(1))
					dc0 := deviceChanges[0].GetVirtualDeviceConfigSpec()
					Expect(dc0.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationEdit))
					Expect(dc0.Device.GetVirtualDevice().Backing).To(Equal(ethCard.GetVirtualEthernetCard().Backing))
					Expect(dc0.Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().SubnetId).To(BeEmpty())
				})

				When("Network Interface CR is old and does not have interface name label", func() {
					BeforeEach(func() {
						obj.SetName("foo-" + interfaceName0)
						delete(obj.GetLabels(), network.VMInterfaceNameLabel)
					})

					It("Returns Edit Operation", func() {
						Expect(err).ToNot(HaveOccurred())

						Expect(deviceChanges).To(HaveLen(1))
						dc0 := deviceChanges[0].GetVirtualDeviceConfigSpec()
						Expect(dc0.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationEdit))
						Expect(dc0.Device.GetVirtualDevice().Backing).To(Equal(ethCard.GetVirtualEthernetCard().Backing))
						Expect(dc0.Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().SubnetId).To(BeEmpty())
					})

					When("An earlier, non-matching orphaned CR without the label also exists", func() {
						BeforeEach(func() {
							// decoyObj also lacks the interface name label but is
							// for a different interface, so it does not match any
							// current ethernet card. It is placed ahead of obj so
							// that finding obj requires looking past index 0 of
							// the without-label candidates.
							decoyObj := obj.DeepCopyObject().(ctrlclient.Object)
							decoyObj.SetName("foo-some-other-interface")
							delete(decoyObj.GetLabels(), network.VMInterfaceNameLabel)

							switch d := decoyObj.(type) {
							case *netopv1alpha1.NetworkInterface:
								d.Status.NetworkID = "decoy-network-id"
							case *ncpv1alpha1.VirtualNetworkInterface:
								d.Status.InterfaceID = "decoy-ext-id"
							case *vpcv1alpha1.SubnetPort:
								d.Status.Attachment.ID = "decoy-ext-id"
							}

							results.OrphanedNetworkInterfaces = append(
								[]ctrlclient.Object{decoyObj}, results.OrphanedNetworkInterfaces...)
						})

						It("still matches obj and returns Edit Operation", func() {
							Expect(err).ToNot(HaveOccurred())

							Expect(deviceChanges).To(HaveLen(1))
							dc0 := deviceChanges[0].GetVirtualDeviceConfigSpec()
							Expect(dc0.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationEdit))
							Expect(dc0.Device.GetVirtualDevice().Backing).To(Equal(ethCard.GetVirtualEthernetCard().Backing))
							Expect(dc0.Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().SubnetId).To(BeEmpty())
						})
					})
				})
			})

			When("Remove", func() {
				BeforeEach(func() {
					currentEthCards = append(currentEthCards, ethCard.(vimtypes.BaseVirtualDevice))
				})

				It("Returns Remove Operation", func() {
					Expect(err).ToNot(HaveOccurred())

					Expect(deviceChanges).To(HaveLen(1))
					dc0 := deviceChanges[0].GetVirtualDeviceConfigSpec()
					Expect(dc0.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationRemove))
					Expect(dc0.Device.GetVirtualDevice().Backing).To(Equal(ethCard.GetVirtualEthernetCard().Backing))
				})
			})
		},
		Entry("VDS", builder.VCSimNetworkVDS),
		Entry("NSX-T", builder.VCSimNetworkNSXT),
		Entry("VPC", builder.VCSimNetworkVPC),
	)
})

func charDVPGBacking(switchUUID, pgKey string) *vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo {
	return &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
		Port: vimtypes.DistributedVirtualSwitchPortConnection{
			SwitchUuid:   switchUUID,
			PortgroupKey: pgKey,
		},
	}
}

func charStdBacking(deviceName string) *vimtypes.VirtualEthernetCardNetworkBackingInfo {
	return &vimtypes.VirtualEthernetCardNetworkBackingInfo{
		VirtualDeviceDeviceBackingInfo: vimtypes.VirtualDeviceDeviceBackingInfo{
			DeviceName: deviceName,
		},
	}
}

func charOpaqueBacking(id string) *vimtypes.VirtualEthernetCardOpaqueNetworkBackingInfo {
	return &vimtypes.VirtualEthernetCardOpaqueNetworkBackingInfo{
		OpaqueNetworkId:   id,
		OpaqueNetworkType: "nsx.LogicalSwitch",
	}
}

// charCard describes an Ethernet card for the characterization tests.
type charCard struct {
	key         int32
	addressType vimtypes.VirtualEthernetCardMacType
	mac         string
	externalID  string
	subnetID    string
	backing     vimtypes.BaseVirtualDeviceBackingInfo
}

func (c charCard) vmxnet3() *vimtypes.VirtualVmxnet3 {
	card := &vimtypes.VirtualVmxnet3{}
	c.apply(card.GetVirtualEthernetCard())
	return card
}

func (c charCard) e1000e() *vimtypes.VirtualE1000e {
	card := &vimtypes.VirtualE1000e{}
	c.apply(card.GetVirtualEthernetCard())
	return card
}

func (c charCard) apply(card *vimtypes.VirtualEthernetCard) {
	card.Key = c.key
	card.AddressType = string(c.addressType)
	card.MacAddress = c.mac
	card.ExternalId = c.externalID
	card.SubnetId = c.subnetID
	card.Backing = c.backing
}

// Characterization (spec 021 T012): pins pre-restructuring behavior.
var _ = Describe("FindMatchingEthCard characterization", func() {

	const (
		mac1     = "00:50:56:aa:bb:01"
		mac1Up   = "00:50:56:AA:BB:01"
		mac2     = "00:50:56:aa:bb:02"
		extID1   = "ext-id-1"
		extID2   = "ext-id-2"
		switch1  = "switch-uuid-1"
		switch2  = "switch-uuid-2"
		pg1      = "dvportgroup-1"
		pg2      = "dvportgroup-2"
		netName1 = "network-1"
		netName2 = "network-2"
		gen      = vimtypes.VirtualEthernetCardMacTypeGenerated
		manual   = vimtypes.VirtualEthernetCardMacTypeManual
		assigned = vimtypes.VirtualEthernetCardMacTypeAssigned
	)

	DescribeTable("matching rules",
		func(desired charCard, current []charCard, expectedIdx int) {
			var currentEthCards object.VirtualDeviceList
			for _, c := range current {
				currentEthCards = append(currentEthCards, c.vmxnet3())
			}
			Expect(network.FindMatchingEthCard(currentEthCards, desired.vmxnet3(), nil)).To(Equal(expectedIdx))
		},

		// Backing.
		Entry("DVPG backing with same switch and portgroup matches",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, mac: mac1, backing: charDVPGBacking(switch1, pg1)}},
			0),
		Entry("DVPG backing with different portgroup does not match",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, backing: charDVPGBacking(switch1, pg2)}},
			-1),
		Entry("DVPG backing with different switch does not match",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, backing: charDVPGBacking(switch2, pg1)}},
			-1),
		Entry("standard backing with same device name matches",
			charCard{addressType: gen, backing: charStdBacking(netName1)},
			[]charCard{{key: 4000, backing: charStdBacking(netName1)}},
			0),
		Entry("standard backing with different device name does not match",
			charCard{addressType: gen, backing: charStdBacking(netName1)},
			[]charCard{{key: 4000, backing: charStdBacking(netName2)}},
			-1),
		Entry("opaque backing with same ID and type matches",
			charCard{addressType: gen, backing: charOpaqueBacking("ls-1")},
			[]charCard{{key: 4000, backing: charOpaqueBacking("ls-1")}},
			0),
		Entry("opaque backing with different ID does not match",
			charCard{addressType: gen, backing: charOpaqueBacking("ls-1")},
			[]charCard{{key: 4000, backing: charOpaqueBacking("ls-2")}},
			-1),
		Entry("different backing types do not match",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, backing: charStdBacking(pg1)}},
			-1),
		Entry("current card without a backing never matches",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000}},
			-1),
		Entry("desired card without a backing never matches",
			charCard{addressType: gen},
			[]charCard{{key: 4000, backing: charDVPGBacking(switch1, pg1)}},
			-1),

		// MAC address.
		Entry("Manual MAC is compared case-insensitively",
			charCard{addressType: manual, mac: mac1Up, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, mac: mac1, backing: charDVPGBacking(switch1, pg1)}},
			0),
		Entry("Manual MAC mismatch does not match even with the same backing",
			charCard{addressType: manual, mac: mac1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, mac: mac2, backing: charDVPGBacking(switch1, pg1)}},
			-1),
		Entry("Generated MAC is not compared",
			charCard{addressType: gen, mac: mac1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, mac: mac2, backing: charDVPGBacking(switch1, pg1)}},
			0),
		Entry("Assigned MAC is not compared",
			charCard{addressType: assigned, mac: mac1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, mac: mac2, backing: charDVPGBacking(switch1, pg1)}},
			0),

		// External ID.
		Entry("non-empty external ID must be equal",
			charCard{addressType: gen, externalID: extID1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, externalID: extID2, backing: charDVPGBacking(switch1, pg1)}},
			-1),
		Entry("equal external ID matches",
			charCard{addressType: gen, externalID: extID1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, externalID: extID1, backing: charDVPGBacking(switch1, pg1)}},
			0),
		Entry("empty desired external ID ignores the current card's external ID",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{{key: 4000, externalID: extID1, backing: charDVPGBacking(switch1, pg1)}},
			0),

		// Several candidates and disagreeing evidence. Every check must pass on
		// the same card; there is no precedence between evidence types.
		Entry("first matching card in device order wins when several match",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{
				{key: 4000, mac: mac1, backing: charDVPGBacking(switch1, pg1)},
				{key: 4001, mac: mac2, backing: charDVPGBacking(switch1, pg1)},
			},
			0),
		Entry("non-matching cards before the match are skipped",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{
				{key: 4000, backing: charDVPGBacking(switch1, pg2)},
				{key: 4001, backing: charDVPGBacking(switch1, pg1)},
			},
			1),
		Entry("Manual MAC on one card and backing on another is no match",
			charCard{addressType: manual, mac: mac1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{
				{key: 4000, mac: mac1, backing: charDVPGBacking(switch1, pg2)},
				{key: 4001, mac: mac2, backing: charDVPGBacking(switch1, pg1)},
			},
			-1),
		Entry("external ID on one card and backing on another is no match",
			charCard{addressType: gen, externalID: extID1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{
				{key: 4000, externalID: extID1, backing: charDVPGBacking(switch1, pg2)},
				{key: 4001, externalID: extID2, backing: charDVPGBacking(switch1, pg1)},
			},
			-1),
		Entry("Manual MAC and external ID on different cards is no match",
			charCard{addressType: manual, mac: mac1, externalID: extID1, backing: charDVPGBacking(switch1, pg1)},
			[]charCard{
				{key: 4000, mac: mac1, externalID: extID2, backing: charDVPGBacking(switch1, pg1)},
				{key: 4001, mac: mac2, externalID: extID1, backing: charDVPGBacking(switch1, pg1)},
			},
			-1),
		Entry("no current cards is no match",
			charCard{addressType: gen, backing: charDVPGBacking(switch1, pg1)},
			nil,
			-1),
	)
})

// Characterization (spec 021 T012): pins pre-restructuring behavior.
var _ = Describe("ReconcileNetworkInterfaces characterization", func() {

	const (
		interfaceName0 = "eth0"
		interfaceName1 = "eth1"
		switchUUID     = "switch-uuid"
		oldPG          = "dvportgroup-old"
		newPG          = "dvportgroup-new"
		otherPG        = "dvportgroup-other"
		stalePG        = "dvportgroup-stale"
		oldMAC         = "00:50:56:00:00:01"
		newMAC         = "00:50:56:00:00:02"
		oldExtID       = "ext-id-old"
		newExtID       = "ext-id-new"
		oldSubnetID    = "/projects/p/vpcs/v/subnets/old"
		gen            = vimtypes.VirtualEthernetCardMacTypeGenerated
		manual         = vimtypes.VirtualEthernetCardMacTypeManual
	)

	var (
		ctx             context.Context
		results         *network.NetworkInterfaceResults
		currentEthCards object.VirtualDeviceList
		deviceChanges   []vimtypes.BaseVirtualDeviceConfigSpec
		err             error
	)

	BeforeEach(func() {
		ctx = pkgcfg.NewContextWithDefaultConfig()
		results = &network.NetworkInterfaceResults{}
		currentEthCards = nil
	})

	JustBeforeEach(func() {
		deviceChanges, err = network.ReconcileNetworkInterfaces(ctx, results, currentEthCards)
	})

	ops := func() []vimtypes.VirtualDeviceConfigSpecOperation {
		var o []vimtypes.VirtualDeviceConfigSpecOperation
		for _, dc := range deviceChanges {
			o = append(o, dc.GetVirtualDeviceConfigSpec().Operation)
		}
		return o
	}

	When("the desired card matches a current card", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, mac: oldMAC, backing: charDVPGBacking(switchUUID, oldPG)}.e1000e())
			results.Devices = append(results.Devices, network.Device{
				InterfaceName: interfaceName0,
				EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, oldPG)}.vmxnet3(),
			})
		})

		It("emits no device change, regardless of the concrete card type", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceChanges).To(BeEmpty())
		})
	})

	When("the attachment changed and there are no orphaned CRs", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, mac: oldMAC, backing: charDVPGBacking(switchUUID, oldPG)}.e1000e())
			results.Devices = append(results.Devices, network.Device{
				InterfaceName: interfaceName0,
				EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, newPG)}.vmxnet3(),
			})
		})

		It("removes the current card and adds a new card, removes first", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))

			removed := deviceChanges[0].GetVirtualDeviceConfigSpec().Device
			Expect(removed).To(BeAssignableToTypeOf(&vimtypes.VirtualE1000e{}))
			Expect(removed.GetVirtualDevice().Key).To(Equal(int32(4000)))

			added := deviceChanges[1].GetVirtualDeviceConfigSpec().Device
			Expect(added).To(BeAssignableToTypeOf(&vimtypes.VirtualVmxnet3{}))
			Expect(added.GetVirtualDevice().Backing).To(Equal(charDVPGBacking(switchUUID, newPG)))
		})
	})

	DescribeTable("same-name orphaned CR Edit preserves the concrete card type and device key",
		func(desired charCard, current charCard, orphan ctrlclient.Object) {
			currentEthCards = object.VirtualDeviceList{current.e1000e()}
			results.Devices = []network.Device{{InterfaceName: interfaceName0, EthCard: desired.vmxnet3()}}
			results.OrphanedNetworkInterfaces = []ctrlclient.Object{orphan}

			deviceChanges, err = network.ReconcileNetworkInterfaces(ctx, results, currentEthCards)
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationEdit,
			}))

			edited := deviceChanges[0].GetVirtualDeviceConfigSpec().Device
			Expect(edited).To(BeAssignableToTypeOf(&vimtypes.VirtualE1000e{}))
			Expect(edited.GetVirtualDevice().Key).To(Equal(current.key))

			ethDev := edited.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
			Expect(ethDev.Backing).To(Equal(desired.backing))
			Expect(ethDev.AddressType).To(Equal(string(desired.addressType)))
			if desired.addressType == manual {
				// Only a provider-pinned MAC is asserted. For a generated MAC,
				// the Go value left in the struct is not a wire-level intent.
				Expect(ethDev.MacAddress).To(Equal(desired.mac))
			}
			Expect(ethDev.ExternalId).To(Equal(desired.externalID))
			Expect(ethDev.SubnetId).To(BeEmpty())
		},
		Entry("VDS",
			charCard{addressType: gen, externalID: newExtID, backing: charDVPGBacking(switchUUID, newPG)},
			charCard{key: 4000, addressType: gen, mac: oldMAC, externalID: oldExtID, backing: charDVPGBacking(switchUUID, oldPG)},
			&netopv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{Name: "vm-old-net-eth0", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName0}},
				Status:     netopv1alpha1.NetworkInterfaceStatus{NetworkID: oldPG, ExternalID: oldExtID},
			}),
		Entry("NSX-T",
			charCard{addressType: manual, mac: newMAC, externalID: newExtID, backing: charDVPGBacking(switchUUID, newPG)},
			charCard{key: 4000, addressType: manual, mac: oldMAC, externalID: oldExtID, backing: charDVPGBacking(switchUUID, oldPG)},
			&ncpv1alpha1.VirtualNetworkInterface{
				ObjectMeta: metav1.ObjectMeta{Name: "vm-old-net-eth0", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName0}},
				Status:     ncpv1alpha1.VirtualNetworkInterfaceStatus{InterfaceID: oldExtID, MacAddress: oldMAC},
			}),
		Entry("VPC",
			charCard{addressType: manual, mac: newMAC, externalID: newExtID, backing: charDVPGBacking(switchUUID, newPG)},
			charCard{key: 4000, addressType: manual, mac: oldMAC, externalID: oldExtID, subnetID: oldSubnetID, backing: charDVPGBacking(switchUUID, oldPG)},
			&vpcv1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{Name: "vm-old-net-eth0", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName0}},
				Status: vpcv1alpha1.SubnetPortStatus{
					Attachment:             vpcv1alpha1.PortAttachment{ID: oldExtID},
					NetworkInterfaceConfig: vpcv1alpha1.NetworkInterfaceConfig{MACAddress: oldMAC},
				},
			}),
	)

	When("the orphaned CR is labeled with a different interface name", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, mac: oldMAC, backing: charDVPGBacking(switchUUID, oldPG)}.e1000e())
			results.Devices = append(results.Devices, network.Device{
				InterfaceName: interfaceName0,
				EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, newPG)}.vmxnet3(),
			})
			results.OrphanedNetworkInterfaces = append(results.OrphanedNetworkInterfaces,
				&netopv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{Name: "vm-old-net-eth0", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName1}},
					Status:     netopv1alpha1.NetworkInterfaceStatus{NetworkID: oldPG},
				})
		})

		It("removes the current card and adds a new card", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
			Expect(deviceChanges[0].GetVirtualDeviceConfigSpec().Device.GetVirtualDevice().Key).To(Equal(int32(4000)))
		})
	})

	When("the same-name orphaned CR does not identify any current card", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, mac: oldMAC, backing: charDVPGBacking(switchUUID, oldPG)}.e1000e())
			results.Devices = append(results.Devices, network.Device{
				InterfaceName: interfaceName0,
				EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, newPG)}.vmxnet3(),
			})
			results.OrphanedNetworkInterfaces = append(results.OrphanedNetworkInterfaces,
				&netopv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{Name: "vm-other-net-eth0", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName0}},
					Status:     netopv1alpha1.NetworkInterfaceStatus{NetworkID: otherPG},
				})
		})

		It("removes the current card and adds a new card", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
		})
	})

	When("a card is claimed by an exact match before another interface's orphaned CR names it", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, mac: oldMAC, backing: charDVPGBacking(switchUUID, oldPG)}.e1000e())
			results.Devices = append(results.Devices,
				network.Device{
					InterfaceName: interfaceName0,
					EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, oldPG)}.vmxnet3(),
				},
				network.Device{
					InterfaceName: interfaceName1,
					EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, newPG)}.vmxnet3(),
				},
			)
			results.OrphanedNetworkInterfaces = append(results.OrphanedNetworkInterfaces,
				&netopv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{Name: "vm-old-net-eth1", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName1}},
					Status:     netopv1alpha1.NetworkInterfaceStatus{NetworkID: oldPG},
				})
		})

		It("keeps the claimed card and adds a new card for the other interface", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
			added := deviceChanges[0].GetVirtualDeviceConfigSpec().Device
			Expect(added.GetVirtualDevice().Backing).To(Equal(charDVPGBacking(switchUUID, newPG)))
		})
	})

	When("interfaces mix an exact match, an orphaned CR Edit, and an unmatched current card", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, mac: oldMAC, backing: charDVPGBacking(switchUUID, otherPG)}.vmxnet3(),
				charCard{key: 4001, addressType: gen, mac: newMAC, backing: charDVPGBacking(switchUUID, oldPG)}.e1000e(),
				charCard{key: 4002, addressType: gen, backing: charDVPGBacking(switchUUID, stalePG)}.vmxnet3(),
			)
			results.Devices = append(results.Devices,
				network.Device{
					InterfaceName: interfaceName0,
					EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, otherPG)}.vmxnet3(),
				},
				network.Device{
					InterfaceName: interfaceName1,
					EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, newPG)}.vmxnet3(),
				},
			)
			results.OrphanedNetworkInterfaces = append(results.OrphanedNetworkInterfaces,
				&netopv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{Name: "vm-old-net-eth1", Labels: map[string]string{network.VMInterfaceNameLabel: interfaceName1}},
					Status:     netopv1alpha1.NetworkInterfaceStatus{NetworkID: oldPG},
				})
		})

		It("removes the unmatched card first, then edits the orphan's card", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationEdit,
			}))

			removed := deviceChanges[0].GetVirtualDeviceConfigSpec().Device
			Expect(removed.GetVirtualDevice().Key).To(Equal(int32(4002)))

			edited := deviceChanges[1].GetVirtualDeviceConfigSpec().Device
			Expect(edited).To(BeAssignableToTypeOf(&vimtypes.VirtualE1000e{}))
			Expect(edited.GetVirtualDevice().Key).To(Equal(int32(4001)))
			Expect(edited.GetVirtualDevice().Backing).To(Equal(charDVPGBacking(switchUUID, newPG)))
		})
	})

	When("there are more current cards than desired interfaces", func() {
		BeforeEach(func() {
			currentEthCards = append(currentEthCards,
				charCard{key: 4000, addressType: gen, backing: charDVPGBacking(switchUUID, oldPG)}.vmxnet3(),
				charCard{key: 4001, addressType: gen, backing: charDVPGBacking(switchUUID, oldPG)}.vmxnet3(),
			)
			results.Devices = append(results.Devices, network.Device{
				InterfaceName: interfaceName0,
				EthCard:       charCard{addressType: gen, backing: charDVPGBacking(switchUUID, oldPG)}.vmxnet3(),
			})
		})

		It("keeps the first matching card and removes the rest", func() {
			Expect(err).ToNot(HaveOccurred())
			Expect(ops()).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
			}))
			Expect(deviceChanges[0].GetVirtualDeviceConfigSpec().Device.GetVirtualDevice().Key).To(Equal(int32(4001)))
		})
	})
})

var _ = Describe("ReconcileNetworkInterfaces unit numbers", func() {

	const (
		netA = "net-a"
		netB = "net-b"
	)

	// ethCard builds an ethernet card with the given properties. A generated
	// MAC (the common case) is an empty MAC with a non-Manual address type.
	ethCard := func(
		key int32,
		unit *int32,
		addressType, mac, externalID string,
		backing vimtypes.BaseVirtualDeviceBackingInfo,
	) vimtypes.BaseVirtualDevice {
		return &vimtypes.VirtualEthernetCard{
			VirtualDevice: vimtypes.VirtualDevice{
				Key:        key,
				UnitNumber: unit,
				Backing:    backing,
			},
			AddressType: addressType,
			MacAddress:  mac,
			ExternalId:  externalID,
		}
	}

	// ethCardV is ethCard for call sites that need the ethernet-card
	// interface (e.g. FindMatchingEthCard's desired-card argument).
	ethCardV := func(
		key int32,
		unit *int32,
		addressType, mac string,
		backing vimtypes.BaseVirtualDeviceBackingInfo,
	) vimtypes.BaseVirtualEthernetCard {
		return ethCard(key, unit, addressType, mac, "", backing).(vimtypes.BaseVirtualEthernetCard)
	}

	netBacking := func(name string) vimtypes.BaseVirtualDeviceBackingInfo {
		return &vimtypes.VirtualEthernetCardNetworkBackingInfo{
			VirtualDeviceDeviceBackingInfo: vimtypes.VirtualDeviceDeviceBackingInfo{
				DeviceName: name,
			},
		}
	}

	result := func(name string, dev vimtypes.BaseVirtualDevice, unit *int32) network.Device {
		return network.Device{
			InterfaceName: name,
			EthCard:       dev,
			UnitNumber:    unit,
		}
	}

	generated := string(vimtypes.VirtualEthernetCardMacTypeGenerated)
	manual := string(vimtypes.VirtualEthernetCardMacTypeManual)

	ops := func(dcs []vimtypes.BaseVirtualDeviceConfigSpec) []vimtypes.VirtualDeviceConfigSpecOperation {
		out := make([]vimtypes.VirtualDeviceConfigSpecOperation, 0, len(dcs))
		for _, dc := range dcs {
			out = append(out, dc.GetVirtualDeviceConfigSpec().Operation)
		}
		return out
	}

	unitOf := func(dc vimtypes.BaseVirtualDeviceConfigSpec) *int32 {
		return dc.GetVirtualDeviceConfigSpec().Device.GetVirtualDevice().UnitNumber
	}

	Describe("FindMatchingEthCard exact-only semantics", func() {

		It("matches only the card at the declared unit number", func() {
			cards := object.VirtualDeviceList{
				ethCard(4000, ptr.To(int32(8)), generated, "", "", netBacking(netA)),
				ethCard(4001, ptr.To(int32(9)), generated, "", "", netBacking(netB)),
			}
			Expect(network.FindMatchingEthCard(
				cards,
				ethCardV(0, ptr.To(int32(9)), generated, "", netBacking(netA)),
				ptr.To(int32(9)))).To(Equal(1))
		})

		It("does not fall back to backing matching on a miss", func() {
			cards := object.VirtualDeviceList{
				ethCard(4000, ptr.To(int32(8)), generated, "", "", netBacking(netA)),
			}
			// Desired card backing-matches the card above, but declares a
			// different, unoccupied unit: no match, ever.
			Expect(network.FindMatchingEthCard(
				cards,
				ethCardV(0, ptr.To(int32(9)), generated, "", netBacking(netA)),
				ptr.To(int32(9)))).To(Equal(-1))
		})

		It("falls back to backing matching when no unit number is declared", func() {
			cards := object.VirtualDeviceList{
				ethCard(4000, ptr.To(int32(8)), generated, "", "", netBacking(netA)),
			}
			Expect(network.FindMatchingEthCard(
				cards,
				ethCardV(0, nil, generated, "", netBacking(netA)),
				nil)).To(Equal(0))
		})
	})

	Describe("AssignEthCardMacAddresses", func() {

		var unitNumbersEnabled bool

		BeforeEach(func() {
			unitNumbersEnabled = true
		})

		run := func(results *network.NetworkInterfaceResults, devs object.VirtualDeviceList) {
			ctx := pkgcfg.WithConfig(pkgcfg.Config{
				Features: pkgcfg.FeatureStates{VMNetworkUnitNumbers: unitNumbersEnabled},
			})
			network.AssignEthCardMacAddresses(ctx, results, devs)
		}

		It("does not let an earlier un-numbered result take a numbered result's device", func() {
			// Both results are new Adds on the same network. In spec order the
			// un-numbered eth0 comes first and would backing-match eth1's
			// device at unit 9 if claims were made in a single pass.
			results := &network.NetworkInterfaceResults{
				Devices: []network.Device{
					result("eth0", ethCard(0, nil, generated, "", "", netBacking(netA)), nil),
					result("eth1", ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA)), ptr.To(int32(9))),
				},
			}
			devs := object.VirtualDeviceList{
				ethCard(4009, ptr.To(int32(9)), generated, "aa:bb:cc:dd:ee:09", "", netBacking(netA)),
				ethCard(4007, ptr.To(int32(7)), generated, "aa:bb:cc:dd:ee:07", "", netBacking(netA)),
			}

			run(results, devs)

			Expect(results.Devices[1].EthCardKey).To(Equal(int32(4009)))
			Expect(results.Devices[1].MacAddress).To(Equal("aa:bb:cc:dd:ee:09"))
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4007)))
			Expect(results.Devices[0].MacAddress).To(Equal("aa:bb:cc:dd:ee:07"))
		})

		It("does not let an earlier un-numbered result take a device another result knows by key", func() {
			results := &network.NetworkInterfaceResults{
				Devices: []network.Device{
					result("eth0", ethCard(0, nil, generated, "", "", netBacking(netA)), nil),
					{
						InterfaceName: "eth1",
						EthCard:       ethCard(0, nil, generated, "", "", netBacking(netA)),
						EthCardKey:    4007,
					},
				},
			}
			devs := object.VirtualDeviceList{
				ethCard(4007, ptr.To(int32(7)), generated, "aa:bb:cc:dd:ee:07", "", netBacking(netA)),
				ethCard(4008, ptr.To(int32(8)), generated, "aa:bb:cc:dd:ee:08", "", netBacking(netA)),
			}

			run(results, devs)

			Expect(results.Devices[1].MacAddress).To(Equal("aa:bb:cc:dd:ee:07"))
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4008)))
			Expect(results.Devices[0].MacAddress).To(Equal("aa:bb:cc:dd:ee:08"))
		})

		It("leaves a numbered result unmatched when no device is at its unit number", func() {
			results := &network.NetworkInterfaceResults{
				Devices: []network.Device{
					result("eth0", ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA)), ptr.To(int32(9))),
				},
			}
			devs := object.VirtualDeviceList{
				ethCard(4007, ptr.To(int32(7)), generated, "aa:bb:cc:dd:ee:07", "", netBacking(netA)),
			}

			run(results, devs)

			Expect(results.Devices[0].EthCardKey).To(BeZero())
			Expect(results.Devices[0].MacAddress).To(BeEmpty())
		})

		sriovCard := func(key int32, mac string) *vimtypes.VirtualSriovEthernetCard {
			return &vimtypes.VirtualSriovEthernetCard{
				VirtualEthernetCard: vimtypes.VirtualEthernetCard{
					VirtualDevice: vimtypes.VirtualDevice{
						Key:        key,
						UnitNumber: ptr.To(int32(45)),
						Backing:    netBacking(netA),
					},
					AddressType: generated,
					MacAddress:  mac,
				},
			}
		}

		It("adopts a backing-matching SR-IOV card when a numbered result misses its slot", func() {
			// Powered-on VM: ReconcileNetworkInterfaces did not run, so the
			// result has no EthCardKey and its SR-IOV card is outside the
			// unit-number band.
			results := &network.NetworkInterfaceResults{
				Devices: []network.Device{
					result("eth0", ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA)), ptr.To(int32(9))),
				},
			}
			devs := object.VirtualDeviceList{
				sriovCard(4100, "aa:bb:cc:dd:ee:01"),
			}

			run(results, devs)

			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4100)))
			Expect(results.Devices[0].MacAddress).To(Equal("aa:bb:cc:dd:ee:01"))
		})

		It("does not let a numbered slot miss take the SR-IOV card an un-numbered result matches", func() {
			results := &network.NetworkInterfaceResults{
				Devices: []network.Device{
					result("eth0", ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA)), ptr.To(int32(9))),
					result("eth1", ethCard(0, nil, generated, "", "", netBacking(netA)), nil),
				},
			}
			devs := object.VirtualDeviceList{
				sriovCard(4100, "aa:bb:cc:dd:ee:01"),
			}

			run(results, devs)

			Expect(results.Devices[1].EthCardKey).To(Equal(int32(4100)))
			Expect(results.Devices[1].MacAddress).To(Equal("aa:bb:cc:dd:ee:01"))
			Expect(results.Devices[0].EthCardKey).To(BeZero())
			Expect(results.Devices[0].MacAddress).To(BeEmpty())
		})

		When("VMNetworkUnitNumbers is disabled", func() {
			BeforeEach(func() {
				unitNumbersEnabled = false
			})

			It("matches by backing and ignores unit numbers", func() {
				results := &network.NetworkInterfaceResults{
					Devices: []network.Device{
						result("eth0", ethCard(0, nil, generated, "", "", netBacking(netA)), ptr.To(int32(9))),
					},
				}
				devs := object.VirtualDeviceList{
					ethCard(4007, ptr.To(int32(7)), generated, "aa:bb:cc:dd:ee:07", "", netBacking(netA)),
				}

				run(results, devs)

				Expect(results.Devices[0].EthCardKey).To(Equal(int32(4007)))
				Expect(results.Devices[0].MacAddress).To(Equal("aa:bb:cc:dd:ee:07"))
			})
		})
	})

	Describe("two-pass claim and compare-then-replace", func() {

		var (
			results *network.NetworkInterfaceResults
			cards   object.VirtualDeviceList
			err     error
		)

		BeforeEach(func() {
			results = &network.NetworkInterfaceResults{}
		})

		JustBeforeEach(func() {
			err = nil
		})

		run := func() []vimtypes.BaseVirtualDeviceConfigSpec {
			ctx := pkgcfg.WithConfig(pkgcfg.Config{
				Features: pkgcfg.FeatureStates{VMNetworkUnitNumbers: true},
			})
			dcs, e := network.ReconcileNetworkInterfaces(ctx, results, cards)
			err = e
			Expect(err).ToNot(HaveOccurred())
			return dcs
		}

		It("no device change when the located device fully matches; adopts Key/MAC", func() {
			dev := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			curMAC := "aa:bb:cc:dd:ee:09"
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(9)), generated, curMAC, "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(dcs).To(BeEmpty())
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4008)))
			Expect(results.Devices[0].MacAddress).To(Equal(curMAC))
			// The learned MAC is written onto the desired device too.
			Expect(dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().MacAddress).To(Equal(curMAC))
		})

		It("adopts a backing-matching SR-IOV card on a slot miss instead of replacing it", func() {
			dev := ethCard(0, ptr.To(int32(7)), generated, "", "", netBacking(netA))
			sriovMAC := "aa:bb:cc:dd:ee:01"
			cards = object.VirtualDeviceList{
				&vimtypes.VirtualSriovEthernetCard{
					VirtualEthernetCard: vimtypes.VirtualEthernetCard{
						VirtualDevice: vimtypes.VirtualDevice{
							Key:        4100,
							UnitNumber: ptr.To(int32(45)),
							Backing:    netBacking(netA),
						},
						AddressType: generated,
						MacAddress:  sriovMAC,
					},
				},
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(7))),
			}

			dcs := run()
			Expect(dcs).To(BeEmpty())
			Expect(results.UpdatedEthCards).To(BeFalse())
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4100)))
			Expect(results.Devices[0].MacAddress).To(Equal(sriovMAC))
		})

		It("does not let a numbered slot miss adopt the SR-IOV card an un-numbered result matches", func() {
			// eth0 is a new numbered interface with no device at its slot yet;
			// eth1 is an un-numbered interface (e.g. type SRIOV, which is never
			// assigned a unit number) whose card is the only SR-IOV card. Both
			// are on the same network. eth1 must keep its card, and eth0 must
			// get an Add at its declared unit.
			numbered := ethCard(0, ptr.To(int32(7)), generated, "", "", netBacking(netA))
			unnumbered := ethCard(0, nil, generated, "", "", netBacking(netA))
			sriovMAC := "aa:bb:cc:dd:ee:01"
			cards = object.VirtualDeviceList{
				&vimtypes.VirtualSriovEthernetCard{
					VirtualEthernetCard: vimtypes.VirtualEthernetCard{
						VirtualDevice: vimtypes.VirtualDevice{
							Key:        4100,
							UnitNumber: ptr.To(int32(45)),
							Backing:    netBacking(netA),
						},
						AddressType: generated,
						MacAddress:  sriovMAC,
					},
				},
			}
			results.Devices = []network.Device{
				result("eth0", numbered, ptr.To(int32(7))),
				result("eth1", unnumbered, nil),
			}

			dcs := run()
			Expect(results.Devices[1].EthCardKey).To(Equal(int32(4100)))
			Expect(results.Devices[1].MacAddress).To(Equal(sriovMAC))
			Expect(results.Devices[0].EthCardKey).To(BeZero())
			Expect(ops(dcs)).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
			Expect(dcs[0].GetVirtualDeviceConfigSpec().Device).To(BeIdenticalTo(numbered))
			Expect(unitOf(dcs[0])).To(Equal(ptr.To(int32(7))))
		})

		It("does not adopt a non-SR-IOV card on a slot miss", func() {
			dev := ethCard(0, ptr.To(int32(7)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(8)), generated, "aa:bb:cc:dd:ee:08", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(7))),
			}

			dcs := run()
			Expect(ops(dcs)).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
		})

		It("replaces when the backing differs; Remove precedes the Add at the same unit", func() {
			dev := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(9)), generated, "aa:bb:cc:dd:ee:09", "", netBacking(netB)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(ops(dcs)).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
			rmDC := dcs[0].GetVirtualDeviceConfigSpec()
			addDC := dcs[1].GetVirtualDeviceConfigSpec()
			Expect(rmDC.Device.GetVirtualDevice().Key).To(Equal(int32(4008)))
			Expect(unitOf(dcs[1])).To(Equal(ptr.To(int32(9))))
			Expect(addDC.Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().Backing).
				To(Equal(dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().Backing))
			// I4: do not adopt the removed device's Key or MAC.
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(0)))
			Expect(results.Devices[0].MacAddress).To(BeEmpty())
			Expect(results.UpdatedEthCards).To(BeTrue())
		})

		It("replaces when the desired ExternalID differs", func() {
			dev := ethCard(0, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:09", "ext-new", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:09", "ext-old", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(ops(dcs)).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
		})

		It("replaces when the desired MAC is Manual and differs", func() {
			dev := ethCard(0, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:01", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:09", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(ops(dcs)).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
		})

		It("does not compare a Generated desired MAC: adopts the located device's", func() {
			// The main false-churn regression: only what the desired state
			// specifies is compared. A Generated MAC is unspecified, so a
			// differing observed MAC must not trigger a replace.
			dev := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:09", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(dcs).To(BeEmpty())
			Expect(results.Devices[0].MacAddress).To(Equal("aa:bb:cc:dd:ee:09"))
		})

		It("leaves a located device of a differing type alone (type excluded, I2)", func() {
			// Desired devices are always built as the default vmxnet3 type; a
			// class-ConfigSpec E1000e at the declared slot must not churn.
			dev := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			vmx := &vimtypes.VirtualVmxnet3{}
			vmx.VirtualEthernetCard = *dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
			dev = vmx
			e1000e := &vimtypes.VirtualE1000e{}
			e1000e.VirtualEthernetCard = *ethCardV(
				4008, ptr.To(int32(9)), generated, "aa:bb:cc:dd:ee:09", netBacking(netA)).GetVirtualEthernetCard()
			cards = object.VirtualDeviceList{e1000e}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(dcs).To(BeEmpty())
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4008)))
		})

		It("flag off: a unit number on the result is ignored (fallback matching)", func() {
			// With the feature off, dev.UnitNumber is nil in production (the
			// population is flag-gated); a directly-constructed result with a
			// unit number must likewise not trigger the exact-only path. The
			// desired card backing-matches a device at a DIFFERENT slot, so
			// exact-only matching would miss and Add — fallback matching, as
			// before this feature, claims the backing-matching device instead.
			ctx := pkgcfg.NewContextWithDefaultConfig() // default config: flag off
			dev := ethCard(0, ptr.To(int32(12)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4000, ptr.To(int32(8)), generated, "aa:bb:cc:dd:ee:08", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(12))),
			}

			dcs, err := network.ReconcileNetworkInterfaces(ctx, results, cards)
			Expect(err).ToNot(HaveOccurred())
			Expect(dcs).To(BeEmpty())
			// Fallback match claimed the device: Key and MAC adopted.
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4000)))
			Expect(results.Devices[0].MacAddress).To(Equal("aa:bb:cc:dd:ee:08"))
			Expect(results.UpdatedEthCards).To(BeFalse())
		})

		It("flag off: an unmatched Add carries no unit number", func() {
			// With the feature off the stamping path never runs: the Add is
			// emitted exactly as before this feature, without a UnitNumber.
			ctx := pkgcfg.NewContextWithDefaultConfig() // default config: flag off
			dev := ethCard(0, nil, generated, "", "", netBacking(netB))
			cards = object.VirtualDeviceList{
				ethCard(4000, ptr.To(int32(8)), generated, "aa:bb:cc:dd:ee:08", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(12))),
			}

			dcs, err := network.ReconcileNetworkInterfaces(ctx, results, cards)
			Expect(err).ToNot(HaveOccurred())
			Expect(ops(dcs)).To(ConsistOf(
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			))
			addDC := dcs[1].GetVirtualDeviceConfigSpec()
			Expect(addDC.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationAdd))
			Expect(addDC.Device.GetVirtualDevice().UnitNumber).To(BeNil())
		})

		It("numbered miss does NOT fall through to a backing match or orphaned-CR edit", func() {
			dev := ethCard(0, ptr.To(int32(12)), generated, "", "", netBacking(netA))
			// A DVP-backed card would match the orphaned NetworkInterface CR
			// below via findMatchingEthCardNetOpNetIf (NetworkID == portgroup
			// key) if the miss were ever routed to the orphaned-CR path — it
			// must not be.
			cards = object.VirtualDeviceList{
				// Backing-matches the desired card but sits at a different slot.
				ethCard(4000, ptr.To(int32(8)), generated, "", "", netBacking(netA)),
				&vimtypes.VirtualEthernetCard{
					VirtualDevice: vimtypes.VirtualDevice{
						Key: 4001,
						Backing: &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
							Port: vimtypes.DistributedVirtualSwitchPortConnection{
								PortgroupKey: "pg-1",
							},
						},
					},
				},
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(12))),
			}
			results.OrphanedNetworkInterfaces = []ctrlclient.Object{
				&netopv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{
						Name: "orphaned-if",
						Labels: map[string]string{
							network.VMInterfaceNameLabel: "eth0",
						},
					},
					Status: netopv1alpha1.NetworkInterfaceStatus{
						NetworkID: "pg-1",
					},
				},
			}

			dcs := run()
			Expect(ops(dcs)).To(ConsistOf(
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			))
			// No Edit: the miss must not reach the orphaned-CR path.
			Expect(ops(dcs)).ToNot(ContainElement(vimtypes.VirtualDeviceConfigSpecOperationEdit))
			// The miss Add is stamped with the declared unit number.
			addDC := dcs[len(dcs)-1].GetVirtualDeviceConfigSpec()
			Expect(addDC.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationAdd))
			Expect(addDC.Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().UnitNumber).
				To(Equal(ptr.To(int32(12))))
			Expect(results.UpdatedEthCards).To(BeTrue())
		})

		It("un-numbered result before a numbered one cannot steal its device", func() {
			// The two-pass claim order (plan Design point 1): pass 1 claims
			// devices for numbered results FIRST, so a preceding un-numbered
			// result must not claim — by backing — the device the numbered
			// result declares as its identity.
			unnumbered := ethCard(0, nil, generated, "", "", netBacking(netA))
			numbered := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4008, ptr.To(int32(9)), generated, "aa:bb:cc:dd:ee:09", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", unnumbered, nil),
				result("eth1", numbered, ptr.To(int32(9))),
			}

			dcs := run()
			// The numbered result claims the device (full match: no change);
			// the un-numbered result finds nothing left and Adds.
			Expect(ops(dcs)).To(ConsistOf(vimtypes.VirtualDeviceConfigSpecOperationAdd))
			Expect(results.Devices[1].EthCardKey).To(Equal(int32(4008)))
			Expect(results.Devices[1].MacAddress).To(Equal("aa:bb:cc:dd:ee:09"))
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(0)))
			Expect(results.UpdatedEthCards).To(BeTrue())
		})

		It("renumber to an empty slot: old device removed, new device added", func() {
			dev := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4007, ptr.To(int32(8)), generated, "aa:bb:cc:dd:ee:08", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev, ptr.To(int32(9))),
			}

			dcs := run()
			Expect(ops(dcs)).To(Equal([]vimtypes.VirtualDeviceConfigSpecOperation{
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			}))
			// The old device is gone; the Add is built fresh: no copied MAC.
			Expect(dcs[0].GetVirtualDeviceConfigSpec().Device.GetVirtualDevice().Key).
				To(Equal(int32(4007)))
			Expect(dcs[1].GetVirtualDeviceConfigSpec().Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().MacAddress).
				To(BeEmpty())
			// The Add is stamped with the newly-declared unit number.
			Expect(dcs[1].GetVirtualDeviceConfigSpec().Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().UnitNumber).
				To(Equal(ptr.To(int32(9))))
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(0)))
			Expect(results.Devices[0].MacAddress).To(BeEmpty())
		})

		It("swap of two differing interfaces: each slot ends up with its own identity", func() {
			// eth0 moves 8 -> 9 and eth1 moves 9 -> 8; the devices at those
			// slots belong to the other interface. Each side replaces the
			// device it finds: no cross-inheritance of backing/MAC.
			dev0 := ethCard(0, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:01", "ext-0", netBacking(netA))
			dev1 := ethCard(0, ptr.To(int32(8)), manual, "aa:bb:cc:dd:ee:02", "ext-1", netBacking(netB))
			cards = object.VirtualDeviceList{
				ethCard(4007, ptr.To(int32(8)), manual, "aa:bb:cc:dd:ee:01", "ext-0", netBacking(netA)),
				ethCard(4008, ptr.To(int32(9)), manual, "aa:bb:cc:dd:ee:02", "ext-1", netBacking(netB)),
			}
			results.Devices = []network.Device{
				result("eth0", dev0, ptr.To(int32(9))),
				result("eth1", dev1, ptr.To(int32(8))),
			}

			dcs := run()
			Expect(ops(dcs)).To(ConsistOf(
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
				vimtypes.VirtualDeviceConfigSpecOperationAdd,
			))
			// All removes precede all adds.
			Expect(ops(dcs)[:2]).To(ConsistOf(
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
				vimtypes.VirtualDeviceConfigSpecOperationRemove,
			))
			// Each Add carries its own interface's identity (and unit).
			var add0, add1 vimtypes.BaseVirtualDevice
			for _, dc := range dcs {
				vd := dc.GetVirtualDeviceConfigSpec()
				if vd.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
					ethDev := vd.Device.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
					if ethDev.MacAddress == "aa:bb:cc:dd:ee:01" {
						add0 = vd.Device
					} else if ethDev.MacAddress == "aa:bb:cc:dd:ee:02" {
						add1 = vd.Device
					}
				}
			}
			Expect(add0).ToNot(BeNil())
			Expect(add1).ToNot(BeNil())
			Expect(add0.GetVirtualDevice().UnitNumber).To(Equal(ptr.To(int32(9))))
			Expect(add1.GetVirtualDevice().UnitNumber).To(Equal(ptr.To(int32(8))))
			// Each Add carries its own interface's backing and ExternalID —
			// no cross-inheritance of the other interface's identity.
			add0Eth := add0.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
			add1Eth := add1.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
			Expect(add0Eth.Backing).To(Equal(dev0.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().Backing))
			Expect(add0Eth.ExternalId).To(Equal("ext-0"))
			Expect(add1Eth.Backing).To(Equal(dev1.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().Backing))
			Expect(add1Eth.ExternalId).To(Equal("ext-1"))
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(0)))
			Expect(results.Devices[1].EthCardKey).To(Equal(int32(0)))
		})

		It("swap of two agreeing interfaces: zero device changes", func() {
			// Same network, Generated MACs: nothing distinguishing is pinned,
			// so the interfaces simply trade slots with no device changes.
			dev0 := ethCard(0, ptr.To(int32(9)), generated, "", "", netBacking(netA))
			dev1 := ethCard(0, ptr.To(int32(8)), generated, "", "", netBacking(netA))
			cards = object.VirtualDeviceList{
				ethCard(4007, ptr.To(int32(8)), generated, "aa:bb:cc:dd:ee:08", "", netBacking(netA)),
				ethCard(4008, ptr.To(int32(9)), generated, "aa:bb:cc:dd:ee:09", "", netBacking(netA)),
			}
			results.Devices = []network.Device{
				result("eth0", dev0, ptr.To(int32(9))),
				result("eth1", dev1, ptr.To(int32(8))),
			}

			dcs := run()
			Expect(dcs).To(BeEmpty())
			Expect(results.Devices[0].EthCardKey).To(Equal(int32(4008)))
			Expect(results.Devices[1].EthCardKey).To(Equal(int32(4007)))
		})
	})
})
