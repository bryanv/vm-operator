// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"os/exec"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/object"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// winState reports adapters, addresses, routes, DNS servers, and the values
// that show whether the guest identity changed.
const winState = `$ErrorActionPreference='SilentlyContinue'
Get-NetAdapter | Sort-Object ifIndex | ForEach-Object { $i=$_.ifIndex
 $ip=(Get-NetIPAddress -InterfaceIndex $i -AddressFamily IPv4 | ForEach-Object { "$($_.IPAddress)/$($_.PrefixLength)[$($_.PrefixOrigin)]" }) -join ','
 $gw=(Get-NetRoute -InterfaceIndex $i -DestinationPrefix '0.0.0.0/0').NextHop -join ','
 $dns=(Get-DnsClientServerAddress -InterfaceIndex $i -AddressFamily IPv4).ServerAddresses -join ','
 "$($_.Name) if=$i mac=$($_.MacAddress) $($_.Status) ip=$ip gw=$gw dns=$dns" }
"host=$(hostname) guid=$((Get-ItemProperty HKLM:\SOFTWARE\Microsoft\Cryptography).MachineGuid) boot=$((Get-CimInstance Win32_OperatingSystem).LastBootUpTime.ToString('s'))"
"absent-nics=" + ((Get-PnpDevice -Class Net | Where-Object { $_.Status -eq 'Unknown' }).FriendlyName -join ',')`

// winPing records the time of each reply from the peer, four times a second.
const winPing = `$s='$p=New-Object System.Net.NetworkInformation.Ping; while($true){ try { if($p.Send("192.0.2.250",1000).Status -eq "Success"){ [DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds() | Out-File -Append -Encoding ascii C:\ping.log } } catch {}; Start-Sleep -Milliseconds 250 }'
Remove-Item C:\ping.log -ErrorAction SilentlyContinue
Set-Content C:\ping.ps1 $s
Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine='powershell.exe -ExecutionPolicy Bypass -File C:\ping.ps1'} | Out-Null
'started'`

const winGap = `$m=MARK; $p=0; $g=0; $n=0; foreach($l in Get-Content C:\ping.log){ $t=[int64]$l; if($t -ge $m){ $n++; if($p -and $t-$p -gt $g){$g=$t-$p} }; $p=$t }
$l=[DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()-$p; if($l -gt $g){$g=$l}; "replies=$n longest-gap=$([math]::Round($g/1000,1))s still-down=$(if($l -gt 3000){'yes'}else{'no'})"`

// winProcs lists what the customization engine may have left running.
const winProcs = `Get-CimInstance Win32_Process | Where-Object { $_.CommandLine -match 'cust|imc|deploy|sysprep' -and $_.ProcessId -ne $PID } | ForEach-Object { "$($_.ProcessId) start=$($_.CreationDate.ToString('s')) $($_.CommandLine)" }; "now=$((Get-Date).ToString('s'))"`

