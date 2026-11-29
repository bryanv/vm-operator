// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"

	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
)

// ---------------------------------------------------------------------------
// GV: what does the guest see for each kind of live Edit?
//
// The guest runs event monitors (udev, rtnetlink, kernel log, and a 5 Hz
// ping to a peer). Before each step a marker goes into every log and the
// kernel log, so each step's events can be read back on their own. After the
// step the guest reports each interface's ifindex, current and permanent
// MAC, carrier change count, and PCI functions. An unchanged ifindex means
// the netdev was not re-created, so the guest saw no hot-plug.

const gvPeerIP = "192.0.2.250"

const gvMonitors = `mkdir -p /root/mon && rm -f /root/mon/*.log
for c in "udevadm monitor --kernel --udev --subsystem-match=net --subsystem-match=pci:udev" \
  "ip -ts monitor link address:ip" "dmesg -w:dmesg" "ping -D -O -i 0.2 ` + gvPeerIP + `:ping"; do
  cmd=${c%:*}; f=${c##*:}
  nohup setsid sh -c "exec stdbuf -oL $cmd" </dev/null >>/root/mon/$f.log 2>&1 &
done
sleep 1; ls /root/mon`

// gvState reports every Ethernet interface and PCI Ethernet function.
const gvState = `for i in /sys/class/net/e*; do n=$(basename $i); ` +
	`echo "$n idx=$(cat $i/ifindex) mac=$(cat $i/address) perm=$(ethtool -P $n 2>/dev/null | awk '{print $3}') ` +
	`oper=$(cat $i/operstate) carrier=$(cat $i/carrier 2>/dev/null) cc=$(cat $i/carrier_changes) ` +
	`drv=$(basename $(readlink $i/device/driver) 2>/dev/null) pci=$(basename $(readlink $i/device) 2>/dev/null) ` +
	`rx=$(cat $i/statistics/rx_packets) wol=$(ethtool $n 2>/dev/null | awk '/Wake-on:/ && !/Supports/{print $2}') ` +
	`ip=$(ip -4 -o addr show dev $n | awk '{print $4}' | tr '\n' ,)"; done; ` +
	`lspci -D -nn | grep -i ethernet | sed 's/^/pci /'`

type gvRun struct {
	r    *runner
	vm   *object.VirtualMachine
	pci  string // The test card's PCI address in the guest.
	mark int
}

func (g *gvRun) markStep(ctx context.Context, label string) string {
	g.mark++
	m := fmt.Sprintf("NICHP-MARK-%02d", g.mark)
	g.r.stepf("%s: %s", m, label)
	_, _ = g.r.guestRun(ctx, g.vm, fmt.Sprintf(
		`echo "%s %s" > /dev/kmsg; for f in /root/mon/*.log; do echo "%s $(date +%%s.%%N) %s" >> $f; done`,
		m, label, m, label))

	return m
}

// report logs the guest state and each monitor's events since the marker.
func (g *gvRun) report(ctx context.Context, m string) {
	g.r.logGuest(ctx, g.vm, "state", gvState)

	seg := fmt.Sprintf(`seg() { awk -v m="%s" 'index($0,m){p=1} p' /root/mon/$1.log; }; `, m)
	g.r.logGuest(ctx, g.vm, "udev", seg+`seg udev | grep -E "^(KERNEL|UDEV)" | head -30`)
	g.r.logGuest(ctx, g.vm, "ip", seg+`seg ip | grep -v NICHP-MARK | grep -v -E "inet6 fe80|valid_lft" | head -30`)
	g.r.logGuest(ctx, g.vm, "dmesg", seg+`seg dmesg | grep -v NICHP-MARK | head -30`)
	g.r.logGuest(ctx, g.vm, "ping", seg+`seg ping | awk 'NR==1{t0=$2} /no answer/{n++; ts=substr($1,2,length($1)-2); if(!f)f=ts; l=ts} /bytes from/{ok++} END{printf "ok=%d lost=%d first_lost=%+.1fs last_lost=%+.1fs\n", ok, n, f?f-t0:0, l?l-t0:0}'`)

	o, _, err := g.r.observe(ctx, g.vm)
	if err == nil {
		parts := make([]string, 0, len(o.GuestNICs))
		for _, n := range o.GuestNICs {
			parts = append(parts, n.String())
		}

		g.r.logf("[tools] %s %s", o.Tools, strings.Join(parts, " | "))
	}
}

