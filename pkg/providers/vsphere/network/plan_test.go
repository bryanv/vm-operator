// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
	"github.com/vmware-tanzu/vm-operator/pkg/constants/testlabels"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/network"
	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
)

// fakeNetworkRef is a network reference whose Ethernet card backing is known
// without vCenter I/O.
type fakeNetworkRef struct {
	backing vimtypes.BaseVirtualDeviceBackingInfo
	err     error
}

var _ object.NetworkReference = fakeNetworkRef{}

func (n fakeNetworkRef) Reference() vimtypes.ManagedObjectReference {
	return vimtypes.ManagedObjectReference{Type: "Network", Value: "fake-network"}
}

func (n fakeNetworkRef) GetInventoryPath() string {
	return ""
}

func (n fakeNetworkRef) EthernetCardBackingInfo(context.Context) (vimtypes.BaseVirtualDeviceBackingInfo, error) {
	return n.backing, n.err
}

func poweredOffInput(names ...string) network.PlanInput {
	return network.PlanInput{
		PowerState:   vimtypes.VirtualMachinePowerStatePoweredOff,
		ApplyChanges: true,
		CardBackings: pgBackings(names...),
	}
}

// pgBackings returns the card backing of each named interface. An interface
// eth<N> is backed by a portgroup only through its Target; any DVPG backing
// works here because the backing itself is opaque to the planner.
func pgBackings(names ...string) map[string]vimtypes.BaseVirtualDeviceBackingInfo {
	out := map[string]vimtypes.BaseVirtualDeviceBackingInfo{}
	for _, name := range names {
		out[name] = charDVPGBacking(matchSwitch, "pg-for-"+name)
	}
	return out
}

func matchAndPlan(ctx context.Context, info *network.Info, in network.PlanInput) *network.Plan {
	network.MatchInterfaces(ctx, info)
	return network.BuildPlan(info, in)
}

// specOps renders the device changes as "Operation:key" strings.
func specOps(p *network.Plan) []string {
	var out []string
	for _, s := range p.DeviceChanges().Specs() {
		spec := s.GetVirtualDeviceConfigSpec()
		out = append(out, fmt.Sprintf("%s:%d", spec.Operation, spec.Device.GetVirtualDevice().Key))
	}
	return out
}

func actionKinds(p *network.Plan) []string {
	var out []string
	for _, a := range p.Actions {
		name := a.Interface
		if name == "" {
			name = fmt.Sprintf("adapter-%d", a.Adapter)
		}
		out = append(out, fmt.Sprintf("%s=%s", name, a.Kind))
	}
	return out
}

func encodeDevices(devs ...vimtypes.BaseVirtualDevice) string {
	var specs []vimtypes.BaseVirtualDeviceConfigSpec
	for _, dev := range devs {
		specs = append(specs, &vimtypes.VirtualDeviceConfigSpec{Device: dev})
	}
	return encodeSpecs(specs)
}

func encodeSpecs(specs []vimtypes.BaseVirtualDeviceConfigSpec) string {
	var w bytes.Buffer
	ExpectWithOffset(1, vimtypes.NewJSONEncoder(&w).Encode(
		vimtypes.VirtualMachineConfigSpec{DeviceChange: specs})).To(Succeed())
	return w.String()
}

func adapterDevices(info *network.Info) []vimtypes.BaseVirtualDevice {
	var out []vimtypes.BaseVirtualDevice
	for _, a := range info.Adapters {
		out = append(out, network.ObservedAdapterDeviceForTest(a))
	}
	return out
}

// xmlDevice returns the SOAP encoding of a device.
func xmlDevice(dev vimtypes.BaseVirtualDevice) string {
	data, err := xml.Marshal(vimtypes.VirtualDeviceConfigSpec{Device: dev})
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	return string(data)
}

// populateEthernetCard sets every common ethernet card field, including the
// ones that other reconcilers own.
func populateEthernetCard(card *vimtypes.VirtualEthernetCard) {
	card.Key = 4000
	card.DeviceInfo = &vimtypes.Description{Label: "Network adapter 1", Summary: "pg-a"}
	card.Backing = &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
		Port: vimtypes.DistributedVirtualSwitchPortConnection{
			SwitchUuid:       matchSwitch,
			PortgroupKey:     matchPGA,
			PortKey:          "42",
			ConnectionCookie: 7,
		},
	}
	card.Connectable = &vimtypes.VirtualDeviceConnectInfo{
		MigrateConnect:    "unset",
		StartConnected:    true,
		AllowGuestControl: true,
		Connected:         true,
		Status:            "ok",
	}
	card.SlotInfo = &vimtypes.VirtualDevicePciBusSlotInfo{PciSlotNumber: 192}
	card.ControllerKey = 100
	card.UnitNumber = ptr.To[int32](7)
	card.NumaNode = ptr.To[int32](1)
	card.DeviceGroupInfo = &vimtypes.VirtualDeviceDeviceGroupInfo{GroupInstanceKey: 3, SequenceId: 1}
	card.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
	card.MacAddress = matchMACA
	card.WakeOnLanEnabled = ptr.To(true)
	card.ResourceAllocation = &vimtypes.VirtualEthernetCardResourceAllocation{
		Reservation: ptr.To[int64](100),
		Share:       vimtypes.SharesInfo{Shares: 50, Level: vimtypes.SharesLevelCustom},
		Limit:       ptr.To[int64](1000),
	}
	card.ExternalId = matchExtA
	card.UptCompatibilityEnabled = ptr.To(false)
	card.SubnetId = "subnet-a"
}

func e1000eCard(key int32, pg, extID, mac, subnetID string) *vimtypes.VirtualE1000e {
	addressType := vimtypes.VirtualEthernetCardMacTypeGenerated
	if mac != "" {
		addressType = vimtypes.VirtualEthernetCardMacTypeAssigned
	}
	return charCard{
		key:         key,
		addressType: addressType,
		mac:         mac,
		externalID:  extID,
		subnetID:    subnetID,
		backing:     charDVPGBacking(matchSwitch, pg),
	}.e1000e()
}

