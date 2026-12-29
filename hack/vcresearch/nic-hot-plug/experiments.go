// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"

	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
)

// Manual MACs are taken from the VMware static range 00:50:56:00:00:00 -
// 00:50:56:3F:FF:FF.
const (
	macP1 = "00:50:56:3f:10:01"
	macP2 = "00:50:56:3f:10:02"
	macP3 = "00:50:56:3f:10:03"
)

type mutateFn func(card *vimtypes.VirtualEthernetCard)

// editCard observes the VM, deep-copies the card with the key, mutates the
// copy, and submits it as an Edit. It logs the hardware and DV port state
// afterwards.
func (r *runner) editCard(ctx context.Context, vm *object.VirtualMachine, key int32, raw bool, mutate mutateFn) obs {
	_, cards, err := r.observe(ctx, vm)
	if err != nil {
		r.logf("observe: %v", err)
		return obs{}
	}

	dev := cardByKey(cards, key)
	if dev == nil {
		r.logf("no card with key %d", key)
		return obs{}
	}

	mutate(dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard())

	if raw {
		r.rawReconfigure(ctx, vm, editSpec(dev))
	} else {
		r.reconfigure(ctx, vm, editSpec(dev))
	}

	after, _ := r.logObs(ctx, vm, "after")
	r.logPorts(ctx, "after", after)

	return after
}

func nicByKey(o obs, key int32) nicObs {
	for _, n := range o.NICs {
		if n.Key == key {
			return n
		}
	}

	return nicObs{}
}

func (r *runner) setBacking(ctx context.Context, card *vimtypes.VirtualEthernetCard, network string) {
	b, err := r.backing(ctx, network)
	if err != nil {
		r.logf("backing %s: %v", network, err)
		return
	}

	card.Backing = b
}

// compare logs which fields changed for the card between two observations.
func (r *runner) compare(label string, before, after obs, key int32) {
	b, a := nicByKey(before, key), nicByKey(after, key)

	var diffs []string

	check := func(name, x, y string) {
		if x != y {
			diffs = append(diffs, fmt.Sprintf("%s %s->%s", name, x, y))
		}
	}

	check("type", b.Type, a.Type)
	check("key", fmt.Sprint(b.Key), fmt.Sprint(a.Key))
	check("unit", b.Unit, a.Unit)
	check("addr", b.AddrType, a.AddrType)
	check("mac", b.MAC, a.MAC)
	check("ext", b.ExtID, a.ExtID)
	check("subnet", b.SubnetID, a.SubnetID)
	check("backing", b.Backing, a.Backing)
	check("port", b.PortKey, a.PortKey)
	check("conn", b.Connected+b.StartConn+b.GuestCtl, a.Connected+a.StartConn+a.GuestCtl)
	check("changeVersion", before.ChangeVersion, after.ChangeVersion)

	if len(diffs) == 0 {
		diffs = []string{"no change"}
	}

	r.logf("RESULT %s: %s", label, strings.Join(diffs, ", "))
}

// ---------------------------------------------------------------------------
// R10: wire behavior of empty and address fields.

func (r *runner) runR10(ctx context.Context) error {
	for _, powered := range []bool{true, false} {
		if err := r.r10(ctx, powered); err != nil {
			r.logf("R10 powered=%v: %v", powered, err)
		}
	}

	return nil
}

func (r *runner) r10(ctx context.Context, powered bool) error {
	suffix := "off"
	if powered {
		suffix = "on"
	}

	vm, err := r.clone(ctx, suffix, []nicSpec{
		{kind: "vmxnet3", network: r.cfg.netA, extID: "nichp-ext-1"},
		{kind: "e1000e", network: r.cfg.netA, extID: "nichp-ext-e1"},
	})
	if err != nil {
		return err
	}

	if powered {
		if err := r.powerOn(ctx, vm); err != nil {
			return err
		}
	}

	before, cards := r.logObs(ctx, vm, "initial")
	r.logPorts(ctx, "initial", before)

	if len(cards) < 2 {
		return fmt.Errorf("expected two cards")
	}

	k := cards[0].GetVirtualDevice().Key
	ke := cards[1].GetVirtualDevice().Key

	type edit struct {
		name string
		key  int32
		raw  bool
		fn   mutateFn
	}

	edits := []edit{
		{"no-op edit of observed vmxnet3", k, false, func(*vimtypes.VirtualEthernetCard) {}},
		{"no-op edit of observed e1000e", ke, false, func(*vimtypes.VirtualEthernetCard) {}},
		{"typed empty externalId (omitted on wire)", k, false, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = "" }},
		{"explicit empty externalId", k, true, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = emptySentinel }},
		{"set externalId keeping observed backing+port", k, false, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = "nichp-ext-2" }},
		{"change externalId with fresh same-portgroup backing (no port key)", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.ExternalId = "nichp-ext-3"
			r.setBacking(ctx, c, r.cfg.netA)
		}},
		{"fresh same-portgroup backing only", k, false, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) }},
		{"set subnetId", k, false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = "nichp-subnet-1" }},
		{"typed empty subnetId (omitted on wire)", k, false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = "" }},
		{"explicit empty subnetId", k, true, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = emptySentinel }},
		{"explicit empty externalId on e1000e", ke, true, func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = emptySentinel }},
		{"addressType generated, MAC kept", k, false, func(c *vimtypes.VirtualEthernetCard) { c.AddressType = "generated" }},
		{"addressType generated, MAC omitted", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "generated"
			c.MacAddress = ""
		}},
		{"addressType assigned, MAC omitted", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "assigned"
			c.MacAddress = ""
		}},
		{"addressType omitted, MAC omitted", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = ""
			c.MacAddress = ""
		}},
		{"manual MAC", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "manual"
			c.MacAddress = macP1
		}},
		{"manual MAC outside static range", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "manual"
			c.MacAddress = "02:00:00:00:10:01"
		}},
		{"manual -> generated, MAC kept", k, false, func(c *vimtypes.VirtualEthernetCard) { c.AddressType = "generated" }},
		{"manual MAC again", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "manual"
			c.MacAddress = macP1
		}},
		{"manual -> generated, MAC omitted", k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "generated"
			c.MacAddress = ""
		}},
		{"no-op edit after address changes", k, false, func(*vimtypes.VirtualEthernetCard) {}},
	}

	for _, e := range edits {
		r.stepf("%s (powered=%v)", e.name, powered)
		pre, _, _ := r.observe(ctx, vm)
		post := r.editCard(ctx, vm, e.key, e.raw, e.fn)
		r.compare(e.name, pre, post, e.key)
	}

	return nil
}

// ---------------------------------------------------------------------------
// R2: backing, external ID, and MAC edited together.

func (r *runner) runR2(ctx context.Context) error {
	for _, powered := range []bool{true, false} {
		if err := r.r2(ctx, powered); err != nil {
			r.logf("R2 powered=%v: %v", powered, err)
		}
	}

	return nil
}