func (g *gvRun) step(ctx context.Context, label string, settle time.Duration, do func()) {
	m := g.markStep(ctx, label)
	do()
	time.Sleep(settle)
	g.report(ctx, m)
}

// configure gives the card at the PCI address a static IP matched by PCI
// path, so the address survives MAC changes, driver rebinds, and a
// same-slot replacement.
func (g *gvRun) configure(ctx context.Context, cidr string) {
	unit := fmt.Sprintf("[Match]\nPath=pci-%s\n\n[Network]\nAddress=%s\nDHCP=no\nLinkLocalAddressing=no\n", g.pci, cidr)
	g.r.logGuest(ctx, g.vm, "netcfg", fmt.Sprintf(
		"rm -f /etc/systemd/network/*nichp*; printf '%%s' '%s' > /etc/systemd/network/05-nichp-test.network && "+
			"networkctl reload && sleep 1 && networkctl reconfigure $(basename /sys/bus/pci/devices/%s/net/*); "+
			"iptables -P INPUT ACCEPT; iptables -P OUTPUT ACCEPT; iptables -F; sleep 2; echo configured",
		unit, g.pci))
}

func (g *gvRun) ifname() string {
	return fmt.Sprintf("$(basename /sys/bus/pci/devices/%s/net/*)", g.pci)
}

func (r *runner) runGV(ctx context.Context) error {
	if err := r.startPeer(ctx, r.cfg.netA); err != nil {
		return err
	}

	vm, err := r.clone(ctx, "on", []nicSpec{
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

	r.watchGuest(ctx, vm, "boot", 90*time.Second, guestNICCount(2))

	g := &gvRun{r: r, vm: vm}

	if err := g.setup(ctx); err != nil {
		return err
	}

	key := func(unit int32) int32 {
		_, cs, _ := r.observe(ctx, vm)
		for _, c := range cs {
			if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == unit {
				return c.GetVirtualDevice().Key
			}
		}

		return 0
	}

	edit := func(mutate mutateFn) func() {
		return func() { r.editCard(ctx, vm, key(8), false, mutate) }
	}

	settle := 8 * time.Second

	g.step(ctx, "baseline", 3*time.Second, func() {})
	g.step(ctx, "Edit: no-op", settle, edit(func(*vimtypes.VirtualEthernetCard) {}))
	g.step(ctx, "Edit: externalId only", settle, edit(func(c *vimtypes.VirtualEthernetCard) { c.ExternalId = "nichp-gv-ext" }))
	g.step(ctx, "Edit: backing netA -> netB (same L2), MAC kept", settle, edit(func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netB) }))
	g.step(ctx, "Edit: backing netB -> netA, MAC kept", settle, edit(func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) }))
	g.step(ctx, "Edit: connected=false", settle, edit(func(c *vimtypes.VirtualEthernetCard) { c.Connectable.Connected = false }))
	g.step(ctx, "Edit: connected=true", settle, edit(func(c *vimtypes.VirtualEthernetCard) { c.Connectable.Connected = true }))
	g.step(ctx, "Edit: wakeOnLanEnabled toggled", settle, edit(func(c *vimtypes.VirtualEthernetCard) {
		c.WakeOnLanEnabled = ptr.To(c.WakeOnLanEnabled == nil || !*c.WakeOnLanEnabled)
	}))
	g.step(ctx, "Edit: resourceAllocation limit=1000 Mbps", settle, edit(func(c *vimtypes.VirtualEthernetCard) {
		c.ResourceAllocation = &vimtypes.VirtualEthernetCardResourceAllocation{
			Reservation: ptr.To[int64](0),
			Limit:       ptr.To[int64](1000),
			Share:       vimtypes.SharesInfo{Level: vimtypes.SharesLevelNormal, Shares: 50},
		}
	}))
	g.step(ctx, "Edit: uptCompatibilityEnabled=true", settle, edit(func(c *vimtypes.VirtualEthernetCard) { c.UptCompatibilityEnabled = ptr.To(true) }))
	g.step(ctx, "Edit: adapter type vmxnet3 -> e1000e at the same key", settle, func() { g.typeEdit(ctx, key(8)) })

	g.step(ctx, "Edit: MAC change, addressType=assigned with MAC omitted", settle, edit(func(c *vimtypes.VirtualEthernetCard) {
		c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
		c.MacAddress = ""
	}))
	g.step(ctx, "guest: link down, set the hardware MAC, link up", 5*time.Second, func() {
		mac := r.hwMAC(ctx, vm, key(8))
		r.logGuest(ctx, vm, "guest-mac", fmt.Sprintf("n=%s; ip link set $n down; ip link set $n address %s; ip link set $n up; echo set $n to %s", g.ifname(), mac, mac))
	})

	g.step(ctx, "Edit: MAC change, manual", settle, edit(func(c *vimtypes.VirtualEthernetCard) {
		c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
		c.MacAddress = macP1
	}))
	g.step(ctx, "guest: unbind and rebind the driver", 8*time.Second, func() {
		r.logGuest(ctx, vm, "guest-rebind", fmt.Sprintf("p=%s; d=$(basename $(readlink /sys/bus/pci/devices/$p/driver)); echo $p > /sys/bus/pci/drivers/$d/unbind; sleep 1; echo $p > /sys/bus/pci/drivers/$d/bind; echo rebound $p to $d", g.pci))
	})

	g.step(ctx, "Edit: MAC change, manual (second)", settle, edit(func(c *vimtypes.VirtualEthernetCard) {
		c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
		c.MacAddress = macP2
	}))
	m := g.markStep(ctx, "guest: reboot")
	g.reboot(ctx, m, true)
	g.report(ctx, m)

	g.step(ctx, "Remove+Add at unit 8: vmxnet3 with a new manual MAC", 15*time.Second, func() {
		g.replace(ctx, key(8), "vmxnet3", macP3)
	})
	g.step(ctx, "Remove+Add at unit 8: e1000e, generated MAC", 15*time.Second, func() {
		g.replace(ctx, key(8), "e1000e", "")
	})
	g.step(ctx, "Edit (e1000e): MAC change, assigned with MAC omitted", settle, edit(func(c *vimtypes.VirtualEthernetCard) {
		c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
		c.MacAddress = ""
	}))
	g.step(ctx, "Edit (e1000e): backing netA -> netB, MAC kept", settle, edit(func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netB) }))
	g.step(ctx, "guest (e1000e): unbind and rebind the driver", 8*time.Second, func() {
		r.logGuest(ctx, vm, "guest-rebind", fmt.Sprintf("p=%s; d=$(basename $(readlink /sys/bus/pci/devices/$p/driver)); echo $p > /sys/bus/pci/drivers/$d/unbind; sleep 1; echo $p > /sys/bus/pci/drivers/$d/bind; echo rebound $p to $d", g.pci))
	})

	return nil
}