var _ = Describe("BuildPlan", Label(testlabels.API), func() {

	var ctx context.Context

	BeforeEach(func() {
		ctx = matchContext(false)
	})

	It("returns an empty plan for a nil observation", func() {
		p := network.BuildPlan(nil, poweredOffInput())
		Expect(p.Actions).To(BeEmpty())
		Expect(p.DeviceChanges().Specs()).To(BeEmpty())
	})

	It("plans NoOp for a matched adapter with an unchanged attachment", func() {
		info := matchInfo(
			[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))},
			dvpgCard(4000, 7, matchPGA))

		p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

		Expect(p.Actions).To(Equal([]network.Action{{
			Kind:      network.ActionNoOp,
			Interface: "eth0",
			Adapter:   4000,
			Reason:    network.PlanReasonAttachmentUnchanged,
		}}))
		Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		Expect(p.Identity).To(Equal(info.Identity))
	})

	Context("Add", func() {
		It("adds a VMXNET3 card with a generated MAC address", func() {
			info := matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))})
			in := poweredOffInput("eth0")

			p := matchAndPlan(ctx, info, in)

			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionAdd))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceNotPresent))
			Expect(p.Actions[0].DeviceKey).To(BeNumerically("<", 0))

			specs := p.DeviceChanges().Specs()
			Expect(specs).To(HaveLen(1))
			spec := specs[0].GetVirtualDeviceConfigSpec()
			Expect(spec.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationAdd))
			card, ok := spec.Device.(*vimtypes.VirtualVmxnet3)
			Expect(ok).To(BeTrue())
			Expect(card.Key).To(Equal(p.Actions[0].DeviceKey))
			Expect(card.Backing).To(BeIdenticalTo(in.CardBackings["eth0"]))
			Expect(card.AddressType).To(Equal(string(vimtypes.VirtualEthernetCardMacTypeGenerated)))
			Expect(card.MacAddress).To(BeEmpty())
			Expect(card.ExternalId).To(BeEmpty())
			Expect(card.UnitNumber).To(BeNil())

			dev, ok := p.DeviceChanges().Lookup(p.Actions[0].DeviceKey)
			Expect(ok).To(BeTrue())
			Expect(dev).To(BeIdenticalTo(spec.Device))
		})

		It("adds a card with the provider's pinned MAC address and external ID", func() {
			target := &network.Attachment{
				Backing:    network.BackingID{Kind: network.BackingKindNSXSegment, ID: matchLSUUID},
				ExternalID: network.FieldIntent{Op: network.IntentSet, Value: matchExtA},
				MAC:        network.MACPolicy{Pinned: matchMACA},
			}
			info := matchInfo([]network.InterfaceState{readyIface("eth0", target)})

			p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

			specs := p.DeviceChanges().Specs()
			Expect(specs).To(HaveLen(1))
			card := specs[0].GetVirtualDeviceConfigSpec().Device.(*vimtypes.VirtualVmxnet3)
			Expect(card.AddressType).To(Equal(string(vimtypes.VirtualEthernetCardMacTypeManual)))
			Expect(card.MacAddress).To(Equal(matchMACA))
			Expect(card.ExternalId).To(Equal(matchExtA))
		})

		It("assigns each added card a distinct temporary key", func() {
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGA)),
				readyIface("eth1", dvpgTarget(matchPGB)),
				readyIface("eth2", dvpgTarget(matchPGC)),
			})

			p := matchAndPlan(ctx, info, poweredOffInput("eth0", "eth1", "eth2"))

			keys := map[int32]struct{}{}
			for _, a := range p.Actions {
				Expect(a.Kind).To(Equal(network.ActionAdd))
				Expect(a.DeviceKey).To(BeNumerically("<", 0))
				keys[a.DeviceKey] = struct{}{}
			}
			Expect(keys).To(HaveLen(3))
			Expect(specOps(p)).To(Equal([]string{
				fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
				fmt.Sprintf("add:%d", p.Actions[1].DeviceKey),
				fmt.Sprintf("add:%d", p.Actions[2].DeviceKey),
			}))
		})

		It("defers an Add whose card backing is not resolved", func() {
			info := matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))})

			p := matchAndPlan(ctx, info, poweredOffInput())

			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionDeferred))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionAdd))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonBackingUnavailable))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})
	})

	Context("Remove", func() {
		It("removes unclaimed adapters in device order", func() {
			info := matchInfo(
				[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGB))},
				dvpgCard(4000, 7, matchPGA),
				dvpgCard(4001, 8, matchPGB),
				dvpgCard(4002, 9, matchPGC))

			p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

			// eth0 claims 4001 by identity. Positional claims are not taken
			// because eth0 is already claimed.
			Expect(actionKinds(p)).To(Equal([]string{
				"eth0=NoOp", "adapter-4000=Remove", "adapter-4002=Remove",
			}))
			Expect(p.Actions[1].Reason).To(Equal(network.PlanReasonRemovalPending))
			Expect(specOps(p)).To(Equal([]string{"remove:4000", "remove:4002"}))
			Expect(p.DeviceChanges().Removed(4000)).To(BeTrue())
			Expect(p.DeviceChanges().Removed(4001)).To(BeFalse())
		})

		It("removes a retiring adapter", func() {
			info := matchInfo(nil, dvpgCard(4000, 7, matchPGA))
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-a-eth9", "eth9", matchPGA),
			})

			p := matchAndPlan(ctx, info, poweredOffInput())

			Expect(info.Disposition[4000]).To(Equal(network.AdapterDispositionRetiring))
			Expect(actionKinds(p)).To(Equal([]string{"adapter-4000=Remove"}))
			Expect(specOps(p)).To(Equal([]string{"remove:4000"}))
		})

		It("removes every adapter when the network is disabled", func() {
			info := matchInfo(nil, dvpgCard(4000, 7, matchPGA), dvpgCard(4001, 8, matchPGB))
			info.Enabled = false

			p := matchAndPlan(ctx, info, poweredOffInput())

			Expect(specOps(p)).To(Equal([]string{"remove:4000", "remove:4001"}))
		})

		It("defers a removal whose device is not available", func() {
			info := matchInfo(nil)
			info.Adapters = []network.ObservedAdapter{{Key: 4000}}
			info.Disposition = map[int32]network.AdapterDisposition{
				4000: network.AdapterDispositionUnclaimed,
			}

			p := network.BuildPlan(info, poweredOffInput())

			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionDeferred))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionRemove))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("never removes a protected adapter", func() {
			By("an incomplete observation")
			info := matchInfo(nil, dvpgCard(4000, 7, matchPGA))
			info.Complete = false
			p := matchAndPlan(ctx, info, poweredOffInput())
			Expect(info.Disposition[4000]).To(Equal(network.AdapterDispositionProtected))
			Expect(p.Actions).To(BeEmpty())
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())

			By("an adapter without a disposition")
			info = matchInfo(nil, dvpgCard(4000, 7, matchPGA))
			p = network.BuildPlan(info, poweredOffInput())
			Expect(p.Actions).To(BeEmpty())
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})
	})

	Context("provider not ready", func() {
		It("retains the adapter claimed by a pending interface", func() {
			info := matchInfo(
				[]network.InterfaceState{phaseIface("eth0", network.ResolutionPending)},
				dvpgCard(4000, 7, matchPGA))

			p := matchAndPlan(ctx, info, poweredOffInput())

			Expect(p.Actions).To(Equal([]network.Action{{
				Kind:      network.ActionNoOp,
				Interface: "eth0",
				Adapter:   4000,
				Reason:    network.PlanReasonProviderPending,
			}}))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("keeps a pending replacement connected", func() {
			iface := phaseIface("eth0", network.ResolutionPending)
			info := matchInfo([]network.InterfaceState{iface}, dvpgCard(4000, 7, matchPGA))
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-a-eth0", "eth0", matchPGA),
			})

			in := poweredOffInput()
			in.Policy.ReplaceAttachments = true
			p := matchAndPlan(ctx, info, in)

			Expect(info.Interfaces[0].AttachmentChange).To(Equal(network.AttachmentChangeReplacement))
			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionNoOp))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonReplacementPending))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("retains the entries of unclaimed pending interfaces", func() {
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGA)),
				phaseIface("eth1", network.ResolutionPending),
				phaseIface("eth2", network.ResolutionPending),
			}, dvpgCard(4000, 7, matchPGA))
			// eth0 claims the only adapter, so neither pending interface has
			// a claim.
			p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

			Expect(actionKinds(p)).To(Equal([]string{
				"eth0=NoOp", "eth1=Deferred", "eth2=Deferred",
			}))
			for _, a := range p.Actions[1:] {
				Expect(a.Proposed).To(BeEmpty())
				Expect(a.Reason).To(Equal(network.PlanReasonProviderPending))
			}
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		DescribeTable("failed and unknown providers",
			func(phase network.ResolutionPhase, reason string) {
				By("a claimed interface keeps its adapter")
				info := matchInfo(
					[]network.InterfaceState{phaseIface("eth0", phase)},
					dvpgCard(4000, 7, matchPGA))
				p := matchAndPlan(ctx, info, poweredOffInput())
				Expect(p.Actions).To(HaveLen(1))
				Expect(p.Actions[0].Kind).To(Equal(network.ActionNoOp))
				Expect(p.Actions[0].Adapter).To(Equal(int32(4000)))
				Expect(p.Actions[0].Reason).To(Equal(reason))
				Expect(p.DeviceChanges().Specs()).To(BeEmpty())

				By("an unclaimed interface is deferred")
				info = matchInfo([]network.InterfaceState{phaseIface("eth0", phase)})
				p = matchAndPlan(ctx, info, poweredOffInput())
				Expect(p.Actions).To(HaveLen(1))
				Expect(p.Actions[0].Kind).To(Equal(network.ActionDeferred))
				Expect(p.Actions[0].Proposed).To(BeEmpty())
				Expect(p.Actions[0].Reason).To(Equal(reason))
			},
			Entry("Failed", network.ResolutionFailed, network.PlanReasonProviderFailed),
			Entry("Unknown", network.ResolutionUnknown, network.PlanReasonProviderUnknown),
		)
	})

	It("defers an ambiguous interface and protects its candidates", func() {
		restore := network.SetAdapterRecordInterfaceForTest(
			func(network.ObservedAdapter, types.UID) (string, bool) { return "eth0", true })
		DeferCleanup(restore)

		info := matchInfo(
			[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))},
			dvpgCard(4000, 7, matchPGA),
			dvpgCard(4001, 8, matchPGA))

		p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

		Expect(p.Actions).To(HaveLen(1))
		Expect(p.Actions[0].Kind).To(Equal(network.ActionDeferred))
		Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonInterfaceMappingAmbiguous))
		Expect(p.DeviceChanges().Specs()).To(BeEmpty())
	})

	Context("attachment replacement", func() {
		It("edits the same-name orphan's adapter with MutableNetworks, preserving its type and key", func() {
			observed := e1000eCard(4000, matchPGA, "", "00:50:56:00:00:99", "subnet-old")
			observed.UnitNumber = ptr.To[int32](7)
			observed.Connectable = &vimtypes.VirtualDeviceConnectInfo{
				StartConnected: true, Connected: true, AllowGuestControl: true,
			}

			target := &network.Attachment{
				Backing:    network.BackingID{Kind: network.BackingKindDVPortgroup, ID: matchPGB},
				ExternalID: network.FieldIntent{Op: network.IntentSet, Value: matchExtB},
				MAC:        network.MACPolicy{Pinned: matchMACB},
			}
			info := matchInfo([]network.InterfaceState{readyIface("eth0", target)}, observed)
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-a-eth0", "eth0", matchPGA),
			})
			before := encodeDevices(adapterDevices(info)...)

			in := poweredOffInput("eth0")
			in.MutableNetworks = true
			p := matchAndPlan(ctx, info, in)

			Expect(info.Interfaces[0].Match.Kind).To(Equal(network.MatchOrphan))
			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionEdit))
			Expect(p.Actions[0].Adapter).To(Equal(int32(4000)))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonAttachmentPending))

			specs := p.DeviceChanges().Specs()
			Expect(specs).To(HaveLen(1))
			spec := specs[0].GetVirtualDeviceConfigSpec()
			Expect(spec.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationEdit))
			card, ok := spec.Device.(*vimtypes.VirtualE1000e)
			Expect(ok).To(BeTrue())
			Expect(card).ToNot(BeIdenticalTo(observed))
			Expect(card.Key).To(Equal(int32(4000)))
			Expect(card.UnitNumber).To(HaveValue(Equal(int32(7))))
			Expect(card.Connectable).To(Equal(observed.Connectable))
			Expect(card.Backing).To(BeIdenticalTo(in.CardBackings["eth0"]))
			Expect(card.AddressType).To(Equal(string(vimtypes.VirtualEthernetCardMacTypeManual)))
			Expect(card.MacAddress).To(Equal(matchMACB))
			Expect(card.ExternalId).To(Equal(matchExtB))
			Expect(card.SubnetId).To(BeEmpty())

			By("leaving the observed device unchanged")
			Expect(encodeDevices(adapterDevices(info)...)).To(Equal(before))
			Expect(observed.SubnetId).To(Equal("subnet-old"))

			dev, ok := p.DeviceChanges().Lookup(4000)
			Expect(ok).To(BeTrue())
			Expect(dev).To(BeIdenticalTo(spec.Device))
		})

		It("replaces the same-name orphan's adapter without MutableNetworks", func() {
			info := matchInfo(
				[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGB))},
				dvpgCard(4000, 7, matchPGA))
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-a-eth0", "eth0", matchPGA),
			})

			p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

			Expect(info.Interfaces[0].Match.Kind).To(Equal(network.MatchOrphan))
			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionReplace))
			Expect(p.Actions[0].Adapter).To(Equal(int32(4000)))
			Expect(specOps(p)).To(Equal([]string{
				"remove:4000", fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
			}))
		})

		// A positional replacement is always Remove+Add, because
		// replacement.md forbids inferring an in-place change from position.
		It("never edits a positionally matched adapter", func() {
			for _, replaceAttachments := range []bool{false, true} {
				info := matchInfo(
					[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGB))},
					dvpgCard(4000, 7, matchPGA))

				in := poweredOffInput("eth0")
				in.Policy.ReplaceAttachments = replaceAttachments
				in.MutableNetworks = true
				p := matchAndPlan(ctx, info, in)

				Expect(info.Interfaces[0].Match.Kind).To(Equal(network.MatchPositional))
				Expect(info.Interfaces[0].AttachmentChange).To(Equal(network.AttachmentChangeReplacement))
				Expect(p.Actions).To(HaveLen(1))
				Expect(p.Actions[0].Kind).To(Equal(network.ActionReplace))
				Expect(specOps(p)).To(Equal([]string{
					"remove:4000", fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
				}))
			}
		})

		It("replaces the adapter at the declared unit number and converges", func() {
			ctx = matchContext(true)
			iface := numbered(readyIface("eth0", dvpgTarget(matchPGB)), 7)
			info := matchInfo([]network.InterfaceState{iface}, dvpgCard(4000, 7, matchPGA))

			in := poweredOffInput()
			in.UnitNumbers = true
			in.CardBackings = map[string]vimtypes.BaseVirtualDeviceBackingInfo{
				"eth0": charDVPGBacking(matchSwitch, matchPGB),
			}
			p := matchAndPlan(ctx, info, in)

			Expect(info.Interfaces[0].Match.Kind).To(Equal(network.MatchUnitNumber))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionReplace))
			Expect(specOps(p)).To(Equal([]string{
				"remove:4000", fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
			}))

			added, ok := p.DeviceChanges().Lookup(p.Actions[0].DeviceKey)
			Expect(ok).To(BeTrue())
			card := added.(*vimtypes.VirtualVmxnet3)
			Expect(card.UnitNumber).To(HaveValue(Equal(int32(7))))
			Expect(card.ControllerKey).To(BeZero())

			By("matching the resulting adapter on the next pass")
			result := *card
			result.Key = 4100
			result.MacAddress = "00:50:56:00:01:00"
			next := matchAndPlan(ctx, matchInfo([]network.InterfaceState{iface}, &result), in)
			Expect(next.Actions).To(Equal([]network.Action{{
				Kind:      network.ActionNoOp,
				Interface: "eth0",
				Adapter:   4100,
				Reason:    network.PlanReasonAttachmentUnchanged,
			}}))
			Expect(next.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("places an added card at its declared unit number only with VMNetworkUnitNumbers", func() {
			ctx = matchContext(true)
			for _, unitNumbers := range []bool{false, true} {
				info := matchInfo([]network.InterfaceState{
					numbered(readyIface("eth0", dvpgTarget(matchPGA)), 9),
				})
				in := poweredOffInput("eth0")
				in.UnitNumbers = unitNumbers
				p := matchAndPlan(ctx, info, in)

				Expect(p.Actions[0].Kind).To(Equal(network.ActionAdd))
				added, ok := p.DeviceChanges().Lookup(p.Actions[0].DeviceKey)
				Expect(ok).To(BeTrue())
				if unitNumbers {
					Expect(added.GetVirtualDevice().UnitNumber).To(HaveValue(Equal(int32(9))))
				} else {
					Expect(added.GetVirtualDevice().UnitNumber).To(BeNil())
				}
			}
		})

		It("retains a matched adapter whose attachment cannot be compared", func() {
			// An NSX target with neither an external ID nor a pinned MAC
			// address carries no comparable identity.
			target := &network.Attachment{
				Backing:    network.BackingID{Kind: network.BackingKindNSXSegment, ID: matchLSUUID},
				ExternalID: network.FieldIntent{Op: network.IntentKeep},
			}
			info := matchInfo(
				[]network.InterfaceState{readyIface("eth0", target)},
				nsxCard(4000, matchExtA, matchMACA))

			p := matchAndPlan(ctx, info, poweredOffInput("eth0"))

			Expect(info.Interfaces[0].AttachmentChange).To(Equal(network.AttachmentChangeUnknown))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionNoOp))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonAttachmentUnknown))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})
	})

	It("emits every removal before any addition when a slot is reused", func() {
		info := matchInfo([]network.InterfaceState{
			readyIface("eth0", dvpgTarget(matchPGA)),
			readyIface("eth1", dvpgTarget(matchPGB)),
			readyIface("eth2", dvpgTarget(matchPGC)),
		},
			dvpgCard(4000, 7, matchPGA),
			dvpgCard(4001, 8, "dvportgroup-old"),
			dvpgCard(4002, 9, "dvportgroup-extra"))
		// eth0 claims 4000 by identity; eth1 and eth2 are zipped with 4001
		// and 4002 and replace them.

		p := matchAndPlan(ctx, info, poweredOffInput("eth0", "eth1", "eth2"))

		Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "eth1=Replace", "eth2=Replace"}))
		Expect(specOps(p)).To(Equal([]string{
			"remove:4001",
			"remove:4002",
			fmt.Sprintf("add:%d", p.Actions[1].DeviceKey),
			fmt.Sprintf("add:%d", p.Actions[2].DeviceKey),
		}))
		Expect(p.Actions[1].DeviceKey).ToNot(Equal(p.Actions[2].DeviceKey))
	})

	Context("power state and dispatch path", func() {
		BeforeEach(func() {
			// eth2 is numbered so that it is not zipped with the extra
			// adapter, which is therefore removed while eth2 is added.
			ctx = matchContext(true)
		})

		newInfo := func() *network.Info {
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGA)),
				readyIface("eth1", dvpgTarget(matchPGB)),
				numbered(readyIface("eth2", dvpgTarget(matchPGC)), 10),
			},
				dvpgCard(4000, 7, matchPGA),
				e1000eCard(4001, "dvportgroup-old", "", "", ""),
				dvpgCard(4002, 9, "dvportgroup-extra"))
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-old-eth1", "eth1", "dvportgroup-old"),
			})
			return info
		}

		expectAllDeferred := func(p *network.Plan, reason string) {
			Expect(actionKinds(p)).To(Equal([]string{
				"eth0=NoOp", "eth1=Deferred", "eth2=Deferred", "adapter-4002=Deferred",
			}))
			Expect(p.Actions[1].Proposed).To(Equal(network.ActionEdit))
			Expect(p.Actions[2].Proposed).To(Equal(network.ActionAdd))
			Expect(p.Actions[3].Proposed).To(Equal(network.ActionRemove))
			for _, a := range p.Actions[1:] {
				Expect(a.Reason).To(Equal(reason))
				Expect(a.DeviceKey).To(BeZero())
				Expect(a.Message).ToNot(BeEmpty())
			}
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		}

		It("applies the changes while powered off", func() {
			in := poweredOffInput("eth0", "eth1", "eth2")
			in.MutableNetworks = true
			p := matchAndPlan(ctx, newInfo(), in)
			Expect(actionKinds(p)).To(Equal([]string{
				"eth0=NoOp", "eth1=Edit", "eth2=Add", "adapter-4002=Remove",
			}))
			Expect(specOps(p)).To(Equal([]string{
				"remove:4002", "edit:4001", fmt.Sprintf("add:%d", p.Actions[2].DeviceKey),
			}))
		})

		DescribeTable("defers every hardware change unless powered off",
			func(powerState vimtypes.VirtualMachinePowerState) {
				in := poweredOffInput("eth0", "eth1", "eth2")
				in.MutableNetworks = true
				in.PowerState = powerState
				expectAllDeferred(matchAndPlan(ctx, newInfo(), in), network.PlanReasonPowerOffRequired)
			},
			Entry("powered on", vimtypes.VirtualMachinePowerStatePoweredOn),
			Entry("suspended", vimtypes.VirtualMachinePowerStateSuspended),
			Entry("unknown", vimtypes.VirtualMachinePowerState("")),
		)

		It("defers every hardware change when the dispatch path does not apply them", func() {
			in := poweredOffInput("eth0", "eth1", "eth2")
			in.MutableNetworks = true
			in.ApplyChanges = false
			expectAllDeferred(matchAndPlan(ctx, newInfo(), in), network.PlanReasonNetworkChangesNotAllowed)
		})
	})
})

