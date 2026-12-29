// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/methods"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// The re-customization experiments (R13 / Q10) ask how the guest network can
// be configured after a NIC is hot-added, hot-removed or edited on a running
// VM:
//
//   - RCG walks a LinuxPrep VM through NIC changes and applies each one with
//     GuestCustomizationManager.CustomizeGuest_Task and
//     StartGuestNetwork_Task.
//   - RCE sends the requests that are expected to fail.
//   - RCCI walks a Cloud-Init VM through the same NIC changes, with the
//     guestinfo metadata that VM Operator writes and no guest credentials.
//   - RCW is RCG for a Windows guest, with Sysprep and WindowsFlexPrep.
//
// -rc-mode selects a variant: RCE nopkg; RCCI boot or atomic; RCG off; RCW
// nostart, unlock, tools or off.
//
// They need a peer at 192.0.2.250 on -net-a and at 198.51.100.250 on -net-b,
// with a DHCP server on -net-b.

const (
	rcPeerA = "192.0.2.250"
	rcPeerB = "198.51.100.250"
	rcMask  = "255.255.255.0"
)

// rcState prints links, addresses, routes, DNS, and the network
// configuration files the customization engines write.
const rcState = guestNetState + "; " +
	"echo \"machine-id=$(cat /etc/machine-id) ifindex=$(cat /sys/class/net/e*/ifindex | tr '\\n' ' ')\"; " +
	"ip -br link show type macvlan 2>/dev/null | sed 's/^/macvlan /'; " +
	"echo '-- routes'; ip -4 route; " +
	"echo '-- dns'; (resolvectl dns 2>/dev/null || cat /etc/resolv.conf) | grep -v '^#'; " +
	"for f in /etc/netplan/*.yaml /etc/systemd/network/*.network /etc/systemd/network/*.link /etc/NetworkManager/system-connections/* /etc/sysconfig/network-scripts/ifcfg-*; do " +
	"[ -f \"$f\" ] && echo \"-- $f\" && grep -v -E '^ *#|^ *$' \"$f\"; done; true"

// rcGap reports the longest interruption of the background ping since MARK.
const rcGap = `sed -n 's/^\[\([0-9.]*\)\].*bytes from.*/\1/p' /var/tmp/ping.log | ` +
	`awk -v m=MARK -v t=$(date +%s.%N) '$1>=m{n++; if(p&&$1-p>g)g=$1-p} {p=$1} ` +
	`END{l=t-p; if(l>g)g=l; printf "replies=%d longest-gap=%.1fs still-down=%s\n",n,g,(l>2)?"yes":"no"}'`

type rcRun struct {
	r  *runner
	vm *object.VirtualMachine

	// sections holds the last logged text of each part of rcState, so that
	// only changes are logged.
	sections map[string]string
	mark     string
}

// guestOut runs a script in the guest and returns its output, retrying while
// guest operations are briefly unavailable.
func (g *rcRun) guestOut(ctx context.Context, script string) string {
	var (
		out string
		err error
	)

	for range 5 {
		if out, err = g.r.guestRun(ctx, g.vm, script); err == nil {
			return strings.TrimSpace(out)
		}

		time.Sleep(3 * time.Second)
	}

	return fmt.Sprintf("guest error: %v (%s)", err, out)
}

func (g *rcRun) startPing(ctx context.Context) {
	_ = g.guestOut(ctx, "pkill -x ping; (setsid ping -D -n -O -i 0.2 "+rcPeerA+" >/var/tmp/ping.log 2>&1 </dev/null &) ; sleep 1; tail -1 /var/tmp/ping.log")
}

// step runs fn and reports what the guest looks like after it and how long
// the first NIC's traffic to the peer stopped meanwhile.
func (g *rcRun) step(ctx context.Context, label string, settle time.Duration, fn func()) {
	r := g.r
	r.stepf("%s", label)

	g.mark = g.guestOut(ctx, "date +%s.%N")

	fn()
	time.Sleep(settle)

	r.logObs(ctx, g.vm, "hw")
	g.logState(ctx)
	r.logGuest(ctx, g.vm, "eth0-ping", strings.ReplaceAll(rcGap, "MARK", g.mark))
	r.logGuest(ctx, g.vm, "reach", fmt.Sprintf("for p in %s %s; do ping -n -c 2 -W 1 $p >/dev/null 2>&1 && echo $p ok || echo $p FAIL; done", rcPeerA, rcPeerB))
}