// GVM: where does a live MAC Edit take effect, per adapter type? The
// host-side port MAC is recorded outside the harness.
func (r *runner) runGVM(ctx context.Context) error {
	if err := r.startPeer(ctx, r.cfg.netA); err != nil {
		return err
	}

	vm, err := r.clone(ctx, "on", []nicSpec{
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

	r.watchGuest(ctx, vm, "boot", 90*time.Second, guestNICCount(2))

	g := &gvRun{r: r, vm: vm}
	if err := g.setup(ctx); err != nil {
		return err
	}

	key := func() int32 {
		_, cs, _ := r.observe(ctx, vm)
		for _, c := range cs {
			if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == 8 {
				return c.GetVirtualDevice().Key
			}
		}

		return 0
	}

	macEdit := func() {
		r.editCard(ctx, vm, key(), false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
			c.MacAddress = ""
		})
	}

	g.step(ctx, "baseline (vmxnet3)", 3*time.Second, func() {})
	g.step(ctx, "Edit (vmxnet3): MAC change, assigned with MAC omitted", 10*time.Second, macEdit)
	g.step(ctx, "Remove+Add at unit 8: e1000e, generated MAC", 15*time.Second, func() { g.replace(ctx, key(), "e1000e", "") })
	g.step(ctx, "Edit (e1000e): MAC change, assigned with MAC omitted", 10*time.Second, macEdit)

	m := g.markStep(ctx, "guest (e1000e): reboot")
	g.reboot(ctx, m, true)
	g.report(ctx, m)

	m = g.markStep(ctx, "power cycle (e1000e)")
	_ = r.powerOff(ctx, vm)
	_ = r.powerOn(ctx, vm)
	g.reboot(ctx, m, false)
	g.report(ctx, m)

	_ = r.powerOff(ctx, vm)
	r.fetchVMXLog(ctx, vm)

	return nil
}

// GVB: a live Edit that changes backing and MAC together, per adapter
// type, and the same Edit powered off.
func (r *runner) runGVB(ctx context.Context) error {
	if err := r.startPeer(ctx, r.cfg.netA); err != nil {
		return err
	}

	vm, err := r.clone(ctx, "on", []nicSpec{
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

	r.watchGuest(ctx, vm, "boot", 90*time.Second, guestNICCount(2))

	g := &gvRun{r: r, vm: vm}
	if err := g.setup(ctx); err != nil {
		return err
	}

	key := func() int32 {
		_, cs, _ := r.observe(ctx, vm)
		for _, c := range cs {
			if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == 8 {
				return c.GetVirtualDevice().Key
			}
		}

		return 0
	}

	both := func(network, mac string) func() {
		return func() {
			r.editCard(ctx, vm, key(), false, func(c *vimtypes.VirtualEthernetCard) {
				r.setBacking(ctx, c, network)

				if mac == "" {
					c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
					c.MacAddress = ""
				} else {
					c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
					c.MacAddress = mac
				}
			})
		}
	}

	g.step(ctx, "baseline (vmxnet3)", 3*time.Second, func() {})
	g.step(ctx, "Edit (vmxnet3): backing netA -> netB and MAC assigned with MAC omitted", 10*time.Second, both(r.cfg.netB, ""))
	g.step(ctx, "guest: link down, set the hardware MAC, link up", 5*time.Second, func() {
		mac := r.hwMAC(ctx, vm, key())
		r.logGuest(ctx, vm, "guest-mac", fmt.Sprintf("n=%s; ip link set $n down; ip link set $n address %s; ip link set $n up; echo set $n to %s", g.ifname(), mac, mac))
	})
	g.step(ctx, "Edit (vmxnet3): backing netB -> netA and manual MAC", 10*time.Second, both(r.cfg.netA, macP1))
	g.step(ctx, "Remove+Add at unit 8: e1000e, generated MAC", 15*time.Second, func() { g.replace(ctx, key(), "e1000e", "") })
	g.step(ctx, "Edit (e1000e): backing netA -> netB and MAC assigned with MAC omitted", 10*time.Second, both(r.cfg.netB, ""))

	m := g.markStep(ctx, "powered off: Edit (e1000e) backing netB -> netA and manual MAC, then power on")
	_ = r.powerOff(ctx, vm)
	both(r.cfg.netA, macP2)()
	_ = r.powerOn(ctx, vm)
	g.reboot(ctx, m, false)
	g.report(ctx, m)

	_ = r.powerOff(ctx, vm)
	r.fetchVMXLog(ctx, vm)

	return nil
}

// setup finds the test card in the guest, configures it, and starts the
// monitors.
func (g *gvRun) setup(ctx context.Context) error {
	r := g.r

	o, _ := r.logObs(ctx, g.vm, "initial")

	var mac string

	for _, n := range o.NICs {
		if n.Unit == "8" {
			mac = n.MAC
		}
	}

	out, err := r.guestRun(ctx, g.vm, fmt.Sprintf("for i in /sys/class/net/e*; do [ \"$(cat $i/address)\" = %s ] && basename $(readlink $i/device); done", mac))
	if err != nil || out == "" {
		return fmt.Errorf("find the test card %s in the guest: %w (%s)", mac, err, out)
	}

	g.pci = strings.TrimSpace(out)
	r.logf("test card mac=%s pci=%s", mac, g.pci)

	r.logGuest(ctx, g.vm, "os", "cat /etc/os-release | grep PRETTY; uname -r; systemctl --version | head -1")
	g.configure(ctx, "192.0.2.61/24")
	r.logGuest(ctx, g.vm, "monitors", gvMonitors)

	return nil
}

// typeEdit submits an Edit that names the card's key with a different
// concrete adapter type.
func (g *gvRun) typeEdit(ctx context.Context, key int32) {
	_, cs, err := g.r.observe(ctx, g.vm)
	if err != nil {
		return
	}

	old := cardByKey(cs, key)
	if old == nil {
		return
	}

	oc := old.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	nc := &vimtypes.VirtualE1000e{VirtualEthernetCard: *oc}
	g.r.reconfigure(ctx, g.vm, editSpec(nc))
	g.r.logObs(ctx, g.vm, "after")
}

// replace removes the card and adds one of the kind at the same unit.
func (g *gvRun) replace(ctx context.Context, key int32, kind, mac string) {
	r := g.r

	_, cs, err := r.observe(ctx, g.vm)
	if err != nil {
		return
	}

	old := cardByKey(cs, key)
	if old == nil {
		return
	}

	card, err := r.newCard(ctx, nicSpec{kind: kind, network: r.cfg.netA, mac: mac, unit: ptr.To[int32](8)}, -700)
	if err != nil {
		r.logf("new card: %v", err)
		return
	}

	r.reconfigure(ctx, g.vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: old},
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
	}})
	o, _ := r.logObs(ctx, g.vm, "after")

	var newMAC string

	for _, n := range o.NICs {
		if n.Unit == "8" {
			newMAC = n.MAC
		}
	}

	// The replacement should reuse the PCI slot; follow it if it did not.
	time.Sleep(5 * time.Second)

	out, err := r.guestRun(ctx, g.vm, fmt.Sprintf("for i in /sys/class/net/e*; do [ \"$(cat $i/address)\" = %s ] && basename $(readlink $i/device); done", newMAC))
	if out = strings.TrimSpace(out); err == nil && out != "" && out != g.pci {
		r.logf("replacement card moved from pci %s to %s", g.pci, out)
		g.pci = out
		g.configure(ctx, "192.0.2.61/24")
	}
}