func (r *runner) r2(ctx context.Context, powered bool) error {
	suffix := "off"
	if powered {
		suffix = "on"
	}

	vm, err := r.clone(ctx, suffix, []nicSpec{
		{network: r.cfg.netA, extID: "nichp-a"},
		{network: r.cfg.netA, extID: "nichp-keep"},
	})
	if err != nil {
		return err
	}

	if powered {
		if err := r.powerOn(ctx, vm); err != nil {
			return err
		}

		if err := r.waitTools(ctx, vm); err != nil {
			return err
		}

		r.logGuest(ctx, vm, "guest", guestNetState)
	}

	before, cards := r.logObs(ctx, vm, "initial")
	r.logPorts(ctx, "initial", before)
	k := cards[0].GetVirtualDevice().Key

	type transition struct {
		name    string
		network string
		ext     string
		addr    string
		mac     string
	}

	transitions := []transition{
		{"generated->generated (A->B same switch, MAC omitted)", r.cfg.netB, "nichp-b", "generated", ""},
		{"generated->generated (B->C other switch, MAC kept)", r.cfg.netC, "nichp-c", "generated", "keep"},
		{"generated->pinned (C->A)", r.cfg.netA, "nichp-a2", "manual", macP2},
		{"pinned->pinned (A->B)", r.cfg.netB, "nichp-b2", "manual", macP3},
		{"pinned->generated (B->C, MAC omitted)", r.cfg.netC, "nichp-c2", "generated", ""},
		{"pinned again (C->A) to test pinned->generated with MAC kept", r.cfg.netA, "nichp-a3", "manual", macP2},
		{"pinned->generated (A->B, MAC kept)", r.cfg.netB, "nichp-b3", "generated", "keep"},
	}

	for _, t := range transitions {
		r.stepf("%s (powered=%v)", t.name, powered)
		pre, _, _ := r.observe(ctx, vm)
		oldPort := nicByKey(pre, k)

		post := r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
			r.setBacking(ctx, c, t.network)
			c.ExternalId = t.ext
			c.AddressType = t.addr

			if t.mac != "keep" {
				c.MacAddress = t.mac
			}
		})
		r.compare(t.name, pre, post, k)

		if strings.HasPrefix(oldPort.Backing, "dvpg:") {
			r.logf("old port %s now -> %s", oldPort.PortKey, r.portConnectee(ctx, strings.TrimPrefix(oldPort.Backing, "dvpg:"), oldPort.PortKey))
		}

		r.stepf("idempotence: re-submit observed card after %s", t.name)
		pre2, _, _ := r.observe(ctx, vm)
		post2 := r.editCard(ctx, vm, k, false, func(*vimtypes.VirtualEthernetCard) {})
		r.compare("re-submit observed", pre2, post2, k)

		if powered {
			r.logGuest(ctx, vm, "guest", guestNetState)
		}
	}

	r.stepf("duplicate manual MAC with the second NIC")
	cur, _, _ := r.observe(ctx, vm)
	second := nicByKey(cur, cards[1].GetVirtualDevice().Key)
	post := r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
		c.AddressType = "manual"
		c.MacAddress = second.MAC
	})
	r.compare("duplicate MAC", cur, post, k)

	return nil
}

// ---------------------------------------------------------------------------
// R3: disconnect a pending replacement and reconnect on apply.

func (r *runner) runR3(ctx context.Context) error {
	vm, err := r.clone(ctx, "on", []nicSpec{
		{network: r.cfg.netA},
		{network: r.cfg.netA},
	})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	o, cards := r.logObs(ctx, vm, "initial")
	k := cards[1].GetVirtualDevice().Key
	mac := nicByKey(o, k).MAC

	if err := r.setStaticIP(ctx, vm, mac, "192.0.2.31/24"); err != nil {
		r.logf("set static IP: %v", err)
	}

	r.watchGuest(ctx, vm, "ip", 90*time.Second, guestHasIP(mac, "192.0.2.31"))
	r.logGuest(ctx, vm, "guest", guestNetState+"; vmware-toolbox-cmd device list; echo list-rc=$?")

	r.stepf("disconnect pending replacement, keep backing, deny guest control")
	before, _ := r.logObs(ctx, vm, "pre")
	after := r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
		c.Connectable.Connected = false
		c.Connectable.StartConnected = false
		c.Connectable.AllowGuestControl = false
	})
	r.compare("disconnect", before, after, k)
	r.watchGuest(ctx, vm, "after-disconnect", 30*time.Second, nil)
	r.logGuest(ctx, vm, "guest", guestNetState)

	r.stepf("guest attempts to reconnect with guest control denied")
	r.logGuest(ctx, vm, "guest", "vmware-toolbox-cmd device list; vmware-toolbox-cmd device enable ethernet1; echo rc=$?; vmware-toolbox-cmd device enable 'Network adapter 2'; echo rc=$?")
	r.logObs(ctx, vm, "after-guest-enable")

	r.stepf("new session (simulated operator restart) observes the disconnected card")
	if err := r.reconnectSession(ctx); err != nil {
		r.logf("reconnect: %v", err)
	}

	vm = object.NewVirtualMachine(r.c.Client, vm.Reference())

	r.logObs(ctx, vm, "new-session")

	r.stepf("failed apply: new backing to nonexistent portgroup with reconnect")
	before, _ = r.logObs(ctx, vm, "pre")
	after = r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
		b, _ := r.backing(ctx, r.cfg.netB)
		port := b.(*vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo)
		port.Port.PortgroupKey = "dvportgroup-999999"
		c.Backing = port
		c.Connectable.Connected = true
		c.Connectable.StartConnected = true
		c.Connectable.AllowGuestControl = true
	})
	r.compare("failed apply", before, after, k)

	r.stepf("apply ready attachment and reconnect in the same reconfigure")
	before, _ = r.logObs(ctx, vm, "pre")
	after = r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
		r.setBacking(ctx, c, r.cfg.netB)
		c.ExternalId = "nichp-replaced"
		c.Connectable.Connected = true
		c.Connectable.StartConnected = true
		c.Connectable.AllowGuestControl = true
	})
	r.compare("apply+reconnect", before, after, k)
	r.watchGuest(ctx, vm, "after-apply", 60*time.Second, nil)
	r.logGuest(ctx, vm, "guest", guestNetState)

	r.stepf("guest disconnects the completed adapter")
	r.logGuest(ctx, vm, "guest", "vmware-toolbox-cmd device disable ethernet1; echo rc=$?")
	time.Sleep(3 * time.Second)
	gd, _ := r.logObs(ctx, vm, "after-guest-disable")
	r.compare("guest disable", after, gd, k)
	r.logGuest(ctx, vm, "guest", guestNetState)

	r.stepf("replace an adapter the guest disconnected (guest control allowed)")
	before = gd
	after = r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
		r.setBacking(ctx, c, r.cfg.netA)
		c.ExternalId = "nichp-replaced-2"
		c.Connectable.Connected = true
		c.Connectable.StartConnected = true
		c.Connectable.AllowGuestControl = true
	})
	r.compare("replace guest-disconnected", before, after, k)

	r.stepf("disconnect with startConnected kept true, then power cycle")
	r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
		c.Connectable.Connected = false
		c.Connectable.StartConnected = true
		c.Connectable.AllowGuestControl = false
	})

	if err := r.shutdown(ctx, vm); err != nil {
		r.logf("shutdown: %v", err)
	}

	r.logObs(ctx, vm, "off")

	if err := r.powerOn(ctx, vm); err != nil {
		r.logf("power on: %v", err)
	}

	r.logObs(ctx, vm, "on-again")

	r.stepf("task cancelability of a NIC reconfigure")
	_, cards = r.logObs(ctx, vm, "pre")
	dev := cardByKey(cards, k)
	dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().ExternalId = "nichp-cancel"

	t, err := vm.Reconfigure(ctx, editSpec(dev))
	if err == nil {
		var tm mo.Task
		_ = t.Properties(ctx, t.Reference(), []string{"info"}, &tm)
		r.logf("task cancelable=%v state=%s", tm.Info.Cancelable, tm.Info.State)

		if err := t.Cancel(ctx); err != nil {
			r.logf("cancel: %s", faultString(err))
		}

		_, err = t.WaitForResult(ctx)
		r.logf("task result after cancel: %v", err)
	}

	r.logObs(ctx, vm, "after-cancel")

	return nil
}