// logState logs the links and addresses, and each other section of rcState
// that changed since it was last logged.
func (g *rcRun) logState(ctx context.Context) {
	if g.sections == nil {
		g.sections = map[string]string{}
	}

	seen := map[string]bool{}

	for i, part := range strings.Split("\n"+g.guestOut(ctx, rcState), "\n-- ") {
		name, body, _ := strings.Cut(part, "\n")
		if i > 0 && g.sections[name] == body {
			seen[name] = true
			continue
		}

		if i > 0 {
			g.r.logf("[guest] {%s} changed", name)

			g.sections[name] = body
			seen[name] = true
		}

		for l := range strings.SplitSeq(body, "\n") {
			g.r.logf("[guest]   %s", l)
		}
	}

	for name := range g.sections {
		if !seen[name] {
			g.r.logf("[guest] {%s} is gone", name)
			delete(g.sections, name)
		}
	}
}

func (g *rcRun) card(ctx context.Context, unit int32) *vimtypes.VirtualEthernetCard {
	_, cs, err := g.r.observe(ctx, g.vm)
	if err != nil {
		return nil
	}

	for _, c := range cs {
		if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == unit {
			return c.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
		}
	}

	return nil
}

func (g *rcRun) mac(ctx context.Context, unit int32) string {
	if c := g.card(ctx, unit); c != nil {
		return c.MacAddress
	}

	return ""
}

func (g *rcRun) add(ctx context.Context, unit int32, network, mac string) {
	card, err := g.r.newCard(ctx, nicSpec{network: network, unit: new(unit), mac: mac}, -500-unit)
	if err != nil {
		g.r.logf("new card: %v", err)
		return
	}

	g.r.reconfigure(ctx, g.vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
	}})
}

func (g *rcRun) remove(ctx context.Context, unit int32) {
	_, cs, err := g.r.observe(ctx, g.vm)
	if err != nil {
		return
	}

	for _, c := range cs {
		if u := c.GetVirtualDevice().UnitNumber; u != nil && *u == unit {
			g.r.reconfigure(ctx, g.vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
				&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: c},
			}})
		}
	}
}

// replaceNIC removes the card and adds a new one at its unit in one task.
func (g *rcRun) replaceNIC(ctx context.Context, unit int32, network string) {
	old := g.card(ctx, unit)
	if old == nil {
		return
	}

	_, cs, err := g.r.observe(ctx, g.vm)
	if err != nil {
		return
	}

	card, err := g.r.newCard(ctx, nicSpec{network: network, unit: new(unit)}, -700)
	if err != nil {
		return
	}

	g.r.reconfigure(ctx, g.vm, vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: cardByKey(cs, old.Key)},
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)},
	}})
}

// edit changes the NIC at unit 8, the one the experiments add.
func (g *rcRun) edit(ctx context.Context, mutate func(*vimtypes.VirtualEthernetCard)) {
	if c := g.card(ctx, 8); c != nil {
		g.r.editCard(ctx, g.vm, c.Key, false, mutate)
	}
}

func (g *rcRun) rebootGuest(ctx context.Context) {
	r := g.r
	before := g.guestOut(ctx, "cat /proc/sys/kernel/random/boot_id")
	_, _ = r.guestRun(ctx, g.vm, "nohup setsid sh -c 'sleep 1; systemctl reboot' </dev/null >/dev/null 2>&1 &")

	start := time.Now()
	for time.Since(start) < 5*time.Minute {
		time.Sleep(5 * time.Second)

		if out, err := r.guestRun(ctx, g.vm, "cat /proc/sys/kernel/random/boot_id"); err == nil && strings.TrimSpace(out) != before {
			r.logf("guest rebooted after %s", time.Since(start).Round(time.Second))
			break
		}
	}

	time.Sleep(20 * time.Second)
	g.startPing(ctx)
}

// ---------------------------------------------------------------------------
// GuestCustomizationManager.

func (r *runner) guestAuth() vimtypes.BaseGuestAuthentication {
	return &vimtypes.NamePasswordAuthentication{Username: r.cfg.guestUser, Password: r.cfg.guestPassword}
}

func (r *runner) waitTask(ctx context.Context, what string, ref vimtypes.ManagedObjectReference, err error, start time.Time) error {
	if err == nil {
		info, werr := object.NewTask(r.c.Client, ref).WaitForResult(ctx)
		err = werr

		if werr == nil && info != nil && info.Result != nil {
			r.logf("%s task result: %#v", what, info.Result)
		}
	}

	r.logf("%s: %s", what, outcome{err: err, duration: time.Since(start)})

	return err
}

func (r *runner) customizeGuest(ctx context.Context, vm *object.VirtualMachine, auth vimtypes.BaseGuestAuthentication, spec vimtypes.CustomizationSpec) error {
	mgr := r.c.ServiceContent.GuestCustomizationManager
	if mgr == nil {
		return errors.New("no guestCustomizationManager")
	}

	macs := make([]string, 0, len(spec.NicSettingMap))
	for _, m := range spec.NicSettingMap {
		s := fmt.Sprintf("%s:%T", m.MacAddress, m.Adapter.Ip)
		if f, ok := m.Adapter.Ip.(*vimtypes.CustomizationFixedIp); ok {
			s = m.MacAddress + "=" + f.IpAddress
		}

		macs = append(macs, s)
	}

	r.logf("CustomizeGuest identity=%T nics=%v dns=%v", spec.Identity, macs, spec.GlobalIPSettings.DnsServerList)

	start := time.Now()
	res, err := methods.CustomizeGuest_Task(ctx, r.c.Client, &vimtypes.CustomizeGuest_Task{This: *mgr, Vm: vm.Reference(), Auth: auth, Spec: spec})

	var ref vimtypes.ManagedObjectReference
	if err == nil {
		ref = res.Returnval
	}

	return r.waitTask(ctx, "CustomizeGuest", ref, err, start)
}