func (r *runner) winRun(ctx context.Context, vm *object.VirtualMachine, script string) (string, error) {
	tc, err := r.toolbox(ctx, vm)
	if err != nil {
		return "", err
	}

	tc.GuestFamily = vimtypes.VirtualMachineGuestOsFamilyWindowsGuest

	var raw bytes.Buffer

	_ = binary.Write(&raw, binary.LittleEndian, utf16.Encode([]rune("$ProgressPreference='SilentlyContinue'\n"+script)))

	var out bytes.Buffer

	cmd := &exec.Cmd{
		Path:   "powershell.exe",
		Args:   []string{"-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(raw.Bytes())},
		Stdout: &out,
	}

	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	err = tc.Run(rctx, cmd)

	return strings.TrimSpace(strings.ReplaceAll(out.String(), "\r", "")), err
}

func (r *runner) logWin(ctx context.Context, vm *object.VirtualMachine, label, script string) string {
	var (
		out string
		err error
	)

	for range 5 {
		if out, err = r.winRun(ctx, vm, script); err == nil {
			break
		}

		time.Sleep(5 * time.Second)
	}

	if err != nil {
		r.logf("[%s] guest error: %v", label, err)
	}

	for l := range strings.SplitSeq(out, "\n") {
		r.logf("[%s]   %s", label, l)
	}

	return out
}

// waitWin waits until the guest runs commands under its customized name, then
// lets a pending customization reboot pass.
func (r *runner) waitWin(ctx context.Context, vm *object.VirtualMachine) {
	deadline := time.Now().Add(15 * time.Minute)
	for time.Now().Before(deadline) {
		if out, err := r.winRun(ctx, vm, "hostname"); err == nil && strings.EqualFold(out, "rc-win") {
			break
		}

		time.Sleep(10 * time.Second)
	}

	time.Sleep(45 * time.Second)
}

// runRCWOff applies NIC changes with WindowsFlexPrep at the next power on. The
// second round shows whether the running-guest lock problem also exists here.
func (r *runner) runRCWOff(ctx context.Context, g *rcRun, mac0 string, step func(string, time.Duration, func())) error {
	var err error

	const imcLog = "Get-Content C:\\Windows\\Temp\\vmware-imc\\guestcust.log -Tail 15 -ErrorAction SilentlyContinue; Test-Path C:\\ProgramData\\vmware-customization-lock.lck"

	boot := func(mac, ip string) {
		if err != nil {
			return
		}

		r.watchGuest(ctx, g.vm, "boot", 10*time.Minute, guestHasIP(mac, ip))
		r.waitWin(ctx, g.vm)
		r.logWin(ctx, g.vm, "imc", imcLog)
		r.logWin(ctx, g.vm, "ping", winPing)
	}

	step("hot-add at unit 8 on net-b, no customization", 25*time.Second, func() { g.add(ctx, 8, r.cfg.netB, "") })
	step("power off, WindowsFlexPrep with both NICs, power on", 10*time.Second, func() {
		err = r.offlineFlex(ctx, g.vm, func() {}, func() vimtypes.CustomizationSpec {
			return winSpec(&vimtypes.CustomizationWindowsFlexPrep{}, fixedNIC(mac0, r.addrA(0), rcPeerA), fixedNIC(g.mac(ctx, 8), r.addrB(0), ""))
		})
		boot(g.mac(ctx, 8), r.addrB(0))
	})

	if err != nil {
		return err
	}

	step("power off, remove unit 8, WindowsFlexPrep with a new address for the first NIC, power on", 10*time.Second, func() {
		err = r.offlineFlex(ctx, g.vm, func() { g.remove(ctx, 8) }, func() vimtypes.CustomizationSpec {
			return winSpec(&vimtypes.CustomizationWindowsFlexPrep{}, fixedNIC(mac0, r.addrA(1), rcPeerA))
		})
		boot(mac0, r.addrA(1))
	})

	return err
}

func winSpec(identity vimtypes.BaseCustomizationIdentitySettings, nics ...vimtypes.CustomizationAdapterMapping) vimtypes.CustomizationSpec {
	for i := range nics {
		nics[i].Adapter.DnsServerList = []string{"192.0.2.53"}
	}

	return vimtypes.CustomizationSpec{
		Options:       &vimtypes.CustomizationWinOptions{ChangeSID: true},
		Identity:      identity,
		NicSettingMap: nics,
	}
}

// runRCW is RCG for a Windows guest: Sysprep at first power on, then
// WindowsFlexPrep while running. -rc-mode=nostart skips StartGuestNetwork,
// unlock deletes the engine's stale lock before each retry, tools upgrades
// VMware Tools first and only checks for the stale lock, and off applies
// WindowsFlexPrep at the next power on instead.
func (r *runner) runRCW(ctx context.Context) error {
	vm, err := r.clone(ctx, "w", []nicSpec{{network: r.cfg.netA, unit: new(int32(7))}})
	if err != nil {
		return err
	}

	g := &rcRun{r: r, vm: vm}
	sysprep := &vimtypes.CustomizationSysprep{
		GuiUnattended: vimtypes.CustomizationGuiUnattended{
			Password: &vimtypes.CustomizationPassword{Value: r.cfg.guestPassword, PlainText: true}, TimeZone: 85,
		},
		UserData: vimtypes.CustomizationUserData{
			FullName: "nichp", OrgName: "nichp", ComputerName: &vimtypes.CustomizationFixedName{Name: "rc-win"},
		},
		Identification: vimtypes.CustomizationIdentification{JoinWorkgroup: "WORKGROUP"},
	}

	start := time.Now()

	t, err := vm.Customize(ctx, winSpec(sysprep, fixedNIC("", r.addrA(0), rcPeerA)))
	if err == nil {
		err = t.Wait(ctx)
	}

	r.logf("CustomizeVM Sysprep (powered off): %s", outcome{err: err, duration: time.Since(start)})

	if err != nil {
		return err
	}

	if err := r.powerOn(ctx, vm); err != nil {
		return err
	}

	mac0 := g.mac(ctx, 7)
	r.watchGuest(ctx, vm, "boot", 20*time.Minute, guestHasIP(mac0, r.addrA(0)))

	r.waitWin(ctx, vm)
	r.logWin(ctx, vm, "os", "(Get-CimInstance Win32_OperatingSystem).Caption; & 'C:\\Program Files\\VMware\\VMware Tools\\vmtoolsd.exe' -v; netsh advfirewall set allprofiles state off")

	if r.cfg.rcMode == "tools" {
		start := time.Now()

		t, err := vm.UpgradeTools(ctx, "")
		if err == nil {
			err = t.Wait(ctx)
		}

		r.logf("UpgradeTools: %s", outcome{err: err, duration: time.Since(start)})

		if err != nil {
			return err
		}

		// The upgrade restarts Tools and can restart the guest.
		time.Sleep(2 * time.Minute)
		r.waitWin(ctx, vm)
		r.logWin(ctx, vm, "tools", "& 'C:\\Program Files\\VMware\\VMware Tools\\vmtoolsd.exe' -v; hostname")
	}

	r.logWin(ctx, vm, "ping", winPing)

	step := func(label string, settle time.Duration, fn func()) {
		r.stepf("%s", label)

		mark := r.logWin(ctx, vm, "mark", "[DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()")

		fn()
		time.Sleep(settle)
		r.logWin(ctx, vm, "guest", winState)
		r.logWin(ctx, vm, "eth0-ping", strings.ReplaceAll(winGap, "MARK", mark))
	}

	auth := r.guestAuth()
	// The engine holds a lock in the guest, so on a failure show what still
	// runs there, abort, and try once more.
	flex := func(nics ...vimtypes.CustomizationAdapterMapping) {
		spec := winSpec(&vimtypes.CustomizationWindowsFlexPrep{}, nics...)
		if err := r.customizeGuest(ctx, vm, auth, spec); err == nil || fault.Is(err, &vimtypes.NicSettingMismatch{}) {
			return
		}

		r.logWin(ctx, vm, "procs", winProcs)

		if r.cfg.rcMode == "unlock" {
			// The engine leaves its lock file behind because it is read-only.
			r.logWin(ctx, vm, "unlock", "Remove-Item -Force C:\\ProgramData\\vmware-customization-lock.lck; 'lock removed'")
		} else {
			_ = r.abortCustomization(ctx, vm, auth)
		}

		_ = r.customizeGuest(ctx, vm, auth, spec)
	}
	nic0 := func() vimtypes.CustomizationAdapterMapping { return fixedNIC(mac0, r.addrA(0), rcPeerA) }

	step("baseline after Sysprep", 3*time.Second, func() {})

	if r.cfg.rcMode == "off" {
		return r.runRCWOff(ctx, g, mac0, step)
	}

	if r.cfg.rcMode == "tools" {
		const lock = "Get-Item -Force C:\\ProgramData\\vmware-customization-lock.lck | ForEach-Object { \"$($_.FullName) readonly=$($_.IsReadOnly)\" }; Select-String -Path C:\\ProgramData\\customize.ps1 -Pattern 'Remove-Item' | ForEach-Object { \"$($_.LineNumber): $($_.Line.Trim())\" }"

		step("hot-add at unit 8 on net-b, no customization", 25*time.Second, func() { g.add(ctx, 8, r.cfg.netB, "") })
		step("first WindowsFlexPrep with both NICs", 15*time.Second, func() { flex(nic0(), fixedNIC(g.mac(ctx, 8), r.addrB(0), "")) })
		r.logWin(ctx, vm, "lock", lock)
		step("second WindowsFlexPrep with both NICs, new address", 15*time.Second, func() { flex(nic0(), fixedNIC(g.mac(ctx, 8), r.addrB(1), "")) })
		r.logWin(ctx, vm, "lock", lock)

		return nil
	}

	step("wrong password", time.Second, func() {
		_ = r.customizeGuest(ctx, vm, &vimtypes.NamePasswordAuthentication{Username: "Administrator", Password: "wrong"}, winSpec(&vimtypes.CustomizationWindowsFlexPrep{}, nic0()))
	})
	step("hot-add at unit 8 on net-b, no customization", 25*time.Second, func() { g.add(ctx, 8, r.cfg.netB, "") })
	step("WindowsFlexPrep with only the new NIC", 10*time.Second, func() { flex(fixedNIC(g.mac(ctx, 8), r.addrB(0), "")) })
	step("WindowsFlexPrep with both NICs", 15*time.Second, func() { flex(nic0(), fixedNIC(g.mac(ctx, 8), r.addrB(0), "")) })
	r.logWin(ctx, vm, "procs", winProcs)

	if r.cfg.rcMode != "nostart" {
		step("StartGuestNetwork", 10*time.Second, func() { _ = r.startGuestNetwork(ctx, vm, auth) })
		r.logWin(ctx, vm, "procs", winProcs)
	}

	step("hot-remove unit 8, no customization", 15*time.Second, func() { g.remove(ctx, 8) })
	step("WindowsFlexPrep with the remaining NIC", 15*time.Second, func() { flex(nic0()) })
	step("hot-add at unit 8 on net-b, then at once WindowsFlexPrep with both NICs, new NIC DHCP", 20*time.Second, func() {
		g.add(ctx, 8, r.cfg.netB, "")
		flex(nic0(), dhcpNIC(g.mac(ctx, 8)))
	})
	step("Edit unit 8 to net-a with the MAC kept, then WindowsFlexPrep with a new address", 15*time.Second, func() {
		g.edit(ctx, func(c *vimtypes.VirtualEthernetCard) { r.setBacking(ctx, c, r.cfg.netA) })
		flex(nic0(), fixedNIC(g.mac(ctx, 8), r.addrA(1), ""))
	})
	step("guest reboot", 30*time.Second, func() {
		_ = vm.RebootGuest(ctx)

		time.Sleep(60 * time.Second)

		for range 40 {
			if _, err := r.winRun(ctx, vm, "hostname"); err == nil {
				break
			}

			time.Sleep(5 * time.Second)
		}

		r.logWin(ctx, vm, "ping", winPing)
	})

	step("WindowsFlexPrep with both NICs after the reboot", 15*time.Second, func() {
		flex(nic0(), fixedNIC(g.mac(ctx, 8), r.addrA(2), ""))
	})
	r.logWin(ctx, vm, "engine-files", "Get-ChildItem C:\\Windows\\Temp\\vmware-imc,C:\\Windows\\Temp\\vmware-* -ErrorAction SilentlyContinue | ForEach-Object { \"$($_.FullName) $($_.Length) $($_.LastWriteTime.ToString('s'))\" }; Get-Content C:\\Windows\\Temp\\vmware-imc\\guestcust.log -Tail 60 -ErrorAction SilentlyContinue")

	return nil
}
