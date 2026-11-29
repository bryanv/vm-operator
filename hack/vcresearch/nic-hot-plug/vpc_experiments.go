// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

const vpcDefaultSubnetSet = "vm-default"

// cardWhere returns a typed deep copy of the first card matching pred.
func cardWhere(cards []vimtypes.BaseVirtualDevice, pred func(*vimtypes.VirtualEthernetCard) bool) vimtypes.BaseVirtualDevice {
	for _, c := range cards {
		if pred(c.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()) {
			cp, err := vimtypes.DeepCopy(c)
			if err != nil {
				panic(err)
			}

			return cp
		}
	}

	return nil
}

func byExt(ext string) func(*vimtypes.VirtualEthernetCard) bool {
	return func(c *vimtypes.VirtualEthernetCard) bool { return c.ExternalId == ext }
}

func cardMAC(d vimtypes.BaseVirtualDevice) string {
	if d == nil {
		return ""
	}

	return strings.ToLower(d.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().MacAddress)
}

func removeSpec(devs ...vimtypes.BaseVirtualDevice) vimtypes.VirtualMachineConfigSpec {
	var spec vimtypes.VirtualMachineConfigSpec

	for _, d := range devs {
		spec.DeviceChange = append(spec.DeviceChange, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove,
			Device:    d,
		})
	}

	return spec
}

func (r *runner) sp(ctx context.Context, suffix, kind, network string) (vpcPort, error) {
	return r.createSubnetPort(ctx, fmt.Sprintf("nichp-%s-%s", strings.ToLower(r.exp), suffix), subnetPortOpts{kind: kind, network: network})
}

// vpcRunning clones a VM with one VMXNET3 card on a new port on the default
// subnet set, powers it on, configures the guest address, and checks
// traffic to the gateway and the peer.
func (r *runner) vpcRunning(ctx context.Context, suffix string) (*object.VirtualMachine, vpcPort, error) {
	p, err := r.sp(ctx, suffix+"-p0", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return nil, p, err
	}

	vm, err := r.vpcClone(ctx, suffix, vpcCard("vmxnet3", p, -100, nil, ""))
	if err != nil {
		return nil, p, err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return nil, p, err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return nil, p, err
	}

	r.configureVPC(ctx, vm, p.MAC, p)
	d, ok := r.waitPing(ctx, vm, "initial", p.MAC, p.Gateway, 90*time.Second)
	r.logf("RESULT initial gateway ping ok=%v after %s", ok, d.Round(time.Second))

	if r.cfg.vpcPeer != "" {
		r.ping(ctx, vm, "initial", p.MAC, r.cfg.vpcPeer)
	}

	o, _ := r.logObs(ctx, vm, "initial")
	r.logPorts(ctx, "initial", o)
	r.logNSX(ctx, "initial", p)

	return vm, p, nil
}

// ---------------------------------------------------------------------------
// VPCENV: the VPC portgroups and a SubnetPort's shape.

func (r *runner) runVPCENV(ctx context.Context) error {
	pgs, err := r.viewDVPGs(ctx)
	if err != nil {
		return err
	}

	for _, pg := range pgs {
		if pg.Config.BackingType != "nsx" {
			continue
		}

		r.logf("dvpg %s %s type=%s backing=%s ls=%s segment=%s subnetId=%s numPorts=%d",
			pg.Self.Value, pg.Name, pg.Config.Type, pg.Config.BackingType, pg.Config.LogicalSwitchUuid,
			pg.Config.SegmentId, pg.Config.SubnetId, pg.Config.NumPorts)
	}

	return nil
}

// ---------------------------------------------------------------------------
// VPC1 (R1/R14 on VPC): hot-add, hot-remove, and same-unit Remove+Add.