func (r *runner) startGuestNetwork(ctx context.Context, vm *object.VirtualMachine, auth vimtypes.BaseGuestAuthentication) error {
	start := time.Now()
	res, err := methods.StartGuestNetwork_Task(ctx, r.c.Client, &vimtypes.StartGuestNetwork_Task{This: *r.c.ServiceContent.GuestCustomizationManager, Vm: vm.Reference(), Auth: auth})

	var ref vimtypes.ManagedObjectReference
	if err == nil {
		ref = res.Returnval
	}

	return r.waitTask(ctx, "StartGuestNetwork", ref, err, start)
}

func (r *runner) abortCustomization(ctx context.Context, vm *object.VirtualMachine, auth vimtypes.BaseGuestAuthentication) error {
	start := time.Now()
	res, err := methods.AbortCustomization_Task(ctx, r.c.Client, &vimtypes.AbortCustomization_Task{This: *r.c.ServiceContent.GuestCustomizationManager, Vm: vm.Reference(), Auth: auth})

	var ref vimtypes.ManagedObjectReference
	if err == nil {
		ref = res.Returnval
	}

	return r.waitTask(ctx, "AbortCustomization", ref, err, start)
}

// addrA and addrB return the n-th test address of this run on -net-a and
// -net-b. -rc-host keeps overlapping runs apart.
func (r *runner) addrA(n int) string { return fmt.Sprintf("192.0.2.%d", r.cfg.rcHost+n) }

func (r *runner) addrB(n int) string { return fmt.Sprintf("198.51.100.%d", r.cfg.rcHost+n) }

func fixedNIC(mac, ip, gateway string) vimtypes.CustomizationAdapterMapping {
	m := vimtypes.CustomizationAdapterMapping{MacAddress: mac, Adapter: vimtypes.CustomizationIPSettings{
		Ip: &vimtypes.CustomizationFixedIp{IpAddress: ip}, SubnetMask: rcMask,
	}}

	if gateway != "" {
		m.Adapter.Gateway = []string{gateway}
	}

	return m
}

func dhcpNIC(mac string) vimtypes.CustomizationAdapterMapping {
	return vimtypes.CustomizationAdapterMapping{MacAddress: mac, Adapter: vimtypes.CustomizationIPSettings{Ip: &vimtypes.CustomizationDhcpIpGenerator{}}}
}

func flexSpec(nics ...vimtypes.CustomizationAdapterMapping) vimtypes.CustomizationSpec {
	return vimtypes.CustomizationSpec{
		Identity:         &vimtypes.CustomizationLinuxFlexPrep{},
		GlobalIPSettings: vimtypes.CustomizationGlobalIPSettings{DnsServerList: []string{"192.0.2.53"}, DnsSuffixList: []string{"rc.example"}},
		NicSettingMap:    nics,
	}
}

func linuxPrepSpec(host string, nics ...vimtypes.CustomizationAdapterMapping) vimtypes.CustomizationSpec {
	s := flexSpec(nics...)
	s.Identity = &vimtypes.CustomizationLinuxPrep{
		HostName:   &vimtypes.CustomizationFixedName{Name: host},
		Domain:     "rc.example",
		HwClockUTC: vimtypes.NewBool(true),
	}

	return s
}

// bootLinuxPrep clones the base with one NIC and customizes it at first power
// on with LinuxPrep, as VM Operator does.
func (r *runner) bootLinuxPrep(ctx context.Context, suffix string) (*rcRun, error) {
	vm, err := r.clone(ctx, suffix, []nicSpec{{network: r.cfg.netA, unit: new(int32(7))}})
	if err != nil {
		return nil, err
	}

	g := &rcRun{r: r, vm: vm}
	start := time.Now()

	t, err := vm.Customize(ctx, linuxPrepSpec("rc-initial", fixedNIC("", r.addrA(0), rcPeerA)))
	if err == nil {
		err = t.Wait(ctx)
	}

	r.logf("CustomizeVM LinuxPrep (powered off): %s", outcome{err: err, duration: time.Since(start)})

	if err != nil {
		return nil, err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return nil, err
	}

	mac := g.mac(ctx, 7)
	if _, ok := r.watchGuest(ctx, vm, "boot", 4*time.Minute, guestHasIP(mac, r.addrA(0))); !ok {
		r.logf("the initial customization did not set the address")
	}

	if err := r.waitTools(ctx, vm); err != nil {
		return nil, err
	}

	time.Sleep(20 * time.Second)

	if err := r.waitTools(ctx, vm); err != nil {
		return nil, err
	}

	r.logGuest(ctx, vm, "os", "grep PRETTY /etc/os-release; uname -r; hostname; vmtoolsd --version; cloud-init --version 2>&1; cloud-init status 2>&1 | head -1; systemctl is-active cloud-init-hotplugd.socket; tail -3 /var/log/vmware-imc/toolsDeployPkg.log")
	g.startPing(ctx)

	return g, nil
}