var _ = Describe("ProposedActions", Label(testlabels.API), func() {

	var ctx context.Context

	BeforeEach(func() {
		ctx = matchContext(true)
	})

	newInfo := func() *network.Info {
		info := matchInfo([]network.InterfaceState{
			readyIface("eth0", dvpgTarget(matchPGA)),
			readyIface("eth1", dvpgTarget(matchPGB)),
			numbered(readyIface("eth2", dvpgTarget(matchPGC)), 10),
			numbered(phaseIface("eth3", network.ResolutionPending), 11),
		},
			dvpgCard(4000, 7, matchPGA),
			e1000eCard(4001, "dvportgroup-old", "", "", ""),
			dvpgCard(4002, 9, "dvportgroup-extra"))
		network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
			orphanNetOP("vm-net-old-eth1", "eth1", "dvportgroup-old"),
		})
		return info
	}

	It("Spec 021 T025: returns nil for a nil observation", func() {
		Expect(network.ProposedActions(nil, poweredOffInput())).To(BeNil())
	})

	DescribeTable("Spec 021 T025: equals the actions BuildPlan returns",
		func(powerState vimtypes.VirtualMachinePowerState, applyChanges bool) {
			in := poweredOffInput("eth0", "eth1", "eth2")
			in.MutableNetworks = true
			in.PowerState = powerState
			in.ApplyChanges = applyChanges

			info := newInfo()
			network.MatchInterfaces(ctx, info)
			proposed := network.ProposedActions(info, in)
			Expect(proposed).ToNot(BeEmpty())

			// BuildPlan assigns the temporary device key of an added card
			// while it composes the card, which ProposedActions does not do.
			p := network.BuildPlan(info, in)
			planned := append([]network.Action(nil), p.Actions...)
			for i := range planned {
				planned[i].DeviceKey = 0
			}
			Expect(proposed).To(Equal(planned))
		},
		Entry("powered off", vimtypes.VirtualMachinePowerStatePoweredOff, true),
		Entry("powered on", vimtypes.VirtualMachinePowerStatePoweredOn, true),
		Entry("suspended", vimtypes.VirtualMachinePowerStateSuspended, true),
		Entry("changes not applied", vimtypes.VirtualMachinePowerStatePoweredOff, false),
	)

	It("Spec 021 T025: keeps an Add whose card is not composed", func() {
		// A card that cannot be built is deferred with DeviceChangeFailed only
		// while BuildPlan composes it, which ProposedActions does not do.
		info := matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))})
		in := poweredOffInput("eth0")
		network.MatchInterfaces(ctx, info)

		actions := network.ProposedActions(info, in)
		Expect(actions).To(HaveLen(1))
		Expect(actions[0].Kind).To(Equal(network.ActionAdd))
	})

	It("Spec 021 T025: proposes power-off deferrals while powered on", func() {
		in := poweredOffInput("eth0", "eth1", "eth2")
		in.MutableNetworks = true
		in.PowerState = vimtypes.VirtualMachinePowerStatePoweredOn

		info := newInfo()
		network.MatchInterfaces(ctx, info)
		actions := network.ProposedActions(info, in)

		var got []string
		for _, a := range actions {
			name := a.Interface
			if name == "" {
				name = fmt.Sprintf("adapter-%d", a.Adapter)
			}
			got = append(got, fmt.Sprintf("%s=%s/%s", name, a.Kind, a.Reason))
		}
		Expect(got).To(Equal([]string{
			"eth0=NoOp/" + network.PlanReasonAttachmentUnchanged,
			"eth1=Deferred/" + network.PlanReasonPowerOffRequired,
			"eth2=Deferred/" + network.PlanReasonPowerOffRequired,
			"eth3=Deferred/" + network.PlanReasonProviderPending,
			"adapter-4002=Deferred/" + network.PlanReasonPowerOffRequired,
		}))
	})

	It("Spec 021 T025: does not mutate the observation", func() {
		in := poweredOffInput("eth0", "eth1", "eth2")
		in.PowerState = vimtypes.VirtualMachinePowerStatePoweredOn

		info := newInfo()
		network.MatchInterfaces(ctx, info)
		before := newInfo()
		network.MatchInterfaces(ctx, before)

		_ = network.ProposedActions(info, in)
		Expect(info.Interfaces).To(Equal(before.Interfaces))
		Expect(info.Disposition).To(Equal(before.Disposition))
		Expect(info.RetiringInterface).To(Equal(before.RetiringInterface))
	})
})

var _ = Describe("DeviceChanges", Label(testlabels.API), func() {

	var (
		c       *network.DeviceChanges
		adapter network.ObservedAdapter
		other   network.ObservedAdapter
		e1000e  *vimtypes.VirtualE1000e
	)

	BeforeEach(func() {
		c = network.NewDeviceChanges()
		e1000e = e1000eCard(4000, matchPGA, matchExtA, matchMACA, "subnet-a")
		adapter = network.NewObservedAdapterForTest(e1000e)
		other = network.NewObservedAdapterForTest(dvpgCard(4001, 8, matchPGB))
	})

	It("returns one typed deep copy per key", func() {
		before := encodeDevices(e1000e)

		dev, err := c.Edit(adapter)
		Expect(err).ToNot(HaveOccurred())
		card, ok := dev.(*vimtypes.VirtualE1000e)
		Expect(ok).To(BeTrue())
		Expect(card).ToNot(BeIdenticalTo(e1000e))
		Expect(encodeDevices(card)).To(Equal(before))

		card.ExternalId = "changed"
		card.Backing.(*vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo).Port.PortgroupKey = "changed"
		Expect(encodeDevices(e1000e)).To(Equal(before))

		again, err := c.Edit(adapter)
		Expect(err).ToNot(HaveOccurred())
		Expect(again).To(BeIdenticalTo(dev))

		Expect(c.Specs()).To(HaveLen(1))
	})

	DescribeTable("copies every field of a fully populated card",
		func(newCard func() vimtypes.BaseVirtualDevice) {
			observed := newCard()
			before := xmlDevice(observed)

			dev, err := network.NewDeviceChanges().Edit(network.NewObservedAdapterForTest(observed))
			Expect(err).ToNot(HaveOccurred())
			Expect(dev).ToNot(BeIdenticalTo(observed))
			Expect(fmt.Sprintf("%T", dev)).To(Equal(fmt.Sprintf("%T", observed)))
			Expect(xmlDevice(dev)).To(Equal(before))
			Expect(dev).To(Equal(observed))
		},
		Entry("VMXNET3", func() vimtypes.BaseVirtualDevice {
			card := &vimtypes.VirtualVmxnet3{
				Uptv2Enabled: ptr.To(true),
				StrictLatencyConfig: &vimtypes.VirtualVmxnet3StrictLatencyConfig{
					Allowed:            ptr.To(true),
					MeasureLatency:     ptr.To(false),
					MaxTxQueues:        4,
					MaxRxQueues:        8,
					TxDataRingDescSize: 256,
					RxDataRingDescSize: 512,
					DisableOffload:     "lro",
				},
			}
			populateEthernetCard(card.GetVirtualEthernetCard())
			return card
		}),
		Entry("E1000e", func() vimtypes.BaseVirtualDevice {
			card := &vimtypes.VirtualE1000e{}
			populateEthernetCard(card.GetVirtualEthernetCard())
			return card
		}),
	)

	It("rejects an Edit of a key being removed and a Remove of a key being edited", func() {
		Expect(c.Remove(adapter)).To(Succeed())
		Expect(c.Remove(adapter)).To(Succeed())
		_, err := c.Edit(adapter)
		Expect(err).To(MatchError(ContainSubstring("being removed")))

		_, err = c.Edit(other)
		Expect(err).ToNot(HaveOccurred())
		Expect(c.Remove(other)).To(MatchError(ContainSubstring("being edited")))

		Expect(c.Removed(4000)).To(BeTrue())
		Expect(c.Removed(4001)).To(BeFalse())
		_, ok := c.Lookup(4000)
		Expect(ok).To(BeFalse())
		_, ok = c.Lookup(4001)
		Expect(ok).To(BeTrue())
	})

	It("rejects an adapter without a device", func() {
		_, err := c.Edit(network.ObservedAdapter{Key: 1})
		Expect(err).To(HaveOccurred())
		Expect(c.Remove(network.ObservedAdapter{Key: 1})).ToNot(Succeed())
		Expect(c.Len()).To(BeZero())
		Expect(c.Specs()).To(BeNil())
	})

	It("orders removals first, then edits and additions as made", func() {
		k1 := c.Add(&vimtypes.VirtualVmxnet3{})
		_, err := c.Edit(other)
		Expect(err).ToNot(HaveOccurred())
		k2 := c.Add(&vimtypes.VirtualVmxnet3{})
		Expect(c.Remove(adapter)).To(Succeed())

		Expect(k1).To(BeNumerically("<", 0))
		Expect(k2).To(BeNumerically("<", 0))
		Expect(k1).ToNot(Equal(k2))
		Expect(c.Len()).To(Equal(4))

		var ops []string
		for _, s := range c.Specs() {
			spec := s.GetVirtualDeviceConfigSpec()
			ops = append(ops, fmt.Sprintf("%s:%d", spec.Operation, spec.Device.GetVirtualDevice().Key))
		}
		Expect(ops).To(Equal([]string{
			"remove:4000",
			fmt.Sprintf("add:%d", k1),
			"edit:4001",
			fmt.Sprintf("add:%d", k2),
		}))
	})
})