func (r *runner) runVPC1(ctx context.Context) error {
	vm, p0, err := r.vpcRunning(ctx, "on")
	if err != nil {
		return err
	}

	r.stepf("hot-add VMXNET3 on a new default-subnet port with the SubnetPort MAC")

	p1, err := r.sp(ctx, "p1", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return err
	}

	r.reconfigure(ctx, vm, addSpec(vpcCard("vmxnet3", p1, -101, nil, "")))
	r.logObs(ctx, vm, "after add p1")
	d, ok := r.waitGuestIf(ctx, vm, p1.MAC)
	r.logf("RESULT guest interface for p1 ok=%v after %s", ok, d.Round(time.Second))
	r.configureVPC(ctx, vm, p1.MAC, p1)
	d, ok = r.waitPing(ctx, vm, "p1", p1.MAC, p1.Gateway, 60*time.Second)
	r.logf("RESULT p1 gateway ping ok=%v after %s", ok, d.Round(time.Second))
	r.logNSX(ctx, "after add p1", p1)

	r.stepf("hot-add E1000e on a subnet-b port with a generated MAC, not the SubnetPort's")

	p2, err := r.sp(ctx, "p2", "Subnet", r.cfg.vpcSubnetB)
	if err != nil {
		return err
	}

	r.reconfigure(ctx, vm, addSpec(vpcCard("e1000e", p2, -102, nil, "generated")))
	_, cards := r.logObs(ctx, vm, "after add p2")
	m2 := cardMAC(cardWhere(cards, byExt(p2.AttachID)))
	r.logf("p2 card MAC %s, SubnetPort MAC %s", m2, p2.MAC)

	if m2 != "" {
		d, ok = r.waitGuestIf(ctx, vm, m2)
		r.logf("RESULT guest interface for p2 ok=%v after %s", ok, d.Round(time.Second))
		r.configureVPC(ctx, vm, m2, p2)
		d, ok = r.waitPing(ctx, vm, "p2", m2, p2.Gateway, 60*time.Second)
		r.logf("RESULT p2 (MAC differs from SubnetPort) gateway ping ok=%v after %s", ok, d.Round(time.Second))
	}

	r.logNSX(ctx, "after add p2", p2)

	r.stepf("hot-add a card on the default-subnet DVPG with no external ID")

	noExt := vpcCard("vmxnet3", p1, -103, nil, "generated")
	noExt.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().ExternalId = ""
	r.reconfigure(ctx, vm, addSpec(noExt))
	o, cards := r.logObs(ctx, vm, "after add no-ext")
	r.logPorts(ctx, "after add no-ext", o)

	if c := cardWhere(cards, byExt("")); c != nil {
		r.stepf("remove the card with no external ID")
		r.reconfigure(ctx, vm, removeSpec(c))
	}

	r.stepf("hot-add a second card with p1's attachment ID while p1's card is attached")

	dup := vpcCard("vmxnet3", p1, -104, nil, "generated")
	r.reconfigure(ctx, vm, addSpec(dup))
	o, cards = r.logObs(ctx, vm, "after add dup")
	r.logPorts(ctx, "after add dup", o)
	r.logNSX(ctx, "after add dup", p1)
	r.ping(ctx, vm, "p1 after dup", p1.MAC, p1.Gateway)

	for _, c := range cards {
		ec := c.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
		if ec.ExternalId == p1.AttachID && strings.ToLower(ec.MacAddress) != p1.MAC {
			r.stepf("remove the duplicate-attachment card")
			r.reconfigure(ctx, vm, removeSpec(c))
			r.logNSX(ctx, "after remove dup", p1)
			d, ok = r.waitPing(ctx, vm, "p1 after dup removed", p1.MAC, p1.Gateway, 30*time.Second)
			r.logf("RESULT p1 ping after removing the duplicate ok=%v after %s", ok, d.Round(time.Second))
		}
	}

	r.stepf("same-unit Remove+Add VMXNET3->E1000e on p1, same attachment and MAC")

	_, cards = r.logObs(ctx, vm, "before swap")
	old := cardWhere(cards, func(c *vimtypes.VirtualEthernetCard) bool {
		return c.ExternalId == p1.AttachID && strings.EqualFold(c.MacAddress, p1.MAC)
	})

	if old == nil {
		return fmt.Errorf("no card for p1")
	}

	unit := old.GetVirtualDevice().UnitNumber
	r.reconfigure(ctx, vm, removeAddSpec(old, vpcCard("e1000e", p1, -105, unit, "")))
	o, _ = r.logObs(ctx, vm, "after swap")
	r.logPorts(ctx, "after swap", o)
	r.logNSX(ctx, "after swap", p1)
	d, ok = r.waitGuestIf(ctx, vm, p1.MAC)
	r.logf("RESULT guest interface after swap ok=%v after %s", ok, d.Round(time.Second))
	r.logGuest(ctx, vm, "guest", guestNetState)
	r.configureVPC(ctx, vm, p1.MAC, p1)
	d, ok = r.waitPing(ctx, vm, "p1 after swap", p1.MAC, p1.Gateway, 90*time.Second)
	r.logf("RESULT p1 ping after same-attachment type swap ok=%v after %s", ok, d.Round(time.Second))
	r.logNSX(ctx, "after swap ping", p1)

	r.stepf("same-unit Remove+Add onto a new default-subnet port p3")

	p3, err := r.sp(ctx, "p3", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return err
	}

	_, cards = r.logObs(ctx, vm, "before replace")
	old = cardWhere(cards, byExt(p1.AttachID))

	if old == nil {
		return fmt.Errorf("no card for p1")
	}

	unit = old.GetVirtualDevice().UnitNumber
	r.reconfigure(ctx, vm, removeAddSpec(old, vpcCard("vmxnet3", p3, -106, unit, "")))
	o, _ = r.logObs(ctx, vm, "after replace")
	r.logPorts(ctx, "after replace", o)
	r.logNSX(ctx, "after replace", p1, p3)
	d, ok = r.waitGuestIf(ctx, vm, p3.MAC)
	r.logf("RESULT guest interface for p3 ok=%v after %s", ok, d.Round(time.Second))
	r.configureVPC(ctx, vm, p3.MAC, p3)
	d, ok = r.waitPing(ctx, vm, "p3", p3.MAC, p3.Gateway, 90*time.Second)
	r.logf("RESULT p3 ping after replacement ok=%v after %s", ok, d.Round(time.Second))

	r.stepf("hot-remove the p2 and p3 cards")

	_, cards = r.logObs(ctx, vm, "before remove")

	for _, p := range []vpcPort{p2, p3} {
		if c := cardWhere(cards, byExt(p.AttachID)); c != nil {
			r.reconfigure(ctx, vm, removeSpec(c))
		}
	}

	r.logObs(ctx, vm, "after remove")
	r.logNSX(ctx, "after remove", p1, p2, p3)

	for _, p := range []vpcPort{p1, p2, p3} {
		r.logSubnetPort(ctx, "after remove", p.Name)
	}

	d, ok = r.waitPing(ctx, vm, "p0 after removes", p0.MAC, p0.Gateway, 30*time.Second)
	r.logf("RESULT p0 ping after removes ok=%v after %s", ok, d.Round(time.Second))

	return nil
}