// rcMacvlan stacks a macvlan on the first NIC, as container networking does.
const rcMacvlan = `for i in /sys/class/net/e*; do n=$(basename $i); break; done; ` +
	`ip link add mv0 link $n type macvlan && ip link set mv0 up && echo "stacked mv0 on $n"`

// runRCG applies NIC changes to a running LinuxPrep guest. -rc-mode=off applies
// them at the next power on instead.
func (r *runner) runRCG(ctx context.Context) error {
	g, err := r.bootLinuxPrep(ctx, "g")
	if err != nil {
		return err
	}

	if r.cfg.rcMode == "off" {
		return r.runRCGOff(ctx, g)
	}

	auth := r.guestAuth()
	mac0 := g.mac(ctx, 7)
	nic0 := fixedNIC(mac0, r.addrA(0), rcPeerA)

	r.logGuest(ctx, g.vm, "macvlan", rcMacvlan)
	g.step(ctx, "baseline after LinuxPrep, with a macvlan on the first NIC", 2*time.Second, func() {})

	g.step(ctx, "hot-add NIC at unit 8 on net-b, no customization", 15*time.Second, func() { g.add(ctx, 8, r.cfg.netB, "") })
	g.step(ctx, "CustomizeGuest with only the new NIC", 8*time.Second, func() {
		_ = r.customizeGuest(ctx, g.vm, auth, flexSpec(fixedNIC(g.mac(ctx, 8), r.addrB(0), "")))
	})
	g.step(ctx, "StartGuestNetwork", 8*time.Second, func() { _ = r.startGuestNetwork(ctx, g.vm, auth) })
	g.step(ctx, "CustomizeGuest with both NICs", 8*time.Second, func() {
		_ = r.customizeGuest(ctx, g.vm, auth, flexSpec(nic0, fixedNIC(g.mac(ctx, 8), r.addrB(0), "")))
	})
	g.step(ctx, "StartGuestNetwork", 8*time.Second, func() { _ = r.startGuestNetwork(ctx, g.vm, auth) })
	g.step(ctx, "guest reboot", 2*time.Second, func() { g.rebootGuest(ctx) })
	r.logGuest(ctx, g.vm, "hostname", "hostname")

	g.step(ctx, "hot-remove NIC at unit 8, no customization", 8*time.Second, func() { g.remove(ctx, 8) })
	g.step(ctx, "CustomizeGuest with the remaining NIC", 8*time.Second, func() { _ = r.customizeGuest(ctx, g.vm, auth, flexSpec(nic0)) })
	g.step(ctx, "StartGuestNetwork", 8*time.Second, func() { _ = r.startGuestNetwork(ctx, g.vm, auth) })

	g.step(ctx, "hot-add at unit 8 on net-b, then at once CustomizeGuest with both NICs, new NIC DHCP", 15*time.Second, func() {
		g.add(ctx, 8, r.cfg.netB, "")
		_ = r.customizeGuest(ctx, g.vm, auth, flexSpec(nic0, dhcpNIC(g.mac(ctx, 8))))
		_ = r.startGuestNetwork(ctx, g.vm, auth)
	})

	g.step(ctx, "Edit unit 8 to net-a with the MAC kept, then CustomizeGuest with a new address", 10*time.Second, func() {
		g.edit(ctx, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) })
		_ = r.customizeGuest(ctx, g.vm, auth, flexSpec(nic0, fixedNIC(g.mac(ctx, 8), r.addrA(1), "")))
		_ = r.startGuestNetwork(ctx, g.vm, auth)
	})

	g.step(ctx, "disconnect unit 8, then StartGuestNetwork", 8*time.Second, func() {
		g.edit(ctx, func(c *vimtypes.VirtualEthernetCard) { c.Connectable.Connected = false })
		_ = r.startGuestNetwork(ctx, g.vm, auth)
	})

	r.logGuest(ctx, g.vm, "engine-log", "tail -c 60000 /var/log/vmware-gosc/instant_clone_customization.log | grep -v DEBUG | tail -150")
	r.logGuest(ctx, g.vm, "leftovers", "ls -la /usr/lib/vmware-gosc | grep -v -E '\\.pm|\\.pl|\\.sh|\\.awk'; ls /etc/netplan /etc/NetworkManager/system-connections /etc/sysconfig/network-scripts 2>/dev/null")

	return nil
}