func (r *runner) reconnectSession(ctx context.Context) error {
	if err := r.c.Logout(ctx); err != nil {
		return err
	}

	if err := r.connect(ctx); err != nil {
		return err
	}

	// Objects hold the client they were created with.
	for i, vm := range r.created {
		r.created[i] = object.NewVirtualMachine(r.c.Client, vm.Reference())
	}

	return nil
}

// ---------------------------------------------------------------------------
// R4: disconnected placeholder backing.

func (r *runner) runR4(ctx context.Context) error {
	for _, powered := range []bool{true, false} {
		suffix := "off"
		if powered {
			suffix = "on"
		}

		vm, err := r.clone(ctx, suffix, []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA, extID: "nichp-ph"}})
		if err != nil {
			return err
		}

		if powered {
			if err := r.powerOn(ctx, vm); err != nil {
				return err
			}
		}

		initial, cards := r.logObs(ctx, vm, "initial")
		r.logPorts(ctx, "initial", initial)
		k := cards[1].GetVirtualDevice().Key
		orig := nicByKey(initial, k)

		for _, name := range []string{"", "nichp-placeholder-does-not-exist"} {
			r.stepf("placeholder network backing deviceName=%q, disconnected (powered=%v)", name, powered)
			pre, _, _ := r.observe(ctx, vm)
			post := r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
				c.Backing = &vimtypes.VirtualEthernetCardNetworkBackingInfo{
					VirtualDeviceDeviceBackingInfo: vimtypes.VirtualDeviceDeviceBackingInfo{DeviceName: name},
				}
				c.Connectable.Connected = false
				c.Connectable.StartConnected = false
				c.Connectable.AllowGuestControl = false
			})
			r.compare("placeholder", pre, post, k)
			r.logf("original port %s now -> %s", orig.PortKey, r.portConnectee(ctx, strings.TrimPrefix(orig.Backing, "dvpg:"), orig.PortKey))
		}

		r.stepf("revert placeholder to the original portgroup (powered=%v)", powered)
		pre, _, _ := r.observe(ctx, vm)
		post := r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
			r.setBacking(ctx, c, r.cfg.netA)
			c.Connectable.Connected = powered
			c.Connectable.StartConnected = true
			c.Connectable.AllowGuestControl = true
		})
		r.compare("revert", pre, post, k)
		r.compare("revert vs original", initial, post, k)
	}

	return nil
}

// ---------------------------------------------------------------------------
// R5: same-unit replacement while running, including rejected pairs.

func (r *runner) runR5(ctx context.Context) error {
	vm, err := r.clone(ctx, "on", []nicSpec{
		{network: r.cfg.netA},
		{network: r.cfg.netA, unit: ptr.To[int32](8)},
		{network: r.cfg.netA, unit: ptr.To[int32](9)},
	})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	initial, cards := r.logObs(ctx, vm, "initial")
	r.logPorts(ctx, "initial", initial)
	r.logGuest(ctx, vm, "guest", guestNetState)

	if err := r.startPeer(ctx, r.cfg.netA); err != nil {
		r.logf("peer: %v", err)
	}

	r.pingPeer(ctx, vm, "baseline", nicByKey(initial, cards[1].GetVirtualDevice().Key).MAC, "192.0.2.55/24")

	target := cards[1]
	tk := target.GetVirtualDevice().Key
	tunit := *target.GetVirtualDevice().UnitNumber

	replace := func(name string, mutate func(n *nicSpec), extra ...vimtypes.BaseVirtualDeviceConfigSpec) {
		r.stepf("%s", name)
		pre, cs := r.logObs(ctx, vm, "pre")
		old := cardByKey(cs, tk)

		if old == nil {
			old = cs[1]
		}

		n := nicSpec{network: r.cfg.netA, unit: ptr.To(tunit)}
		mutate(&n)

		card, err := r.newCard(ctx, n, -200)
		if err != nil {
			r.logf("new card: %v", err)
			return
		}

		spec := vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: old},
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
		}}
		spec.DeviceChange = append(spec.DeviceChange, extra...)

		r.reconfigure(ctx, vm, spec)
		post, cs2 := r.logObs(ctx, vm, "post")
		r.logPorts(ctx, "post", post)

		for _, c := range cs2 {
			if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == tunit {
				tk = c.GetVirtualDevice().Key
			}
		}

		r.logf("RESULT %s: before %s | after %s", name, nicByKey(pre, old.GetVirtualDevice().Key), nicByKey(post, tk))
		r.watchGuest(ctx, vm, "guest", 40*time.Second, func(o obs) bool {
			for _, g := range o.GuestNICs {
				if g.DeviceKey == tk && strings.EqualFold(g.MAC, nicByKey(post, tk).MAC) {
					return true
				}
			}

			return false
		})
		r.logGuest(ctx, vm, "guest", guestNetState)

		if nicByKey(post, tk).Backing == "dvpg:"+r.nets[r.cfg.netA].Reference().Value {
			r.pingPeer(ctx, vm, "ping", nicByKey(post, tk).MAC, "192.0.2.55/24")
		}
	}

	replace("same-type replace at same unit, generated MAC", func(*nicSpec) {})
	replace("same-type replace carrying the old MAC as manual", func(n *nicSpec) {
		n.mac = nicByKey(pre(ctx, r, vm), tk).MAC
	})
	replace("same-type replace with pinned MAC and new portgroup", func(n *nicSpec) {
		n.mac = macP1
		n.network = r.cfg.netB
	})

	r.stepf("rejected pair: replacement collides with an occupied unit")
	before, _ := r.logObs(ctx, vm, "pre")
	replace("replace into occupied unit 9", func(n *nicSpec) { n.unit = ptr.To[int32](9) })
	after, _ := r.logObs(ctx, vm, "post")
	r.compare("collision (target)", before, after, tk)

	r.stepf("rejected pair: add with nonexistent portgroup")
	before, _ = r.logObs(ctx, vm, "pre")
	replace("replace with bad portgroup", func(n *nicSpec) { n.network = r.cfg.netA },
		&vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd,
			Device: &vimtypes.VirtualVmxnet3{VirtualVmxnet: vimtypes.VirtualVmxnet{VirtualEthernetCard: vimtypes.VirtualEthernetCard{
				VirtualDevice: vimtypes.VirtualDevice{
					Key: -300,
					Backing: &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
						Port: vimtypes.DistributedVirtualSwitchPortConnection{
							SwitchUuid:   "50 00 00 00 00 00 00 00-00 00 00 00 00 00 00 00",
							PortgroupKey: "dvportgroup-999999",
						},
					},
				},
				AddressType: "generated",
			}}},
		})
	after, _ = r.logObs(ctx, vm, "post")
	r.compare("bad portgroup (target)", before, after, tk)

	r.stepf("stale changeVersion")
	_, cs := r.logObs(ctx, vm, "pre")
	dev := firstCard(cs)
	dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().ExternalId = "nichp-stale"
	spec := editSpec(dev)
	spec.ChangeVersion = "2000-01-01T00:00:00.000000Z"
	r.reconfigure(ctx, vm, spec)
	r.logObs(ctx, vm, "post")

	return nil
}

// ---------------------------------------------------------------------------
// R6: legacy unnumbered adapters on the same backing.