// ---------------------------------------------------------------------------
// VPC2 (R2/R3 on VPC): attachment Edits running and powered off.

func (r *runner) runVPC2(ctx context.Context) error {
	for _, powered := range []bool{true, false} {
		if err := r.vpc2(ctx, powered); err != nil {
			r.logf("vpc2 powered=%v: %v", powered, err)
		}
	}

	return nil
}

// vpcCheck configures the guest for the port on the interface with the MAC
// and pings its gateway, powering the VM on first when it is off.
func (r *runner) vpcCheck(ctx context.Context, vm *object.VirtualMachine, label, guestMAC string, p vpcPort) {
	o, _, _ := r.observe(ctx, vm)
	if o.Power != string(vimtypes.VirtualMachinePowerStatePoweredOn) {
		if err := r.powerOn(ctx, vm); err != nil {
			r.logf("power on: %v", err)
			return
		}

		if err := r.waitTools(ctx, vm); err != nil {
			r.logf("tools: %v", err)
			return
		}

		r.logObs(ctx, vm, label+" powered on")
	}

	r.logGuest(ctx, vm, "guest", guestNetState)
	r.configureVPC(ctx, vm, guestMAC, p)
	d, ok := r.waitPing(ctx, vm, label, guestMAC, p.Gateway, 60*time.Second)
	r.logf("RESULT %s: gateway ping via guest MAC %s ok=%v after %s", label, guestMAC, ok, d.Round(time.Second))
	r.logNSX(ctx, label, p)
}