// runRCE sends requests that are expected to fail.
func (r *runner) runRCE(ctx context.Context) error {
	g, err := r.bootLinuxPrep(ctx, "e")
	if err != nil {
		return err
	}

	auth := r.guestAuth()
	vm := g.vm
	nic0 := fixedNIC(g.mac(ctx, 7), r.addrA(0), rcPeerA)

	try := func(label string, fn func()) {
		r.stepf("%s", label)
		fn()
		r.logGuest(ctx, vm, "eth", "ip -br -4 a; hostname")
	}

	// Does the guest need the engine package at all?
	if r.cfg.rcMode == "nopkg" {
		find := "ls -la /usr/lib/vmware-gosc /root/.gosc* 2>&1; find / -xdev -iname '*gosc*' -not -path '/proc/*' 2>/dev/null | head -20"

		r.logGuest(ctx, vm, "purge", "if command -v dpkg >/dev/null; then dpkg -P $(dpkg-query -W -f '${Package}\n' | grep -i gosc); else rpm -e $(rpm -qa | grep -i gosc); fi 2>&1; rm -rf /usr/lib/vmware-gosc /root/.gosc*; "+find)
		g.add(ctx, 8, r.cfg.netB, "")
		time.Sleep(20 * time.Second)

		nic1 := fixedNIC(g.mac(ctx, 8), r.addrB(0), "")

		try("no engine package: CustomizeGuest", func() { _ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1)) })
		try("no engine package: StartGuestNetwork", func() { _ = r.startGuestNetwork(ctx, vm, auth) })
		r.logGuest(ctx, vm, "after", find+"; tail -c 6000 /var/log/vmware-gosc/instant_clone_customization.log | grep -v DEBUG | tail -30")

		return nil
	}

	try("wrong password", func() {
		_ = r.customizeGuest(ctx, vm, &vimtypes.NamePasswordAuthentication{Username: "root", Password: "wrong"}, flexSpec(nic0))
	})
	r.logGuest(ctx, vm, "user", "id plain 2>/dev/null || useradd -m plain; echo plain:"+r.cfg.guestPassword+" | chpasswd && echo created")
	try("non-root user", func() {
		_ = r.customizeGuest(ctx, vm, &vimtypes.NamePasswordAuthentication{Username: "plain", Password: r.cfg.guestPassword}, flexSpec(nic0))
	})
	try("abort with nothing running", func() { _ = r.abortCustomization(ctx, vm, auth) })
	try("a MAC the VM does not have", func() {
		_ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, fixedNIC("00:50:56:3f:ff:01", r.addrB(0), "")))
	})

	g.add(ctx, 8, r.cfg.netB, "")
	time.Sleep(10 * time.Second)

	nic1 := fixedNIC(g.mac(ctx, 8), r.addrB(0), "")

	try("one mapping without a MAC, two NICs", func() { _ = r.customizeGuest(ctx, vm, auth, flexSpec(fixedNIC("", r.addrA(0), rcPeerA))) })
	try("mappings in the reverse of PCI order", func() { _ = r.customizeGuest(ctx, vm, auth, flexSpec(nic1, nic0)) })
	try("LinuxPrep identity on a running VM", func() { _ = r.customizeGuest(ctx, vm, auth, linuxPrepSpec("rc-renamed", nic0, nic1)) })
	try("two CustomizeGuest calls at once", func() {
		done := make(chan struct{})

		go func() {
			defer close(done)

			_ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1))
		}()

		time.Sleep(700 * time.Millisecond)

		_ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1))

		<-done
	})
	try("ReconfigVM while CustomizeGuest runs", func() {
		done := make(chan struct{})

		go func() {
			defer close(done)

			_ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1))
		}()

		time.Sleep(700 * time.Millisecond)
		g.add(ctx, 9, r.cfg.netB, "")

		<-done
	})
	try("CustomizeVM_Task with FlexPrep on the running VM", func() {
		start := time.Now()

		t, err := vm.Customize(ctx, flexSpec(nic0, nic1))
		if err == nil {
			err = t.Wait(ctx)
		}

		r.logf("CustomizeVM: %s", outcome{err: err, duration: time.Since(start)})
	})

	// The add above restarts nothing in the guest, but guest operations can be
	// unavailable for a moment after it. Go back to two NICs first.
	time.Sleep(20 * time.Second)
	g.remove(ctx, 9)
	time.Sleep(20 * time.Second)

	try("engine package removed", func() {
		r.logGuest(ctx, vm, "mv", "mv /usr/lib/vmware-gosc /usr/lib/vmware-gosc.off && echo moved")
		_ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1))
		r.logGuest(ctx, vm, "mv", "mv /usr/lib/vmware-gosc.off /usr/lib/vmware-gosc && echo restored")
	})
	try("retry after the failures", func() { _ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1)) })

	r.logGuest(ctx, vm, "engine-log", "tail -c 60000 /var/log/vmware-gosc/instant_clone_customization.log | grep -v DEBUG | tail -120")

	r.stepf("powered off: CustomizeGuest, then CustomizeVM_Task with FlexPrep")

	if err := r.shutdown(ctx, vm); err != nil {
		return err
	}

	_ = r.customizeGuest(ctx, vm, auth, flexSpec(nic0, nic1))
	start := time.Now()

	t, err := vm.Customize(ctx, vimtypes.CustomizationSpec{
		Identity: &vimtypes.CustomizationLinuxFlexPrep{},
		NicSettingMap: []vimtypes.CustomizationAdapterMapping{
			fixedNIC("", r.addrA(5), rcPeerA), fixedNIC("", r.addrB(5), ""), fixedNIC("", r.addrB(6), ""),
		},
	})
	if err == nil {
		err = t.Wait(ctx)
	}

	r.logf("CustomizeVM FlexPrep powered off: %s", outcome{err: err, duration: time.Since(start)})

	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	r.watchGuest(ctx, vm, "boot", 3*time.Minute, guestHasIP(g.mac(ctx, 7), r.addrA(5)))

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.logGuest(ctx, vm, "guest", "hostname; "+rcState)

	return nil
}