func (r *runner) runR6(ctx context.Context) error {
	vm, err := r.clone(ctx, "off", []nicSpec{{network: r.cfg.netA}})
	if err != nil {
		return err
	}

	r.logObs(ctx, vm, "initial")

	addUnnumbered := func(name string, n int, net string, unitFor func(i int) *int32) {
		r.stepf("%s", name)

		var spec vimtypes.VirtualMachineConfigSpec

		for i := range n {
			card, err := r.newCard(ctx, nicSpec{network: net, unit: unitFor(i)}, int32(-400-i))
			if err != nil {
				r.logf("new card: %v", err)
				return
			}

			spec.DeviceChange = append(spec.DeviceChange, &vimtypes.VirtualDeviceConfigSpec{
				Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd,
				Device:    card.(vimtypes.BaseVirtualDevice),
			})
		}

		r.reconfigure(ctx, vm, spec)
		r.logObs(ctx, vm, "post")
	}

	none := func(int) *int32 { return nil }

	addUnnumbered("add two unnumbered generated-MAC NICs on the same backing (powered off)", 2, r.cfg.netA, none)

	r.stepf("power on, observe guest order")
	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.watchGuest(ctx, vm, "boot", 60*time.Second, guestNICCount(3))
	r.logObs(ctx, vm, "on")
	r.logGuest(ctx, vm, "guest", guestNetState)

	addUnnumbered("hot-add two unnumbered NICs on the same backing", 2, r.cfg.netA, none)
	r.watchGuest(ctx, vm, "hot-add", 60*time.Second, guestNICCount(5))
	r.logGuest(ctx, vm, "guest", guestNetState)

	r.stepf("hot-remove the second NIC (middle of the zip)")
	o, cards := r.logObs(ctx, vm, "pre")
	removed := cards[1]
	r.reconfigure(ctx, vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: removed},
	}})
	r.watchGuest(ctx, vm, "hot-remove", 60*time.Second, guestNICCount(len(o.NICs)-1))
	r.logObs(ctx, vm, "post")

	addUnnumbered("hot-add one unnumbered NIC after the removal (which unit is reused?)", 1, r.cfg.netA, none)
	r.watchGuest(ctx, vm, "re-add", 60*time.Second, guestNICCount(len(o.NICs)))
	r.logGuest(ctx, vm, "guest", guestNetState)

	r.stepf("power cycle and compare order")
	before, _ := r.logObs(ctx, vm, "before-cycle")

	if err := r.shutdown(ctx, vm); err != nil {
		r.logf("shutdown: %v", err)
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.watchGuest(ctx, vm, "reboot", 90*time.Second, guestNICCount(len(before.NICs)))
	after, _ := r.logObs(ctx, vm, "after-cycle")
	r.logGuest(ctx, vm, "guest", guestNetState)

	for i := range before.NICs {
		if i < len(after.NICs) {
			r.compare(fmt.Sprintf("cycle nic[%d]", i), before, after, before.NICs[i].Key)
		}
	}

	r.stepf("mixed: one numbered (unit 15) and one unnumbered in one reconfigure")
	addUnnumbered("mixed add", 2, r.cfg.netA, func(i int) *int32 {
		if i == 0 {
			return ptr.To[int32](15)
		}

		return nil
	})

	return nil
}

// ---------------------------------------------------------------------------
// R8: attachment change while preserving key and MAC; guest report timing.

func (r *runner) runR8(ctx context.Context) error {
	vm, err := r.clone(ctx, "on", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	o, cards := r.logObs(ctx, vm, "initial")
	k0, k1 := cards[0].GetVirtualDevice().Key, cards[1].GetVirtualDevice().Key
	mac0, mac1 := nicByKey(o, k0).MAC, nicByKey(o, k1).MAC

	_ = r.setStaticIP(ctx, vm, mac0, "192.0.2.80/24")
	_ = r.setStaticIP(ctx, vm, mac1, "192.0.2.81/24")
	r.watchGuest(ctx, vm, "static-ip", 90*time.Second, func(o obs) bool {
		return guestHasIP(mac0, "192.0.2.80")(o) && guestHasIP(mac1, "192.0.2.81")(o)
	})

	r.stepf("change attachment of NIC1 (same switch) keeping key and MAC")
	pre, _, _ := r.observe(ctx, vm)
	post := r.editCard(ctx, vm, k1, false, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netB) })
	r.compare("attachment A->B", pre, post, k1)
	r.watchGuest(ctx, vm, "A->B", 60*time.Second, nil)
	r.logGuest(ctx, vm, "guest", guestNetState)

	r.stepf("change attachment of NIC1 to the other switch")
	r.editCard(ctx, vm, k1, false, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netC) })
	r.watchGuest(ctx, vm, "B->C", 60*time.Second, nil)

	r.stepf("guest changes its IP on NIC1 (changed-IP report latency)")
	_ = r.setStaticIP(ctx, vm, mac1, "192.0.2.91/24")
	d, ok := r.watchGuest(ctx, vm, "ip-change", 120*time.Second, guestHasIP(mac1, "192.0.2.91"))
	r.logf("RESULT changed IP reported=%v after %s", ok, d.Round(time.Second))

	r.stepf("guest overrides the MAC of NIC1")
	r.logGuest(ctx, vm, "guest", fmt.Sprintf("n=$(ip -o link | awk -F': ' '/%s/{print $2}'); ip link set $n down; ip link set $n address 00:50:56:3f:20:01; ip link set $n up; ip -br link", mac1))
	r.watchGuest(ctx, vm, "mac-override", 60*time.Second, nil)
	r.logObs(ctx, vm, "mac-override")

	r.stepf("stop Tools, then change attachment again")
	r.logGuest(ctx, vm, "guest", "systemctl stop vmtoolsd; echo stopped")
	r.watchGuest(ctx, vm, "tools-stopped", 30*time.Second, nil)
	_ = r.editCard(ctx, vm, k1, false, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) })
	r.watchGuest(ctx, vm, "no-tools change", 45*time.Second, nil)

	r.stepf("hot-add a NIC while Tools is stopped")
	card, err := r.newCard(ctx, nicSpec{network: r.cfg.netA}, -500)
	if err == nil {
		r.reconfigure(ctx, vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
		}})
	}

	r.watchGuest(ctx, vm, "no-tools add", 30*time.Second, nil)

	r.stepf("restart Tools via power cycle of the service is impossible without Tools; reboot the guest")
	if t, err := vm.Reset(ctx); err == nil {
		_ = t.Wait(ctx)
	}

	r.watchGuest(ctx, vm, "after-reset", 120*time.Second, func(o obs) bool { return o.Tools == "guestToolsRunning" && len(o.GuestNICs) >= 3 })
	r.logObs(ctx, vm, "final")

	return nil
}

// ---------------------------------------------------------------------------
// R12: powered-off guest cache reset.