func (r *runner) vpc2(ctx context.Context, powered bool) error {
	suffix := "off"
	if powered {
		suffix = "on"
	}

	vm, pA, err := r.vpcRunning(ctx, suffix)
	if err != nil {
		return err
	}

	_, cards := r.logObs(ctx, vm, "start")
	key := cards[0].GetVirtualDevice().Key

	if !powered {
		if err := r.shutdown(ctx, vm); err != nil {
			return err
		}
	}

	r.stepf("Edit: move to a subnet-b port, keeping the card's MAC (powered=%v)", powered)

	pB, err := r.sp(ctx, suffix+"-pb", "Subnet", r.cfg.vpcSubnetB)
	if err != nil {
		return err
	}

	pre, _, _ := r.observe(ctx, vm)
	post := r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { setVPCBacking(c, pB) })
	r.compare("move keep MAC", pre, post, key)
	r.logNSX(ctx, "after move keep MAC", pA, pB)
	r.vpcCheck(ctx, vm, "move keep MAC", hwMACByKey(post, key), pB)

	if !powered {
		if err := r.shutdown(ctx, vm); err != nil {
			return err
		}
	}

	r.stepf("Edit: move to a subnet-c port with that SubnetPort's MAC (powered=%v)", powered)

	pC, err := r.sp(ctx, suffix+"-pc", "Subnet", r.cfg.vpcSubnetC)
	if err != nil {
		return err
	}

	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) {
		setVPCBacking(c, pC)
		c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
		c.MacAddress = pC.MAC
	})
	r.compare("move new MAC", pre, post, key)
	r.logNSX(ctx, "after move new MAC", pB, pC)

	guestMAC := pC.MAC
	if powered && r.ifByMAC(ctx, vm, pC.MAC) == "" {
		// GV: a live MAC Edit does not reach the guest.
		guestMAC = pA.MAC
	}

	r.vpcCheck(ctx, vm, "move new MAC", guestMAC, pC)

	if !powered {
		return nil
	}

	r.stepf("R3: disconnect in place")

	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) {
		c.Connectable.Connected = false
		c.Connectable.StartConnected = false
		c.Connectable.AllowGuestControl = false
	})
	r.compare("disconnect", pre, post, key)
	r.logNSX(ctx, "after disconnect", pC)

	r.stepf("R3: apply a default-subnet port and reconnect in one Edit, keeping the MAC")

	pD, err := r.sp(ctx, suffix+"-pd", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return err
	}

	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) {
		setVPCBacking(c, pD)
		c.Connectable.Connected = true
		c.Connectable.StartConnected = true
		c.Connectable.AllowGuestControl = true
	})
	r.compare("apply and reconnect", pre, post, key)
	r.logNSX(ctx, "after apply and reconnect", pC, pD)
	r.vpcCheck(ctx, vm, "apply and reconnect", guestMAC, pD)

	r.stepf("external-ID-only Edit to another default-subnet port, keeping backing and port key")

	pE, err := r.sp(ctx, suffix+"-pe", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return err
	}

	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = pE.AttachID })
	r.compare("external-ID only", pre, post, key)
	r.logNSX(ctx, "after external-ID only", pD, pE)
	r.vpcCheck(ctx, vm, "external-ID only", guestMAC, pE)

	return nil
}

// ---------------------------------------------------------------------------
// VPC4 (R4 on VPC): placeholder backing and NSX port release.