// ---------------------------------------------------------------------------
// Cloud-Init.

// rcHotplugLog prints what the hotplug hook did since MARK.
const rcHotplugLog = `journalctl -b -u cloud-init-hotplugd.service --since @MARK --no-pager -o short-precise 2>/dev/null | ` +
	`grep -E "args=|Failed|RuntimeError|Finished" | cut -c1-200 | tail -8; ` +
	`sed "s/ /T/" /var/log/cloud-init.log | awk -v s=$(date -u -d @MARK +%Y-%m-%dT%H:%M:%S) "substr(\$1,1,19)>=s" | ` +
	`grep -E "update attempt|Failed to detect|Applying config|activator|Running command .*(netplan|networkctl|ip.,)|Exiting" | cut -c1-200 | tail -25`

type ciNIC struct {
	name, mac, cidr, gateway string
	dhcp                     bool
}

// ciMetadata builds the metadata document VM Operator writes.
func ciMetadata(instance string, nics ...ciNIC) string {
	var b strings.Builder

	fmt.Fprintf(&b, "instance-id: %s\nlocal-hostname: rc-ci\nhostname: rc-ci\nnetwork:\n  version: 2\n  ethernets:\n", instance)

	for _, n := range nics {
		fmt.Fprintf(&b, "    %s:\n      match:\n        macaddress: \"%s\"\n      set-name: %s\n      dhcp4: %v\n      dhcp6: false\n      accept-ra: false\n", n.name, n.mac, n.name, n.dhcp)

		if n.cidr != "" {
			fmt.Fprintf(&b, "      addresses:\n      - %s\n", n.cidr)
		}

		if n.gateway != "" {
			fmt.Fprintf(&b, "      gateway4: %s\n", n.gateway)
		}

		b.WriteString("      nameservers:\n        addresses:\n        - 192.0.2.53\n")
	}

	return b.String()
}

func metadataOptions(md string) []vimtypes.BaseOptionValue {
	return []vimtypes.BaseOptionValue{
		&vimtypes.OptionValue{Key: "guestinfo.metadata", Value: base64.StdEncoding.EncodeToString([]byte(md))},
		&vimtypes.OptionValue{Key: "guestinfo.metadata.encoding", Value: "base64"},
	}
}

func (g *rcRun) setMetadata(ctx context.Context, md, ud string) {
	b64 := base64.StdEncoding.EncodeToString
	spec := vimtypes.VirtualMachineConfigSpec{ExtraConfig: metadataOptions(md)}

	if ud != "" {
		spec.ExtraConfig = append(spec.ExtraConfig,
			&vimtypes.OptionValue{Key: "guestinfo.userdata", Value: b64([]byte(ud))},
			&vimtypes.OptionValue{Key: "guestinfo.userdata.encoding", Value: "base64"})
	}

	t, err := g.vm.Reconfigure(ctx, spec)
	if err == nil {
		err = t.Wait(ctx)
	}

	g.r.logf("guestinfo metadata updated: err=%v", err)
}

func (g *rcRun) hotplugLog(ctx context.Context) {
	g.r.logGuest(ctx, g.vm, "ci-hotplug", strings.ReplaceAll(rcHotplugLog, "MARK", strings.Split(g.mark, ".")[0]))
}

