# Network Reconciliation Research

## Repository findings

Findings refer to the checkout inspected on 2026-10-18 and re-verified on 2026-10-19 against `2337d5e73`; the flexible-customization facts were added on 2026-10-20, which includes the spec 008 API commit `3bff55da6` (#2002). Proposed behavior is in [plan.md](./plan.md); the items below describe the code and existing design constraints that motivate it.

| Area | Evidence | Implication |
|---|---|---|
| Volume context | `pkg/providers/vsphere/vmprovider_vm.go`: `getVolumeInfo`; `pkg/util/volumes/volumes_util.go`: `VolumeInfo`, `WithContext`, `FromContext` | A per-pass observation in context is established practice. NIC identity semantics still differ from disk placement semantics. |
| Update preparation | `session/session_vm_update.go`: `reconcilePoweredOffOrPoweredOnVM` returns on `reconcileNetworkInterfaces` error before hardware reconfiguration | One pending provider currently blocks independent config work in that path. |
| Pending is a terminal error | `network/network.go`: `ErrNetworkInterfaceNotReady` is `pkgerr.NoRequeueErrorf`; errors are joined and wrapped, so `pkgerr.IsNoRequeueError` still matches. `vmprovider_vm.go:updateVirtualMachine` returns at step 10 for any NoRequeue config error; its `IsOnToOff` escape only applies to ordinary errors | A pending interface also skips `reconcilePowerState`, so a requested power-off and snapshot create wait for networking. Recovery depends on provider CR watches; the result is a `TerminalError`, not a retry. G2/AC3 fix this baseline. |
| Other provider waits | NCP ready-without-`ProviderStatus` returns `NoRequeueNoErr` (silent stop); VPC ready-without-`LogicalSwitchUUID` and a missing network `APIVersion` return `NoRequeueErrorf` | Map each to an explicit Pending/Failed outcome with a reason; none of them may silently stop the pass. |
| Update provider reads | `network/network.go`: `CreateAndWaitForNetworkInterfaces` and provider-specific polling helpers | Update collection aggregates errors but discards all devices on any error. Each not-ready CR is polled for up to `RetryTimeout` (15s), one interface after another, on the reconcile worker. Replace with complete per-interface outcomes and rely on the existing CR watches. |
| Create provider reads | `network/network.go`: `CreateNetworkDevices`; provider `vmCreateDoNetworking` | Create already ensures all CRs before collecting results, but still requires all to be ready. Preserve create prerequisites. |
| Mixed desired/observed state | `network/network.go`: `Device.EthCard`, `EthCardKey`, `MacAddress`; `network/reconcile.go`: `ReconcileNetworkInterfaces` | Matching currently writes observed MAC into desired card/result; distinguish those roles before adding broader edit behavior. |
| Existing edit precedent | `network/reconcile.go`: `findExistingEthCardForOrphanedCR` and edit branch | Same-name orphan CR evidence can retain an adapter's concrete type; the current edit resets backing/address fields and clears `SubnetId`. |
| Generated MAC | `network/network.go`: `getNetOPNetworkInterfaceDevice`; session `fixupMacAddresses` and `fixupMacAddressMutableNetworks` | NetOP may not supply MAC. Hardware observation is already needed, but positional and backing-based matching need stronger ambiguity handling for hot-plug. |
| Bootstrap separation | `network/bootstrap.go`: `BuildBootstraps`; session `reconcileNetworkAndGuestCustomizationState`; [vmop-3999 plan](../004-remove-network-interface-result/plan.md) | Keep bootstrap lazy and complete. Its length/order assumptions do not support filtering out pending interfaces. |
| Live path | Session `poweredOnReconfigure` | General NIC Add/Remove is absent; the VPC restore fixup is a special case that already edits attachments, but in its own `Reconfigure` task (`handleRestoredVPCInterfaces`) before the shared config task. |
| Powered-off paths diverge | `getConfigSpecForPoweredOffVM` always calls `UpdateEthCardDeviceChanges`; `resizeVMWhenPoweredStateOff` calls it only with `MutableNetworks`; the resize path is chosen when `VMResizeCPUMemory` is on and the VM stays off | Network convergence currently depends on the resize flag and the power transition. A restored VPC VM that is powered off is converged by Remove+Add (same MAC, new key) because the powered-off path never calls `VPCPostRestoreBackingFixup`. |
| Attachment changes without mutable networks | `webhooks/virtualmachine/validation/virtualmachine_validator.go:validateImmutableNetwork` permits network re-pointing when `vmopv1.FailedOverVMAnnotation` is present; the VPC restore annotation `nsx/reconfigure-nic` is set by NSX | Attachment replacement is not only a `MutableNetworks` scenario. With `MutableNetworks` off no orphan CRs are listed, so today these converge by Remove+Add on the powered-off update path. |
| Task barrier | Session `doReconfigure` returns `ErrReconfigure` after successful reconfiguration | Post-apply observation normally belongs to the next pass. A proposed context cannot pretend it was refreshed in place. |
| Cleanup | `network/list_interfaces.go`: `ListOrphanedNetworkInterfaces`; session `reconcileNetworkAndGuestCustomizationState` | Desired CRs are currently derived from ready devices. A partial-result refactor must change that or it will misclassify pending CRs as orphaned. Orphans are listed only with `MutableNetworks` while powered off, deleted without a UID precondition, and delete failures are logged and dropped. Cleanup is currently tied to bootstrap processing and relies on the previous pass's `ErrReconfigure` barrier, not on an observation, to know the old attachment is unused. |
| Matching consumers | `network/devices.go:MapEthernetDevicesToSpecIdx` (CR `Get` per interface, positional zip when `MutableNetworks` is off); `pkg/vmconfig/bootoptions/bootoptions_reconciler.go`; `pkg/providers/vsphere/virtualmachine/networkextraconfig/nic_matcher.go:DefaultNICMatcher` (positional zip); `network/reconcile.go:FindMatchingEthCard`; session `fixupMacAddresses` (positional zip when `MutableNetworks` is off) | Five call sites use three different matching rules; all must consume the same identity decision. |
| Conditions | `api/v1alpha6/virtualmachine_types.go` and `virtualmachine_network_types.go` | `VirtualMachineConditionNetworkReady` (`VirtualMachineNetworkReady`) is written only by the create path (`vmCreateDoNetworking`); after creation it stays as last set even while an update-path interface is pending. NetworkConfigSynced is specifically NIC tuning, written by `update_status.go:reconcileStatusNetworkExtraConfig` and `vmconfig/networkextraconfig` `OnResult`. Interface status has no readiness-condition field in this checkout. |
| Interface status creation | `vmlifecycle/update_status.go`: `updateGuestNetworkStatus`, `guestNicInfoToInterfaceStatus`, `updateInterfaceStatus` | Entries originate from Tools reports; missing reports mean missing entries. Hardware tuning only fills an existing named entry. Spec-first assembly is a deliberate behavior change. |
| Guest identity validation | `vmlifecycle/update_status.go`: guest NIC loop | Negative pseudo-device IDs are excluded, but no hardware MAC cross-check occurs here and missing device-map entries can become unnamed guest entries. |
| Primary IP synchronization | `vmlifecycle/update_status.go`: primary selection and `primaryIPsInNICData` | Global guest/cloud-init primary values and per-NIC data can agree while both remain stale. Current synchronization does not establish current-attachment validity. |
| Active IP consumers | `controllers/virtualmachineservice/virtualmachineservice_controller.go`: `virtualMachinePrimaryIPs`; `pkg/prober/probe/tcp.go`: `Probe` | A warning condition alone will not stop use of invalidated primary IPs. Verify active-field withdrawal and downstream recovery. |
| Older API status restore | `api/v1alpha2/virtualmachine_conversion.go`, `api/v1alpha5/virtualmachine_conversion.go`: `ConvertTo` and `ConvertFrom` | Conversion annotations preserve hub fields and whole-status restoration exists. Test that older status updates cannot overwrite fresher validity observations. |
| Adapter copy safety | `network/reconcile.go` and `network/nsxt.go` edit the selected observed card directly; `virtualmachine/networkextraconfig/nic_fields.go:findOrCreateDeviceEdit` also appends the observed device directly | The new planner must own typed deep copies and compose field contributions without changing the pre-task observation. |
| Empty fields on the wire | Pinned govmomi `vim25/types/types.go:VirtualEthernetCard` uses XML `omitempty` for ExternalId, SubnetId, AddressType and MacAddress | A Go zero value is not an explicit clearing request. Verify wire intent, especially cross-provider edits. |
| Provider allocation names | `network/network.go`: `NetOPCRName`, `NCPCRName`, `VPCCRName`, provider create helpers | Network-name-based naming, old naming fallbacks, and a shared VPC attachment reference require validated coexistence/handoff behavior. |
| Existing backing comparison | `pkg/util/resize/backings.go` matches DV switch/portgroup but not explicit port key; standard backing comparison uses device name | Reuse only where semantics fit; normalize actual requested backing identity rather than silently ignoring pinned port IDs or inventory scope. |
| Cloud-init action gate | `vmlifecycle/bootstrap_cloudinit.go:BootStrapCloudInit` gates on `UpdatedEthCards` with a comment assuming no hot-plug | The gate cannot fire today: the powered-on path never calls `ReconcileNetworkInterfaces`, and the powered-off path returns `ErrReconfigure` before bootstrap whenever it set the flag. The real protection is the reconfigure barrier. Replace the boolean with explicit readiness state rather than preserving its semantics. |
| Bootstrap idempotence | `vmlifecycle/bootstrap.go:DoBootstrap` hashes the bootstrap ConfigSpec and CustomizationSpec into annotations; LinuxPrep/Sysprep run only `IsOffToOn` and include per-NIC settings from `network.GuestOSCustomization`; Cloud-Init runs on every pass, including powered on | Any applied NIC change alters the hash, because `GuestOSCustomization` feeds `CustomizationSpec.NicSettingMap`. LinuxPrep/Sysprep therefore re-customize at the next start unless `customizeAtNextPowerOn` is false, and Cloud-Init guestinfo is rewritten on a running VM. Q9 (resolved 2026-11-28): this stays as is, with or without the capability. |
| Admission and watches | `webhooks/virtualmachine/validation/virtualmachine_validator.go`: mutable-network update validation; `controllers/virtualmachine/virtualmachine/virtualmachine_controller.go`: provider CR watches | Admission and CR watches already support parts of the workflow; runtime eligibility still belongs in the provider. |
| Spec 008 state | #2002 introduced the API and capability, #2133 added admission and backfill, and #2200 implemented reconciliation, placement, status, boot selection and SR-IOV handling. | Keep the backfill and Tools-only naming fallback from #2200. The planner shares the exact-slot rule and SR-IOV exception. See [compatibility with NIC unit numbers](./plan.md#compatibility-with-nic-unit-numbers). |
| API precedent | Spec 008 plan "API / CRD strategy" and `pkg/crd/crd.go:Install` `removeFields` | Optional v1alpha6 fields are being added without a version bump, removed from the CRD while their feature is off, and restored for older versions via conversion annotations (status via `dst.Status = restored.Status`). This is the default answer for Q6. |
| VM context copies | `pkg/context/virtualmachine_context.go`: `VirtualMachineContext` is passed by value; session `UpdateVirtualMachine` replaces `vmCtx.Context` on its copy | Per-pass network state must be a pointer allocated before status, or later phases (power state) cannot see the config phase's results. |

Paths beginning `network/` and `session/` in this table are relative to `pkg/providers/vsphere/`.

## Unit-number constraints

[Spec 008 G11](../008-nic-unit-numbers/spec.md) requires exact-only matching for numbered interfaces and a numbered-first claim pass. It explicitly defers edit-in-place and live hardware convergence, and its task T032 (vmop-4092) commits to this follow-on: live add, live application of admitted renumbering, and a device-preserving Edit for numbered interfaces. Its MAC-coherence warning applies directly: an edit must never combine a new provider attachment ID with a MAC inherited from a different provider-pinned interface. T032 also lists adapter-type support as a separate follow-on. This draft initially kept it out of scope; the feature owner's 2026-10-27 decision includes it here using Remove+Add. The evidence and adopted contract are recorded below.

The [existing platform research](../008-nic-unit-numbers/research.md) reports explicit unit-number hot-add in E15 and same-slot removal/addition in E06 on its recorded vCenter/ESX builds. It also reports key reuse after replacement. This is useful evidence for those testbed cases, not a supported matrix for all NIC types, guest OSes, providers, or live edits. Tests must not equate unchanged device key with absence of replacement.

## Platform API references

- `VirtualDeviceOption.plugAndPlay` describes hot-add capability, while `hotRemoveSupported` describes hot-remove capability. This provides separate eligibility inputs, not a complete live-edit policy. [VirtualDeviceOption](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.device.VirtualDeviceOption.html)
- `GuestOsDescriptor.supportsHotPlugPCI` reports whether the configured guest OS supports PCI hot plug. It comes from the same `QueryConfigOption` result as the device options and is the guest-side input to R1. The pinned govmomi exposes it as `SupportsHotPlugPCI`. The existing `pkg/providers/vsphere/environment_browser.go:QueryConfigOptionEx` returns both, but it lives in the root provider package, which `session` and `network` cannot import.
- `VirtualDeviceConnectInfo.connected` is meaningful while running; `startConnected` controls connection on startup, and `allowGuestControl` controls guest connection control. The pending-replacement policy must account for all applicable fields. [VirtualDeviceConnectInfo](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.device.VirtualDevice.ConnectInfo.html)
- `GuestNicInfo` documents device identity and guest configuration fields without a per-interface report timestamp. `GuestInfo.toolsRunningStatus` describes Tools availability, not the age of a NIC report. No freshness guarantee can be inferred from rereading these cached properties. [GuestNicInfo](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.GuestInfo.NicInfo.html), [GuestInfo](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.GuestInfo.html)
- The Ethernet-card API explicitly uses an empty external ID to unset it and permits the platform to override Generated/Assigned MACs. The subnet-ID description does not establish the same unset behavior. [VirtualEthernetCard](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.device.VirtualEthernetCard.html)
- DV port connection cookies are server-generated; a portgroup target need not pin a port, and binding rules constrain when a port key may be supplied. [DistributedVirtualSwitchPortConnection](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.dvs.PortConnection.html)
- Device configuration expects necessary complete device properties. ConfigSpec supports a changeVersion guard. ReconfigVM applies the submitted configuration atomically; this does not include provider CR changes or make client timeouts definitive. [VirtualDeviceConfigSpec](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.device.VirtualDeviceSpec.html), [ConfigSpec](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.vm.ConfigSpec.html), [ReconfigVM_Task](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.VirtualMachine.html#reconfigure)
- `ResetGuestInformation` clears the VM's guest cache only while powered off and requires `VirtualMachine.Config.ResetGuestInfo`. This is an offline recovery candidate, not permission to power-cycle automatically or evidence of live report freshness. [ResetGuestInformation](https://developer.broadcom.com/xapis/vsphere-web-services-api/latest/vim.VirtualMachine.html#resetGuestInformation)
- **Flexible guest customization (Q10).** vSphere API 9.1 adds network-only customization of a running guest. Findings:
  - **Types.** The pinned govmomi has `CustomizationLinuxFlexPrep` and `CustomizationWindowsFlexPrep`, both `minAPIVersionForType` 9.1.0.0. They take the place of `LinuxPrep`/`Sysprep` in `CustomizationSpec.Identity` and carry no identity settings in 9.1. API 9.1 also adds `CustomizationDisableIpV4`.
  - **Methods.** The spec is applied with `VirtualMachineGuestCustomizationManager.CustomizeGuest_Task`, reached through `ServiceContent.guestCustomizationManager`. Linux guests also need `StartGuestNetwork_Task`. `AbortCustomization_Task` releases the engine lock after a failed step, and the guest network may then be inconsistent.
  - **Credentials.** All three request types carry a required `auth BaseGuestAuthentication` (no `omitempty`). VM Operator holds no guest credentials and never calls guest-operations APIs today, so this is the adoption blocker.
  - **Scope.** Only IP address, gateway, and DNS for one or more NICs. Adapters are selected by MAC in `nicSettingMap` or by PCI order. Windows supports per-NIC DNS; Linux DNS is global.
  - **Requirements.** The VM must be running with `toolsd` available. The documented guests are RHEL 6.8+/7.4+, CentOS 7.4+, SLES 11 SP4/12 SP3+, Ubuntu 16.04+, Windows 7+, and Windows Server 2008 R2+. The recovery page says the procedure tolerates vMotion.
  - **Not documented** (answered by the R13 results below). Whether a reboot is needed; whether NICs omitted from `nicSettingMap` are left untouched; how much `StartGuestNetwork_Task` disrupts other NICs; whether `CustomizeVM_Task` accepts a FlexPrep identity on a powered-off VM; how it interacts with a concurrent `ReconfigVM_Task`; and whether a Cloud-Init-managed guest tolerates it.
  - **Test support.** The pinned vcsim has no `GuestCustomizationManager` handlers, so tests need a provider-level seam or a custom simulator handler.
  - **Sources.** [Flexible customization for running VMs](https://techdocs.broadcom.com/us/en/vmware-cis/vcf/vcf-9-0-and-later/9-1/administration-sdks-cli-and-tools/introduction-to-the-vcf-programming-guide/the-vsphere-web-services-sdk/virtual-machine-guest-operations/flexible-customization-for-running-virtual-machines.html), [Customizing the guest with a flexible spec](https://techdocs.broadcom.com/us/en/vmware-cis/vcf/vcf-9-0-and-later/9-1/administration-sdks-cli-and-tools/introduction-to-the-vcf-programming-guide/the-vsphere-web-services-sdk/virtual-machine-guest-operations/flexible-customization-for-running-virtual-machines/customing-the-guest-with-flexible-customization-spec.html), [Restarting the guest network](https://techdocs.broadcom.com/us/en/vmware-cis/vcf/vcf-9-0-and-later/9-1/administration-sdks-cli-and-tools/introduction-to-the-vcf-programming-guide/the-vsphere-web-services-sdk/virtual-machine-guest-operations/flexible-customization-for-running-virtual-machines/restarting-the-guest-network.html), [Recovering from customization errors](https://techdocs.broadcom.com/us/en/vmware-cis/vcf/vcf-9-0-and-later/9-1/administration-sdks-cli-and-tools/introduction-to-the-vcf-programming-guide/the-vsphere-web-services-sdk/virtual-machine-guest-operations/flexible-customization-for-running-virtual-machines/recovering-from-guest-customization-errors.html).

## Local serialization experiment

Ran a temporary Go program using the repository's pinned govmomi `v0.57.0-alpha.0.0.20260930024634-9b65cf3964d3`. It created a `VirtualVmxnet3` with a connected `Connectable`, nonempty external/subnet IDs, copied it with `types.DeepCopy[types.BaseVirtualDevice]`, assigned empty IDs and `Connected=false` on the copy, then marshaled a ConfigSpec containing the Edit with `vim25/xml.Marshal`.

```text
concrete_copy_type=*types.VirtualVmxnet3
original_connection_preserved=true
external_id_element_present=false
subnet_id_element_present=false
connected_false_on_wire=true
```

This verifies copy isolation for the exercised nested pointer and wire omission of empty IDs. Two further facts from the pinned source: `types.DeepCopy` round-trips through the JSON codec, so empty `omitempty` slices and maps come back nil and must not be treated as a semantic change; and `SubnetId` carries `vim:"9.0.0.0"`, so it is serialized only for sessions negotiated at that API version or later. `VirtualDeviceConnectInfo.Connected`, `StartConnected`, and `AllowGuestControl` are not `omitempty`, so every Edit of a card with a non-nil `Connectable` restates all three; an Edit built from observed state therefore re-asserts the observed runtime connection. It does not prove how any vCenter treats omitted subnet IDs, establish a working explicit-empty serializer, or validate platform live edits. The complete request serializer and server read-back remain required implementation tests.

## Adapter-type changes (2026-10-27)

**Decision:** The feature owner accepted Remove+Add for adapter-type changes on 2026-10-27, noting these changes should be uncommon. Use it both powered off and for supported live transitions; do not implement or require further comparison with type-changing Edit. The available evidence does not establish that SOAP `ReconfigVM` universally prohibits changing a concrete NIC type through Edit, nor does it establish supported live type-changing Edit behavior on the target platform. No real-vCenter experiment was available for this investigation.

| Evidence | What it establishes |
|---|---|
| VMware's [Terraform provider NIC update implementation](https://github.com/vmware/terraform-provider-vsphere/blob/main/vsphere/internal/virtualdevice/virtual_machine_network_interface_subresource.go), `NetworkInterfaceSubresource.Update` | An `adapter_type` change creates the requested concrete card with a temporary negative key and returns Remove followed by Add in the same device-change list. Ordinary updates use Edit. This is an implementation precedent, not proof that Edit is forbidden by the API. |
| [Original SOAP conversion example and reported success](https://community.broadcom.com/vmware-cloud-foundation/discussion/wrong-network-adapter-created-by-new-vm) | A 2008 example submits a `VirtualPCNet32` with the existing `VirtualVmxnet` key and operation Edit through `ReconfigVM`. This contradicts a blanket claim that concrete type conversion can never use Edit, but does not validate modern VMXNET3/E1000e conversions or hot-plug. |
| [Firsthand PowerCLI conversion reports](https://community.broadcom.com/vmware-cloud-foundation/discussion/what-is-doing-set-networkadapter-cmdlet) | Historical E1000-to-VMXNET3 changes could appear successful in VM configuration while the running guest still saw E1000; powered-off conversion was recognized on startup. These reports do not expose the SOAP operation. They require us to verify guest-visible replacement, not only task success or config read-back. |
| Broadcom's [E1000e-to-VMXNET3 procedure](https://knowledge.broadcom.com/external/article/457367/procedure-to-change-virtual-network-adap.html) | The documented vSphere Client procedure shuts down the VM, removes the old adapter, adds the requested type, and configures the new guest interface. It establishes a documented offline replacement path, not a live support guarantee. |

The pinned govmomi `EditDevice` helper merely submits the provided device with operation Edit. Vcsim replaces its stored device during Edit without establishing real-host type-transition support. Neither is sufficient evidence for enabling this operation.

**Planned handling:** G16 and AC24–AC25 replace the draft's adapter-type exclusion and non-default-type deferral. `Policy.AdapterTypes` gates explicit-type create/add and replacement. Match hardware by the existing identity rules first, including exact unit-number matching, then compare the explicit desired concrete type with the observed type. A mismatch is a replacement of that matched adapter; type must not become another identity selector or cause fallback to a different unit. Amended 2026-12-14 (owner): an omitted type takes the class ConfigSpec device's type on create and is VMXNet3 only without one; on update the webhook's VMXNet3 default replaces a matched adapter of another type, and the planner accepts the observed type of an unset type.

Construct a fresh destination-type device and submit Remove+Add in one reconfigure at the same unit number. Apply the ready provider attachment, its MAC policy, the agreed connection defaults, and only tuning supported by the destination type. Do not copy subtype-specific fields blindly. A type-only change must not by itself allocate a replacement provider CR; if the attachment also changes, use the existing readiness and disconnect/reconnect contract. Preserve the existing card until the pair is eligible, and defer with an actionable reason when live replacement is unsupported. Observe actual type, key, and MAC afterward, invalidate prior guest data, and verify a subsequent pass is a no-op. R14 must validate each supported pair before live activation; retaining an explicit offline path does not authorize the operator to power-cycle a VM.

## Required experiments

Record VM hardware/guest versions, actual card subtype, provider/backing, host and vCenter versions, capability inputs, exact requested ConfigSpec, fault/task results, and before/after hardware. Use disposable test VMs. Vcsim is not evidence of live platform support.

1. **R1 / Q2**: Hot-add and hot-remove each supported card/provider combination; include denied support and runtime restrictions. Verify capability lookup against actual acceptance and guest observation.
2. **R2 / Q2**: Edit backing, external ID, and provider-pinned MAC together while on/off. Cover generated-to-generated, pinned-to-pinned, pinned-to-generated, and generated-to-pinned transitions. Verify destination-port/MAC coherence, generated-address preservation where permitted, and idempotence.
3. **R3 / Q2**: Disconnect a pending replacement while retaining its backing, prevent guest reconnection, restart the operator, then apply the ready provider CR's attachment and reconnect in the same reconfigure. Check `Connected=true` while running, `StartConnected=true`, and `AllowGuestControl=true`, including an adapter disconnected before replacement. Verify cancellation revalidates its target, task failure does not reconnect to the old attachment, and a later guest disconnect after completion causes no reconnect loop. No previous connection settings are saved.
4. **R4 / Q3**: Try a disconnected `VirtualEthernetCardNetworkBackingInfo` placeholder with no unintended real attachment across supported backing types/power states. Determine whether it releases the old provider port and whether reverting to the real backing preserves identity. Optional; do not enable it on assumption.
5. **R5 / Q2**: Replace at the same unit number while running, including pair rejection. Observe actual MAC/key results and verify no cleanup follows a failed or uncertain task.
6. **R6 / Q5**: Add two unnumbered, generated-MAC NICs to the same backing; interrupt after reconfiguration and restart before MAC observation. Verify the accepted legacy zip uses spec order and observed hardware order after numbered/unique claims, remains shared by all consumers, and permits unchanged-VM power-on. Cover pending entries, unequal counts, mixed numbered/unnumbered entries, and legacy reordering. The feature owner selected positional compatibility on 2026-10-31; this experiment verifies that contract rather than gating it on durable unique identity.
7. **R7**: Fail or time out reconfiguration, delete/recreate CRs with the same names, rapidly change desired networks, and revert a snapshot. Verify reconstruction from observed state, correct UID deletion preconditions, and no stale power-on authorization.
8. **R8 / Q7**: Change attachment while preserving key/MAC and initially preserving the guest IP report. Record guest-property changes, Tools state, task ordering, and any available refresh/acknowledgment evidence. Test same-IP recovery, delayed mixed reports, guest MAC overrides, and no Tools. Determine exactly which signal establishes acceptable post-change data; do not equate a poll timestamp or arbitrary timeout with freshness.
9. **R9 / Q7**: Crash between invalidation persistence, reconfigure, and status publication; repeat with failed/uncertain tasks, snapshot revert, and out-of-band NIC changes. Prove restart preserves uncertainty and does not indefinitely invalidate unchanged attachments. Validate active primary-IP withdrawal/recovery through Service endpoints and default probes.
10. **R10 / Q2**: Capture full SOAP requests for explicit ExternalId clear, subnet-ID reset behavior, Generated/Assigned preservation and manual-to-managed generation. Verify each concrete card's `xsi:type`, full configuration, platform read-back, and subsequent no-op. Cover same-backing external-ID change without accidental port rebind.
11. **R11 / Q8**: Exercise allocation overlap, same-network replacement, legacy CR names, Subnet/SubnetSet name collisions, A→B→A cancellation, and A→B→C supersession for every provider. Record when old allocations can be released, especially when hardware has no per-CR identity or guest IPAM still uses the old allocation.
12. **R12 / Q7**: Validate powered-off cache reset, cleared-data observation, next-boot report recovery, same-IP and changed-IP cases, missing privileges, crash between steps, and VM-wide effects. Verify cloud-init cached primary hints cannot undo invalidation and that guest validity does not block power-on. This gives Q7 a concrete offline recovery path while the live signal is investigated.
13. **R13 / Q10**: Optional. On API 9.1, apply a `LinuxFlexPrep` and a `WindowsFlexPrep` spec to running guests after a hot-add and after an attachment edit. Find out:
    - which `GuestAuthentication` forms vCenter accepts, and whether any of them avoids per-VM guest credentials;
    - whether NICs omitted from `nicSettingMap` are left untouched;
    - how far `StartGuestNetwork_Task` disrupts other NICs;
    - abort and retry behavior, and interaction with a concurrent reconfigure;
    - behavior on a Cloud-Init-managed guest;
    - whether a powered-off `CustomizeVM_Task` accepts the FlexPrep identity.

    Without a credential model that needs no user secrets, record Q10 as not adopted.

14. **R14 / Q2**: Validate a single Remove+Add reconfigure at the same unit for concrete type changes in both directions for VMXNET3/E1000e and each additional supported type, powered off and powered on. Type-changing Edit comparison is not required. Capture the SOAP concrete type, task outcome, hardware read-back, and actual guest PCI device/driver before any reboot or power cycle. Cover destination-incompatible tuning/UPT fields, generated and pinned MACs, simultaneous attachment change, pending provider readiness, failure/uncertain completion, operator restart, and subsequent no-op. Record supported pairs separately from merely accepted requests; neither a config-only type change nor a vcsim result proves live replacement.

## Experiment results

### R1 (partial R14), 2026-11-15

Environment: vCenter 9.2.0 build 25917935 (API 9.1.2.0), ESXi 9.2.0 build 25917897, VDS (NetOP) only, DVPG backing. Probe VM not managed by VM Operator, vmx-23, guestId `vmwarePhoton64Guest` (Photon OS 5.0, open-vm-tools), powered on for every operation.

- Capability inputs: the guest descriptor reports `supportsHotPlugPCI=true`; `VirtualDeviceOption.plugAndPlay` and `hotRemoveSupported` are true for `VirtualVmxnet3` and `VirtualE1000e` at vmx-15 and vmx-23. At vmx-23, 24 of 193 guest descriptors report `supportsHotPlugPCI=false` (for example `winNTGuest`, `darwin*Guest`).
- Live hot-add and hot-remove of `VirtualVmxnet3` and `VirtualE1000e` succeeded (add about 1 s, remove about 6 s). The guest bound the expected driver without a reboot. A hot-added card with no `connectable` given reads back `connected`, `startConnected`, and `allowGuestControl` all true.
- A single-task Remove+Add at the same unit number changing concrete type succeeded live in both directions (three runs). The new card reused the device key, unit number, and PCI slot, received a new MAC and a new DV port, and the guest saw the new driver at the same PCI address with the same interface name.
- A requested `addressType=generated` reads back as `assigned`. Device keys are reused after removal, so key alone cannot distinguish a replacement from the original adapter.
- vCenter does not enforce the guest descriptor: it accepted live hot-add on a `winNTGuest` VM (`supportsHotPlugPCI=false`). An unacknowledged hot-remove failed after about 60 s with `msg.vigor.hotRemoveStillExists` and left the device in place. Live eligibility must therefore be decided by VM Operator from the configuration options, and a hot-remove fault must be treated as a real task failure.
- Guest network information lags hardware: for 10–30 s after a hot-add or type swap `guest.net` was empty (including the untouched adapter), and for 10–20 s after a hot-remove it still listed the removed adapter. Task completion is not a guest-data freshness signal (R8/Q7).

Not covered: other card types (SR-IOV, VRDMA), NSX-T and VPC backings, powered-off variants, pinned MACs, simultaneous attachment change, failed or uncertain tasks, and operator restart.

### Second testbed, 2026-11-28

Environment for every result below: vCenter 9.2.0 build 25950971 (API 9.1.2.0; the govmomi session negotiated 9.1.0.0, so `subnetId` is serialized), ESXi 9.2.0 build 25950449, VDS only. Backings are two early-binding DVPGs on one VDS (A and B) and one DVPG on a second VDS (C); two extra DVPGs carrying a `subnetId` were created for the subnet cases. Probe VMs are not managed by VM Operator: linked clones of a vmx-23 EFI Photon OS 5.0 VM (kernel 6.1 `esx` flavor, open-vm-tools 12.2.0, systemd-networkd, cloud-init 23.1.1), pinned to one host with DRS disabled per VM. Guest state was read through Tools guest operations rather than SSH so that disconnecting the NIC under test did not cut the observation channel. Requests were sent with the repository's pinned govmomi and traced to disk; the harness is `hack/vcresearch/nic-hot-plug`. No Supervisor or VM Operator was involved.

Capability inputs re-read on this build match R1: `plugAndPlay` and `hotRemoveSupported` are true for `VirtualE1000`, `VirtualE1000e`, `VirtualVmxnet2`, `VirtualVmxnet3`, and `VirtualVmxnet3Vrdma` at vmx-15/21/23. `VirtualSriovEthernetCard` reports `plugAndPlay=false` with `hotRemoveSupported=true`, so SR-IOV hot-add must be denied from the config options alone. At vmx-23, 24 of 193 guest descriptors have `supportsHotPlugPCI=false` (all `darwin*`, `dosGuest`, `os2Guest`, `openServer5/6Guest`, `unixWare7Guest`, `winNTGuest`).

### R10, 2026-11-28

Each case edits one card, starting from a typed deep copy of the observed device, on a running VM and again on a powered-off VM. The results matched in both power states except where noted. Explicit empty elements were sent by replacing a sentinel string in the marshaled request, because the pinned marshaller omits empty strings.

- **Wire shape.** An Edit built from the observed device restates the whole device. That includes `deviceInfo`, `slotInfo`, `resourceAllocation`, `wakeOnLanEnabled`, `uptCompatibilityEnabled`, the `xsi:type` of the concrete card (`VirtualVmxnet3` with `uptv2Enabled` and `strictLatencyConfig`, or `VirtualE1000e`), the DV port `portKey` and `connectionCookie`, and `connectable` (now including `migrateConnect=unset`). A no-op Edit of the observed card succeeds and changes nothing except `config.changeVersion`. It still runs a reconfigure task, so "no-op" must mean "no task submitted", not "an Edit with identical content".
- **ExternalId.** An omitted (typed empty) `externalId` leaves the value in place. An explicit `<externalId></externalId>` clears it on both `VirtualVmxnet3` and `VirtualE1000e`. Setting or changing the external ID while restating the observed backing keeps the DV port. Product clear support (T016) still needs a serializer that can emit an explicit empty element; the sentinel replacement used here exists only in the harness.
- **Port rebind.** An Edit whose DVPG backing names only the switch UUID and portgroup key (no `portKey`) moves the card to a new port on the same portgroup, with or without an external-ID change. The previous port was free again immediately: a later rebind reused it. Same-backing edits must therefore carry the observed `portKey`/`connectionCookie`. Only a real attachment change may submit a portgroup-only backing.
- **SubnetId.** Setting a `subnetId` on a card whose DVPG has no subnet ID fails with `InvalidArgument` on `device.backing` (`com.vmware.vim.vpxd.dvs.subnetIdMismatch`). An explicit empty `<subnetId></subnetId>` fails with `InvalidArgument` on `device.subnetId` (`com.vmware.vim.vpxd.dvs.emptySubnetId`, "The subnet ID on VNIC can't be empty"), even when moving to a DVPG without a subnet. On a DVPG created with `subnetId` (backing type `standard`), the matching ID is accepted and a different ID fails with the same mismatch fault. The card read-back never includes `subnetId`, although the DVPG's own `config.subnetId` does. Moving a card between subnet DVPGs, or to a DVPG without a subnet, succeeds with `subnetId` omitted. So there is no reset operation: the only valid "no subnet" request is omission, a nonempty value is only a check against the target DVPG, and read-back cannot be used to compare it. Real NSX VPC portgroups were not available here; on VPC the card does read `subnetId` back (VPC testbed, 2026-11-29).
- **MAC address, running VM.**

  | Requested `addressType` | Requested MAC | Result |
  |---|---|---|
  | omitted | omitted | MAC and `addressType` unchanged |
  | `assigned` | omitted | vCenter assigns a **new** `00:50:56` MAC |
  | `generated` | omitted | vCenter assigns a new `00:50:56` MAC; reads back `assigned` |
  | `generated` | kept | The host generates a `00:0c:29` MAC derived from the VM, and `addressType` reads back `generated`. The same MAC came back on a later repeat. |
  | `manual` | given | MAC applied as given |
  | `manual` → `generated` | kept | Same `00:0c:29` result as `generated` with the MAC kept |
  | `manual` → `generated` | omitted | New `00:50:56` MAC, reads back `assigned` |

  Every Edit must restate the observed MAC and type. Omitting the MAC with `assigned`/`generated` regenerates it, and restating a vCenter-assigned MAC with type `generated` changes it on a running VM.
- **MAC address, powered-off VM.** The results are the same, except that `generated` with the MAC kept only changes `addressType` to `generated` and keeps the MAC. The value it gets at the next power-on was not observed.
- **Manual MAC range.** A manual MAC outside the VMware static range (`02:00:00:00:10:01`) was accepted, both running and powered off. vCenter does not enforce the `00:50:56:00:00:00`–`00:50:56:3F:FF:FF` range here, so any range policy belongs to VM Operator or the provider.

Not covered: NSX-T and VPC portgroups (real subnet-backed VNICs), `VirtualSriovEthernetCard` and `VirtualVmxnet3Vrdma`, and opaque-network backings.

### R2, 2026-11-28

Each Edit changes backing, external ID, and MAC together, on a `VirtualVmxnet3` running and again powered off. Same-switch moves are A↔B and cross-switch moves go to or from C. Each transition was followed by re-submitting the observed card unchanged.

- **vCenter accepts every transition, running and powered off:** generated→generated (MAC omitted or kept), generated→pinned, pinned→pinned, and pinned→generated (MAC omitted or kept), within one switch and across switches. Each moved the card to a new DV port. The old port reported no connectee immediately after the task. The MAC rules are the R10 rules: an omitted MAC gets a new vCenter MAC, and a MAC kept with type `generated` becomes a host `00:0c:29` MAC on a running VM.
- **Idempotence.** Re-submitting the observed card changes only `changeVersion`; key, port, MAC, and external ID are stable.
- **Duplicate MACs.** Setting a manual MAC equal to another NIC's MAC on the same VM was accepted, running and powered off. VM Operator must detect duplicates itself.
- **A live MAC change does not reach the guest (R2G).** A running Photon VM had a peer VM on the same DVPG (`macChanges=false`, `forgedTransmits=false`) and a static IP keyed to the MAC. Both a vCenter-assigned and a manual MAC change succeeded in vCenter, and hardware read back the new MAC. The guest interface kept the old MAC, and ping to the peer failed from then on. A guest link bounce did not restore traffic, and neither did a disconnect/reconnect Edit. Within about 3 s, Tools reported the guest NIC with the old MAC and `deviceConfigId=-1` (no hardware match) while still listing its IP. A `vm.Reset` picked up the new MAC, and the guest's MAC-matched network config then no longer applied, so the address was lost. GV (below) explains the mechanism and corrects the claim that only a reboot recovers.
- **Attachment-only live edits keep traffic.** A live backing change between two DVPGs on the same switch, with the MAC preserved, kept ping working (observed while setting up R2G). R8 examines guest reporting for this case.

Not covered: NSX-T/VPC attachments, provider-pinned MAC/port coherence enforced by NSX, and guests other than Photon OS 5.0.

### GV: what a live Edit looks like to the guest, 2026-11-29

GV runs one test card at unit 8 on two guests: Ubuntu 20.04.3 and Photon OS 5.0.
- **Ubuntu:** kernel 5.4, systemd 245, cloud-init 21.4. This is the Cluster API image in the testbed's content library.
- **Photon:** kernel 6.1, systemd 253.

**Setup.**
- A peer VM sits on `network-1`. Its VDS security policy rejects promiscuous mode, MAC changes and forged transmits, which are the VDS defaults.
- The test card's static address is matched by PCI path (`systemd-networkd` `Path=`), so the guest config does not depend on the MAC.
- The guest runs `udevadm monitor` (net and pci), `ip monitor link address`, `dmesg -w`, and a 5 Hz ping to the peer.
- Before each step a marker goes into every log. After the step the guest reports each interface's ifindex, current and permanent MAC, carrier change count, and PCI functions.
- An unchanged ifindex means the kernel did not re-create the interface, so the guest saw no hot-plug.
- The host side was read from the vSwitch port's MAC (`net-stats -l`) and the VM's `vmware.log`.

Ubuntu and Photon behaved the same in every Edit step. They differed only in the Remove+Add path (last row), because the two VMs place their NICs on different kinds of slot. Rows are VMXNET3 unless marked.

| Live Edit of the card | What the guest sees | Traffic |
|---|---|---|
| No-op (observed card re-submitted) | Nothing; no carrier change | No loss |
| `externalId` only | Carrier down/up for about 20 ms; same interface | No loss |
| Backing to another DVPG on the same L2 and back, MAC kept | Carrier down/up for about 20 ms; same interface | 0–1 pings lost |
| `connected=false` | Carrier down, held | Stops |
| `connected=true` | Carrier up | About 3 s to recover |
| `wakeOnLanEnabled` toggled (read-back not checked) | Carrier down/up; the guest's Wake-on setting does not change | No loss |
| `resourceAllocation` limit (read-back not checked) | Nothing | No loss |
| `uptCompatibilityEnabled=true` (read-back not checked) | Nothing | No loss |
| Different adapter type at the same key | Rejected with `InvalidDeviceSpec`; nothing | No loss |
| MAC change (assigned or manual), VMXNET3 | Carrier down/up for about 20 ms only. Same ifindex, and the interface's current and permanent MAC keep the old value. | Stops and does not recover |
| MAC change, E1000e | Carrier down/up for 2–3 s only. The guest keeps the old MAC. | Recovers after 2–3 s, still on the old MAC |
| Remove+Add at the same unit (for comparison) | A PCI hot-unplug and hot-plug: udev `remove`/`add` on the PCI device, a new ifindex, and a driver probe. The same PCI address and name return, with the new MAC. | About 6 s lost on Ubuntu, about 1 s on Photon |

Notes on the matrix:
- On Ubuntu, `systemd-networkd` removed and re-added the static address on every carrier bounce.
- E1000e carrier bounces lasted 2–3 s for every live Edit, including a backing-only change (2–10 pings lost). VMXNET3 bounces lasted about 20 ms.
- The `wakeOnLanEnabled`, `resourceAllocation`, and `uptCompatibilityEnabled` rows did not read the field back, so "Nothing" may also mean that the Edit did not change it.
- The Remove+Add path depends on the slot, not the distribution. The Ubuntu VM (BIOS firmware) has its NICs behind PCIe root ports, and the hot-plug went through PCIe native hot-plug (`pciehp`: attention button, slot power-off, card present). VMX logged `Requesting hot-remove of 'ethernet1'` and waited about 5 s for the guest to release the slot, which matches the `pciehp` button delay, before `Hot-adding ethernet1`. The task took about 8 s.
- The Photon VM (EFI firmware) has its NICs on a conventional PCI bus (`0000:02:0x.0`). It logged no `pciehp` lines, and the task took about 2.5 s. Which firmware or hardware setting chooses the slot type was not isolated.

**A live MAC Edit is not a hot-plug event.** For a MAC Edit, `vmware.log` shows `ConfigDB: Setting ethernet1.generatedAddress` and a hot-plug batch with no device operation. It shows no hot-remove and no hot-add. NIC hot-plug through Add and Remove works on both guests.

**Why VMXNET3 traffic stops.**
- VMX gives the device the new MAC: `vmware.log` logs `Ethernet1 MAC Address: <new>`.
- The guest driver reads the MAC only when it probes the device, so it keeps sending with the old one. The vSwitch port, which reconnects on the Edit, reports the guest's old MAC.
- On a portgroup that rejects MAC changes and forged transmits, traffic from a guest MAC that differs from the configured MAC is dropped.
- GVS isolates the policy. On a DVPG that accepts MAC changes and forged transmits, the same live MAC Edit lost no pings while the guest kept the old MAC. Moving that card back to `network-1` with a backing-only Edit stopped traffic.

**Guest-side recovery without a reboot, VMXNET3.** Each of these restored traffic within about 5 s:
- Setting the interface to the hardware MAC (`ip link set dev X address <new>`).
- Unbinding and rebinding the driver. The re-probed interface came up with the new MAC as its permanent address.
- A guest reboot.

A link bounce alone does not help: after one, the interface and the vSwitch port both still had the old MAC. The likely cause is that the driver programs its own MAC into the device when the link comes up, but that is inferred, not observed.

**E1000e defers the MAC to the next power cycle.**
- VMX records the new MAC in its config (`ConfigDB: Setting ethernet1.generatedAddress`). Unlike the VMXNET3 Edit, it logs no `Ethernet1 MAC Address` line, so the device apparently keeps the old MAC.
- The guest kept the old MAC across a driver rebind and across a guest reboot. Only a power-off and power-on presented the new MAC.
- Until then vCenter reports the new MAC while the wire carries the old one, and traffic keeps flowing. The vSwitch port showed the old MAC, as it did for VMXNET3. Presumably the port's security check also still uses the old MAC, because the device never took the new one, but that is inferred.

**Tools.** After every live MAC Edit, Tools reported the guest NIC with the old MAC and `deviceConfigId=-1` until the guest's MAC matched the hardware again. On E1000e that held until the power cycle.

**Guest network config across a MAC change.**
- Ubuntu's cloud-init-generated netplan config matches the first NIC by `macaddress` and sets its name.
- Photon's default `99-dhcp-en.network` matches by name.
- After any guest-visible MAC change (re-probe, reboot, or Remove+Add with a new MAC), a MAC-keyed guest config no longer matches. Changing a pinned MAC therefore also needs guest reconfiguration. This inference comes from the generated config: in the probes cloud-init was not re-run and did not re-render it.

**Backing and MAC changed together (GVB, Ubuntu).** The combined Edit behaves like a MAC-only Edit on the new portgroup:
- **VMXNET3, live:** the guest saw only a link flap and kept the old MAC. The new port carried the old MAC, and traffic stopped. That held for both an assigned and a manual MAC. Once the guest set the hardware MAC, traffic resumed on the new portgroup, and Tools attributed the NIC to the card again (`deviceConfigId` matched, `network` named the new portgroup).
- **E1000e, live:** traffic continued on the new portgroup with the old MAC (two pings lost). vCenter reported the new MAC and Tools reported `deviceConfigId=-1`.
- **Powered off:** an E1000e Edit that changed backing and set a manual MAC, followed by power-on, brought the guest up with the new MAC on the new portgroup, and traffic worked at once. The guest config was matched by PCI path, so it still applied.

**Implications.**
- vSphere supports NIC hot-plug through Add and Remove. A live MAC Edit is not hot-plug: the guest gets at most a link flap.
- With the default VDS security policy, a live MAC Edit cuts traffic on VMXNET3 until the guest adopts the new MAC.
- On E1000e a live MAC Edit makes the inventory disagree with the wire until the next power cycle.
- A MAC change must be applied either powered off or as a Remove+Add. A live MAC Edit is never right, whatever the guest.
- A backing change or connection change by Edit reaches the guest only as a carrier event. The guest cannot tell from it that its network changed; it gets only a DHCP-renewal trigger.

Not covered: NSX-T and VPC segment security (spoof guard and MAC management profiles), Windows guests, and E1000e on a portgroup that accepts MAC changes.

### GV re-run on a third testbed, 2026-12-15

GV, GVM, GVB, and GVS were re-run to check the live MAC Edit findings above on a fresh testbed: vCenter 9.2.0 build 25991094 (API 9.1.2.0), ESXi 9.2.0 build 25991015, with the probe VMs on `network-1` of a VPC Supervisor testbed. That portgroup has the VDS default security policy, so it rejects MAC changes and forged transmits. The second portgroup was a new early-binding DVPG on the same VDS. The guests were linked clones of the content library's `ubuntu-2004-cloud-init-21.4-kube-v1.20.10` (BIOS, kernel 5.4, Tools 11.3.0) and `photon-5.0` (EFI, kernel 6.1, Tools 12.2.0) images, both deployed at vmx-15. Ubuntu ran all four experiments and Photon ran GV and GVM. To cover a current kernel, the test library's `noble-server-cloudimg-amd64` image (Ubuntu 24.04.5, BIOS, kernel 6.8, Tools 13.0.10, deployed as vmx-10) was upgraded into two base VMs, one at vmx-15 and one at vmx-23. The vmx-15 copy ran all four experiments and the vmx-23 copy ran GV and GVM. The Photon image has no `ethtool` or `lspci`, so its rows have no permanent MAC or PCI list. The vSwitch port MAC was sampled every 2 s with `net-stats -l`.

Every live MAC Edit result above reproduced on all three guests, and the two Ubuntu 24.04 hardware versions behaved the same:
- **VMXNET3:** the guest saw only carrier flaps, with the same ifindex and the old current and permanent MAC. Pings stopped 3.5–8 s after the Edit and did not recover within 25 s (Ubuntu 20.04, Photon) or about 48 s (Ubuntu 24.04). That held for assigned and manual MACs, and for a backing and MAC change together (GVB). The vSwitch port kept the old MAC until the guest adopted the new one.
- **Guest-side recovery:** setting the hardware MAC with `ip link`, rebinding the driver, or rebooting the guest restored traffic. The rebind gave a new ifindex whose permanent MAC was the new one.
- **E1000e:** the guest kept the old MAC, lost 0.2–3 s of traffic (one ping on Ubuntu 24.04), and recovered on the old MAC. `vmware.log` recorded `ethernet1.generatedAddress` with no `Ethernet1 MAC Address` line. The old MAC survived a driver rebind and a guest reboot. Only a power cycle presented the new MAC.
- **GVS:** on a DVPG that accepts MAC changes and forged transmits, the same VMXNET3 Edit lost no pings while the guest kept the old MAC. A backing-only Edit back to `network-1` stopped traffic.

Two details differed from the 2026-11-29 runs, and one earlier reading was wrong:
- **Tools lag:** Tools did not always switch to `deviceConfigId=-1` by the next sample. Ubuntu 24.04 with Tools 13.0.10 always had by then. On Photon, 25 s after a VMXNET3 MAC Edit, Tools still attributed the guest's old MAC to the card's device key. VM Operator's guest identity check compares both the device key and the MAC with the current adapter, so such a report is still rejected.
- **Remove+Add path:** on these vmx-15 VMs, both guests had the test card behind a PCIe root port (`0000:13:00.0`). The Photon Remove+Add then went through `Requesting hot-remove` and the roughly 5 s slot release, as Ubuntu's did, and took about 8.7 s instead of the 2.5 s of the 2026-11-29 Photon VM, whose NICs were on a conventional PCI bus. Ubuntu 24.04 placed the card behind the same root port at vmx-15 and at vmx-23, and both used `pciehp` and took about 8.6 s, with about 7 s of lost pings. The hardware version does not choose the slot type; the image's PCI layout appears to. This supports the earlier note that the slot type, not the distribution, decides the Remove+Add path.
- **VMXNET3 to E1000e Remove+Add:** in GVM this step lost 16–21 s of pings, but the loss started at +0.2 s because the preceding VMXNET3 MAC Edit had already stopped traffic. In GV, where traffic was healthy beforehand, the same change lost about 7 s, like a same-type Remove+Add. In GVM, `vmware.log` continued in a new VMX process right after the hot-remove (GV does not save `vmware.log`, so the same-type case was not compared). Its cause was not isolated, and it did not add measurable loss.

### R5, 2026-11-28

Each case is one Remove+Add of a `VirtualVmxnet3` at the same explicit unit number on a running VM with three NICs (units 7–9). A peer VM on the same DVPG was used for ping checks.

- **Same-unit replacement works live.** The task took about 3.4 s. The new card reused the device key, unit number, and PCI slot, and was connected to a different DV port. The guest saw the new MAC at the same PCI address and interface name within about 10 s. Once the guest's MAC-matched address was reapplied, ping to the peer worked. This held for each variant:
  - a new vCenter MAC;
  - the old MAC carried over as a `manual` MAC (accepted, `addressType` reads back `manual`);
  - a new pinned MAC on a different portgroup.

  As in R1, the key and slot do not distinguish a replacement from the original card.
- **Pre-host rejections are atomic.** Running and powered off, a request whose extra Add named a nonexistent DVS failed in vpxd (`NotFound`, `com.vmware.vim.vpxd.dvs.notFound`) and left the VM untouched. So did a stale `ConfigSpec.changeVersion` (`ConcurrentAccess`, `com.vmware.vim.vpxd.vpx.vmprov.ConfigVersionMismatch`).
- **A host-side rejection of a live Remove+Add is not atomic (reproduced three times).** The case is Remove of the card at unit 8 plus Add of a new card at the occupied unit 9 on a running VM. The task failed with `InvalidDeviceSpec` ("Invalid configuration for device '1'", stage "Reconfiguring Virtual Machine on destination host"), and the VM read back unchanged when the task completed. Then:
  - 6–8 s later the removed card disappeared from `config.hardware.device`, and its DV port reported no connectee;
  - the guest lost the interface;
  - `config.changeVersion` never changed;
  - the removal persisted across guest shutdown and power-on, so the VM came back with two NICs.

  Without the Remove, the same Add failed with nothing applied. On a powered-off VM the failed Remove+Add left all three cards in place. So the platform can hot-remove the old adapter even when the replacement task fails. Task failure does not prove the old card survived, and `changeVersion` does not reveal the change. A failed or uncertain live Remove+Add must therefore be treated as possibly partially applied. Follow it with a fresh hardware observation after a delay, not with a retry against the pre-task view. Validating unit-number availability before submission avoids this trigger. No other host-stage failure of a live Remove+Add could be produced here, so it is unknown whether other failures behave the same way.
- **A task can succeed with a dead card.** A live Remove+Add whose Add named a nonexistent portgroup key on the real switch was accepted, with `VirtualVmxnet3` and with `VirtualE1000e`. The task succeeded, and the old card was removed as requested. The new card read back with that portgroup key, no port, `connected=false`, and `connectable.status=unrecoverableError`, and the guest saw it with no carrier. An Edit with the same backing fails at the host (R3). Task success alone does not show that a new card is attached: check `connectable.connected` and `status` on the result.
- **Guest names are positional.** After the partial removal and a reboot, the guest renamed the former `eth2` to `eth1`. Kernel names in this guest are assigned by PCI order at boot, so any guest-side config keyed by name rather than MAC can move to a different adapter.

Not covered: replacement rejected for reasons other than a unit collision (for example, a host resource limit), SR-IOV and VRDMA cards, and Windows guests.

### R14 (remaining cases), 2026-11-28

Each case is a single Remove+Add at unit 8, powered off and then running, followed by a no-op re-submit of the observed card. Read-back is the same in both power states unless noted.

- **Supported pairs.** VMXNET3↔E1000e succeeded both ways powered off (about 0.5 s) and running (about 3 s). The variants were a new vCenter MAC, the old MAC carried as `manual`, and a pinned MAC with a simultaneous attachment and external-ID change. The new card kept key 4001, unit 8, and PCI slot 34, and the requested MAC, backing, and external ID applied. On the running VM the guest bound `e1000e` or `vmxnet3` at the same PCI address (`0000:02:02.0`) and interface name, with the requested MAC, within about 25 s and without a reboot. The re-submit changed only `changeVersion`.
- **Destination-incompatible tuning.** Requesting `uptCompatibilityEnabled=true` on an `E1000e` destination was accepted. Adding a `VirtualVmxnet3` with `uptv2Enabled=true` (and UPT compatibility) failed before reaching the host, with `InvalidVmConfig` (`com.vmware.vim.vpxd.vmcheck.fullGuestMemoryRequiredForUPT`), and left the old card in place in both power states. UPTv2 needs a full memory reservation, so tuning must be filtered for the destination before submission.
- **vCenter does not enforce the guest's supported adapter list.** Photon's descriptor lists only `VirtualE1000e`, `VirtualSriovEthernetCard`, `VirtualVmxnet3`, and `VirtualVmxnet3Vrdma`. Yet `VirtualVmxnet2`, `VirtualPCNet32`, and `VirtualE1000` swaps were all accepted, powered off and running. `E1000` came up in the guest with the `e1000` driver. `Vmxnet2` and `PCNet32` produced no guest interface because the kernel has no driver for them. `Policy.AdapterTypes` must check `GuestOsDescriptor.supportedEthernetCard` itself, as R1 found for `supportsHotPlugPCI`.
- **Tools state flaps on live hot-plug.** After every live Remove+Add, `guest.toolsRunningStatus` read `guestToolsNotRunning` for about 5 s and `guest.net` was empty for 10–25 s, including the adapter that was not touched. This adds to the R1 lag observation: a Tools status alone is not a stable gate for publishing guest data immediately after a hot-plug.

Not covered: SR-IOV and VRDMA destinations, failure or uncertainty after host acceptance (the R5 partial-removal result was reproduced only for same-type VMXNET3 with a unit collision), and operator restart.

### R3 (platform half), 2026-11-28

A running VM with two `VirtualVmxnet3` cards; the second card carried a static guest IP. Operator restart was simulated by logging out and observing from a new session. VM Operator itself was not restarted.

- **Disconnect while keeping the backing.** Setting `connected=false`, `startConnected=false`, `allowGuestControl=false` in one Edit kept key, MAC, backing, and DV port. The guest saw carrier loss at once, and Tools reported the NIC `connected=false` with no IPs. A new session read the same state back, so the disconnected state is durable in the VM configuration and needs no saved operator state to rediscover.
- **No guest reconnection path.** `vmware-toolbox-cmd device list` lists nothing in this guest, and `device enable`/`disable` on the NIC fails ("device not found"). That held both with `allowGuestControl=false` and later with `allowGuestControl=true`, and hardware never changed. On this probe VM the guest cannot reconnect or disconnect the NIC. The `isolation.device.*` settings were not inspected. The "later guest disconnect" case therefore cannot arise from inside the guest here; only an API client can disconnect the card.
- **Apply and reconnect together.** An Edit that set the ready attachment (new portgroup, new external ID) plus `connected=true`, `startConnected=true`, `allowGuestControl=true` succeeded. The card moved to a new DV port with the same key and MAC, and the guest regained carrier with its address intact. The same request against a guest-disconnected card (`connected=false`, `allowGuestControl=true`) also succeeded.
- **A failed apply leaves the card disconnected on its old attachment.** An Edit naming a nonexistent portgroup on the real switch, with `connected=true`, failed at the host stage with `InvalidDeviceSpec` (`com.vmware.vim.vm.error.invalidDvsPortBackingReconfig`). It left the card disconnected on its old backing and port. This was an Edit, not a Remove+Add; the R5 partial-apply behavior was not seen.
- **`startConnected` governs power-on.** A card disconnected with `startConnected=true` came back `connected=true` after guest shutdown and power-on. A pending replacement must therefore set `startConnected=false`, or a restart attaches it to the old allocation.
- **Reconfigure cannot be cancelled.** `ReconfigVM_Task` reported `cancelable=true`, but `CancelTask` returned `NotSupported` and the task completed. Cancellation of an in-flight NIC operation must therefore be a later, revalidated reconfigure, not a task cancel.

Not covered: VM Operator restart between steps, guests that enable `isolation.device.connectable` controls, and NSX/VPC attachments.

### R6 (platform half), 2026-11-28

The VM started with one `VirtualVmxnet3` on A. Unnumbered generated-MAC cards were then added on the same backing, powered off and running.

- **Unit and key assignment.** Unnumbered cards received the lowest free unit numbers in device-change order: two cards added powered off got units 8 and 9, and two hot-added got 10 and 11. In every case the device key was `4000 + (unit − 7)`, including an explicitly numbered card at unit 15 (key 4008). Key reuse after removal follows directly from this.
- **Refilled units are listed last.** After hot-removing the card at unit 8 and hot-adding one unnumbered card, the new card took unit 8 and key 4001 and was the **last** ethernet card in `config.hardware.device`. The list order stayed [7, 9, 10, 11, 8] across guest shutdown and power-on, so it is insertion order, not unit, key, or slot order. The guest named the cards by PCI order and showed the refilled card as `eth1`. So "observed device order" (as `MapEthernetDevicesToSpecIdx` and the T014 positional zip use it) differs from unit order and guest order once a card has been replaced. The legacy zip already uses this order, so parity holds. But on a legacy VM whose same-backing interface the old Remove+Add path replaced, the zip pairs that interface with a different adapter. That is the existing behavior, not a new divergence. Whether to keep it as a documented limitation or to sort by unit number (a parity change) is an owner decision for Q5; see the reload result below.
- **PCI slot follows add order.** In a mixed request (numbered unit 15 first, then an unnumbered card), the unnumbered card took unit 12 with slot 39, and the numbered card got slot 38. Slot order therefore follows device-change order, not unit order.
- **Stability.** Units, keys, MACs, slots, and list order were unchanged by guest shutdown and power-on.
- **List order is not stable across a configuration reload.** On a second VM, cards at units 7–9 had unit 8 removed and re-added while powered off, giving list order [7, 9, 8]. After power-on and a vMotion to another host, the order was [7, 8, 9], and it stayed so after vMotion back and after unregister and register. Whether power-on or the vMotion reordered it was not isolated. So an unchanged VM can see its ethernet cards reordered by vMotion or re-registration, and a positional zip "in observed device order" can then pair the same spec entries with different adapters. The same holds for the legacy `MapEthernetDevicesToSpecIdx` and `DefaultNICMatcher` zips on main. Sorting the remaining adapters by unit number (or key) would make the zip independent of list order. Unit order matched both the post-reload list order and the guest's PCI order in these runs. The feature owner chose unit-number order on 2026-11-29 (spec Q5 amendment, task T038).

The consumer-sharing part of the contract (planning, readiness, status, MAC observation, boot options, and tuning all using one zip) is a code property: the T014 matcher unit tests exercise it, and this experiment does not. Pending entries, unequal counts, restart before MAC observation, and unchanged-VM power-on require the Supervisor run.

### R8 (platform half), 2026-11-28

A running VM with two NICs carried static addresses (no DHCP on these networks), and guest data was polled once per second.

- **The `network` field is not a guest signal.** After a live backing change with key and MAC preserved, `guest.net[].network` named the new portgroup in the very next poll, and the reported IP stayed the same. vSphere derives `network` from the hardware, so it cannot show that the guest reconfigured.
- **Same-IP after an attachment change.** The guest kept its address and Tools kept reporting it. Nothing in the report distinguished "still valid" from "stale but unchanged".
- **Changed-IP latency.** When the guest changed its own address, the new value appeared about 17 s later.
- **Guest MAC override.** After the guest changed its interface MAC, Tools reported the new MAC with `deviceConfigId=-1`, no network name, and no IPs (the MAC-matched config stopped applying). The guest.net entries remained. Reports with `deviceConfigId=-1` must not be attributed to an adapter, by position or otherwise.
- **No Tools means no data, not stale data.** Stopping `vmtoolsd` cleared `guest.net` and `guest.ipAddress` at once, and they stayed empty through a later attachment change and a hot-add. After a guest reset, Tools reported running at about 16 s, and the first per-NIC entries appeared at about 52 s.
- **Every live Edit bounces carrier (R8C).** Guest carrier went down and up, and `systemd-networkd` logged "Lost carrier"/"Gained carrier", for each of these live Edits:
  - a same-switch backing change;
  - a cross-switch backing change;
  - a rebind to a new port on the same portgroup;
  - an external-ID-only change.

  A disconnect held carrier down, and the reconnect raised it. Carrier on the VM's other NIC did not change. A guest that renews DHCP on carrier change therefore gets a renewal trigger from any applied attachment change. Unrelated Edits also cause a brief outage, which is one more reason never to submit an Edit when nothing changed. GV (below) measured which Edits bounce carrier: a pure no-op Edit does not.

Not covered: DHCP-addressed guests (no DHCP server on these networks), Windows guests, and an acknowledgement or refresh signal from Tools (none exists in `GuestNicInfo`).

### R12, 2026-11-28

A running VM had a static address on its second NIC. It was shut down from the guest and then powered on, with and without `ResetGuestInformation`.

- **Powered on.** `ResetGuestInformation` fails with `InvalidState`.
- **Power-off clears NIC data even without a reset.** After guest shutdown, `guest.net` was empty and `guest.ipAddress` was blank. Hostname, guest ID, full name, and Tools version were retained.
- **Reset clears VM-wide guest identity too.** Powered off, the call succeeded. It cleared `guest.net` and additionally `hostName`, `guestId`, `guestFullName`, `toolsVersion`, `toolsRunningStatus` (empty), `guestState` (`unknown`), `ipStack`, and `disk`. The reset is VM-wide and gives nothing extra for NIC data, so it adds no value as a NIC revalidation step.
- **Next-boot recovery.** With or without a reset, and with the same or a changed address, Tools reported running about 19 s after power-on and the first per-NIC report arrived about 49 s after power-on. It carried the current address. No stale address was observed after any power cycle.

So vSphere guest NIC data is cleared whenever the VM powers off or Tools stops. Staleness is a running-VM problem only: the guest keeps reporting its old address after a live attachment change. The offline recovery path does not need `ResetGuestInformation`. Any staleness after a power cycle can only come from VM Operator's own copy in Kubernetes status, which must be invalidated by VM Operator, not by the vSphere cache. Privilege errors were not tested because the reset is unnecessary. A hard power-off (`PowerOffVM_Task`) of a VM with a reported address also cleared `guest.net` and `guest.ipAddress` immediately, keeping hostname and guest ID, the same as guest shutdown.

### R4, 2026-11-28

A `VirtualVmxnet3` on A, running and powered off, was edited to a disconnected (`connected`, `startConnected`, `allowGuestControl` all false) `VirtualEthernetCardNetworkBackingInfo` and then reverted to its DVPG with a portgroup-only backing.

- **Accepted, in both power states.** An empty `deviceName` reads back as `VirtualEthernetCardLegacyNetworkBackingInfo`. A nonexistent network name (`nichp-placeholder-does-not-exist`) is accepted and read back as given: vCenter does not check that the name exists.
- **The old DV port is released immediately.** The previous port reported no connectee as soon as the task completed, so a placeholder does detach the old attachment on VDS. Whether NSX/VPC release their port allocation on this signal was not tested.
- **Revert preserves identity.** Reverting kept the key, unit, MAC, and external ID, and in this run even the same port number, which was simply the lowest free port.
- **Hazard.** A placeholder name that happens to match a real standard portgroup on the host would become a real attachment. The empty-name legacy backing avoids that, but it is an unusual backing type that other code may not expect.

Q3 can be answered for VDS: a placeholder is technically viable and does release the DV port. Disconnect-in-place (R3) already meets the baseline, so leaving placeholder support deferred remains reasonable. Not covered: NSX-T and VPC, and power-on with a placeholder backing.

### VPC testbed, 2026-11-29

Environment for every result below: vCenter 9.2.0 build 25967536 (API 9.1.2.0; session 9.1.0.0), ESXi 9.2.0 build 25967516, NSX 9.2.0.0 build 25967425, and a Supervisor with NSX VPC networking in one vSphere Namespace. Each VPC subnet is carried by an NSX-backed ephemeral DVPG (`backingType=nsx`) whose `config.subnetId` names the subnet. The probe VMs were deployed from the Photon OS 5.0 content-library image (vmx-23, EFI, open-vm-tools 12.2.0, cloud-init 23.1.1) outside the namespace, because vCenter denies guest operations and cloning on namespace VMs. They are not managed by VM Operator. Each VPC card got its own `SubnetPort` CR, created with kubectl, and was built as VM Operator builds one: a portgroup-only DVPG backing, the `SubnetPort` attachment ID as `externalId`, and the `SubnetPort` MAC as a manual MAC. NSX state was read from the policy API: port realized state, address bindings, and the VIFs (VNICs) bound to each attachment. The harness is `hack/vcresearch/nic-hot-plug` (`VPC*` experiments). Pings to a peer VM on the same subnet failed; whether VPC policy or the guest firewall blocked them was not isolated, so traffic was checked by pinging each subnet's gateway.

**Ground truth.** A VM created by the stock VM Operator has a `VirtualVmxnet3` card on the subnet's DVPG with an NSX-assigned `portKey` UUID, a manual `04:50:56` MAC equal to the `SubnetPort` status MAC, and `externalId` equal to the attachment ID. Unlike VDS (R10), the card **reads back `subnetId`**, equal to the DVPG's `config.subnetId`, although VM Operator never sends it.

#### R1/R14 on VPC

- **Hot-add and hot-remove work.** A live hot-add of a `VirtualVmxnet3` on a new `SubnetPort` took about 7 s (about 1 s on VDS). The guest saw the interface within 4 s and reached the gateway once addressed. NSX bound the VNIC to the port. Hot-remove took about 7 s.
- **Same-unit Remove+Add works but is slow.** VMXNET3 onto a new `SubnetPort` succeeded in about 28 s (about 3 s on VDS). The new card reused the key and unit, the guest bound it under the same interface name, and traffic resumed. A VMXNET3→E1000e Remove+Add on the same attachment and MAC also took about 28 s and got the same DV port back; its source card was the one a duplicate attachment had disabled (below), so a same-unit Remove+Add recovers such a card.
- **NSX did not enforce MAC coherence here.** An E1000e added with a generated MAC (`00:50:56`), not the `SubnetPort` MAC, passed ICMP to the gateway under this testbed's default VPC security settings. NSX's realized binding kept the `SubnetPort` MAC, and its discovered bindings showed the VNIC's MAC. A stricter segment security profile was not tried.
- **A card without `externalId` gets an unmanaged NSX port.** vCenter accepted it, generated an external ID, and NSX created an untracked `VpcSubnetPort` named `default:<portKey>` with no IPv4 allocation. That port was still present right after the VM was destroyed and was gone at the next check, about 30 minutes later. VM Operator must never add a VPC card without its attachment ID. `getVPCSubnetPortDevice` checks the `Ready` condition and the logical-switch UUID but not an empty `status.attachment.id`; an Add should require one.
- **A second card with an attachment ID already in use takes over the port.** A hot-add reusing another card's `externalId` succeeded. The new card took the same DV port, and the original card dropped to `connected=false`, `connectable.status=unrecoverableError`, with its port cleared. It stayed dead after the duplicate was removed, and its traffic stopped, until the same-unit Remove+Add below replaced it. Recovery by an Edit was not tested. No two cards may carry the same VPC attachment ID, even briefly. A Remove+Add that reuses an attachment works only because the Remove is in the same task.
- **NSX's attachment state is not detachment evidence.** After a card was hot-removed or moved away, the old port still reported `attachment.state=ATTACHED` with the VM's `.vmx` listed as attacher. Only the VIF list emptied. The `SubnetPort` CR stayed `Ready` and has no field showing whether a VNIC uses it. On VPC the only applied-allocation evidence is therefore the card's own `externalId`.

#### R2/R3/R10 on VPC: attachment Edits

- **Restating the observed `subnetId` breaks a move.** An Edit built from the observed card that changes the DVPG and attachment fails before reaching the host, with `InvalidArgument` on `device.backing` (`com.vmware.vim.vpxd.dvs.subnetIdMismatch`), and leaves the card unchanged. With `subnetId` omitted, the same move succeeds, and the read-back `subnetId` becomes the new DVPG's. Moving back while keeping the stale ID fails the same way. Another subnet's ID on an unchanged backing also fails with the mismatch fault, and the matching ID or an omitted one is accepted. So on VPC, omission on a backing change is the valid way to "clear" the old subnet, and it is what VM Operator already does on its existing paths (`devices.go`, `nsxt.go`, `plan.go`, `reconcile.go`). The T026 attachment Edit (`validateAttachmentEdit`) instead returns `ErrClearUnsupported` when the observed card has a subnet ID and the backing changes. That is safe only because T026 is VDS-only; extending it to VPC needs omission, not refusal.
- **Live and powered-off moves work.** A live Edit to a different subnet's DVPG with the new attachment and the MAC kept succeeded in about 1.2 s. The card got a new DV port, NSX moved the VIF to the new port, and once the guest was readdressed it reached the new gateway. Powered off, the same move and a move that also changed the MAC both succeeded, and traffic worked after power-on with the guest seeing the new MAC. A no-op Edit restating the observed card, including `subnetId`, changed only `changeVersion`.
- **A live MAC change did not break traffic on VPC.** A live move that also set the new `SubnetPort` MAC changed the hardware MAC. The guest kept its old MAC (GV), but ICMP to the gateway still worked, because nothing enforced the binding (above). That differs from VDS with default security (R2G). The MAC rule from GV still stands, since the guest's view and the hardware disagree.
- **On VPC, `externalId` belongs to the port.** An `externalId`-only Edit that restated the observed `portKey` moved the card to a new DV port, which NSX bound to the new attachment; on VDS the same Edit keeps the port (R10). An explicit empty `<externalId></externalId>` with the port restated succeeded, but the card read back its original ID: on an NSX-backed DVPG the external ID cannot be cleared.
- **R3 on VPC.** Disconnect-in-place (`connected`, `startConnected`, `allowGuestControl` all false) kept the VIF bound to its port. A single Edit that applied a new attachment and reconnected succeeded, and traffic resumed on the new subnet.

#### R4 on VPC

A placeholder `VirtualEthernetCardNetworkBackingInfo` with an empty name, disconnected, is rejected while the observed `subnetId` is restated (`InvalidArgument`, `com.vmware.vim.vpxd.dvs.subnetIdOnNonDvpgBacking`, "Can't set both subnet ID and non-DVPG backing"). With `subnetId` omitted, it was accepted. The card lost its external ID and port, and NSX unbound the VIF, but the NSX port, its IP allocation, and the `SubnetPort` CR all remained. Reverting to the DVPG and attachment restored the same DV port key, and traffic resumed. A placeholder therefore detaches the VNIC but does not release the VPC allocation; only deleting the `SubnetPort` does.

#### R11 on VPC (Q8)

- **Allocations may overlap, including for one interface.** Two `SubnetPort`s on the same `SubnetSet` coexisted, with distinct IPs and MACs. So did two more, on different subnets, carrying the same `nsx.vmware.com/attachment_ref` as an existing VM's interface (three ports with one reference, as an interface's old and new allocations would have). A running card moved live from one to the other with both present, and deleting the old one afterwards did not affect it. nsx-operator requires the reference to name an existing VirtualMachine: a `SubnetPort` whose reference names a missing VM stays `NotReady`. So did a third that bound another port's MAC through `addressBindings`: NSX does not detect duplicate MACs. A port that bound another port's IP did not become ready, but because the `SubnetSet` had placed it on a different subnet, the duplicate-IP case is inconclusive.
- **One `SubnetSet` can span several L2 segments.** Once its first /27 filled, `vm-default` placed new ports on additional subnets with their own DVPGs and gateways. Two allocations from the same `SubnetSet` are therefore not necessarily on the same DVPG, and the guest's gateway can change.
- **Releasing the old allocation before the switch drops traffic.** Deleting a `SubnetPort` while a running card was attached to it was not blocked: the CR had no finalizer and was gone in about 3 s, and NSX deleted the port. The card stayed `connected` on its DV port, the VIF lingered, and traffic stopped at once. The old allocation must be retained until an observed card no longer carries its attachment ID, which is what the stock powered-off path does (below). Deleting the old port after a move Edit had been applied had no effect on the moved card.
- **Recreated names are new allocations.** A `SubnetPort` deleted and recreated under the same name got a new UID, attachment ID, MAC, and IP. The attachment ID is derived from the CR UID (its bytes are the ASCII of the UID's first 16 characters, with UUID version and variant bits set), so a new UID always means a new attachment. A→B→A after A was released is a fresh allocation; it reuses A only while A is retained.
- **A `SubnetPort`'s parent must not be changed.** The API accepted a patch from `subnetSet` to `subnet` on an existing `SubnetPort`. The CR stayed `Ready` with its old attachment ID and IP, and NSX no longer had a port for that attachment.
- **Subnet and SubnetSet names can collide, and VM Operator mishandles it.** A namespace can have a `Subnet` and a `SubnetSet` with the same name. `VPCCRName` ignores the kind, and `createVPCNetworkInterface` sets the parent only when it creates the CR. On the Supervisor, switching a powered-off VM's interface from a `Subnet` to a same-named `SubnetSet` kept the same `SubnetPort` (same UID, `spec.subnet` unchanged), and the VM reported `NetworkReady=True` while still on the old subnet. This happened with the branch build and again with the stock build, so it is an existing bug on main, independent of hot plug.
- **Stock behavior for a powered-off change.** With `MutableNetworks` on, re-pointing a stopped VM's interface from the default `SubnetSet` to a `Subnet` created the new `SubnetPort` (a new name, so no collision), applied one powered-off Edit of the same key with the new backing, attachment, and `SubnetPort` MAC, and deleted the old `SubnetPort` in the same pass. The whole sequence took under 12 s.

#### Supervisor runs with the branch

The branch (`2b5b2c2b6`) was deployed with its CRDs, and `supports_VM_service_network_hot_plug` was activated in the `Capabilities` status and the capabilities ConfigMap. `VMNetworkUnitNumbers` was off.

- **Parity.** A VM that the stock build created and re-pointed powered on under the branch with no NIC device change, and it got per-interface status (all True; `GuestInfoValid=Unknown/VMNotRunning` while off).
- **T025 status on VPC.** Adding an interface on a nonexistent `Subnet` to a running VM gave `NetworkReady=False/ProviderPending` naming `eth1`, with `ProviderPending` and `DeviceNotPresent` on the interface. Once the `Subnet` existed, `ProviderReady` turned True and the interface reported `PowerOffRequired`, with one Warning Event (live changes are not enabled). A VM Operator restart changed no condition, kept every `lastTransitionTime`, and emitted no new Event. Powering off applied the add, and both interfaces were Ready after power-on. Removing the interface from the running VM left a nameless retiring entry, `NetworkReady=False/PowerOffRequired` naming the adapter and unit, and `NetworkResourcesCleanedUp=False/CleanupPending` ("retained (AttachmentInUse)"). Powering off removed the adapter and the `SubnetPort` and cleared the condition.
- **T029 and R9 consumers on VPC.** A ClusterIP `VirtualMachineService` listed the VM's IP. At power-off, `primaryIP4` and the endpoint were withdrawn. The interface was re-pointed to another `Subnet` while off (a new MAC), and after power-on no stale address was published at any point. The Cloud-Init guest did not configure the new MAC, so it only had a link-local address (`GuestNetworkConfigSynced=False/NotSynced`) and the endpoint stayed empty. The stock build behaved the same on a fresh VM, so this is existing Cloud-Init behavior for a re-point after first boot, not a branch regression. The existing VPC re-point smoke test does not cover it: its VM is first powered on after the re-point, on a DHCP subnet. VPC rejects TCP readiness probes at admission, so the default-probe part of R9 does not apply to VPC.

Not covered on VPC: SR-IOV and VRDMA, Windows guests, live operations through VM Operator (`Policy.LiveChanges` is not wired), Edit-based recovery of a card that lost its port to a duplicate attachment, the duplicate-IP case, NSX-T (NCP) segments, and the R9 crash-between-steps cases, which have nothing to test until the T017 operation record exists. The experimental E2E cases were not run; the T029 VPC re-point case was reproduced by hand as above.

#### Supervisor runs with T026, 2026-11-30

Same testbed as above (vCenter 9.2.0 build 25967536, NSX 9.2.0.0 build 25967425), with `cb229cb40` deployed: the VPC and NSX-T attachment Edit (gated, `Policy.EditAttachments` false), the SubnetPort attachment-ID wait, and the VPC restore fold (`MatchRestored`). `supports_VM_service_network_hot_plug` was active and `VMNetworkUnitNumbers` was off.

- **Parity.** After the redeploy, the three managed VMs of the earlier runs (powered off, VPC `Subnet` interfaces) kept every adapter field (key, unit, MAC, external ID, subnet ID, port) and every VM and interface condition, including `lastTransitionTime`. No Event was emitted. The fourth VM carries `vmoperator.vmware.com/paused` from the earlier runs and was not reconciled.
- **Restore simulation.** A real NSX restore was not run. Its observation was reproduced instead: a VM was created with a spec `macAddr`, so VM Operator writes the MAC into the SubnetPort's address binding. Deleting the SubnetPort (cluster-admin; `supervisor-admin` may not) makes VM Operator recreate it with the same MAC and a new UID and attachment ID, which is what NSX leaves after a restore. The annotation `nsx/reconfigure-nic` was then set, with the interface names that nsx-operator writes (`UpdateReconfigureNicAnnotation` appends each restored interface's name, from the SubnetPort's attachment reference, separated by ", ").
- **Running VM.** Deleting the SubnetPort and setting `nsx/reconfigure-nic=eth0` led, within about 2 s, to one reconfigure that VM Operator logged as the restore task ("Reconfiguring VM network devices for restored VPC SubnetPorts", one device change). vCenter's event shows `device(4000)` modified: new `externalId` and DV port, MAC, unit, subnet ID, and PCI slot kept. The annotation was then removed, every condition was True, and one `NetworkInterfaceReady` Event was emitted. Setting the annotation again on the converged VM only removed it, with no device change.
- **Powered off.** The same steps while powered off replaced the adapter, as before: vCenter reused key 4000 and unit 7 (R1) but reset the PCI slot (`pciSlotNumber 33 -> <unset>`), the signature of Remove+Add. The powered-off path removed the annotation.
- **Named interfaces.** With the restore pending on `eth0` of a running VM and the annotation naming only `eth9`, nothing was applied for 30 s: `eth0` reported `PowerOffRequired`, and the annotation was removed because no named interface was pending. Naming `eth0` then gave the live Edit (no slot reset) and Ready.
- **IP.** The recreated SubnetPort got a new IP (172.26.0.58), while the guest kept its earlier lease (172.26.0.62), which VM Operator published from Tools about 15 s after the Edit. That is an artifact of the simulation, which makes a new allocation; a restore brings back the original allocation.

Not covered: a real NSX restore, the gated attachment Edit (needs `Policy.EditAttachments`), and a SubnetPort that reports Ready without an attachment ID, which nsx-operator could not be made to produce.

### T034 E2E runs on VDS and VPC, 2026-12-12 to 2026-12-14

The branch at `7a0f5c7f6` (controller image `1.9.0-7a0f5c7f6`) was exercised with the experimental E2E cases in `vm_networking.go`, `vm_guestcustomization.go`, `vm_nic_extra_config.go`, and the VPC cases, on one VDS and one VPC Supervisor (both Photon OS guests). The `experimental` labels were kept on every case. The first runs failed only because of wrong expectations in the new cases, which were corrected; no product code changed.

**Testbeds and capabilities**

- VDS testbed: `supports_VM_service_mutable_networks` and `supports_VM_service_network_hot_plug` on. `supports_vm_service_byo_network_interface`, `supports_vm_service_network_interface_unit_numbers`, and `supports_vm_service_classless_vm` off, so the external-interface, numbered-interface, and NIC-tuning cases skipped. Hot plug was added to `spec.supervisor` of the Capabilities CR, and the controller reads `status.supervisor`.
- VPC testbed: first run with hot plug off (capability-absent parity), then with all five capabilities on. Enabling is one-way, so the testbed stays enabled.

**Capability-absent parity (VPC, hot plug off).** The existing cases (mutability, status naming, power-off but no power-on with a pending interface, orphan provider-resource deletion, LinuxPrep re-customization after an add) passed unchanged. Every capability-gated case skipped.

**Passed on hardware** (AC numbers are those the case exercises):

| Case | VDS | VPC |
| --- | --- | --- |
| Status entry named after its Ethernet card; pending interface can power off but not on; provider resource of a removed interface deleted after its card is gone | pass | pass |
| Pending interface reports a status entry immediately (AC12) | pass | pass |
| Add and remove an interface of a running VM without a power cycle (AC1, AC2) | pass | pass |
| Adapter of a running VM replaced when its type changes, VMXNET3 and E1000e (AC24) | pass | pass |
| Stale guest data not reported across a powered-off attachment change (T029) | skipped (VPC only) | pass |
| Adapter of a re-pointed interface of a running VM replaced (T033) | skipped (VPC only) | pass |
| Old attachment kept while a re-pointed network is missing, then restored (AC5) | pass | pass |
| Power-on blocked until a missing re-pointed network is restored (G2) | pass | pass |
| Pending interface changes of a suspended VM applied when it resumes | pass | pass |
| Explicit adapter type on a hot-added interface (AC25) | pass | pass |
| LinuxPrep: live interface add and remove does not re-customize, the next power cycle does (G15) | pass | pass |
| External network interfaces, unit numbers, NIC tuning | skipped (capability off) | pass |

Cases that failed on their first run were fixed and rerun individually on the testbed where they failed; the full set was not rerun in one pass after the fixes. The VPC type-change case was rerun after the type-clearing step was removed from it (AC25 amendment), and the VDS run predates that removal.

**Not validated on hardware**

- Deferral of an unsupported live adapter change while an independent interface is added. The Photon guest does not support E1000 adapters, so the plan reports `DeviceChangeFailed` ("guest ID vmwarePhoton64Guest does not support VirtualE1000 adapters") rather than `PowerOffRequired`, and the case skips. It needs a guest that supports a type outside the validated live pairs.
- Re-point to a second VDS network (the namespace has one network), provider migration and overlap handoff (T028), operator restart with a replacement pending, a guest without PCI hot plug, a VM without Tools, Windows Sysprep, NSX-T, and SR-IOV.
- Guest invalidation when both the device key and MAC are reused after a type change (follow-on, see below).

**Findings**

- **A suspended VM is never reconfigured.** Interface changes made while it is suspended stay pending: the new interface reports `ProviderReady=False/ProviderPending` and `HardwareReady=Unknown/AttachmentUnknown` (the provider resource is not created until the VM runs), and there is no `PowerOffRequired` and no retiring entry for a removed interface. On resume the changes apply live and the removed interface's provider resource is deleted. When an interface is removed and a new one added in the same edit, the new interface takes over the unowned adapter (same device key and MAC); the adapter is not replaced. The status text during suspension does not say that resuming applies the change.
- **vSphere stops reporting the customization start time after a live NIC change** on the Photon guest. The customization hash annotation and the boot time are the reliable evidence that no re-customization happened.
- **Fresh VMs are rejected until upgraded.** With unit numbers on, a VM patched before its first reconcile is rejected with "modifying this VM is not allowed until it is upgraded". Cases that edit interfaces right after create must retry.
- **Classless VM and interface type.** With `supports_vm_service_classless_vm` on, the VMXNet3 tuning field is present on VMXNet3 interfaces, so changing the type needs the field cleared (`vmxnet3 tuning fields require interface type VMXNet3`), and the mutating webhook defaults an unset type to VMXNet3 on update. The owner decided on 2026-12-14 (AC25 and G16 amended) that an unset type takes the VM Class ConfigSpec device's type on create and is VMXNet3 only without one, and that on update the webhook default (VMXNet3) governs. The planner is unchanged: it accepts the observed type of an unset type, so the replacement comes from the webhook default, and capability-absent behavior is unchanged. The `type` godoc, `plan.md`, `provider-design.md`, `replacement.md`, and `model.md` were brought in line.
- **Same IP after a re-point on VPC.** A new SubnetPort can hand out the same address, so a different IP is not evidence of replacement. The cases check a new MAC at the same unit number, and a guest report that matches the new adapter.
- **AC24 versus the implementation.** AC24 and G16 were amended on 2026-12-14 (owner) to say a type change invalidates guest data when the device key or MAC changes, so the old wording no longer applies; the following describes the gap that remains. For a live replacement, vSphere gives the new card a new MAC, so a stale report fails the identity check. When key and MAC are both reused (a pinned MAC), the implementation accepts a stale report until Tools reports again; the persisted invalidation needs the operation record of T017 and R9, which is not built (Q7). The E2E cases check a changed MAC and cannot test the reuse case.

### T034 E2E run on VPC testbed 1959834, 2026-12-16

Controller image `1.9.0-1f48194d0` (branch HEAD at the start of the run; not redeployed). NSX (VPC) topology, Supervisor 10.162.110.15. All five network capabilities were on, so no gated case skipped. Selection: `LABEL_FILTER="smoke || experimental || core-functional"` with the mutability, LinuxPrep network change, unit number, NIC tuning, network interface, Ethernet card, and External network focus. Result: 25 passed, 2 failed, 10 pending (backup-restore and Veeam, not networking), 279 skipped. The `experimental` labels are kept on every case.

**Passed on this testbed**

- Existing mutability cases: add an interface with mutability on, and move an interface to a different subnet.
- LinuxPrep: re-run customization after an interface is added.
- Status named after the Ethernet card; pending interface powers off but not on; provider resource of a removed interface deleted after its card is gone; pending status reported immediately.
- Add and remove without a power cycle; adapter replaced when the type changes; no stale guest data across a powered-off attachment change; adapter of a re-pointed interface replaced.
- Old attachment kept while a re-pointed network is missing; power-on blocked until restored; suspended VM applies pending changes on resume; explicit adapter type on a hot-added interface.
- Unit-number backfill and stability cases; NIC tuning kept on each adapter when an interface is added while powered off.
- External network: mixed interfaces, power cycle, release on delete, and non-privileged user rejected.

**Failed on this testbed (not yet diagnosed)**

- External network interface add and remove (`vm_networking.go:456`). The admission webhook denied the spec patch with "modifying this VM is not allowed until it is upgraded". This matches the fresh-VM rule above, so the test most likely patched before the first reconcile finished. Not confirmed.
- LinuxPrep "re-customize only at the next start after a live network interface change" (`vm_guestcustomization.go:807`). It timed out after 300s with no customization start time, before any change was made. Guest reporting on this testbed is the first suspect. Not confirmed.

### Implementation verification on a Supervisor, 2026-11-15

Same vCenter/ESXi 9.2 VDS environment, with the hot-plug capability enabled and VM Operator built from the implementation branch. The VMs used Photon OS 5.0.

- Parity (after T011–T014, T023, T032 and again after T020): an existing Cloud-Init VM with one interface kept its adapter key, MAC, IP, and all conditions after the operator was redeployed. The only reconfigure was the routine backup ExtraConfig refresh.
- G15 (T032), withdrawn rule: with the second customization hash, a LinuxPrep VM customized at first power-on was not customized again after power-off, adding a second interface, and power-on. That rule was withdrawn on 2026-11-28 (spec Q9); with the single hash, the same sequence re-customizes the guest at the next start.
- G2 (T020): adding an interface on a nonexistent network to a running VM left it running with `VirtualMachineNetworkReady=False`, reason `ProviderPending`, naming the interface. A power-off request succeeded (previously blocked). A power-on request was held for 60 s with `VirtualMachinePowerStateSynced=False`. Removing the interface let the VM power on with its remaining adapter unchanged, and the pending provider resource was deleted. Before T022, each requeued pass emitted an `UpdateFailure` Event; T022 removes that.

### R13 / Q10: guest network after a NIC change, 2026-12-28 to 2026-12-29

Environment: vCenter 9.2.0 build 26064816 (API 9.1.2.0), VDS portgroups, VMXNET3 only. Guests: Ubuntu 24.04, AlmaLinux 9.9, Photon OS 5.0 and Windows Server 2022. Probe VMs are not managed by VM Operator. Most cases ran once.

**`CustomizeGuest_Task` on a running guest**

- **Guests.** Works on Ubuntu and AlmaLinux for add, remove and edit, without a reboot. Always follow it with `StartGuestNetwork_Task`: AlmaLinux, and Ubuntu with cloud-init active, apply the address only then. Photon is rejected as an unsupported distribution.
- **Windows.** The first call works and every later one fails with `CustomizationAcquireLock`, with VMware Tools 10.3.10 and 13.2.0. The script vCenter runs in the guest marks its lock file read-only and then deletes it with `Remove-Item` without `-Force`, which fails. `AbortCustomization_Task` times out and a reboot does not clear the lock. After deleting the file by hand, calls worked for remove, add, edit and after a reboot.
- **Credentials.** User name and password only were tried; Linux needs root. No form that avoids per-VM guest secrets was found, but other `GuestAuthentication` forms were not tested.
- **`nicSettingMap`.** It must list every NIC; a partial map fails with `NicSettingMismatch`. Order does not matter when MACs are given.
- **Disruption.** The longest gap in the existing NIC's traffic was 0.4 s on Ubuntu (3.3 s once on a busy host), 0.6 s on AlmaLinux and about 3.6 s on Windows. On Linux each call also changes `/etc/machine-id` and rebinds every NIC's driver, which destroys a macvlan stacked on a NIC.
- **Concurrency.** Of two calls at once, one succeeds and the other times out after 65 to 73 s. A ReconfigVM during a call succeeded once and once caused `GuestOperationsUnavailable`, which is transient.

**FlexPrep with `CustomizeVM_Task` on a powered-off VM**

- It is accepted, needs no guest credentials, and applied the settings at the next power-on on Ubuntu (one round), AlmaLinux and Windows (two rounds each: after a hot-add, and after a removal with a new address). The Windows lock problem does not occur. Hostname, and the machine-id (AlmaLinux) or MachineGuid (Windows), did not change.
- A guest with cloud-init installed can silently hand LinuxPrep to cloud-init (seen on AlmaLinux with its shipped `disable_vmware_customization: false`). FlexPrep was not tested in that setup.

**Cloud-Init hotplug, no guest credentials**

- With cloud-init 25.2 or later and its hotplug socket enabled, a hot-add is configured from the `guestinfo` metadata within seconds. Ubuntu 24.04 (26.2) works as shipped. AlmaLinux 9.9 (24.4) has no hook. Photon needs a newer package, the socket enabled, and a networkd reload.
- Metadata may be written before the add, in the same ReconfigVM, or right after it. The hook retries for about 19 s; metadata written 30 s later was missed, and a reboot with the same instance ID did not repair it. Remove+Add with a new MAC plus metadata in one ReconfigVM also works.
- An Edit of an existing NIC and a hot-remove raise no hook, so new metadata is ignored until the next hot-add.

**Recommendation for Q10 (owner decision pending).** Do not run `CustomizeGuest_Task` automatically: it needs root or Administrator secrets, has side effects beyond the network, and is broken on Windows after the first call. For running VMs, rely on Cloud-Init hotplug. When the MAC is known, send the metadata and the NIC change in one ReconfigVM. For LinuxPrep and Sysprep VMs, G15 stands; FlexPrep at the next start is a lighter alternative that keeps the guest's identity.

Not covered: NSX and VPC, SR-IOV, IPv6, and guests other than those listed.

## Draft decisions

Keep old backing plus disconnection as the baseline; make placeholder backing optional. Use explicit readiness data rather than conditions for control flow. Preserve unit-number identity and lazy bootstrap construction. Prefer unique matching evidence over destructive guesses. Keep old provider resources until observed detachment, even if this delays cleanup. Gate rollout of platform-dependent cases on the experiments above.

The user-requested status extension supersedes the initial no-new-fields scope: add per-interface conditions and observed hardware fields in an eligible API version, and assemble entries independently of Tools. See [status.md](./status.md). Treat guest-report consistency and source freshness as distinct claims; unvalidated refresh behavior remains Q7.

## Correctness review dispositions

The review tightened the plan in six areas: explicit replacement classification and field ownership; XML-presence semantics for clearing; attachment reconnection and cancellation; changeVersion/no-op handling plus atomic task fault isolation; allocation-specific cleanup; and actionable status with a tested guest-data recovery route. The feature owner's 2026-10-27 clarification supersedes the earlier saved-connection-policy proposal: automatically reconnect in the same reconfigure that applies a ready replacement, with no saved historical connection settings. Connected/StartConnected spec fields remain future work. [replacement.md](./replacement.md) is the detailed payload contract. The review also requires current resolved config to remain discoverable without running bootstrap, and shutdown to take precedence over new live NIC tasks.

Remaining rollout gates are intentional: live edit/MAC/subnet behavior (Q2/R10), API version/conversion (Q6, with spec 008's v1alpha6 precedent as the default), guest recovery and the shared operation record (Q7/R12), provider allocation handoff (Q8/R11), and network-only guest customization (Q10/R13, planned follow-on). Q9 is resolved (spec G15). The local experiment is not a substitute for these platform/provider tests.


## Review decisions (2026-10-31)

- Preserve the existing same-name orphan-CR Edit with the hot-plug capability absent. It preserves concrete adapter type and key; describing every existing attachment change as Remove+Add was incorrect. Upcoming explicit interface `spec.type` support (G16/T037) will replace a matched adapter on an explicit type mismatch; omitted type preserves existing hardware.
- Resolve Q5 with positional compatibility: after exact-number and unique claims, zip ambiguous legacy unnumbered interfaces in spec order with remaining observed hardware in device order (amended 2026-11-29: unit-number order; see R6). Planning, readiness, status, MAC observation, boot options, and tuning share that mapping. Do not filter pending entries out of the zip or use it for numbered misses. Guest-report-to-hardware validation remains a separate identity check.
- Capability enablement is one-way on supported testbeds. Disable/re-enable cycles are not a delivery requirement; restart and unfinished-operation recovery remain required.
- LinuxPrep/Sysprep are invoked only on an off-to-on transition, never to apply a hot-plug change to a running VM. Before power-on, hardware must match the current desired configuration regardless of the customization-hash policy. The review’s hash and task-order observations concerned the next power-on, not live customization or permission to start with stale hardware. The feature owner identified a future VC customization API improvement to clear pending customization; its availability and adoption are follow-up work, not an assumed current API or a prerequisite for hardware hot plug.