var _ = Describe("EthernetCardBackings", Label(testlabels.API), func() {
	It("resolves the card backing of each Ready interface with a resolved network", func() {
		backingA := charDVPGBacking(matchSwitch, matchPGA)

		ready := readyIface("eth0", dvpgTarget(matchPGA))
		network.SetResolutionBackingForTest(&ready.Provider, fakeNetworkRef{backing: backingA})

		failing := readyIface("eth1", dvpgTarget(matchPGB))
		network.SetResolutionBackingForTest(&failing.Provider, fakeNetworkRef{err: errors.New("boom")})

		unresolved := readyIface("eth2", dvpgTarget(matchPGC))

		pending := phaseIface("eth3", network.ResolutionPending)
		network.SetResolutionBackingForTest(&pending.Provider, fakeNetworkRef{backing: backingA})

		info := matchInfo([]network.InterfaceState{ready, failing, unresolved, pending})

		backings, err := network.EthernetCardBackings(context.Background(), &vmopv1.VirtualMachine{}, info)
		Expect(err).To(MatchError(ContainSubstring("boom")))
		Expect(err).To(MatchError(ContainSubstring(`"eth1"`)))
		Expect(backings).To(HaveLen(1))
		Expect(backings["eth0"]).To(BeIdenticalTo(backingA))

		backings, err = network.EthernetCardBackings(context.Background(), nil, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(backings).To(BeNil())
	})
})

// planParityIface describes a Ready interface for the parity test.
type planParityIface struct {
	name  string
	pg    string
	extID string
	mac   string
}

// planParityCase runs the same fixture through ReconcileNetworkInterfaces,
// today's powered-off device reconciliation, and BuildPlan. Each side gets
// its own copies of the devices and provider resources because
// ReconcileNetworkInterfaces mutates its inputs.
type planParityCase struct {
	mutableNetworks bool
	disabled        bool
	ifaces          []planParityIface
	orphans         func() []ctrlclient.Object
	devices         func() []vimtypes.BaseVirtualDevice
	expectedOps     []string
}

func (tc planParityCase) run() {
	ctx := pkgcfg.UpdateContext(matchContext(false), func(config *pkgcfg.Config) {
		config.Features.MutableNetworks = tc.mutableNetworks
	})

	orphans := func() []ctrlclient.Object {
		if tc.orphans == nil {
			return nil
		}
		return tc.orphans()
	}
	devices := func() []vimtypes.BaseVirtualDevice {
		if tc.devices == nil {
			return nil
		}
		return tc.devices()
	}

	var (
		results  = &network.NetworkInterfaceResults{}
		states   []network.InterfaceState
		backings = map[string]vimtypes.BaseVirtualDeviceBackingInfo{}
	)

	for _, f := range tc.ifaces {
		backing := charDVPGBacking(matchSwitch, f.pg)
		backings[f.name] = backing

		dev := network.Device{
			InterfaceName: f.name,
			Backing:       fakeNetworkRef{backing: backing},
			NetworkID:     f.pg,
			MacAddress:    f.mac,
			ExternalID:    f.extID,
		}
		card, err := network.CreateVirtualEthernetCard(ctx, dev,
			vmopv1.VirtualMachineNetworkInterfaceSpec{Name: f.name})
		Expect(err).ToNot(HaveOccurred())
		dev.EthCard = card
		results.Devices = append(results.Devices, dev)

		target := &network.Attachment{
			Backing:    network.BackingID{Kind: network.BackingKindDVPortgroup, ID: f.pg},
			ExternalID: network.FieldIntent{Op: network.IntentKeep},
			MAC:        network.MACPolicy{Pinned: f.mac},
		}
		if f.extID != "" {
			target.ExternalID = network.FieldIntent{Op: network.IntentSet, Value: f.extID}
		}
		states = append(states, readyIface(f.name, target))
	}

	// Today's code lists the orphaned provider resources only with
	// MutableNetworks while the VM is powered off.
	if tc.mutableNetworks {
		results.OrphanedNetworkInterfaces = orphans()
	}

	oracle, err := network.ReconcileNetworkInterfaces(ctx, results, devices())
	Expect(err).ToNot(HaveOccurred())

	info := matchInfo(states, devices()...)
	info.Enabled = !tc.disabled
	network.SetInfoOwnedObjectsForTest(info, orphans())
	before := encodeDevices(adapterDevices(info)...)

	p := matchAndPlan(ctx, info, network.PlanInput{
		PowerState:      vimtypes.VirtualMachinePowerStatePoweredOff,
		ApplyChanges:    true,
		MutableNetworks: tc.mutableNetworks,
		CardBackings:    backings,
	})
	planned := p.DeviceChanges().Specs()

	By("leaving the observed devices unchanged")
	Expect(encodeDevices(adapterDevices(info)...)).To(Equal(before))

	By("producing the same operations in the same order")
	ops := func(specs []vimtypes.BaseVirtualDeviceConfigSpec) []string {
		var out []string
		for _, s := range specs {
			spec := s.GetVirtualDeviceConfigSpec()
			key := spec.Device.GetVirtualDevice().Key
			if spec.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
				key = 0
			}
			out = append(out, fmt.Sprintf("%s:%d", spec.Operation, key))
		}
		return out
	}
	Expect(ops(planned)).To(Equal(ops(oracle)))
	Expect(ops(planned)).To(Equal(tc.expectedOps))

	By("producing the same devices, except for the temporary keys of additions")
	// Today's additions carry random negative keys; the planner assigns
	// distinct ones.
	for _, specs := range [][]vimtypes.BaseVirtualDeviceConfigSpec{planned, oracle} {
		for _, s := range specs {
			spec := s.GetVirtualDeviceConfigSpec()
			if spec.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
				Expect(spec.Device.GetVirtualDevice().Key).To(BeNumerically("<", 0))
				spec.Device.GetVirtualDevice().Key = 0
			}
		}
	}
	Expect(encodeSpecs(planned)).To(Equal(encodeSpecs(oracle)))

	xmlSpecs := func(specs []vimtypes.BaseVirtualDeviceConfigSpec) string {
		data, err := xml.Marshal(vimtypes.VirtualMachineConfigSpec{DeviceChange: specs})
		Expect(err).ToNot(HaveOccurred())
		return string(data)
	}
	Expect(xmlSpecs(planned)).To(Equal(xmlSpecs(oracle)))
}

var _ = Describe("BuildPlan parity with ReconcileNetworkInterfaces", Label(testlabels.API), func() {

	const (
		pgOld   = "dvportgroup-old"
		pgExtra = "dvportgroup-extra"
		macOld  = "00:50:56:00:00:99"
	)

	orphanEth0 := func() []ctrlclient.Object {
		return []ctrlclient.Object{orphanNetOP("vm-net-a-eth0", "eth0", matchPGA)}
	}

	DescribeTable("device changes",
		func(tc planParityCase) { tc.run() },

		Entry("an interface is added to a VM without adapters", planParityCase{
			ifaces:      []planParityIface{{name: "eth0", pg: matchPGA}},
			expectedOps: []string{"add:0"},
		}),

		Entry("an interface with a pinned MAC address and external ID is added", planParityCase{
			ifaces:      []planParityIface{{name: "eth0", pg: matchPGA, extID: matchExtA, mac: matchMACA}},
			expectedOps: []string{"add:0"},
		}),

		Entry("the adapter is unchanged", planParityCase{
			ifaces: []planParityIface{{name: "eth0", pg: matchPGA}},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{dvpgCard(4000, 7, matchPGA)}
			},
		}),

		Entry("an NSX adapter is unchanged", planParityCase{
			ifaces: []planParityIface{{name: "eth0", pg: matchPGA, extID: matchExtA, mac: matchMACA}},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{nsxCard(4000, matchExtA, matchMACA)}
			},
		}),

		Entry("an extra adapter is removed", planParityCase{
			ifaces: []planParityIface{{name: "eth0", pg: matchPGA}},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{
					dvpgCard(4000, 7, matchPGB),
					dvpgCard(4001, 8, matchPGA),
				}
			},
			expectedOps: []string{"remove:4000"},
		}),

		Entry("the network changes without orphan evidence", planParityCase{
			mutableNetworks: true,
			ifaces:          []planParityIface{{name: "eth0", pg: matchPGB}},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{dvpgCard(4000, 7, matchPGA)}
			},
			expectedOps: []string{"remove:4000", "add:0"},
		}),

		Entry("an NSX attachment changes without orphan evidence", planParityCase{
			mutableNetworks: true,
			ifaces:          []planParityIface{{name: "eth0", pg: matchPGA, extID: matchExtB, mac: matchMACB}},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{nsxCard(4000, matchExtA, matchMACA)}
			},
			expectedOps: []string{"remove:4000", "add:0"},
		}),

		Entry("a same-name orphan's adapter is edited with MutableNetworks", planParityCase{
			mutableNetworks: true,
			ifaces:          []planParityIface{{name: "eth0", pg: matchPGB, extID: matchExtB, mac: matchMACB}},
			orphans:         orphanEth0,
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{e1000eCard(4000, matchPGA, "", macOld, "subnet-old")}
			},
			expectedOps: []string{"edit:4000"},
		}),

		Entry("a same-name orphan's adapter is edited to a generated MAC address", planParityCase{
			mutableNetworks: true,
			ifaces:          []planParityIface{{name: "eth0", pg: matchPGB}},
			orphans:         orphanEth0,
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{e1000eCard(4000, matchPGA, "", macOld, "subnet-old")}
			},
			expectedOps: []string{"edit:4000"},
		}),

		Entry("an unlabeled same-name orphan's adapter is edited with MutableNetworks", planParityCase{
			mutableNetworks: true,
			ifaces:          []planParityIface{{name: "eth0", pg: matchPGB}},
			orphans: func() []ctrlclient.Object {
				return []ctrlclient.Object{orphanNetOP("foo-eth0", "", matchPGA)}
			},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{e1000eCard(4000, matchPGA, "", "", "")}
			},
			expectedOps: []string{"edit:4000"},
		}),

		Entry("a same-name orphan's adapter is replaced without MutableNetworks", planParityCase{
			ifaces:  []planParityIface{{name: "eth0", pg: matchPGB}},
			orphans: orphanEth0,
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{e1000eCard(4000, matchPGA, "", macOld, "subnet-old")}
			},
			expectedOps: []string{"remove:4000", "add:0"},
		}),

		Entry("unchanged, edited, added, and removed adapters together", planParityCase{
			mutableNetworks: true,
			ifaces: []planParityIface{
				{name: "eth0", pg: matchPGA},
				{name: "eth1", pg: matchPGB},
				{name: "eth2", pg: matchPGC},
			},
			orphans: func() []ctrlclient.Object {
				return []ctrlclient.Object{orphanNetOP("vm-net-old-eth1", "eth1", pgOld)}
			},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{
					dvpgCard(4000, 7, matchPGA),
					e1000eCard(4001, pgOld, "", "", ""),
					dvpgCard(4002, 9, pgExtra),
				}
			},
			expectedOps: []string{"remove:4002", "edit:4001", "add:0"},
		}),

		Entry("interfaces are added around a matched adapter", planParityCase{
			ifaces: []planParityIface{
				{name: "eth0", pg: matchPGA},
				{name: "eth1", pg: matchPGB},
				{name: "eth2", pg: matchPGC},
			},
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{
					dvpgCard(4000, 7, matchPGB),
					dvpgCard(4001, 8, pgOld),
				}
			},
			expectedOps: []string{"remove:4001", "add:0", "add:0"},
		}),

		Entry("the network is disabled", planParityCase{
			disabled: true,
			devices: func() []vimtypes.BaseVirtualDevice {
				return []vimtypes.BaseVirtualDevice{
					dvpgCard(4000, 7, matchPGA),
					dvpgCard(4001, 8, matchPGB),
				}
			},
			expectedOps: []string{"remove:4000", "remove:4001"},
		}),
	)
})