// atomicMetadata sends the metadata and the NIC change in one ReconfigVM, as
// VM Operator would if it knew the MAC in advance.
func (g *rcRun) atomicMetadata(ctx context.Context, instance string, eth0 ciNIC) error {
	r := g.r
	change := func(mac, cidr string, replace bool) error {
		card, err := r.newCard(ctx, nicSpec{network: r.cfg.netB, unit: new(int32(8)), mac: mac}, -508)
		if err != nil {
			return err
		}

		spec := vimtypes.VirtualMachineConfigSpec{
			ExtraConfig: metadataOptions(ciMetadata(instance, eth0, ciNIC{name: "eth1", mac: mac, cidr: cidr})),
		}

		if replace {
			_, cs, err := r.observe(ctx, g.vm)
			if err != nil {
				return err
			}

			old := g.card(ctx, 8)
			if old == nil {
				return errors.New("no NIC at unit 8 to replace")
			}

			spec.DeviceChange = append(spec.DeviceChange,
				&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: cardByKey(cs, old.Key)})
		}

		spec.DeviceChange = append(spec.DeviceChange,
			&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: card.(vimtypes.BaseVirtualDevice)})

		r.reconfigure(ctx, g.vm, spec)

		return nil
	}

	var err error

	g.step(ctx, "one ReconfigVM: metadata and hot-add at unit 8 (manual MAC)", 25*time.Second, func() {
		err = change("00:50:56:3a:00:28", r.addrB(0)+"/24", false)
	})
	g.hotplugLog(ctx)

	if err != nil {
		return err
	}

	g.step(ctx, "one ReconfigVM: metadata and Remove+Add at unit 8 (new manual MAC, new address)", 25*time.Second, func() {
		err = change("00:50:56:3a:00:29", r.addrB(1)+"/24", true)
	})
	g.hotplugLog(ctx)

	if err != nil {
		return err
	}

	g.step(ctx, "guest reboot", 5*time.Second, func() { g.rebootGuest(ctx) })

	return nil
}

// offlineFlex shuts the VM down, optionally changes its NICs, applies the spec
// with CustomizeVM_Task, which takes no guest credentials, and powers it on.
func (r *runner) offlineFlex(ctx context.Context, vm *object.VirtualMachine, change func(), spec func() vimtypes.CustomizationSpec) error {
	if err := r.shutdown(ctx, vm); err != nil {
		return err
	}

	change()

	start := time.Now()

	t, err := vm.Customize(ctx, spec())
	if err == nil {
		err = t.Wait(ctx)
	}

	r.logf("CustomizeVM FlexPrep powered off: %s", outcome{err: err, duration: time.Since(start)})

	if err != nil {
		return err
	}

	return r.powerOn(ctx, vm)
}

// runRCGOff applies NIC changes to a LinuxPrep guest with a FlexPrep identity
// at the next power on.
func (r *runner) runRCGOff(ctx context.Context, g *rcRun) error {
	var err error

	mac0 := g.mac(ctx, 7)
	nic0 := fixedNIC(mac0, r.addrA(0), rcPeerA)
	boot := func(mac, ip string) {
		if err != nil {
			return
		}

		r.watchGuest(ctx, g.vm, "boot", 4*time.Minute, guestHasIP(mac, ip))

		if err = r.waitTools(ctx, g.vm); err == nil {
			time.Sleep(20 * time.Second)
			r.logGuest(ctx, g.vm, "hostname", "hostname; tail -3 /var/log/vmware-imc/toolsDeployPkg.log")
			g.startPing(ctx)
		}
	}

	g.step(ctx, "baseline", 2*time.Second, func() {})
	g.step(ctx, "hot-add at unit 8, no customization", 15*time.Second, func() { g.add(ctx, 8, r.cfg.netB, "") })
	g.step(ctx, "power off, FlexPrep with both NICs, power on", 5*time.Second, func() {
		err = r.offlineFlex(ctx, g.vm, func() {}, func() vimtypes.CustomizationSpec {
			return flexSpec(nic0, fixedNIC(g.mac(ctx, 8), r.addrB(0), ""))
		})
		boot(g.mac(ctx, 8), r.addrB(0))
	})

	if err != nil {
		return err
	}

	g.step(ctx, "power off, remove unit 8, FlexPrep with a new address for the first NIC, power on", 5*time.Second, func() {
		err = r.offlineFlex(ctx, g.vm, func() { g.remove(ctx, 8) }, func() vimtypes.CustomizationSpec {
			return flexSpec(fixedNIC(mac0, r.addrA(1), rcPeerA))
		})
		boot(mac0, r.addrA(1))
	})

	return err
}