func (r *runner) runVPC4(ctx context.Context) error {
	vm, p, err := r.vpcRunning(ctx, "on")
	if err != nil {
		return err
	}

	_, cards := r.logObs(ctx, vm, "start")
	key := cards[0].GetVirtualDevice().Key

	r.stepf("placeholder: empty legacy network backing, disconnected")

	pre, _, _ := r.observe(ctx, vm)
	post := r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) {
		c.Backing = &vimtypes.VirtualEthernetCardNetworkBackingInfo{}
		c.SubnetId = ""
		c.Connectable.Connected = false
		c.Connectable.StartConnected = false
		c.Connectable.AllowGuestControl = false
	})
	r.compare("placeholder", pre, post, key)
	r.logNSX(ctx, "after placeholder", p)
	r.logSubnetPort(ctx, "after placeholder", p.Name)

	r.stepf("revert to the port's DVPG and reconnect")

	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) {
		setVPCBacking(c, p)
		c.Connectable.Connected = true
		c.Connectable.StartConnected = true
		c.Connectable.AllowGuestControl = true
	})
	r.compare("revert", pre, post, key)
	r.logNSX(ctx, "after revert", p)
	r.vpcCheck(ctx, vm, "revert", p.MAC, p)

	return nil
}

// ---------------------------------------------------------------------------
// VPC10 (R10 on VPC): subnetId and external-ID clear.

func (r *runner) runVPC10(ctx context.Context) error {
	vm, p, err := r.vpcRunning(ctx, "on")
	if err != nil {
		return err
	}

	_, cards := r.logObs(ctx, vm, "start")
	key := cards[0].GetVirtualDevice().Key

	r.stepf("no-op Edit of the observed card (restates subnetId and port)")
	pre, _, _ := r.observe(ctx, vm)
	post := r.editCard(ctx, vm, key, false, func(*vimtypes.VirtualEthernetCard) {})
	r.compare("no-op", pre, post, key)
	r.logNSX(ctx, "after no-op", p)

	r.stepf("Edit with subnetId omitted")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = "" })
	r.compare("subnetId omitted", pre, post, key)

	pB, err := r.sp(ctx, "pb", "Subnet", r.cfg.vpcSubnetB)
	if err != nil {
		return err
	}

	r.stepf("Edit with another subnet's subnetId on the same DVPG")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = pB.SubnetID })
	r.compare("subnetId mismatch", pre, post, key)

	r.stepf("Edit with the matching subnetId in DVPG form")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = p.SubnetID })
	r.compare("subnetId match", pre, post, key)

	r.stepf("move to subnet-b with subnetId omitted; check read-back")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { setVPCBacking(c, pB) })
	r.compare("move subnetId omitted", pre, post, key)
	r.logNSX(ctx, "after move", p, pB)

	r.stepf("move back to the default subnet keeping the read-back (stale) subnetId")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) {
		stale := c.SubnetId
		setVPCBacking(c, p)
		c.SubnetId = stale
	})
	r.compare("move stale subnetId", pre, post, key)

	r.stepf("move back to the default subnet with subnetId omitted")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { setVPCBacking(c, p) })
	r.compare("move back subnetId omitted", pre, post, key)

	r.stepf("explicit empty externalId")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, true, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = emptySentinel })
	r.compare("externalId clear", pre, post, key)
	r.logNSX(ctx, "after externalId clear", p, pB)
	r.ping(ctx, vm, "after externalId clear", hwMACByKey(post, key), p.Gateway)

	r.stepf("restore the attachment ID")
	pre, _, _ = r.observe(ctx, vm)
	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = p.AttachID })
	r.compare("externalId restore", pre, post, key)
	r.vpcCheck(ctx, vm, "externalId restore", hwMACByKey(post, key), p)

	return nil
}

// ---------------------------------------------------------------------------
// VPC11 (R11 on VPC): allocation overlap, release, and reuse.