// reboot optionally reboots the guest from inside, waits for guest operations to work
// again, and restarts the monitors.
func (g *gvRun) reboot(ctx context.Context, m string, guestReboot bool) {
	r := g.r
	if guestReboot {
		r.logGuest(ctx, g.vm, "guest-reboot", "nohup setsid sh -c 'sleep 2; systemctl reboot' </dev/null >/dev/null 2>&1 & echo rebooting")
	}

	start := time.Now()
	time.Sleep(20 * time.Second)

	for time.Since(start) < 5*time.Minute {
		if out, err := r.guestRun(ctx, g.vm, "cat /proc/uptime"); err == nil {
			r.logf("guest back after %s (uptime %s)", time.Since(start).Round(time.Second), out)
			break
		}

		time.Sleep(5 * time.Second)
	}

	time.Sleep(10 * time.Second)
	r.logGuest(ctx, g.vm, "monitors", gvMonitors)
	_, _ = r.guestRun(ctx, g.vm, fmt.Sprintf(`for f in /root/mon/*.log; do echo "%s $(date +%%s.%%N) after reboot" >> $f; done`, m))
	r.logGuest(ctx, g.vm, "boot-dmesg", `dmesg | grep -i -E "vmxnet3|e1000e|renamed" | head -20`)
	r.logGuest(ctx, g.vm, "boot-net", `networkctl list --no-pager; journalctl -b -u systemd-networkd --no-pager | tail -5`)
}