// runRCCI applies NIC changes to a running Cloud-Init guest. -rc-mode=boot
// enables network updates on every boot through user data. -rc-mode=atomic
// sends the metadata in the same ReconfigVM as the NIC change.
func (r *runner) runRCCI(ctx context.Context) error {
	vm, err := r.clone(ctx, "ci", []nicSpec{{network: r.cfg.netA, unit: new(int32(7))}})
	if err != nil {
		return err
	}

	g := &rcRun{r: r, vm: vm}
	instance := fmt.Sprintf("rc-%d", time.Now().Unix())
	eth0 := ciNIC{name: "eth0", mac: g.mac(ctx, 7), cidr: r.addrA(0) + "/24", gateway: rcPeerA}

	ud := "#cloud-config\ndisable_root: false\n"
	if r.cfg.rcMode == "boot" {
		ud += "updates:\n  network:\n    when: [boot-new-instance, boot, hotplug]\n"
	}

	g.setMetadata(ctx, ciMetadata(instance, eth0), ud)

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	r.watchGuest(ctx, vm, "boot", 3*time.Minute, guestHasIP(eth0.mac, r.addrA(0)))

	if err := r.waitTools(ctx, vm); err != nil {
		return err
	}

	r.logGuest(ctx, vm, "ci", "timeout 120 cloud-init status --wait; grep PRETTY /etc/os-release; cloud-init --version 2>&1; systemctl is-active cloud-init-hotplugd.socket; cat /etc/udev/rules.d/*hotplug*rules; cloud-init devel hotplug-hook -s net query 2>&1 | tail -1")
	g.startPing(ctx)

	g.step(ctx, "baseline", 2*time.Second, func() {})

	if r.cfg.rcMode == "atomic" {
		return g.atomicMetadata(ctx, instance, eth0)
	}

	const manual = "00:50:56:3a:00:18"

	g.step(ctx, "metadata first (manual MAC), then hot-add at unit 8 on net-b", 20*time.Second, func() {
		g.setMetadata(ctx, ciMetadata(instance, eth0, ciNIC{name: "eth1", mac: manual, cidr: r.addrB(0) + "/24"}), "")
		g.add(ctx, 8, r.cfg.netB, manual)
	})
	g.hotplugLog(ctx)

	g.step(ctx, "hot-remove unit 8, then metadata without it", 15*time.Second, func() {
		g.remove(ctx, 8)
		g.setMetadata(ctx, ciMetadata(instance, eth0), "")
	})
	g.hotplugLog(ctx)

	var eth1 ciNIC

	g.step(ctx, "hot-add at unit 8 (generated MAC), then metadata at once", 30*time.Second, func() {
		g.add(ctx, 8, r.cfg.netB, "")
		eth1 = ciNIC{name: "eth1", mac: g.mac(ctx, 8), cidr: r.addrB(1) + "/24"}
		g.setMetadata(ctx, ciMetadata(instance, eth0, eth1), "")
	})
	g.hotplugLog(ctx)

	g.step(ctx, "Edit unit 8 to net-a (MAC kept), then metadata with a new address", 20*time.Second, func() {
		g.edit(ctx, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) })
		eth1.cidr = r.addrA(2) + "/24"
		g.setMetadata(ctx, ciMetadata(instance, eth0, eth1), "")
	})
	g.hotplugLog(ctx)

	g.step(ctx, "networkctl reload in the guest", 8*time.Second, func() { r.logGuest(ctx, g.vm, "reload", "networkctl reload; echo rc=$?") })

	g.step(ctx, "Remove+Add at unit 8 on net-b in one task (generated MAC), then metadata", 25*time.Second, func() {
		g.replaceNIC(ctx, 8, r.cfg.netB)
		eth1 = ciNIC{name: "eth1", mac: g.mac(ctx, 8), cidr: r.addrB(4) + "/24"}
		g.setMetadata(ctx, ciMetadata(instance, eth0, eth1), "")
	})
	g.hotplugLog(ctx)

	var eth2 ciNIC

	g.step(ctx, "hot-add at unit 9 on net-b, metadata 30s later", 45*time.Second, func() {
		g.add(ctx, 9, r.cfg.netB, "")
		time.Sleep(30 * time.Second)

		eth2 = ciNIC{name: "eth2", mac: g.mac(ctx, 9), dhcp: true}
		g.setMetadata(ctx, ciMetadata(instance, eth0, eth1, eth2), "")
	})
	g.hotplugLog(ctx)

	g.step(ctx, "guest reboot with the same instance ID", 5*time.Second, func() { g.rebootGuest(ctx) })

	g.step(ctx, "hot-add at unit 10 on net-b with metadata at once (does it repair the earlier ones?)", 35*time.Second, func() {
		g.add(ctx, 10, r.cfg.netB, "")
		g.setMetadata(ctx, ciMetadata(instance, eth0, eth1, eth2, ciNIC{name: "eth3", mac: g.mac(ctx, 10), cidr: r.addrB(3) + "/24"}), "")
	})
	g.hotplugLog(ctx)

	out := g.guestOut(ctx, "cat /var/log/cloud-init.log | gzip -c | base64 -w0")
	if b, err := base64.StdEncoding.DecodeString(out); err == nil {
		_ = os.WriteFile(filepath.Join(r.cfg.out, r.exp, "cloud-init.log.gz"), b, 0o600)
	}

	return nil
}