func (r *runner) runVPC11(ctx context.Context) error {
	r.stepf("two SubnetPorts on the default subnet set at once")

	pA, err := r.sp(ctx, "a", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return err
	}

	pB, err := r.sp(ctx, "b", "SubnetSet", vpcDefaultSubnetSet)
	if err != nil {
		return err
	}

	r.logf("RESULT overlap: a=%s b=%s", pA, pB)

	r.stepf("a third SubnetPort binding a's MAC")

	if pM, err := r.createSubnetPort(ctx, "nichp-vpc11-mac", subnetPortOpts{kind: "SubnetSet", network: vpcDefaultSubnetSet, mac: pA.MAC}); err != nil {
		r.logf("RESULT duplicate MAC binding: %v", err)
	} else {
		r.logf("RESULT duplicate MAC binding accepted: %s", pM)
	}

	r.logSubnetPort(ctx, "dup mac", "nichp-vpc11-mac")

	r.stepf("a SubnetPort binding a's IP")

	if pI, err := r.createSubnetPort(ctx, "nichp-vpc11-ip", subnetPortOpts{kind: "SubnetSet", network: vpcDefaultSubnetSet, ip: pA.IP()}); err != nil {
		r.logf("RESULT duplicate IP binding: %v", err)
	} else {
		r.logf("RESULT duplicate IP binding accepted: %s", pI)
	}

	r.logSubnetPort(ctx, "dup ip", "nichp-vpc11-ip")

	r.stepf("SubnetPort on the same subnet with a's MAC on a card attached to a")

	vm, err := r.vpcClone(ctx, "on", vpcCard("vmxnet3", pA, -100, nil, ""))
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.configureVPC(ctx, vm, pA.MAC, pA)
	d, ok := r.waitPing(ctx, vm, "a", pA.MAC, pA.Gateway, 90*time.Second)
	r.logf("RESULT a ping ok=%v after %s", ok, d.Round(time.Second))
	r.logNSX(ctx, "attached a", pA, pB)

	r.stepf("delete a's SubnetPort while the card is attached to it")

	r.deleteSubnetPort(ctx, pA.Name, 3*time.Minute)
	o, _ := r.logObs(ctx, vm, "after delete a")
	r.logPorts(ctx, "after delete a", o)
	r.logNSX(ctx, "after delete a", pA)
	r.ping(ctx, vm, "after delete a", pA.MAC, pA.Gateway)
	time.Sleep(20 * time.Second)
	r.ping(ctx, vm, "after delete a +20s", pA.MAC, pA.Gateway)

	r.stepf("a new SubnetPort right after: is a's IP reused?")

	pN, err := r.sp(ctx, "n", "SubnetSet", vpcDefaultSubnetSet)
	if err == nil {
		r.logf("RESULT new port after delete: %s (a had %s)", pN, pA.CIDR)
	}

	r.stepf("recreate a's name")

	pA2, err := r.sp(ctx, "a", "SubnetSet", vpcDefaultSubnetSet)
	if err == nil {
		r.logf("RESULT recreated a: %s (was %s)", pA2, pA)
		r.logNSX(ctx, "recreated a", pA2)
	}

	r.stepf("move the card to b with an Edit, then delete the old (deleted) attachment's leftovers")

	_, cards := r.logObs(ctx, vm, "before move")
	key := cards[0].GetVirtualDevice().Key
	post := r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { setVPCBacking(c, pB) })
	r.vpcCheck(ctx, vm, "moved to b keep MAC", hwMACByKey(post, key), pB)

	r.stepf("delete b's SubnetPort after detaching the card from it (move to a2 first)")

	post = r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { setVPCBacking(c, pA2) })
	r.logNSX(ctx, "after move to a2", pB, pA2)
	r.deleteSubnetPort(ctx, pB.Name, 2*time.Minute)
	r.vpcCheck(ctx, vm, "a2 after b deleted", hwMACByKey(post, key), pA2)

	r.stepf("spec mutability: change a SubnetPort's subnetSet to a subnet")

	out, err := r.kubectl(ctx, fmt.Sprintf(`kubectl -n %s patch subnetport %s --type merge -p '{"spec":{"subnetSet":null,"subnet":"%s"}}'`, r.cfg.ns, pN.Name, r.cfg.vpcSubnetB), "")
	r.logf("RESULT patch subnetSet->subnet: err=%v %s", err, out)
	time.Sleep(15 * time.Second)
	r.logSubnetPort(ctx, "after patch", pN.Name)

	r.stepf("name collision: a SubnetSet with an existing Subnet's name")

	out, err = r.kubectl(ctx, "kubectl apply -f -", fmt.Sprintf(`apiVersion: crd.nsx.vmware.com/v1alpha1
kind: SubnetSet
metadata:
  name: %s
  namespace: %s
spec:
  accessMode: Private
  ipv4SubnetSize: 16
`, r.cfg.vpcSubnetB, r.cfg.ns))
	r.logf("RESULT SubnetSet named like Subnet %s: err=%v %s", r.cfg.vpcSubnetB, err, out)
	time.Sleep(15 * time.Second)
	out, _ = r.kubectl(ctx, fmt.Sprintf("kubectl -n %s get subnet,subnetset", r.cfg.ns), "")
	r.logf("subnets and subnetsets:\n%s", out)
	out, _ = r.kubectl(ctx, fmt.Sprintf("kubectl -n %s delete subnetset %s --ignore-not-found", r.cfg.ns, r.cfg.vpcSubnetB), "")
	r.logf("cleanup subnetset: %s", out)

	return nil
}