func (r *runner) runR12(ctx context.Context) error {
	vm, err := r.clone(ctx, "on", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	o, cards := r.logObs(ctx, vm, "initial")
	k1 := cards[1].GetVirtualDevice().Key
	mac1 := nicByKey(o, k1).MAC
	_ = r.setStaticIP(ctx, vm, mac1, "192.0.2.121/24")
	r.watchGuest(ctx, vm, "static-ip", 90*time.Second, guestHasIP(mac1, "192.0.2.121"))

	r.stepf("ResetGuestInformation while powered on")
	r.logf("result: %v", faultOrOK(r.resetGuest(ctx, vm)))

	r.logGuestProps(ctx, vm, "before-off")

	r.stepf("shut down; guest data retained while off?")
	if err := r.shutdown(ctx, vm); err != nil {
		return err
	}

	r.logGuestProps(ctx, vm, "off")

	r.stepf("ResetGuestInformation while powered off")
	r.logf("result: %v", faultOrOK(r.resetGuest(ctx, vm)))
	r.logGuestProps(ctx, vm, "off-after-reset")

	r.stepf("power on (same IP); time to first per-NIC report")
	start := time.Now()

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	d, ok := r.watchGuest(ctx, vm, "same-ip", 180*time.Second, guestHasIP(mac1, "192.0.2.121"))
	r.logf("RESULT same-IP report=%v after %s (since power-on request %s)", ok, d.Round(time.Second), time.Since(start).Round(time.Second))
	r.logGuestProps(ctx, vm, "on-after-reset")

	r.stepf("change the guest IP config for next boot, then shut down, reset, and boot")
	name := strings.ReplaceAll(mac1, ":", "")
	r.logGuest(ctx, vm, "guest", fmt.Sprintf("sed -i 's#192.0.2.121/24#192.0.2.122/24#' /etc/systemd/network/10-nichp-%s.network && cat /etc/systemd/network/10-nichp-%s.network", name, name))

	if err := r.shutdown(ctx, vm); err != nil {
		return err
	}

	r.logf("reset: %v", faultOrOK(r.resetGuest(ctx, vm)))

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	d, ok = r.watchGuest(ctx, vm, "changed-ip", 180*time.Second, guestHasIP(mac1, "192.0.2.122"))
	r.logf("RESULT changed-IP report=%v after %s", ok, d.Round(time.Second))

	r.stepf("without reset: change IP for next boot, shut down, observe stale data while off and after boot")
	r.logGuest(ctx, vm, "guest", fmt.Sprintf("sed -i 's#192.0.2.122/24#192.0.2.123/24#' /etc/systemd/network/10-nichp-%s.network", name))

	if err := r.shutdown(ctx, vm); err != nil {
		return err
	}

	r.logGuestProps(ctx, vm, "off-no-reset")

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	d, ok = r.watchGuest(ctx, vm, "no-reset", 180*time.Second, guestHasIP(mac1, "192.0.2.123"))
	r.logf("RESULT no-reset changed-IP report=%v after %s", ok, d.Round(time.Second))

	return nil
}

func (r *runner) resetGuest(ctx context.Context, vm *object.VirtualMachine) error {
	req := vimtypes.ResetGuestInformation{This: vm.Reference()}
	_, err := methods.ResetGuestInformation(ctx, r.c.Client, &req)

	return err
}

func faultOrOK(err error) string {
	if err == nil {
		return "ok"
	}

	return faultString(err)
}

func (r *runner) logGuestProps(ctx context.Context, vm *object.VirtualMachine, label string) {
	var m mo.VirtualMachine

	err := vm.Properties(ctx, vm.Reference(), []string{"guest", "runtime.powerState", "summary.guest"}, &m)
	if err != nil {
		r.logf("[%s] %v", label, err)
		return
	}

	g := m.Guest
	r.logf("[%s] power=%s tools=%s toolsVersion=%s guestState=%s hostName=%q ipAddress=%q guestId=%q guestFullName=%q nets=%d ipStack=%d disks=%d",
		label, m.Runtime.PowerState, g.ToolsRunningStatus, g.ToolsVersion, g.GuestState, g.HostName, g.IpAddress, g.GuestId, g.GuestFullName, len(g.Net), len(g.IpStack), len(g.Disk))

	for _, n := range g.Net {
		var ips []string
		if n.IpConfig != nil {
			for _, ip := range n.IpConfig.IpAddress {
				ips = append(ips, ip.IpAddress)
			}
		}

		r.logf("[%s]   guest dev=%d mac=%s net=%q ips=%v", label, n.DeviceConfigId, n.MacAddress, n.Network, ips)
	}
}

// ---------------------------------------------------------------------------
// R14: remaining same-unit type-change cases.

func (r *runner) runR14(ctx context.Context) error {
	for _, powered := range []bool{false, true} {
		if err := r.r14(ctx, powered); err != nil {
			r.logf("R14 powered=%v: %v", powered, err)
		}
	}

	return nil
}

func (r *runner) r14(ctx context.Context, powered bool) error {
	suffix := "off"
	if powered {
		suffix = "on"
	}

	vm, err := r.clone(ctx, suffix, []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA, unit: ptr.To[int32](8)}})
	if err != nil {
		return err
	}

	if powered {
		if err := r.powerOn(ctx, vm); err != nil {
			return err
		}

		if err := r.waitTools(ctx, vm); err != nil {
			return err
		}

		r.logGuest(ctx, vm, "guest", guestNetState)
	}

	r.logObs(ctx, vm, "initial")

	swap := func(name, kind, network, mac string, mutate func(card *vimtypes.VirtualEthernetCard, dev vimtypes.BaseVirtualDevice)) {
		r.stepf("%s (powered=%v)", name, powered)
		pre, cs := r.logObs(ctx, vm, "pre")

		var old vimtypes.BaseVirtualDevice

		for _, c := range cs {
			if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == 8 {
				old = c
			}
		}

		if old == nil {
			r.logf("no card at unit 8")
			return
		}

		if mac == "keep" {
			mac = old.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard().MacAddress
		}

		card, err := r.newCard(ctx, nicSpec{kind: kind, network: network, mac: mac, unit: ptr.To[int32](8)}, -600)
		if err != nil {
			r.logf("new card: %v", err)
			return
		}

		if mutate != nil {
			mutate(card.GetVirtualEthernetCard(), card.(vimtypes.BaseVirtualDevice))
		}

		r.reconfigure(ctx, vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: old},
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
		}})

		post, cs2 := r.logObs(ctx, vm, "post")
		r.logPorts(ctx, "post", post)

		var newKey int32

		for _, c := range cs2 {
			if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == 8 {
				newKey = c.GetVirtualDevice().Key
			}
		}

		r.logf("RESULT %s: before %s | after %s", name, nicByKey(pre, old.GetVirtualDevice().Key), nicByKey(post, newKey))

		if powered {
			r.watchGuest(ctx, vm, "guest", 40*time.Second, guestNICCount(2))
			r.logGuest(ctx, vm, "guest", guestNetState)
		}

		r.stepf("no-op re-submit after %s", name)
		p1, _, _ := r.observe(ctx, vm)
		p2 := r.editCard(ctx, vm, newKey, false, func(*vimtypes.VirtualEthernetCard) {})
		r.compare("no-op", p1, p2, newKey)
	}

	swap("vmxnet3 -> e1000e, generated MAC", "e1000e", r.cfg.netA, "", nil)
	swap("e1000e -> vmxnet3, generated MAC", "vmxnet3", r.cfg.netA, "", nil)
	swap("vmxnet3 -> e1000e carrying the old MAC as manual", "e1000e", r.cfg.netA, "keep", nil)
	swap("e1000e -> vmxnet3 with pinned MAC and attachment change", "vmxnet3", r.cfg.netB, macP2, func(c *vimtypes.VirtualEthernetCard, _ vimtypes.BaseVirtualDevice) {
		c.ExternalId = "nichp-swap"
	})
	swap("vmxnet3 -> e1000e with UPT compatibility requested on the destination", "e1000e", r.cfg.netA, "", func(c *vimtypes.VirtualEthernetCard, _ vimtypes.BaseVirtualDevice) {
		c.UptCompatibilityEnabled = ptr.To(true)
	})
	swap("e1000e -> vmxnet3 with uptv2 on the destination", "vmxnet3", r.cfg.netA, "", func(_ *vimtypes.VirtualEthernetCard, d vimtypes.BaseVirtualDevice) {
		if v, ok := d.(*vimtypes.VirtualVmxnet3); ok {
			v.Uptv2Enabled = ptr.To(true)
			v.UptCompatibilityEnabled = ptr.To(true)
		}
	})
	swap("vmxnet3 -> vmxnet2 (legacy VirtualVmxnet2)", "vmxnet2", r.cfg.netA, "", nil)
	swap("-> pcnet32", "pcnet32", r.cfg.netA, "", nil)
	swap("-> e1000", "e1000", r.cfg.netA, "", nil)
	swap("-> vmxnet3 to finish", "vmxnet3", r.cfg.netA, "", nil)

	return nil
}

