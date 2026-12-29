# Re-customizing the guest network after NIC hot-plug (R13 / Q10)

Findings from the `RCG`, `RCE`, `RCCI` and `RCW` experiments in this directory, run 2026-12-28 and 2026-12-29 against vCenter 9.2.0 (API 9.1.2.0) with VDS portgroups. A condensed version is in the "R13 / Q10" results of spec 021's `research.md`, on the `bryanv/network-interface-hotplug-impl` branch.

## Short answer

- **Cloud-Init can do it without guest credentials, but only on hot-add and only with cloud-init 25.2 or later.** It worked unmodified on Ubuntu 24.04 (26.2). Photon needs a newer package and two fixes. AlmaLinux 9 ships 24.4, which is too old.
- **GOSC (`CustomizeGuest_Task`) works on a running Ubuntu 24.04 and AlmaLinux 9 VM, for add, remove and edit.** It needs root credentials for the guest and has side effects beyond the network. Photon is rejected.
- **On Windows the first `CustomizeGuest_Task` works and every later one fails**, because of a bug in the script vCenter runs in the guest. It also happens with current VMware Tools (13.2.0).
- **FlexPrep on a powered-off VM (`CustomizeVM_Task`) works on Ubuntu, AlmaLinux and Windows without guest credentials.** It applies the network settings at the next power-on and keeps the guest's identity.

## GOSC

| Guest | Result |
|---|---|
| Ubuntu 24.04 | Works. With cloud-init disabled the address was applied by `CustomizeGuest` alone. With cloud-init active the new NIC stayed down until `StartGuestNetwork`, then kept its address over a reboot. Remove, DHCP and edit also worked that way. Always call both. |
| AlmaLinux 9.9 | Works, but the new address is applied only after `StartGuestNetwork`, which took 1 to 34 s. |
| Photon 5 | `CustomizeGuest` and `StartGuestNetwork` fail with code 255; engine log: "Unsupported Guest OS distribution". LinuxPrep at power-on works. |
| Windows Server 2022 (Tools 10.3.10 and 13.2.0) | First call works; later calls fail with `CustomizationAcquireLock`. |

- **The spec must list every NIC.** Listing only the new one fails with `NicSettingMismatch`, on Linux and Windows. Mapping order does not matter when MACs are given.
- **Hot-remove cleans nothing up in the guest.** The next `CustomizeGuest` rewrites the configuration with exactly the NICs given. Settings survive a reboot.
- **Interruption of the existing NIC is short:** longest gap in pings from the guest was 0.4 s on Ubuntu (3.3 s in one run on a busy host), 0.6 s on AlmaLinux and about 3.6 s on Windows.
- **Side effects on Linux, on each call:** `/etc/machine-id` changes and every NIC is detached from and reattached to its driver. Interface indexes change and a macvlan stacked on a NIC is destroyed and not restored. This would break container or CNI interfaces stacked on a NIC. The Windows MachineGuid did not change.
- **The engine package did not need to be pre-installed.** With the package removed from AlmaLinux and Ubuntu and `/usr/lib/vmware-gosc` absent, `CustomizeGuest` and `StartGuestNetwork` still succeeded. vCenter appears to upload the engine: a non-root user fails with `CannotAccessFile` on `/root/.gosc_linux_gce.zip`. This contradicts what we were told and should be confirmed with the GOSC team.
- **StartGuestNetwork does not reconnect a disconnected NIC.**
- **Errors:** wrong password is `InvalidGuestLogin`. Of two concurrent calls, one succeeds and the other times out after 65 to 73 s. A ReconfigVM during `CustomizeGuest` succeeded once and once caused `GuestOperationsUnavailable`; the same transient fault was seen right after a hot-add, so it should be retried. A LinuxPrep identity is accepted on a running VM and renames the host.
- **Powered off:** `CustomizeGuest` fails with `InvalidPowerState`, but `CustomizeVM_Task` with a FlexPrep identity succeeds without guest credentials, applies all NICs at the next boot and keeps the hostname.
- **LinuxPrep can be silently handed to cloud-init.** AlmaLinux ships `disable_vmware_customization: false`; with cloud-init installed but disabled, LinuxPrep reported success, did nothing, and left the NIC disconnected.

### The Windows lock

`C:\ProgramData\customize.ps1` creates `vmware-customization-lock.lck`, marks it read-only, and later deletes it with `Remove-Item` without `-Force`. That fails on a read-only file (checked in the guest), so the lock outlives a successful run. `AbortCustomization` times out after 61 s and does not clear it. Neither a reboot nor the script's 10-minute stale-lock rule helped. Skipping `StartGuestNetwork` makes no difference. Upgrading Tools from 10.3.10 to 13.2.0 did not help (`win-tools`): the lock was still there and read-only after the first successful call, and the second call failed. The faulty `Remove-Item -Path $LOCK_FILE` is at lines 1007, 1119 and 1181 of the script. Worth a bug against GOSC. With the lock deleted (`Remove-Item -Force`) and the call retried, `CustomizeGuest` succeeded every time (`win5`): after a hot-remove, for a hot-add with DHCP, for an edit with a new address, and after a guest reboot. The addresses set before the reboot survived it. So the lock is what blocks later calls.