var _ = Describe("Live Add and Remove", Label(testlabels.API), func() {

	var (
		ctx   context.Context
		calls int
	)

	BeforeEach(func() {
		ctx = matchContext(true)
		calls = 0
	})

	// liveInput returns the input of a powered-on VM with live changes on.
	liveInput := func(e network.Eligibility, names ...string) network.PlanInput {
		in := poweredOffInput(names...)
		in.PowerState = vimtypes.VirtualMachinePowerStatePoweredOn
		in.DesiredPowerState = vmopv1.VirtualMachinePowerStateOn
		in.Policy.LiveChanges = true
		in.ProviderType = pkgcfg.NetworkProviderTypeVDS
		in.Eligibility = func() network.Eligibility {
			calls++
			return e
		}
		return in
	}

	photon := func() network.Eligibility {
		return network.NewEligibility(eligOption(), eligPhoton)
	}

	addInfo := func() *network.Info {
		return matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))})
	}

	// removeInfo has eth0 matched to 4000 and an unclaimed adapter 4001.
	removeInfo := func(extra vimtypes.BaseVirtualDevice) *network.Info {
		return matchInfo(
			[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))},
			dvpgCard(4000, 7, matchPGA), extra)
	}

	Context("Add", func() {
		It("Spec 021 T031: keeps an eligible Add and composes its device change", func() {
			in := liveInput(photon(), "eth0")
			p := matchAndPlan(ctx, addInfo(), in)

			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
			specs := p.DeviceChanges().Specs()
			Expect(specs).To(HaveLen(1))
			spec := specs[0].GetVirtualDeviceConfigSpec()
			Expect(spec.Operation).To(Equal(vimtypes.VirtualDeviceConfigSpecOperationAdd))
			card, ok := spec.Device.(*vimtypes.VirtualVmxnet3)
			Expect(ok).To(BeTrue())
			Expect(card.Backing).To(BeIdenticalTo(in.CardBackings["eth0"]))
			Expect(calls).To(Equal(1))
		})

		It("Spec 021 T031: ProposedActions keeps an eligible Add", func() {
			info := addInfo()
			network.MatchInterfaces(ctx, info)
			actions := network.ProposedActions(info, liveInput(photon(), "eth0"))
			Expect(actions).To(HaveLen(1))
			Expect(actions[0].Kind).To(Equal(network.ActionAdd))
		})

		It("Spec 021 T031: defers an Add on a guest without PCI hot plug", func() {
			p := matchAndPlan(ctx, addInfo(),
				liveInput(network.NewEligibility(eligOption(), eligWinNT), "eth0"))

			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionAdd))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring(
				"requires the VM to be powered off because guest ID winNTGuest does not support PCI hot plug"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("Spec 021 T031: defers an Add of a card that is not plugAndPlay", func() {
			opt := eligOption()
			opt.HardwareOptions.VirtualDeviceOption[1] = eligDevice("VirtualVmxnet3", false, true)
			p := matchAndPlan(ctx, addInfo(),
				liveInput(network.NewEligibility(opt, eligPhoton), "eth0"))

			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring("VirtualVmxnet3 devices cannot be hot-added"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("Spec 021 T031: defers an Add when the resolution failed", func() {
			p := matchAndPlan(ctx, addInfo(),
				liveInput(network.UnknownEligibility(errors.New("boom")), "eth0"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Message).To(ContainSubstring("boom"))
		})

		It("Spec 021 T031: defers an Add with a nil Eligibility", func() {
			in := liveInput(photon(), "eth0")
			in.Eligibility = nil
			p := matchAndPlan(ctx, addInfo(), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
		})
	})

	Context("Remove", func() {
		It("Spec 021 T031: keeps a Remove of a hot-removable card", func() {
			p := matchAndPlan(ctx, removeInfo(dvpgCard(4001, 8, matchPGB)), liveInput(photon(), "eth0"))

			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "adapter-4001=Remove"}))
			Expect(specOps(p)).To(Equal([]string{"remove:4001"}))
			Expect(calls).To(Equal(1))
		})

		It("Spec 021 T031: defers a Remove of a card that is not hot-removable", func() {
			info := removeInfo(e1000eCard(4001, matchPGB, "", "", ""))
			p := matchAndPlan(ctx, info, liveInput(photon(), "eth0"))

			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "adapter-4001=Deferred"}))
			Expect(p.Actions[1].Proposed).To(Equal(network.ActionRemove))
			Expect(p.Actions[1].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[1].Message).To(ContainSubstring("VirtualE1000e devices cannot be hot-removed"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("Spec 021 T031: defers a Remove on a guest without PCI hot plug", func() {
			p := matchAndPlan(ctx, removeInfo(dvpgCard(4001, 8, matchPGB)),
				liveInput(network.NewEligibility(eligOption(), eligWinNT), "eth0"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "adapter-4001=Deferred"}))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})
	})

	Context("provider and SR-IOV gate", func() {
		DescribeTable("Spec 021 T031: keeps a live Add on every known provider",
			func(pt pkgcfg.NetworkProviderType, live bool) {
				in := liveInput(photon(), "eth0")
				in.ProviderType = pt
				p := matchAndPlan(ctx, addInfo(), in)
				if live {
					Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
					Expect(calls).To(Equal(1))
					return
				}
				Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
				Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
				Expect(p.Actions[0].Message).To(ContainSubstring(
					`requires the VM to be powered off because the network provider "" is not known`))
				Expect(p.DeviceChanges().Specs()).To(BeEmpty())
				Expect(calls).To(BeZero())
			},
			Entry("VDS", pkgcfg.NetworkProviderTypeVDS, true),
			Entry("Named", pkgcfg.NetworkProviderTypeNamed, true),
			Entry("Spec 021 T031: NSXT", pkgcfg.NetworkProviderTypeNSXT, true),
			Entry("Spec 021 T031: VPC", pkgcfg.NetworkProviderTypeVPC, true),
			Entry("unset", pkgcfg.NetworkProviderType(""), false),
		)

		It("Spec 021 T031: keeps a live Remove with an NSXT provider", func() {
			in := liveInput(photon(), "eth0")
			in.ProviderType = pkgcfg.NetworkProviderTypeNSXT
			p := matchAndPlan(ctx, removeInfo(dvpgCard(4001, 8, matchPGB)), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "adapter-4001=Remove"}))
			Expect(calls).To(Equal(1))
		})

		It("Spec 021 T031: keeps a live Add when interfaces use different known providers", func() {
			other := readyIface("eth1", dvpgTarget(matchPGB))
			other.Provider.Ref.Type = pkgcfg.NetworkProviderTypeNSXT
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGA)), other,
			})
			p := matchAndPlan(ctx, info, liveInput(photon(), "eth0", "eth1"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add", "eth1=Add"}))
		})

		It("Spec 021 T031: defers a live Add when an interface uses an unknown provider", func() {
			other := readyIface("eth1", dvpgTarget(matchPGB))
			other.Provider.Ref.Type = pkgcfg.NetworkProviderType("bogus")
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGA)), other,
			})
			p := matchAndPlan(ctx, info, liveInput(photon(), "eth0", "eth1"))

			Expect(p.Actions[0].Kind).To(Equal(network.ActionDeferred))
			Expect(p.Actions[0].Message).To(ContainSubstring(
				`network interface "eth1" uses the unknown network provider "bogus"`))
			Expect(calls).To(BeZero())
		})

		Context("Spec 021 T031: NSX", func() {
			nsxIface := func(name string, extID network.FieldIntent) network.InterfaceState {
				iface := readyIface(name, &network.Attachment{
					Backing:    network.BackingID{Kind: network.BackingKindNSXSegment, ID: matchLSUUID},
					ExternalID: extID,
					MAC:        network.MACPolicy{Pinned: matchMACB},
				})
				iface.Provider.Ref.Type = pkgcfg.NetworkProviderTypeVPC
				return iface
			}
			nsxInput := func() network.PlanInput {
				in := liveInput(photon(), "eth0")
				in.ProviderType = pkgcfg.NetworkProviderTypeVPC
				return in
			}

			It("keeps a live Add with an attachment ID", func() {
				p := matchAndPlan(ctx, matchInfo([]network.InterfaceState{nsxIface("eth0", setIntent(matchExtB))}), nsxInput())
				Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
				card := p.DeviceChanges().Specs()[0].GetVirtualDeviceConfigSpec().Device.(*vimtypes.VirtualVmxnet3)
				Expect(card.ExternalId).To(Equal(matchExtB))
				Expect(card.MacAddress).To(Equal(matchMACB))
			})

		})

		It("Spec 021 T031: defers a live Remove of an SR-IOV adapter even when eligible", func() {
			sriov := &vimtypes.VirtualSriovEthernetCard{}
			sriov.Key = 4001
			sriov.UnitNumber = ptr.To[int32](8)
			sriov.Backing = charDVPGBacking(matchSwitch, matchPGB)
			p := matchAndPlan(ctx, removeInfo(sriov), liveInput(photon(), "eth0"))

			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp", "adapter-4001=Deferred"}))
			Expect(p.Actions[1].Proposed).To(Equal(network.ActionRemove))
			Expect(p.Actions[1].Message).To(ContainSubstring("SR-IOV adapters cannot be removed live"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
			Expect(calls).To(BeZero())
		})
	})

	Context("power state", func() {
		DescribeTable("Spec 021 T031: defers every change when power-off or suspend is requested",
			func(desired vmopv1.VirtualMachinePowerState) {
				in := liveInput(photon(), "eth0")
				in.DesiredPowerState = desired
				p := matchAndPlan(ctx, addInfo(), in)

				Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
				Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
				Expect(p.Actions[0].Message).To(ContainSubstring(string(desired)))
				Expect(p.DeviceChanges().Specs()).To(BeEmpty())
				Expect(calls).To(BeZero())
			},
			Entry("PoweredOff", vmopv1.VirtualMachinePowerStateOff),
			Entry("Suspended", vmopv1.VirtualMachinePowerStateSuspended),
		)

		It("Spec 021 T031: treats an empty desired power state as PoweredOn", func() {
			in := liveInput(photon(), "eth0")
			in.DesiredPowerState = ""
			p := matchAndPlan(ctx, addInfo(), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
		})

		It("Spec 021 T031: defers every change of a suspended VM", func() {
			in := liveInput(photon(), "eth0")
			in.PowerState = vimtypes.VirtualMachinePowerStateSuspended
			p := matchAndPlan(ctx, addInfo(), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(calls).To(BeZero())
		})
	})

	Context("Edit and Replace", func() {
		It("Spec 021 T033: defers a Replace without ReplaceAttachments even when eligible", func() {
			info := matchInfo([]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGB))},
				dvpgCard(4000, 7, matchPGA))
			p := matchAndPlan(ctx, info, liveInput(photon(), "eth0"))

			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionReplace))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
			Expect(calls).To(BeZero())
		})

		It("Spec 021 T033: never applies a same-name orphan Edit live, even when eligible", func() {
			observed := e1000eCard(4000, matchPGA, "", "00:50:56:00:00:99", "subnet-old")
			observed.UnitNumber = ptr.To[int32](7)
			target := &network.Attachment{
				Backing:    network.BackingID{Kind: network.BackingKindDVPortgroup, ID: matchPGB},
				ExternalID: network.FieldIntent{Op: network.IntentSet, Value: matchExtB},
				MAC:        network.MACPolicy{Pinned: matchMACB},
			}
			info := matchInfo([]network.InterfaceState{readyIface("eth0", target)}, observed)
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-a-eth0", "eth0", matchPGA),
			})
			in := liveInput(photon(), "eth0")
			in.MutableNetworks = true
			p := matchAndPlan(ctx, info, in)

			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionEdit))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})
	})

	Context("Spec 021 T033: live Replace", func() {
		// replaceInfo has eth0, unnumbered unless unit is set, claimed by
		// identity to card at unit 7 and re-pointed from matchPGA to
		// matchPGB.
		replaceInfo := func(card vimtypes.BaseVirtualDevice, unit *int32) *network.Info {
			iface := readyIface("eth0", dvpgTarget(matchPGB))
			if unit != nil {
				iface = numbered(iface, *unit)
			}
			info := matchInfo([]network.InterfaceState{iface}, card)
			if unit == nil {
				// MatchInterfaces claims by identity only an adapter that
				// satisfies the Ready target, so the claim is set directly.
				info.Interfaces[0].Match = network.Match{Kind: network.MatchIdentity, AdapterKey: 4000}
				info.Interfaces[0].AttachmentChange = network.AttachmentChangeReplacement
			}
			return info
		}

		replaceInput := func(e network.Eligibility) network.PlanInput {
			in := liveInput(e, "eth0")
			in.UnitNumbers = true
			in.Policy.ReplaceAttachments = true
			return in
		}

		e1000e := func() *vimtypes.VirtualE1000e {
			v := dvpgCard(4000, 7, matchPGA)
			return &vimtypes.VirtualE1000e{VirtualEthernetCard: v.VirtualVmxnet.VirtualEthernetCard}
		}

		addedDevice := func(p *network.Plan) vimtypes.BaseVirtualDevice {
			GinkgoHelper()
			for _, spec := range p.DeviceChanges().Specs() {
				s := spec.GetVirtualDeviceConfigSpec()
				if s.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
					return s.Device
				}
			}
			Fail("no added device")
			return nil
		}

		expectLiveReplace := func(p *network.Plan) {
			GinkgoHelper()
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Replace"}))
			Expect(specOps(p)).To(Equal([]string{
				"remove:4000", fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
			}))
			// Research R5: an Add into an occupied unit fails on the host
			// after the old card is removed, so the replacement must take
			// the unit the removal frees, and no other.
			Expect(addedDevice(p).GetVirtualDevice().UnitNumber).To(HaveValue(Equal(int32(7))))
		}

		It("replaces an eligible unnumbered adapter at its unit number in one change set", func() {
			p := network.BuildPlan(replaceInfo(dvpgCard(4000, 7, matchPGA), nil), replaceInput(photon()))
			expectLiveReplace(p)
			Expect(addedDevice(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualVmxnet3{}))
			Expect(calls).To(Equal(1))
		})

		It("replaces an eligible numbered adapter at its declared unit number", func() {
			info := replaceInfo(dvpgCard(4000, 7, matchPGA), ptr.To[int32](7))
			p := matchAndPlan(ctx, info, replaceInput(photon()))
			Expect(info.Interfaces[0].Match.Kind).To(Equal(network.MatchUnitNumber))
			expectLiveReplace(p)
		})

		It("ProposedActions agrees that the Replace is applied live", func() {
			actions := network.ProposedActions(
				replaceInfo(dvpgCard(4000, 7, matchPGA), nil), replaceInput(photon()))
			Expect(actions).To(HaveLen(1))
			Expect(actions[0].Kind).To(Equal(network.ActionReplace))
		})

		It("defers a Replace of an adapter type that is not hot-removable", func() {
			// eligOption's E1000e is hot-addable but not hot-removable.
			p := network.BuildPlan(replaceInfo(e1000e(), nil), replaceInput(photon()))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionReplace))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring("VirtualE1000e devices cannot be hot-removed"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("defers a Replace of an adapter type that is not hot-addable", func() {
			opt := eligOption()
			opt.HardwareOptions.VirtualDeviceOption[1] = eligDevice("VirtualVmxnet3", false, true)
			p := network.BuildPlan(replaceInfo(dvpgCard(4000, 7, matchPGA), nil),
				replaceInput(network.NewEligibility(opt, eligPhoton)))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring("VirtualVmxnet3 devices cannot be hot-added"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("defers a Replace on a guest without PCI hot plug", func() {
			p := network.BuildPlan(replaceInfo(dvpgCard(4000, 7, matchPGA), nil),
				replaceInput(network.NewEligibility(eligOption(), eligWinNT)))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Message).To(ContainSubstring("does not support PCI hot plug"))
		})

		It("defers a Replace when the eligibility is unknown", func() {
			in := replaceInput(network.Eligibility{})
			p := network.BuildPlan(replaceInfo(dvpgCard(4000, 7, matchPGA), nil), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
		})

		It("defers a Replace while a power-off is requested", func() {
			in := replaceInput(photon())
			in.DesiredPowerState = vmopv1.VirtualMachinePowerStateOff
			p := network.BuildPlan(replaceInfo(dvpgCard(4000, 7, matchPGA), nil), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(calls).To(BeZero())
		})

		It("defers a Replace with an unknown network provider", func() {
			in := replaceInput(photon())
			in.ProviderType = ""
			p := network.BuildPlan(replaceInfo(dvpgCard(4000, 7, matchPGA), nil), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
		})

		It("defers a Replace of an adapter claimed only by position", func() {
			info := replaceInfo(dvpgCard(4000, 7, matchPGA), nil)
			info.Interfaces[0].Match = network.Match{Kind: network.MatchPositional, AdapterKey: 4000}
			p := network.BuildPlan(info, replaceInput(photon()))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionReplace))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring("only by its position"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("still replaces an adapter claimed only by position while powered off", func() {
			info := replaceInfo(dvpgCard(4000, 7, matchPGA), nil)
			info.Interfaces[0].Match = network.Match{Kind: network.MatchPositional, AdapterKey: 4000}
			in := replaceInput(photon())
			in.PowerState = vimtypes.VirtualMachinePowerStatePoweredOff
			p := network.BuildPlan(info, in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Replace"}))
		})

		// Owner decision 2026-12-10: a replacement that keeps the MAC address
		// is applied live too. vSphere reuses the device key (research R14),
		// so a stale guest report passes the identity checks until Tools
		// reports again, which is brief (R1).
		It("replaces an adapter live when the new card keeps the adapter's MAC address", func() {
			card := dvpgCard(4000, 7, matchPGA)
			target := dvpgTarget(matchPGB)
			target.MAC.Pinned = strings.ToUpper(card.MacAddress)
			info := replaceInfo(card, nil)
			info.Interfaces[0].Provider.Target = target
			p := network.BuildPlan(info, replaceInput(photon()))
			expectLiveReplace(p)
		})

		It("replaces an adapter live when the new card's pinned MAC address differs", func() {
			card := dvpgCard(4000, 7, matchPGA)
			target := dvpgTarget(matchPGB)
			target.MAC.Pinned = "00:50:56:00:02:01"
			info := replaceInfo(card, nil)
			info.Interfaces[0].Provider.Target = target
			p := network.BuildPlan(info, replaceInput(photon()))
			expectLiveReplace(p)
		})

		It("defers a Replace of an adapter type that cannot be replaced as a failed device change", func() {
			v := dvpgCard(4000, 7, matchPGA)
			card := &vimtypes.VirtualE1000{VirtualEthernetCard: v.VirtualVmxnet.VirtualEthernetCard}
			p := network.BuildPlan(replaceInfo(card, nil), replaceInput(photon()))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("keeps a live Replace together with an independent live Add", func() {
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGB)),
				readyIface("eth1", dvpgTarget(matchPGA)),
			}, dvpgCard(4000, 7, matchPGA))
			info.Interfaces[0].Match = network.Match{Kind: network.MatchIdentity, AdapterKey: 4000}
			info.Interfaces[0].AttachmentChange = network.AttachmentChangeReplacement
			info.Interfaces[1].Match = network.Match{Kind: network.MatchNone}
			in := liveInput(photon(), "eth0", "eth1")
			in.Policy.ReplaceAttachments = true
			p := network.BuildPlan(info, in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Replace", "eth1=Add"}))
			Expect(specOps(p)).To(HaveLen(3))
			Expect(specOps(p)[0]).To(Equal("remove:4000"))
			Expect(calls).To(Equal(1))
		})
	})

	Context("Spec 021 T037: adapter types", func() {
		// typeInfo has eth0 of type t claimed by identity to card at unit 7,
		// which is already attached to eth0's network.
		typeInfo := func(
			card vimtypes.BaseVirtualDevice,
			t vmopv1.VirtualMachineNetworkInterfaceType) *network.Info {

			iface := readyIface("eth0", dvpgTarget(matchPGA))
			iface.Spec.Type = t
			info := matchInfo([]network.InterfaceState{iface}, card)
			info.Interfaces[0].Match = network.Match{Kind: network.MatchIdentity, AdapterKey: 4000}
			info.Interfaces[0].AttachmentChange = network.AttachmentChangeUnchanged
			return info
		}

		// addTypeInfo has a new eth0 of type t that no adapter is claimed for.
		addTypeInfo := func(t vmopv1.VirtualMachineNetworkInterfaceType) *network.Info {
			iface := readyIface("eth0", dvpgTarget(matchPGA))
			iface.Spec.Type = t
			info := matchInfo([]network.InterfaceState{iface})
			info.Interfaces[0].Match = network.Match{Kind: network.MatchNone}
			return info
		}

		typeInput := func(e network.Eligibility) network.PlanInput {
			in := liveInput(e, "eth0")
			in.UnitNumbers = true
			in.Policy.ReplaceAttachments = true
			in.Policy.AdapterTypes = true
			return in
		}

		poweredOff := func(in network.PlanInput) network.PlanInput {
			in.PowerState = vimtypes.VirtualMachinePowerStatePoweredOff
			return in
		}

		ethernet := func() vimtypes.VirtualEthernetCard {
			return dvpgCard(4000, 7, matchPGA).VirtualVmxnet.VirtualEthernetCard
		}
		vmxnet3 := func() vimtypes.BaseVirtualDevice { return dvpgCard(4000, 7, matchPGA) }
		e1000e := func() vimtypes.BaseVirtualDevice {
			return &vimtypes.VirtualE1000e{VirtualEthernetCard: ethernet()}
		}
		e1000 := func() vimtypes.BaseVirtualDevice {
			return &vimtypes.VirtualE1000{VirtualEthernetCard: ethernet()}
		}
		sriov := func() vimtypes.BaseVirtualDevice {
			return &vimtypes.VirtualSriovEthernetCard{VirtualEthernetCard: ethernet()}
		}
		vrdma := func() vimtypes.BaseVirtualDevice {
			return &vimtypes.VirtualVmxnet3Vrdma{VirtualVmxnet3: *dvpgCard(4000, 7, matchPGA)}
		}

		added := func(p *network.Plan) vimtypes.BaseVirtualDevice {
			GinkgoHelper()
			for _, spec := range p.DeviceChanges().Specs() {
				s := spec.GetVirtualDeviceConfigSpec()
				if s.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
					return s.Device
				}
			}
			Fail("no added device")
			return nil
		}

		// expectTypeReplace expects one Replace of adapter 4000 with a card
		// like expected at the unit number the removal frees.
		expectTypeReplace := func(p *network.Plan, expected vimtypes.BaseVirtualDevice) {
			GinkgoHelper()
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Replace"}))
			Expect(specOps(p)).To(Equal([]string{
				"remove:4000", fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
			}))
			Expect(added(p)).To(BeAssignableToTypeOf(expected))
			Expect(added(p).GetVirtualDevice().UnitNumber).To(HaveValue(Equal(int32(7))))
		}

		expectNoChange := func(p *network.Plan) {
			GinkgoHelper()
			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp"}))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		}

		e1000eRemovable := func() network.Eligibility {
			opt := eligOption()
			opt.HardwareOptions.VirtualDeviceOption[2] = eligDevice("VirtualE1000e", true, true)
			return network.NewEligibility(opt, eligPhoton)
		}

		photonWithE1000 := func() network.Eligibility {
			opt := eligOption()
			opt.GuestOSDescriptor[0].SupportedEthernetCard = append(
				opt.GuestOSDescriptor[0].SupportedEthernetCard, "VirtualE1000")
			opt.HardwareOptions.VirtualDeviceOption = append(
				opt.HardwareOptions.VirtualDeviceOption, eligDevice("VirtualE1000", true, true))
			return network.NewEligibility(opt, eligPhoton)
		}

		It("replaces a powered-off adapter whose type differs from an explicit type", func() {
			info := typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e)
			p := network.BuildPlan(info, poweredOff(typeInput(photon())))
			expectTypeReplace(p, &vimtypes.VirtualE1000e{})
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonHardwarePending))
			Expect(p.Actions[0].Message).To(Equal(
				"replace VirtualVmxnet3 adapter 4000 of network interface \"eth0\" with a E1000e adapter"))
			// The guest descriptor is checked even while powered off.
			Expect(calls).To(Equal(1))
		})

		It("replaces a numbered adapter matched by unit number at that unit number", func() {
			iface := numbered(readyIface("eth0", dvpgTarget(matchPGA)), 7)
			iface.Spec.Type = vmopv1.VirtualMachineNetworkInterfaceTypeE1000e
			info := matchInfo([]network.InterfaceState{iface}, vmxnet3())
			p := matchAndPlan(ctx, info, poweredOff(typeInput(photon())))
			Expect(info.Interfaces[0].Match.Kind).To(Equal(network.MatchUnitNumber))
			expectTypeReplace(p, &vimtypes.VirtualE1000e{})
		})

		It("ProposedActions agrees that the adapter is replaced for its type", func() {
			actions := network.ProposedActions(
				typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				poweredOff(typeInput(photon())))
			Expect(actions).To(HaveLen(1))
			Expect(actions[0].Kind).To(Equal(network.ActionReplace))
			Expect(actions[0].Reason).To(Equal(network.PlanReasonHardwarePending))
		})

		It("is a no-op once the adapter has the requested type", func() {
			p := network.BuildPlan(
				typeInfo(e1000e(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				typeInput(photon()))
			expectNoChange(p)
			Expect(calls).To(BeZero())
		})

		It("keeps the adapter's type when the type is omitted or cleared", func() {
			p := network.BuildPlan(typeInfo(e1000e(), ""), typeInput(photon()))
			expectNoChange(p)
			Expect(calls).To(BeZero())
		})

		It("replaces a running VMXNET3 adapter with an E1000e adapter, a validated pair", func() {
			p := network.BuildPlan(
				typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				typeInput(photon()))
			expectTypeReplace(p, &vimtypes.VirtualE1000e{})
		})

		It("replaces a running E1000e adapter with a VMXNET3 adapter when E1000e is hot-removable", func() {
			p := network.BuildPlan(
				typeInfo(e1000e(), vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3),
				typeInput(e1000eRemovable()))
			expectTypeReplace(p, &vimtypes.VirtualVmxnet3{})
		})

		It("defers a live replacement whose source type is not hot-removable", func() {
			// eligOption's E1000e is hot-addable but not hot-removable.
			p := network.BuildPlan(
				typeInfo(e1000e(), vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3),
				typeInput(photon()))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionReplace))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring("VirtualE1000e devices cannot be hot-removed"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("defers a live replacement whose destination type is not hot-addable", func() {
			opt := eligOption()
			opt.HardwareOptions.VirtualDeviceOption[2] = eligDevice("VirtualE1000e", false, true)
			p := network.BuildPlan(
				typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				typeInput(network.NewEligibility(opt, eligPhoton)))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring("VirtualE1000e devices cannot be hot-added"))
		})

		It("defers a live replacement of a pair that is not validated, and applies it powered off", func() {
			info := typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000)
			p := network.BuildPlan(info, typeInput(photonWithE1000()))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(p.Actions[0].Message).To(ContainSubstring(
				"replacing a VirtualVmxnet3 adapter with a VirtualE1000 adapter is not validated"))

			p = network.BuildPlan(info, poweredOff(typeInput(photonWithE1000())))
			expectTypeReplace(p, &vimtypes.VirtualE1000{})
		})

		It("replaces a powered-off adapter of a type whose replacement is not validated live", func() {
			p := network.BuildPlan(
				typeInfo(e1000(), vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3),
				poweredOff(typeInput(photon())))
			expectTypeReplace(p, &vimtypes.VirtualVmxnet3{})
		})

		It("keeps the observed type when a powered-off attachment change replaces an E1000 adapter", func() {
			info := typeInfo(e1000(), "")
			info.Interfaces[0].Provider.Target = dvpgTarget(matchPGB)
			info.Interfaces[0].AttachmentChange = network.AttachmentChangeReplacement
			p := network.BuildPlan(info, poweredOff(typeInput(photon())))
			expectTypeReplace(p, &vimtypes.VirtualE1000{})
		})

		It("reports a type the guest does not support without substituting another type", func() {
			for _, in := range []network.PlanInput{typeInput(photon()), poweredOff(typeInput(photon()))} {
				p := network.BuildPlan(
					typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypePCNet32), in)
				Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
				Expect(p.Actions[0].Proposed).To(Equal(network.ActionReplace))
				Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
				Expect(p.Actions[0].Message).To(ContainSubstring(
					"does not support VirtualPCNet32 adapters"))
				Expect(p.DeviceChanges().Specs()).To(BeEmpty())
			}
		})

		It("waits when the guest's supported types are unknown", func() {
			p := network.BuildPlan(
				typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				poweredOff(typeInput(network.Eligibility{})))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("accepts VMXNet3 for a VMXNET3 VRDMA adapter, as the NIC config backfill records it", func() {
			p := network.BuildPlan(
				typeInfo(vrdma(), vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3),
				poweredOff(typeInput(photon())))
			expectNoChange(p)
		})

		It("reports another explicit type for an adapter of a type it cannot replace", func() {
			p := network.BuildPlan(
				typeInfo(vrdma(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				poweredOff(typeInput(photon())))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
			Expect(p.Actions[0].Message).To(ContainSubstring(
				"replacing an adapter of type VirtualVmxnet3Vrdma is not supported"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		DescribeTable("excludes SR-IOV from type changes",
			func(card func() vimtypes.BaseVirtualDevice, t vmopv1.VirtualMachineNetworkInterfaceType) {
				expectNoChange(network.BuildPlan(typeInfo(card(), t), poweredOff(typeInput(photon()))))
				Expect(calls).To(BeZero())
			},
			Entry("an SRIOV interface on the VMXNET3 card it falls back to", vmxnet3,
				vmopv1.VirtualMachineNetworkInterfaceTypeSRIOV),
			Entry("a VMXNet3 interface on an SR-IOV card", sriov,
				vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3),
			Entry("an E1000e interface on an SR-IOV card", sriov,
				vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
		)

		It("leaves a type mismatch alone without AdapterTypes", func() {
			in := poweredOff(typeInput(photon()))
			in.Policy.AdapterTypes = false
			expectNoChange(network.BuildPlan(
				typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e), in))
		})

		It("replaces the adapter for its type and its attachment in one change", func() {
			info := typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e)
			info.Interfaces[0].Provider.Target = dvpgTarget(matchPGB)
			info.Interfaces[0].AttachmentChange = network.AttachmentChangeReplacement
			p := network.BuildPlan(info, poweredOff(typeInput(photon())))
			expectTypeReplace(p, &vimtypes.VirtualE1000e{})
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonAttachmentPending))
			Expect(added(p).GetVirtualDevice().Backing).To(Equal(pgBackings("eth0")["eth0"]))
		})

		It("keeps the adapter while the provider resource of a type change is pending", func() {
			info := typeInfo(vmxnet3(), vmopv1.VirtualMachineNetworkInterfaceTypeE1000e)
			info.Interfaces[0].Provider.Phase = network.ResolutionPending
			info.Interfaces[0].Provider.Target = nil
			p := network.BuildPlan(info, poweredOff(typeInput(photon())))
			expectNoChange(p)
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonProviderPending))
		})

		It("adds a card of an explicit type the guest supports", func() {
			p := network.BuildPlan(addTypeInfo(vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				poweredOff(typeInput(photon())))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
			Expect(added(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualE1000e{}))
		})

		It("hot-adds a card of an explicit hot-addable type", func() {
			p := network.BuildPlan(addTypeInfo(vmopv1.VirtualMachineNetworkInterfaceTypeE1000e),
				typeInput(photon()))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
			Expect(added(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualE1000e{}))
		})

		It("does not add a card of an explicit type the guest does not support", func() {
			p := network.BuildPlan(addTypeInfo(vmopv1.VirtualMachineNetworkInterfaceTypePCNet32),
				poweredOff(typeInput(photon())))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionAdd))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})

		It("adds a VMXNET3 card for an SRIOV interface without checking the guest", func() {
			p := network.BuildPlan(addTypeInfo(vmopv1.VirtualMachineNetworkInterfaceTypeSRIOV),
				poweredOff(typeInput(photon())))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
			Expect(added(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualVmxnet3{}))
			Expect(calls).To(BeZero())
		})

		It("adds a card of the type spec.type names without AdapterTypes, as the main update path does", func() {
			in := poweredOff(typeInput(photon()))
			in.Policy = network.Policy{}
			p := network.BuildPlan(addTypeInfo(vmopv1.VirtualMachineNetworkInterfaceTypePCNet32), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
			Expect(added(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualPCNet32{}))
			Expect(calls).To(BeZero())
		})

		It("adds an SRIOV interface's card without its unit number", func() {
			info := addTypeInfo(vmopv1.VirtualMachineNetworkInterfaceTypeSRIOV)
			info.Interfaces[0].Spec.UnitNumber = ptr.To[int32](9)
			p := network.BuildPlan(info, poweredOff(typeInput(photon())))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Add"}))
			Expect(added(p).GetVirtualDevice().UnitNumber).To(BeNil())
		})
	})

	Context("Eligibility calls", func() {
		It("Spec 021 T031: is not called in steady state", func() {
			info := matchInfo(
				[]network.InterfaceState{readyIface("eth0", dvpgTarget(matchPGA))},
				dvpgCard(4000, 7, matchPGA))
			p := matchAndPlan(ctx, info, liveInput(photon(), "eth0"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=NoOp"}))
			Expect(calls).To(BeZero())
		})

		It("Spec 021 T031: is not called without LiveChanges", func() {
			in := liveInput(photon(), "eth0")
			in.Policy.LiveChanges = false
			p := matchAndPlan(ctx, addInfo(), in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonPowerOffRequired))
			Expect(calls).To(BeZero())
		})

		It("Spec 021 T031: is called once for several candidates", func() {
			info := matchInfo([]network.InterfaceState{
				readyIface("eth0", dvpgTarget(matchPGA)),
				numbered(readyIface("eth1", dvpgTarget(matchPGB)), 10),
				numbered(readyIface("eth2", dvpgTarget(matchPGC)), 11),
			},
				dvpgCard(4000, 7, matchPGA),
				dvpgCard(4002, 9, "dvportgroup-extra"))
			network.MatchInterfaces(ctx, info)
			in := liveInput(photon(), "eth0", "eth1", "eth2")

			_ = network.ProposedActions(info, in)
			Expect(calls).To(Equal(1))

			calls = 0
			p := network.BuildPlan(info, in)
			Expect(calls).To(Equal(1))
			Expect(actionKinds(p)).To(Equal([]string{
				"eth0=NoOp", "eth1=Add", "eth2=Add", "adapter-4002=Remove",
			}))
		})
	})
})

var _ = Describe("NewPlanInput", Label(testlabels.API), func() {

	moVM := func(ps vimtypes.VirtualMachinePowerState) mo.VirtualMachine {
		return mo.VirtualMachine{Runtime: vimtypes.VirtualMachineRuntimeInfo{PowerState: ps}}
	}

	It("Spec 021 T031: takes the policy of the context without a state", func() {
		ctx := pkgcfg.UpdateContext(pkgcfg.NewContextWithDefaultConfig(), func(c *pkgcfg.Config) {
			c.Features.MutableNetworks = true
			c.Features.VMNetworkUnitNumbers = true
			c.NetworkProviderType = pkgcfg.NetworkProviderTypeNSXT
		})
		ctx = network.WithPolicyOverride(ctx, func(p *network.Policy) { p.LiveChanges = true })
		vm := &vmopv1.VirtualMachine{}
		vm.Spec.PowerState = vmopv1.VirtualMachinePowerStateOff

		in := network.NewPlanInput(ctx, nil, vm, moVM(vimtypes.VirtualMachinePowerStatePoweredOn))

		Expect(in.Policy.LiveChanges).To(BeTrue())
		Expect(in.PowerState).To(Equal(vimtypes.VirtualMachinePowerStatePoweredOn))
		Expect(in.DesiredPowerState).To(Equal(vmopv1.VirtualMachinePowerStateOff))
		Expect(in.ApplyChanges).To(BeTrue())
		Expect(in.MutableNetworks).To(BeTrue())
		Expect(in.UnitNumbers).To(BeTrue())
		Expect(in.ProviderType).To(Equal(pkgcfg.NetworkProviderTypeNSXT))
		Expect(in.CardBackings).To(BeNil())
		Expect(in.Eligibility).To(BeNil())
	})

	It("Spec 021 T031: takes the policy and eligibility of the state", func() {
		ctx := pkgcfg.NewContextWithDefaultConfig()
		st := &network.ReconcileState{Policy: network.Policy{LiveChanges: true, ReplaceAttachments: true}}
		calls := 0
		st.SetEligibilityResolver(func() network.Eligibility {
			calls++
			return network.NewEligibility(eligOption(), eligPhoton)
		})

		in := network.NewPlanInput(ctx, st, &vmopv1.VirtualMachine{},
			moVM(vimtypes.VirtualMachinePowerStatePoweredOff))

		Expect(in.Policy).To(Equal(st.Policy))
		Expect(in.MutableNetworks).To(BeFalse())
		Expect(in.UnitNumbers).To(BeFalse())
		Expect(in.Eligibility).ToNot(BeNil())
		Expect(calls).To(BeZero())
		Expect(in.Eligibility().HotAdd("VirtualVmxnet3").Supported).To(BeTrue())
		Expect(calls).To(Equal(1))
	})
})

var _ = Describe("Attachment replacement", Label(testlabels.API), func() {

	var ctx context.Context

	BeforeEach(func() {
		ctx = matchContext(true)
	})

	// claimInfo returns an info whose eth0 claims the observed adapter 4000
	// at unit 7 through the given kind, with a Ready VDS provider whose
	// target is matchPGB so that the claim is a replacement.
	claimInfo := func(kind network.MatchKind) *network.Info {
		iface := readyIface("eth0", dvpgTarget(matchPGB))
		if kind == network.MatchUnitNumber {
			iface = numbered(iface, 7)
		}
		info := matchInfo([]network.InterfaceState{iface}, dvpgCard(4000, 7, matchPGA))
		switch kind {
		case network.MatchIdentity:
			// MatchInterfaces claims by identity only an adapter that
			// satisfies the Ready target, i.e. never a replacement, so the
			// claim is set directly.
			info.Interfaces[0].Match = network.Match{Kind: network.MatchIdentity, AdapterKey: 4000}
			info.Interfaces[0].AttachmentChange = network.AttachmentChangeReplacement
			return info
		case network.MatchOrphan:
			network.SetInfoOwnedObjectsForTest(info, []ctrlclient.Object{
				orphanNetOP("vm-net-a-eth0", "eth0", matchPGA),
			})
		default:
		}
		network.MatchInterfaces(ctx, info)
		return info
	}

	plan := func(kind network.MatchKind, mutableNetworks, replaceAttachments bool) *network.Plan {
		info := claimInfo(kind)
		Expect(info.Interfaces[0].Match.Kind).To(Equal(kind))
		Expect(info.Interfaces[0].AttachmentChange).To(Equal(network.AttachmentChangeReplacement))
		in := poweredOffInput("eth0")
		in.UnitNumbers = true
		in.MutableNetworks = mutableNetworks
		in.Policy.ReplaceAttachments = replaceAttachments
		return network.BuildPlan(info, in)
	}

	expectReplace := func(p *network.Plan) {
		GinkgoHelper()
		Expect(p.Actions).To(HaveLen(1))
		Expect(p.Actions[0].Kind).To(Equal(network.ActionReplace))
		Expect(specOps(p)).To(Equal([]string{
			"remove:4000", fmt.Sprintf("add:%d", p.Actions[0].DeviceKey),
		}))
	}

	DescribeTable("Spec 021 T026: replaces the adapter of every claim with ReplaceAttachments",
		func(kind network.MatchKind, mutableNetworks bool) {
			expectReplace(plan(kind, mutableNetworks, true))
		},
		Entry("unit number", network.MatchUnitNumber, false),
		Entry("identity", network.MatchIdentity, false),
		Entry("orphan without MutableNetworks", network.MatchOrphan, false),
		Entry("orphan with MutableNetworks", network.MatchOrphan, true),
	)

	addedUnit := func(p *network.Plan) *int32 {
		GinkgoHelper()
		for _, spec := range p.DeviceChanges().Specs() {
			s := spec.GetVirtualDeviceConfigSpec()
			if s.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
				return s.Device.GetVirtualDevice().UnitNumber
			}
		}
		Fail("no added device")
		return nil
	}

	It("Spec 021 T026: places an unnumbered replacement at the replaced adapter's unit with ReplaceAttachments", func() {
		p := plan(network.MatchIdentity, false, true)
		expectReplace(p)
		Expect(addedUnit(p)).To(HaveValue(Equal(int32(7))))
	})

	It("Spec 021 T026: leaves an unnumbered replacement's unit to vSphere without ReplaceAttachments, as today", func() {
		p := plan(network.MatchIdentity, false, false)
		expectReplace(p)
		Expect(addedUnit(p)).To(BeNil())
	})

	Context("replacement adapter type", func() {
		// typedPlan plans the replacement of the claimed adapter 4000 with
		// the given card in place of the usual VMXNET3 card.
		typedPlan := func(card vimtypes.BaseVirtualDevice, replaceAttachments bool) *network.Plan {
			iface := numbered(readyIface("eth0", dvpgTarget(matchPGB)), 7)
			info := matchInfo([]network.InterfaceState{iface}, card)
			network.MatchInterfaces(ctx, info)
			in := poweredOffInput("eth0")
			in.UnitNumbers = true
			in.Policy.ReplaceAttachments = replaceAttachments
			return network.BuildPlan(info, in)
		}

		e1000e := func() *vimtypes.VirtualE1000e {
			v := dvpgCard(4000, 7, matchPGA)
			return &vimtypes.VirtualE1000e{VirtualEthernetCard: v.VirtualVmxnet.VirtualEthernetCard}
		}

		addedCard := func(p *network.Plan) vimtypes.BaseVirtualDevice {
			GinkgoHelper()
			for _, spec := range p.DeviceChanges().Specs() {
				s := spec.GetVirtualDeviceConfigSpec()
				if s.Operation == vimtypes.VirtualDeviceConfigSpecOperationAdd {
					return s.Device
				}
			}
			Fail("no added device")
			return nil
		}

		It("Spec 021 T029: replaces a VMXNET3 adapter with a VMXNET3 card", func() {
			p := typedPlan(dvpgCard(4000, 7, matchPGA), true)
			expectReplace(p)
			Expect(addedCard(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualVmxnet3{}))
		})

		It("Spec 021 T029: replaces an E1000e adapter with an E1000e card", func() {
			p := typedPlan(e1000e(), true)
			expectReplace(p)
			Expect(addedCard(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualE1000e{}))
			Expect(addedCard(p).GetVirtualDevice().UnitNumber).To(HaveValue(Equal(int32(7))))
		})

		It("Spec 021 T029: replaces an E1000e adapter with a VMXNET3 card without ReplaceAttachments, as today", func() {
			p := typedPlan(e1000e(), false)
			expectReplace(p)
			Expect(addedCard(p)).To(BeAssignableToTypeOf(&vimtypes.VirtualVmxnet3{}))
		})

		It("Spec 021 T029: defers replacing an adapter whose type is not validated", func() {
			v := dvpgCard(4000, 7, matchPGA)
			p := typedPlan(&vimtypes.VirtualE1000{VirtualEthernetCard: v.VirtualVmxnet.VirtualEthernetCard}, true)
			Expect(p.Actions).To(HaveLen(1))
			Expect(p.Actions[0].Kind).To(Equal(network.ActionDeferred))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionReplace))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonDeviceChangeFailed))
			Expect(p.Actions[0].Message).To(ContainSubstring("VirtualE1000 is not supported"))
			Expect(p.DeviceChanges().Specs()).To(BeEmpty())
		})
	})

	Context("Spec 021 T026: without ReplaceAttachments", func() {
		DescribeTable("replaces the adapter",
			func(kind network.MatchKind, mutableNetworks bool) {
				expectReplace(plan(kind, mutableNetworks, false))
			},
			Entry("unit number", network.MatchUnitNumber, true),
			Entry("identity", network.MatchIdentity, true),
			Entry("orphan without MutableNetworks", network.MatchOrphan, false),
		)

		It("keeps today's same-name orphan edit with MutableNetworks", func() {
			p := plan(network.MatchOrphan, true, false)
			Expect(p.Actions[0].Kind).To(Equal(network.ActionEdit))
			Expect(specOps(p)).To(Equal([]string{"edit:4000"}))
		})
	})
})