func pre(ctx context.Context, r *runner, vm *object.VirtualMachine) obs {
	o, _, _ := r.observe(ctx, vm)
	return o
}

// ---------------------------------------------------------------------------
// R10S: subnet-ID transitions, using a DVPG that carries a subnet ID.

func (r *runner) runR10S(ctx context.Context) error {
	ref, ok := r.nets[r.cfg.netA].(*object.DistributedVirtualPortgroup)
	if !ok {
		return fmt.Errorf("%s is not a distributed portgroup", r.cfg.netA)
	}

	var pg mo.DistributedVirtualPortgroup
	if err := ref.Properties(ctx, ref.Reference(), []string{"config.distributedVirtualSwitch"}, &pg); err != nil {
		return err
	}

	dvs := object.NewDistributedVirtualSwitch(r.c.Client, *pg.Config.DistributedVirtualSwitch)

	create := func(name, subnet string) (*object.DistributedVirtualPortgroup, error) {
		r.stepf("create DVPG %s with subnetId=%q", name, subnet)

		t, err := dvs.AddPortgroup(ctx, []vimtypes.DVPortgroupConfigSpec{{
			Name: name, Type: string(vimtypes.DistributedVirtualPortgroupPortgroupTypeEarlyBinding),
			NumPorts: 8, SubnetId: subnet,
		}})
		if err == nil {
			_, err = t.WaitForResult(ctx)
		}

		if err != nil {
			r.logf("RESULT create DVPG with subnetId: %s", faultString(err))
			return nil, err
		}

		n, err := r.finder.Network(ctx, name)
		if err != nil {
			return nil, err
		}

		var cfg mo.DistributedVirtualPortgroup
		_ = n.(*object.DistributedVirtualPortgroup).Properties(ctx, n.Reference(), []string{"config"}, &cfg)
		r.logf("RESULT created %s: subnetId=%q backingType=%q", name, cfg.Config.SubnetId, cfg.Config.BackingType)
		r.nets[name] = n

		return n.(*object.DistributedVirtualPortgroup), nil
	}

	pg1, err := create("nichp-pg-subnet-1", "nichp-subnet-1")
	if err != nil {
		return err
	}

	defer destroyPG(ctx, r, pg1)

	pg2, err := create("nichp-pg-subnet-2", "nichp-subnet-2")
	if err == nil {
		defer destroyPG(ctx, r, pg2)
	}

	for _, powered := range []bool{true, false} {
		suffix := "off"
		if powered {
			suffix = "on"
		}

		r.stepf("create VM on subnet DVPG without subnetId on the card (powered=%v)", powered)

		vm, err := r.clone(ctx, suffix, []nicSpec{{network: "nichp-pg-subnet-1"}})
		if err != nil {
			r.logf("RESULT clone onto subnet DVPG without card subnetId: %s", faultString(err))

			continue
		}

		if powered {
			if err := r.powerOn(ctx, vm); err != nil {
				r.logf("power on: %s", faultString(err))
			}
		}

		o, cards := r.logObs(ctx, vm, "initial")
		k := cards[0].GetVirtualDevice().Key
		_ = o

		steps := []struct {
			name string
			raw  bool
			fn   mutateFn
		}{
			{"set matching subnetId", false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = "nichp-subnet-1" }},
			{"set mismatching subnetId", false, func(c *vimtypes.VirtualEthernetCard) { c.SubnetId = "nichp-subnet-2" }},
			{"move to subnet-2 DVPG, subnetId omitted (stale subnet-1 retained?)", false, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, "nichp-pg-subnet-2")
				c.SubnetId = ""
			}},
			{"move to subnet-2 DVPG with subnetId subnet-2", false, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, "nichp-pg-subnet-2")
				c.SubnetId = "nichp-subnet-2"
			}},
			{"move to plain DVPG, subnetId omitted", false, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, r.cfg.netB)
				c.SubnetId = ""
			}},
			{"move to plain DVPG, explicit empty subnetId", true, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, r.cfg.netB)
				c.SubnetId = emptySentinel
			}},
			{"no-op after moves", false, func(*vimtypes.VirtualEthernetCard) {}},
			{"move back to subnet-1 DVPG with subnetId subnet-1", false, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, "nichp-pg-subnet-1")
				c.SubnetId = "nichp-subnet-1"
			}},
			{"move to plain DVPG keeping subnetId subnet-1", false, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, r.cfg.netB)
			}},
		}

		for _, s := range steps {
			r.stepf("%s (powered=%v)", s.name, powered)
			pre, _, _ := r.observe(ctx, vm)
			post := r.editCard(ctx, vm, k, s.raw, s.fn)
			r.compare(s.name, pre, post, k)
		}

		r.cleanup(ctx)
	}

	return nil
}

func destroyPG(ctx context.Context, r *runner, pg *object.DistributedVirtualPortgroup) {
	t, err := pg.Destroy(ctx)
	if err == nil {
		err = t.Wait(ctx)
	}

	r.logf("destroy %s: %v", pg.InventoryPath, err)
}

// ---------------------------------------------------------------------------
// R2G: does a live MAC edit reach the guest, and does traffic survive it?

func (r *runner) runR2G(ctx context.Context) error {
	peer, err := r.clone(ctx, "peer", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	vm, err := r.clone(ctx, "on", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	for _, v := range []*object.VirtualMachine{peer, vm} {
		if err := r.powerOn(ctx, v); err != nil {
			return err
		}
	}

	for _, v := range []*object.VirtualMachine{peer, vm} {
		if err := r.waitTools(ctx, v); err != nil {
			return err
		}
	}

	po, _ := r.logObs(ctx, peer, "peer")
	o, cards := r.logObs(ctx, vm, "vm")
	k := cards[1].GetVirtualDevice().Key
	mac := nicByKey(o, k).MAC

	_ = r.setStaticIP(ctx, peer, po.NICs[1].MAC, "192.0.2.52/24")
	_ = r.setStaticIP(ctx, vm, mac, "192.0.2.51/24")
	r.watchGuest(ctx, peer, "peer-ip", 60*time.Second, guestHasIP(po.NICs[1].MAC, "192.0.2.52"))
	r.watchGuest(ctx, vm, "ip", 60*time.Second, guestHasIP(mac, "192.0.2.51"))

	// Photon's default iptables policy drops inbound ICMP.
	for _, v := range []*object.VirtualMachine{peer, vm} {
		r.logGuest(ctx, v, "fw", "iptables -P INPUT ACCEPT; iptables -P OUTPUT ACCEPT; iptables -F; echo flushed")
	}

	ping := func(label string) {
		r.logGuest(ctx, vm, label, "ping -c 3 -W 1 192.0.2.52 >/dev/null 2>&1 && echo PING-OK || echo PING-FAIL")
	}

	ping("baseline")
	r.logGuest(ctx, vm, "guest", guestNetState)

	for _, c := range []struct {
		name string
		fn   mutateFn
	}{
		{"live MAC change: assigned, MAC omitted", func(c *vimtypes.VirtualEthernetCard) { c.MacAddress = "" }},
		{"live MAC change: manual", func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = "manual"
			c.MacAddress = macP1
		}},
	} {
		r.stepf("%s", c.name)
		after := r.editCard(ctx, vm, k, false, c.fn)
		r.logf("hardware MAC now %s", nicByKey(after, k).MAC)
		time.Sleep(5 * time.Second)
		r.logGuest(ctx, vm, "guest", guestNetState)
		ping("after-" + c.name)
		r.watchGuest(ctx, vm, "report", 30*time.Second, nil)
	}

	r.stepf("guest link down/up")
	r.logGuest(ctx, vm, "guest", fmt.Sprintf("n=$(ip -o link | awk -F': ' '/%s/{print $2}'); ip link set $n down; ip link set $n up; sleep 3; %s", mac, guestNetState))
	ping("after-link-bounce")

	r.stepf("disconnect and reconnect the card")
	r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) { c.Connectable.Connected = false })
	r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) { c.Connectable.Connected = true })
	time.Sleep(5 * time.Second)
	r.logGuest(ctx, vm, "guest", guestNetState)
	ping("after-reconnect")

	r.stepf("guest reboot")
	if t, err := vm.Reset(ctx); err == nil {
		_ = t.Wait(ctx)
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.watchGuest(ctx, vm, "reboot", 60*time.Second, guestNICCount(2))
	r.logGuest(ctx, vm, "guest", guestNetState)
	r.logObs(ctx, vm, "after-reboot")

	r.stepf("hot-remove and hot-add a card with the new manual MAC")

	return nil
}