### At the next power-on: FlexPrep with `CustomizeVM_Task`

This path needs no guest credentials and did not hit the Windows lock. It worked on every guest tried:

| Guest | Tested |
|---|---|
| Ubuntu 24.04 | One round, all NICs applied, hostname kept |
| AlmaLinux 9.9 (`alma-off`) | Two rounds: hot-add then power-off; remove plus a new address for the first NIC |
| Windows Server 2022 (`win-off`) | The same two rounds |

- The NICs got exactly the settings in the spec. On AlmaLinux the removed NIC's configuration file was deleted.
- Hostname, `/etc/machine-id` (AlmaLinux) and MachineGuid (Windows) did not change, unlike the running-guest call on Linux.
- AlmaLinux restarted once by itself during that boot, so the address was reported about 80 s after power-on. Windows reported it after 53 to 56 s with no extra restart seen.
- The AlmaLinux run had cloud-init's VMware customization turned off (`nodelegate` snapshot). With the shipped setting, FlexPrep may be handed to cloud-init and lost, as LinuxPrep was. That was not tested.

## Cloud-Init (DataSourceVMware)

| Guest | cloud-init | Hot-add result |
|---|---|---|
| Ubuntu 24.04 | 26.2 | Works as shipped, about 1 to 5 s |
| Photon 5, stock image | 23.1.1 | No hook; the NIC gets DHCP from `99-dhcp-en.network` |
| Photon 5, updated packages | 26.2-8 | No hook: `cloud-init-hotplugd.socket` is disabled by the package, although `hotplug-hook query` says "enabled" |
| Photon 5, updated, socket enabled | 26.2-8 | The hook writes the right file but does not reload networkd, so the NIC keeps DHCP until `networkctl reload` or a reboot |
| AlmaLinux 9.9 | 24.4 | No hook; NetworkManager gives the NIC DHCP |

- **Timing:** the hook retries for about 19 s after the add. Metadata written before the add, in the same ReconfigVM as the add, or right after it, worked. Metadata written 30 s later was missed.
- **One ReconfigVM can carry both** (`noble-atomic`, Ubuntu). Metadata plus Add, and metadata plus Remove+Add at the same unit with a new MAC, each configured the NIC on the hook's first attempt, with no interruption of the first NIC, and survived a reboot. The MAC must be known in advance, so this fits NICs whose MAC is set by the provider.
- **A missed add is not repaired by a reboot** with the same instance ID by default. It was repaired by a later successful hot-add, which re-renders every NIC, or by a reboot when user data allows boot-time network updates (the `-rc-mode boot` variant).
- **Edit does nothing.** Changing the backing of an existing NIC raises no event in the guest, so new metadata is ignored. Remove+Add in one ReconfigVM with a new MAC does trigger the hook.
- **Hot-remove does nothing.** The old stanza stays in the guest until the next hot-add.
- The hook covers e1000, e1000e, vlance, vmxnet2, vmxnet3 and vrdma, but not SR-IOV (from the udev rule, not tested).

The `boot` variant sends this user data:

```go
if r.cfg.rcMode == "boot" {
		ud += "updates:\n  network:\n    when: [boot-new-instance, boot, hotplug]\n"
	}
```

## Recommendations for VM Operator

1. Use Cloud-Init hotplug as the supported path for running VMs. When the MAC is known, put the metadata in the same ReconfigVM as the add, which leaves no window in between. Otherwise write it immediately after the add task returns.
2. For Cloud-Init VMs, replace the NIC (Remove+Add with a new MAC) when an edit changes its guest network settings.
3. Do not run `CustomizeGuest_Task` automatically. VM Operator has no root credentials for the guest, and the machine-id and driver side effects are too invasive. For LinuxPrep and Sysprep VMs, document that the guest needs manual setup, or apply FlexPrep with `CustomizeVM_Task` while the VM is powered off. The latter needs no guest credentials and is proven on Ubuntu, AlmaLinux and Windows. Spec 021 (G15) already re-runs LinuxPrep or Sysprep at the next start; FlexPrep would be a lighter alternative that keeps the guest's identity.
4. Ask the Photon owners to enable the hotplug socket and reload networkd, and update the image to cloud-init 25.2 or later.

## Limits

- Only user name and password authentication was tried for the guest. Other `GuestAuthentication` forms were not.
- One run per case in most places, all with VMXNET3 on VDS. No NSX, SR-IOV or IPv6.
- An early pass used one address in three VMs at once. Its ping results were discarded; only its configuration results were used.
- The first `alma-ci` run read a leftover NoCloud seed ISO and is invalid. Use `alma-ci2`.
- The later runs shared a busy host, so their durations are pessimistic.