var _ = Describe("VPC restore", Label(testlabels.API), func() {

	const (
		restoredExtID    = "ext-id-restored"
		observedSubnetID = "/orgs/default/projects/p/vpcs/v/subnets/s"
	)

	var (
		ctx         context.Context
		unitNumbers bool
	)

	BeforeEach(func() {
		unitNumbers = false
	})

	// restoredCard is the adapter as the backup left it: the SubnetPort's
	// MAC address and the attachment ID of the SubnetPort that NSX replaced.
	restoredCard := func(key int32, unitNumber int32, mac string) *vimtypes.VirtualVmxnet3 {
		card := nsxCard(key, matchExtA, mac)
		card.UnitNumber = ptr.To(unitNumber)
		card.SubnetId = observedSubnetID
		card.Connectable = &vimtypes.VirtualDeviceConnectInfo{
			Connected:         true,
			StartConnected:    false,
			AllowGuestControl: false,
		}
		return card
	}

	// vpcIface is a Ready interface on a recreated SubnetPort that keeps the
	// MAC address and has a new attachment ID.
	vpcIface := func(name, mac, extID string) network.InterfaceState {
		iface := readyIface(name, &network.Attachment{
			Backing:    network.BackingID{Kind: network.BackingKindNSXSegment, ID: matchLSUUID},
			ExternalID: setIntent(extID),
			MAC:        network.MACPolicy{Pinned: mac},
		})
		iface.Provider.Ref.Type = pkgcfg.NetworkProviderTypeVPC
		return iface
	}

	restoreInfo := func(ifaces []network.InterfaceState, devices ...vimtypes.BaseVirtualDevice) *network.Info {
		info := matchInfo(ifaces, devices...)
		info.RestoreRequested = true
		network.MatchInterfaces(ctx, info)
		return info
	}

	poweredOn := func(names ...string) network.PlanInput {
		in := poweredOffInput(names...)
		in.PowerState = vimtypes.VirtualMachinePowerStatePoweredOn
		in.DesiredPowerState = vmopv1.VirtualMachinePowerStateOn
		in.ProviderType = pkgcfg.NetworkProviderTypeVPC
		in.UnitNumbers = unitNumbers
		return in
	}

	JustBeforeEach(func() {
		ctx = matchContext(unitNumbers)
	})

	Context("Spec 021 T026: matching", func() {
		It("claims the adapter with the SubnetPort's MAC address and another attachment ID", func() {
			info := restoreInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA))
			Expect(kinds(info)).To(Equal(map[string]network.MatchKind{"eth0": network.MatchRestored}))
			Expect(claims(info)).To(Equal(map[string]int32{"eth0": 4000}))
			Expect(changes(info)).To(HaveKeyWithValue("eth0", network.AttachmentChangeReplacement))
			Expect(network.RestorePending(info)).To(BeTrue())
		})

		DescribeTable("claims only an interface that the annotation names",
			func(value string, claimed bool) {
				info := matchInfo(
					[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
					restoredCard(4000, 7, matchMACA))
				network.SetInfoRestoreAnnotationForTest(info, value)
				network.MatchInterfaces(ctx, info)
				if claimed {
					Expect(kinds(info)["eth0"]).To(Equal(network.MatchRestored))
				} else {
					Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
				}
			},
			Entry("named", "eth0", true),
			Entry("named among others", "eth2, eth0", true),
			Entry("not named", "eth1, eth2", false),
			Entry("true names every interface", "true", true),
			Entry("empty names every interface", "", true),
		)

		It("does not claim an interface the annotation does not name, which stays deferred while running", func() {
			// A user re-point of an interface with a spec MAC address looks
			// like a restore: a new SubnetPort with the same MAC address.
			info := matchInfo(
				[]network.InterfaceState{
					vpcIface("eth0", matchMACA, restoredExtID),
					vpcIface("eth1", matchMACB, matchExtB),
				},
				restoredCard(4000, 7, matchMACA), nsxCard(4001, matchExtB, matchMACB))
			network.SetInfoRestoreAnnotationForTest(info, "eth1")
			network.MatchInterfaces(ctx, info)
			Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))

			p := network.BuildPlan(info, poweredOn("eth0", "eth1"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred", "eth1=NoOp"}))
			Expect(p.RestoreChanges(info)).To(BeEmpty())
		})

		It("keeps the restore pending only for a named interface that is not Ready", func() {
			pending := vpcIface("eth1", matchMACB, matchExtB)
			pending.Provider.Phase = network.ResolutionPending
			info := matchInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID), pending},
				nsxCard(4000, restoredExtID, matchMACA))
			network.SetInfoRestoreAnnotationForTest(info, "eth0")
			network.MatchInterfaces(ctx, info)
			Expect(network.RestorePending(info)).To(BeFalse())

			network.SetInfoRestoreAnnotationForTest(info, "eth0, eth1")
			network.MatchInterfaces(ctx, info)
			Expect(network.RestorePending(info)).To(BeTrue())
		})

		It("does not claim when another adapter carries the attachment ID", func() {
			other := nsxCard(4001, restoredExtID, matchMACB)
			other.UnitNumber = ptr.To[int32](8)
			info := restoreInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA), other)
			Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
		})

		It("does not claim without the restore annotation", func() {
			info := matchInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA))
			network.MatchInterfaces(ctx, info)
			Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
		})

		It("claims by identity once the adapter carries the new attachment", func() {
			card := restoredCard(4000, 7, matchMACA)
			card.ExternalId = restoredExtID
			info := restoreInfo([]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)}, card)
			Expect(kinds(info)).To(Equal(map[string]network.MatchKind{"eth0": network.MatchIdentity}))
			Expect(changes(info)).To(HaveKeyWithValue("eth0", network.AttachmentChangeUnchanged))
			Expect(network.RestorePending(info)).To(BeFalse())
		})

		It("does not claim when two adapters carry the MAC address", func() {
			info := restoreInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA), restoredCard(4001, 8, matchMACA))
			Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
		})

		It("does not claim for an NSX-T interface", func() {
			iface := vpcIface("eth0", matchMACA, restoredExtID)
			iface.Provider.Ref.Type = pkgcfg.NetworkProviderTypeNSXT
			info := restoreInfo([]network.InterfaceState{iface}, restoredCard(4000, 7, matchMACA))
			Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
		})

		It("does not claim while the SubnetPort is not Ready", func() {
			iface := vpcIface("eth0", matchMACA, restoredExtID)
			iface.Provider.Phase = network.ResolutionPending
			info := restoreInfo([]network.InterfaceState{iface}, restoredCard(4000, 7, matchMACA))
			Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
			Expect(network.RestorePending(info)).To(BeTrue())
		})

		Context("with unit numbers", func() {
			BeforeEach(func() {
				unitNumbers = true
			})

			It("claims a numbered interface's adapter at its unit number", func() {
				info := restoreInfo(
					[]network.InterfaceState{numbered(vpcIface("eth0", matchMACA, restoredExtID), 7)},
					restoredCard(4000, 7, matchMACA))
				Expect(kinds(info)).To(Equal(map[string]network.MatchKind{"eth0": network.MatchRestored}))
			})

			It("does not claim a numbered interface's adapter at another unit number", func() {
				info := restoreInfo(
					[]network.InterfaceState{numbered(vpcIface("eth0", matchMACA, restoredExtID), 8)},
					restoredCard(4000, 7, matchMACA))
				Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
			})

			It("does not claim an adapter at a unit number another interface declares", func() {
				other := numbered(vpcIface("eth1", matchMACB, matchExtB), 7)
				info := restoreInfo(
					[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID), other},
					restoredCard(4000, 7, matchMACA))
				Expect(kinds(info)["eth0"]).ToNot(Equal(network.MatchRestored))
				Expect(kinds(info)["eth1"]).To(Equal(network.MatchUnitNumber))
			})
		})
	})

	Context("Spec 021 T026: planning", func() {
		expectRestoreEdit := func(p *network.Plan, info *network.Info, in network.PlanInput) {
			GinkgoHelper()
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Edit"}))
			Expect(p.Actions[0].Adapter).To(Equal(int32(4000)))

			specs := p.RestoreChanges(info)
			Expect(specs).To(HaveLen(1))
			Expect(specOps(p)).To(Equal([]string{"edit:4000"}))
			card := specs[0].GetVirtualDeviceConfigSpec().Device.(*vimtypes.VirtualVmxnet3)
			Expect(card.ExternalId).To(Equal(restoredExtID))
			Expect(card.MacAddress).To(Equal(matchMACA))
			Expect(card.AddressType).To(Equal(string(vimtypes.VirtualEthernetCardMacTypeManual)))
			Expect(card.Backing).To(BeIdenticalTo(in.CardBackings["eth0"]))
			Expect(card.SubnetId).To(BeEmpty())
			Expect(card.UnitNumber).To(HaveValue(Equal(int32(7))))
			// The connection settings are kept, as before.
			Expect(card.Connectable.Connected).To(BeTrue())
			Expect(card.Connectable.StartConnected).To(BeFalse())
			Expect(card.Connectable.AllowGuestControl).To(BeFalse())
		}

		It("edits the adapter live without the live change policy", func() {
			observed := restoredCard(4000, 7, matchMACA)
			before := xmlDevice(observed)
			info := restoreInfo([]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)}, observed)
			in := poweredOn("eth0")
			Expect(in.Policy.LiveChanges).To(BeFalse())
			p := network.BuildPlan(info, in)
			expectRestoreEdit(p, info, in)
			Expect(xmlDevice(observed)).To(Equal(before))

			proposed := network.ProposedActions(info, in)
			Expect(proposed).To(HaveLen(1))
			Expect(proposed[0].Kind).To(Equal(network.ActionEdit))
		})

		It("edits the adapter live while a power-off is requested", func() {
			info := restoreInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA))
			in := poweredOn("eth0")
			in.DesiredPowerState = vmopv1.VirtualMachinePowerStateOff
			expectRestoreEdit(network.BuildPlan(info, in), info, in)
		})

		It("replaces the adapter while powered off", func() {
			info := restoreInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA))
			p := network.BuildPlan(info, poweredOffInput("eth0"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Replace"}))
			Expect(p.RestoreChanges(info)).To(BeEmpty())
		})

		It("defers the Edit while the backing is not resolved, keeping the restore pending", func() {
			info := restoreInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA))
			in := poweredOn("eth0")
			in.CardBackings = nil
			p := network.BuildPlan(info, in)
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.Actions[0].Proposed).To(Equal(network.ActionEdit))
			Expect(p.Actions[0].Reason).To(Equal(network.PlanReasonBackingUnavailable))
			Expect(p.RestoreChanges(info)).To(BeEmpty())
			Expect(network.RestorePending(info)).To(BeTrue())
		})

		It("returns only the restore Edits", func() {
			info := restoreInfo(
				[]network.InterfaceState{
					vpcIface("eth0", matchMACA, restoredExtID),
					vpcIface("eth1", matchMACB, matchExtB),
				},
				restoredCard(4000, 7, matchMACA))
			in := poweredOn("eth0", "eth1")
			p := network.BuildPlan(info, in)

			// The new interface's Add waits for the live change policy.
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Edit", "eth1=Deferred"}))
			Expect(p.RestoreChanges(info)).To(HaveLen(1))
		})

		It("keeps a running VM's other changes deferred without the annotation", func() {
			info := matchInfo(
				[]network.InterfaceState{vpcIface("eth0", matchMACA, restoredExtID)},
				restoredCard(4000, 7, matchMACA))
			network.MatchInterfaces(ctx, info)
			p := network.BuildPlan(info, poweredOn("eth0"))
			Expect(actionKinds(p)).To(Equal([]string{"eth0=Deferred"}))
			Expect(p.RestoreChanges(info)).To(BeEmpty())
		})
	})
})