// startPeer creates a running peer VM with 192.0.2.250 on -net-a and the
// given network, with the guest firewall opened.
func (r *runner) startPeer(ctx context.Context, network string) error {
	peer, err := r.clone(ctx, "peer", []nicSpec{{network: network}})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, peer); err != nil {
		return err
	}

	if err := r.waitTools(ctx, peer); err != nil {
		return err
	}

	o, _ := r.logObs(ctx, peer, "peer")
	_ = r.setStaticIP(ctx, peer, o.NICs[0].MAC, "192.0.2.250/24")
	r.logGuest(ctx, peer, "peer-fw", "iptables -P INPUT ACCEPT; iptables -P OUTPUT ACCEPT; iptables -F; echo flushed")
	r.watchGuest(ctx, peer, "peer-ip", 60*time.Second, guestHasIP(o.NICs[0].MAC, "192.0.2.250"))

	return nil
}

// pingPeer configures cidr on the guest interface with mac and pings the
// peer from it.
func (r *runner) pingPeer(ctx context.Context, vm *object.VirtualMachine, label, mac, cidr string) {
	_ = r.setStaticIP(ctx, vm, mac, cidr)
	r.logGuest(ctx, vm, "fw", "iptables -P INPUT ACCEPT; iptables -P OUTPUT ACCEPT; iptables -F; echo flushed")
	time.Sleep(3 * time.Second)
	r.logGuest(ctx, vm, label, "ping -c 3 -W 1 192.0.2.250 >/dev/null 2>&1 && echo PING-OK || echo PING-FAIL")
}

// ---------------------------------------------------------------------------
// R5X: is a failed Remove+Add atomic?

func (r *runner) runR5X(ctx context.Context) error {
	powers := []bool{true, true, false}
	if os.Getenv("NICHP_R5X_CYCLE") != "" {
		powers = []bool{true}
	}

	for _, powered := range powers {
		suffix := "off"
		if powered {
			suffix = "on"
		}

		vm, err := r.clone(ctx, suffix, []nicSpec{
			{network: r.cfg.netA, unit: ptr.To[int32](7)},
			{network: r.cfg.netA, unit: ptr.To[int32](8)},
			{network: r.cfg.netA, unit: ptr.To[int32](9)},
		})
		if err != nil {
			return err
		}

		if powered {
			if err := r.powerOn(ctx, vm); err != nil {
				return err
			}

			if err := r.waitTools(ctx, vm); err != nil {
				return err
			}

			r.watchGuest(ctx, vm, "boot", 60*time.Second, guestNICCount(3))
		}

		for _, c := range []struct {
			name       string
			removeUnit int32
			addUnit    *int32
			addNet     string
		}{
			{"add-only into occupied unit 9", -1, ptr.To[int32](9), r.cfg.netA},
			{"remove unit 8 + add into occupied unit 9", 8, ptr.To[int32](9), r.cfg.netA},
		} {
			r.stepf("%s (powered=%v)", c.name, powered)
			pre, cs := r.logObs(ctx, vm, "pre")

			var spec vimtypes.VirtualMachineConfigSpec

			for _, d := range cs {
				if u := d.GetVirtualDevice().UnitNumber; u != nil && *u == c.removeUnit {
					spec.DeviceChange = append(spec.DeviceChange, &vimtypes.VirtualDeviceConfigSpec{
						Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: d,
					})
				}
			}

			card, _ := r.newCard(ctx, nicSpec{network: c.addNet, unit: c.addUnit}, -700)
			spec.DeviceChange = append(spec.DeviceChange, &vimtypes.VirtualDeviceConfigSpec{
				Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice),
			})

			r.reconfigure(ctx, vm, spec)

			last := ""
			start := time.Now()

			for time.Since(start) < 45*time.Second {
				o, _, _ := r.observe(ctx, vm)

				var keys []string
				for _, n := range o.NICs {
					keys = append(keys, fmt.Sprintf("%d@%s", n.Key, n.Unit))
				}

				cur := fmt.Sprintf("changeVersion=%s hw=%v guestNICs=%d", o.ChangeVersion, keys, len(o.GuestNICs))
				if cur != last {
					r.logf("[poll +%s] %s", time.Since(start).Round(time.Second), cur)
					last = cur
				}

				time.Sleep(time.Second)
			}

			post, _ := r.logObs(ctx, vm, "post")
			r.logf("RESULT %s: hw NICs %d -> %d, changeVersion %s -> %s", c.name, len(pre.NICs), len(post.NICs), pre.ChangeVersion, post.ChangeVersion)

			if powered {
				r.logGuest(ctx, vm, "guest", guestNetState)
			}

			for _, n := range pre.NICs {
				r.logf("port of %d (%s) -> %s", n.Key, n.PortKey, r.portConnectee(ctx, strings.TrimPrefix(n.Backing, "dvpg:"), n.PortKey))
			}
		}

		if powered && os.Getenv("NICHP_R5X_CYCLE") != "" {
			r.stepf("power cycle after the failed live Remove+Add")

			if err := r.shutdown(ctx, vm); err != nil {
				r.logf("shutdown: %v", err)
			}

			r.logObs(ctx, vm, "off")

			if err := r.powerOn(ctx, vm); err == nil {
				_ = r.waitTools(ctx, vm)
				r.watchGuest(ctx, vm, "boot", 60*time.Second, guestNICCount(2))
			}

			r.logObs(ctx, vm, "on")
			r.logGuest(ctx, vm, "guest", guestNetState)
		}

		r.cleanup(ctx)
	}

	return nil
}

// ---------------------------------------------------------------------------
// R8C: does a live attachment edit bounce guest carrier?

func (r *runner) runR8C(ctx context.Context) error {
	vm, err := r.clone(ctx, "on", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	_, cards := r.logObs(ctx, vm, "initial")
	k := cards[1].GetVirtualDevice().Key
	carrier := "for n in eth0 eth1; do echo \"$n carrier=$(cat /sys/class/net/$n/carrier) changes=$(cat /sys/class/net/$n/carrier_changes) up=$(cat /sys/class/net/$n/carrier_up_count) down=$(cat /sys/class/net/$n/carrier_down_count)\"; done"

	r.logGuest(ctx, vm, "carrier-initial", carrier)

	for _, c := range []struct {
		name string
		fn   mutateFn
	}{
		{"backing A->B, same switch", func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netB) }},
		{"backing B->C, other switch", func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netC) }},
		{"same backing, new port", func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netC) }},
		{"externalId change only", func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = "nichp-carrier" }},
		{"disconnect", func(c *vimtypes.VirtualEthernetCard) { c.Connectable.Connected = false }},
		{"reconnect with backing C->A", func(c *vimtypes.VirtualEthernetCard) {
			r.setBacking(ctx, c, r.cfg.netA)
			c.Connectable.Connected = true
		}},
	} {
		r.stepf("%s", c.name)
		r.editCard(ctx, vm, k, false, c.fn)
		time.Sleep(3 * time.Second)
		r.logGuest(ctx, vm, "carrier", carrier+"; journalctl -u systemd-networkd --since '-20s' --no-pager -q | tail -3")
	}

	return nil
}