// ---------------------------------------------------------------------------
// VPC11R (R11 on VPC): old and new SubnetPorts that share VM Operator's
// attachment reference, as an interface's old and new allocations do.

func (r *runner) runVPC11R(ctx context.Context) error {
	const ref = "virtualmachine/nichp-base/eth0" // The ref of an existing, paused VM's interface; nsx-operator resolves the VM.

	r.stepf("two SubnetPorts with the same attachment_ref on different subnets")

	pA, err := r.createSubnetPort(ctx, "nichp-vpc11r-a", subnetPortOpts{kind: "SubnetSet", network: vpcDefaultSubnetSet, attachmentRef: ref})
	if err != nil {
		return err
	}

	pB, err := r.createSubnetPort(ctx, "nichp-vpc11r-b", subnetPortOpts{kind: "Subnet", network: r.cfg.vpcSubnetB, attachmentRef: ref})
	if err != nil {
		r.logf("RESULT second port with the same attachment_ref: %v", err)
		r.logSubnetPort(ctx, "b", "nichp-vpc11r-b")

		return nil
	}

	r.logf("RESULT both ready: a=%s b=%s", pA, pB)
	r.logSubnetPort(ctx, "a", pA.Name)
	r.logSubnetPort(ctx, "b", pB.Name)
	r.logNSX(ctx, "both", pA, pB)

	r.stepf("attach a running card to a")

	vm, err := r.vpcClone(ctx, "on", vpcCard("vmxnet3", pA, -100, nil, ""))
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.configureVPC(ctx, vm, pA.MAC, pA)
	d, ok := r.waitPing(ctx, vm, "a", pA.MAC, pA.Gateway, 90*time.Second)
	r.logf("RESULT a ping ok=%v after %s", ok, d.Round(time.Second))

	r.stepf("live move to b with both ports present, keeping the MAC")

	_, cards := r.logObs(ctx, vm, "before move")
	key := cards[0].GetVirtualDevice().Key
	post := r.editCard(ctx, vm, key, false, func(c *vimtypes.VirtualEthernetCard) { setVPCBacking(c, pB) })
	r.logNSX(ctx, "after move", pA, pB)
	r.vpcCheck(ctx, vm, "moved to b", hwMACByKey(post, key), pB)

	r.stepf("delete a after the move")

	r.deleteSubnetPort(ctx, pA.Name, 2*time.Minute)
	r.logNSX(ctx, "after delete a", pA, pB)
	r.logSubnetPort(ctx, "after delete a", pB.Name)
	d, ok = r.waitPing(ctx, vm, "b after a deleted", hwMACByKey(post, key), pB.Gateway, 30*time.Second)
	r.logf("RESULT b ping after deleting a ok=%v after %s", ok, d.Round(time.Second))

	return nil
}