func (r *runner) hwMAC(ctx context.Context, vm *object.VirtualMachine, key int32) string {
	o, _, err := r.observe(ctx, vm)
	if err != nil {
		return ""
	}

	return nicByKey(o, key).MAC
}

// fetchVMXLog downloads the VM's vmware logs into the experiment directory.
// The VM must be powered off.
func (r *runner) fetchVMXLog(ctx context.Context, vm *object.VirtualMachine) {
	var v mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config.files.logDirectory"}, &v); err != nil {
		r.logf("vmware.log: %v", err)
		return
	}

	var p object.DatastorePath
	if !p.FromString(v.Config.Files.LogDirectory) {
		r.logf("vmware.log: bad path %q", v.Config.Files.LogDirectory)
		return
	}

	// A power cycle rotates the log, so fetch the older ones too.
	for _, name := range []string{"vmware.log", "vmware-1.log", "vmware-2.log"} {
		local := filepath.Join(r.cfg.out, r.exp, name)
		if err := r.ds.DownloadFile(ctx, path.Join(p.Path, name), local, &soap.DefaultDownload); err != nil {
			r.logf("%s: %v", name, err)
			continue
		}

		r.logf("%s saved to %s", name, local)
	}
}

// ---------------------------------------------------------------------------
// GVS: does a live MAC Edit keep traffic when the port accepts MAC changes
// and forged transmits?