// ---------------------------------------------------------------------------
// FU: follow-ups to R5X, R6, and R12.

func (r *runner) runFU(ctx context.Context) error {
	if err := r.fuPartialBadPortgroup(ctx); err != nil {
		r.logf("partial: %v", err)
	}

	if err := r.fuOrderReload(ctx); err != nil {
		r.logf("order: %v", err)
	}

	if err := r.fuHardPowerOff(ctx); err != nil {
		r.logf("hard power-off: %v", err)
	}

	return nil
}

// fuPartialBadPortgroup repeats the R5X failed live Remove+Add with a host
// stage failure other than a unit collision: a real switch UUID with a
// nonexistent portgroup key, into a free unit.
func (r *runner) fuPartialBadPortgroup(ctx context.Context) error {
	for _, kind := range []string{"vmxnet3", "e1000e"} {
		vm, err := r.clone(ctx, "pg-"+kind, []nicSpec{
			{network: r.cfg.netA, unit: ptr.To[int32](7)},
			{network: r.cfg.netA, unit: ptr.To[int32](8)},
		})
		if err != nil {
			return err
		}

		if err := r.powerOn(ctx, vm); err != nil {
			return err
		}

		if err := r.waitTools(ctx, vm); err != nil {
			return err
		}

		r.watchGuest(ctx, vm, "boot", 60*time.Second, guestNICCount(2))

		r.stepf("live Remove(unit 8) + Add %s at free unit 9 with nonexistent portgroup key", kind)
		pre, cs := r.logObs(ctx, vm, "pre")

		var old vimtypes.BaseVirtualDevice

		for _, d := range cs {
			if u := d.GetVirtualDevice().UnitNumber; u != nil && *u == 8 {
				old = d
			}
		}

		card, err := r.newCard(ctx, nicSpec{kind: kind, network: r.cfg.netA, unit: ptr.To[int32](9)}, -800)
		if err != nil {
			return err
		}

		b := card.GetVirtualEthernetCard().Backing.(*vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo)
		b.Port.PortgroupKey = "dvportgroup-999999"

		r.reconfigure(ctx, vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: old},
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
		}})

		r.pollHardware(ctx, vm, 45*time.Second)
		post, _ := r.logObs(ctx, vm, "post")
		r.logf("RESULT bad-portgroup Remove+Add (%s): hw NICs %d -> %d, changeVersion %s -> %s", kind, len(pre.NICs), len(post.NICs), pre.ChangeVersion, post.ChangeVersion)
		r.logGuest(ctx, vm, "guest", guestNetState)
		r.cleanup(ctx)
	}

	return nil
}

func (r *runner) pollHardware(ctx context.Context, vm *object.VirtualMachine, d time.Duration) {
	last := ""
	start := time.Now()

	for time.Since(start) < d {
		o, _, _ := r.observe(ctx, vm)

		keys := make([]string, 0, len(o.NICs))
		for _, n := range o.NICs {
			keys = append(keys, fmt.Sprintf("%d@%s", n.Key, n.Unit))
		}

		cur := fmt.Sprintf("changeVersion=%s hw=%v guestNICs=%d", o.ChangeVersion, keys, len(o.GuestNICs))
		if cur != last {
			r.logf("[poll +%s] %s", time.Since(start).Round(time.Second), cur)
			last = cur
		}

		time.Sleep(time.Second)
	}
}

func ethOrder(o obs) string {
	parts := make([]string, 0, len(o.NICs))
	for _, n := range o.NICs {
		parts = append(parts, fmt.Sprintf("%d@%s", n.Key, n.Unit))
	}

	return strings.Join(parts, ",")
}

// fuOrderReload builds the R6 refilled order and checks it across vMotion
// and unregister/register.
func (r *runner) fuOrderReload(ctx context.Context) error {
	vm, err := r.clone(ctx, "order", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	r.stepf("refill unit 8 while powered off")
	_, cs := r.logObs(ctx, vm, "pre")
	r.reconfigure(ctx, vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: cs[1]},
	}})

	card, _ := r.newCard(ctx, nicSpec{network: r.cfg.netA}, -900)
	r.reconfigure(ctx, vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
	}})
	o, _ := r.logObs(ctx, vm, "refilled")
	r.logf("RESULT order after refill: %s", ethOrder(o))

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	r.stepf("vMotion to another host and back")
	hosts, err := r.cluster.Hosts(ctx)
	if err != nil {
		return err
	}

	for _, h := range []*object.HostSystem{otherHost(hosts, r.host), r.host} {
		if h == nil {
			continue
		}

		t, err := vm.Migrate(ctx, nil, h, vimtypes.VirtualMachineMovePriorityDefaultPriority, "")
		if err == nil {
			err = t.Wait(ctx)
		}

		o, _ := r.logObs(ctx, vm, "migrated")
		r.logf("RESULT order after vMotion to %s (err=%v): %s", h.Reference().Value, err, ethOrder(o))
	}

	r.stepf("unregister and register")
	if err := r.powerOff(ctx, vm); err != nil {
		return err
	}

	var m mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config.files.vmPathName", "name"}, &m); err != nil {
		return err
	}

	if err := vm.Unregister(ctx); err != nil {
		return err
	}

	r.created = slices.DeleteFunc(r.created, func(v *object.VirtualMachine) bool { return v.Reference() == vm.Reference() })

	t, err := r.folder.RegisterVM(ctx, m.Config.Files.VmPathName, m.Name, false, r.pool, r.host)
	if err != nil {
		return err
	}

	info, err := t.WaitForResult(ctx)
	if err != nil {
		return err
	}

	vm = object.NewVirtualMachine(r.c.Client, info.Result.(vimtypes.ManagedObjectReference))
	r.created = append(r.created, vm)
	o, _ = r.logObs(ctx, vm, "registered")
	r.logf("RESULT order after re-register: %s", ethOrder(o))

	return nil
}

func otherHost(hosts []*object.HostSystem, h *object.HostSystem) *object.HostSystem {
	for _, x := range hosts {
		if x.Reference() != h.Reference() {
			return x
		}
	}

	return nil
}

// fuHardPowerOff checks guest.net after a hard power-off.
func (r *runner) fuHardPowerOff(ctx context.Context) error {
	vm, err := r.clone(ctx, "hardoff", []nicSpec{{network: r.cfg.netA}, {network: r.cfg.netA}})
	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	o, _ := r.logObs(ctx, vm, "initial")
	mac := o.NICs[1].MAC
	_ = r.setStaticIP(ctx, vm, mac, "192.0.2.131/24")
	r.watchGuest(ctx, vm, "ip", 90*time.Second, guestHasIP(mac, "192.0.2.131"))

	r.stepf("hard power-off")
	r.logGuestProps(ctx, vm, "before")

	if err := r.powerOff(ctx, vm); err != nil {
		return err
	}

	r.logGuestProps(ctx, vm, "after-hard-off")
	time.Sleep(10 * time.Second)
	r.logGuestProps(ctx, vm, "after-hard-off+10s")

	return nil
}