func (r *runner) runGVS(ctx context.Context) error {
	ref, ok := r.nets[r.cfg.netA].(*object.DistributedVirtualPortgroup)
	if !ok {
		return fmt.Errorf("%s is not a distributed portgroup", r.cfg.netA)
	}

	var pgA mo.DistributedVirtualPortgroup
	if err := ref.Properties(ctx, ref.Reference(), []string{"config"}, &pgA); err != nil {
		return err
	}

	if s, ok := pgA.Config.DefaultPortConfig.(*vimtypes.VMwareDVSPortSetting); ok {
		if mp := s.MacManagementPolicy; mp != nil {
			r.logf("%s macManagementPolicy: promiscuous=%v macChanges=%v forgedTransmits=%v", r.cfg.netA, ptrStr(mp.AllowPromiscuous), ptrStr(mp.MacChanges), ptrStr(mp.ForgedTransmits))
		}

		if sp := s.SecurityPolicy; sp != nil && sp.MacChanges != nil && sp.ForgedTransmits != nil {
			r.logf("%s securityPolicy: macChanges=%v forgedTransmits=%v", r.cfg.netA, ptrStr(sp.MacChanges.Value), ptrStr(sp.ForgedTransmits.Value))
		}
	}

	dvs := object.NewDistributedVirtualSwitch(r.c.Client, *pgA.Config.DistributedVirtualSwitch)
	name := "nichp-pg-macchg"

	t, err := dvs.AddPortgroup(ctx, []vimtypes.DVPortgroupConfigSpec{{
		Name: name, Type: string(vimtypes.DistributedVirtualPortgroupPortgroupTypeEarlyBinding), NumPorts: 8,
		DefaultPortConfig: &vimtypes.VMwareDVSPortSetting{
			MacManagementPolicy: &vimtypes.DVSMacManagementPolicy{
				AllowPromiscuous: ptr.To(false),
				MacChanges:       ptr.To(true),
				ForgedTransmits:  ptr.To(true),
			},
		},
	}})
	if err == nil {
		_, err = t.WaitForResult(ctx)
	}

	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}

	n, err := r.finder.Network(ctx, name)
	if err != nil {
		return err
	}

	pg := n.(*object.DistributedVirtualPortgroup)
	r.nets[name] = n

	defer destroyPG(ctx, r, pg)

	if err := r.startPeer(ctx, r.cfg.netA); err != nil {
		return err
	}

	vm, err := r.clone(ctx, "on", []nicSpec{
		{network: r.cfg.netA, unit: ptr.To[int32](7)},
		{network: name, unit: ptr.To[int32](8)},
	})
	if err != nil {
		return err
	}

	// The temporary portgroup can only be destroyed once no VM uses it, so
	// this experiment always removes its VMs, even with -keep.
	defer r.cleanup(ctx)

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.watchGuest(ctx, vm, "boot", 90*time.Second, guestNICCount(2))

	g := &gvRun{r: r, vm: vm}
	if err := g.setup(ctx); err != nil {
		return err
	}

	_, cs, _ := r.observe(ctx, vm)

	var k int32

	for _, c := range cs {
		if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == 8 {
			k = c.GetVirtualDevice().Key
		}
	}

	g.step(ctx, "baseline on a portgroup that accepts MAC changes and forged transmits", 3*time.Second, func() {})
	g.step(ctx, "Edit: MAC change, assigned with MAC omitted", 8*time.Second, func() {
		r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) {
			c.AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
			c.MacAddress = ""
		})
	})
	g.step(ctx, "guest: link down/up", 5*time.Second, func() {
		r.logGuest(ctx, vm, "guest-link", fmt.Sprintf("n=%s; ip link set $n down; ip link set $n up; echo bounced $n", g.ifname()))
	})
	g.step(ctx, "Edit: backing to netA (rejects MAC changes), MAC kept", 8*time.Second, func() {
		r.editCard(ctx, vm, k, false, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) })
	})

	return nil
}

func ptrStr(b *bool) string {
	if b == nil {
		return "unset"
	}

	return fmt.Sprint(*b)
}
