// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package vmlifecycle

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vmdk"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apierrorsutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	"github.com/vmware-tanzu/vm-operator/api/v1alpha6/common"
	"github.com/vmware-tanzu/vm-operator/pkg/conditions"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
	pkgconst "github.com/vmware-tanzu/vm-operator/pkg/constants"
	pkgctx "github.com/vmware-tanzu/vm-operator/pkg/context"
	pkglog "github.com/vmware-tanzu/vm-operator/pkg/log"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/constants"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/network"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/vcenter"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/virtualmachine"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/virtualmachine/extraconfig"
	"github.com/vmware-tanzu/vm-operator/pkg/providers/vsphere/virtualmachine/networkextraconfig"
	vmoprecord "github.com/vmware-tanzu/vm-operator/pkg/record"
	"github.com/vmware-tanzu/vm-operator/pkg/topology"
	pkgutil "github.com/vmware-tanzu/vm-operator/pkg/util"
	kubeutil "github.com/vmware-tanzu/vm-operator/pkg/util/kube"
	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
	vmopv1util "github.com/vmware-tanzu/vm-operator/pkg/util/vmopv1"
	pkgvol "github.com/vmware-tanzu/vm-operator/pkg/util/volumes"
)

type ReconcileStatusData struct {
	// ComputePolicyQuerier is used to map the VM's compute policies to
	// affinity Tags when the affinity status feature is enabled. When nil,
	// the compute-policy query is skipped.
	ComputePolicyQuerier ComputePolicyQuerier

	// HomeStoragePolicyQuerier is used to find the storage policy of the VM's
	// home directory, which determines status.volumeAttributesClassName. When
	// nil, that field is not reconciled.
	HomeStoragePolicyQuerier HomeStoragePolicyQuerier

	// NetworkDeviceKeysToSpecIdxNaming maps the network device's DeviceKey to
	// its corresponding index in the VM's Spec.Network.Interfaces[]. It is
	// the name-resolution counterpart of the exact-only mapping that
	// network.MapEthernetDevicesToSpecIdx also returns: the same mapping plus
	// relaxed fallback entries for numbered interfaces that missed their
	// exact slot. It is
	// used ONLY to label status entries with their spec name — a wrong entry
	// can mislabel a status entry but can never move hardware (spec.md G13,
	// I15). It must never be used for hardware changes or boot selection.
	NetworkDeviceKeysToSpecIdxNaming map[int32]int

	// NetworkDeviceKeysToUnitNumber maps the network device's DeviceKey to
	// its observed vSphere PCI unit number. Populated only when the
	// VMNetworkUnitNumbers feature is enabled; when nil,
	// status.network.interfaces[i].unitNumber is not written.
	NetworkDeviceKeysToUnitNumber map[int32]int32

	// NetworkPolicy is the network policy of the pass. When its
	// InterfaceStatus field is true, status.network.interfaces is assembled
	// spec-first from NetworkInfo instead of from the interfaces VMware Tools
	// reports.
	NetworkPolicy network.Policy

	// NetworkInfo is the matched network observation of the pass. It is used
	// only when NetworkPolicy.InterfaceStatus is true.
	NetworkInfo *network.Info
}

func ReconcileStatus(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	vcVM *object.VirtualMachine,
	data ReconcileStatusData) error {

	vm := vmCtx.VM

	// This is implicitly true: ensure the condition is set since it is how we
	// determine the old v1a1 Phase.
	conditions.MarkTrue(vm, vmopv1.VirtualMachineConditionCreated)

	var errs []error

	errs = append(errs, reconcileStatusAnno2Conditions(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusClass(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusPowerState(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusPlatform(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusHardware(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusHardwareVersion(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusGuest(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusStorage(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusZone(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusNodeName(vmCtx, k8sClient, vcVM, data)...)
	errs = append(errs, reconcileStatusController(vmCtx, k8sClient, vcVM, data)...)

	cfg := pkgcfg.FromContext(vmCtx.Context)

	if cfg.Features.VMServiceClasslessVM {
		errs = append(errs, reconcileStatusExtraConfig(vmCtx, k8sClient, vcVM, data)...)
		errs = append(errs, reconcileComputeConfigSynced(vmCtx, k8sClient, vcVM, data)...)
		errs = append(errs, reconcileStatusNetworkExtraConfig(vmCtx, k8sClient, vcVM, data)...)
	}

	if cfg.Features.VMSharedDisks {
		errs = append(errs, reconcileHardwareCondition(vmCtx, k8sClient, vcVM, data)...)
	}

	if cfg.AsyncSignalEnabled {
		errs = append(errs, reconcileStatusProbe(vmCtx, k8sClient, vcVM, data)...)
	}

	if cfg.Features.VMGroups {
		errs = append(errs, reconcileStatusGroup(vmCtx, k8sClient, vcVM, data)...)
	}

	if cfg.Features.VMSnapshots {
		errs = append(errs, reconcileStatusSnapshot(vmCtx, k8sClient, vcVM, data)...)
	}

	// The affinity status never returns an error, and it clears the status
	// when the feature is disabled.
	ReconcileAffinityStatus(vmCtx, k8sClient, data.ComputePolicyQuerier)

	MarkReconciliationCondition(vmCtx.VM)

	return apierrorsutil.NewAggregate(errs)
}

var anno2ConditionRegex = regexp.MustCompile(`^condition.vmoperator.vmware.com.protected/(.+)?$`)

// reconcileStatusAnno2Conditions sets conditions on the VM based on
// annotation values.
func reconcileStatusAnno2Conditions(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	for k, v := range vmCtx.VM.Annotations {
		if anno2ConditionRegex.MatchString(k) {
			var (
				t string
				s metav1.ConditionStatus
				r string
				m string
			)
			p := strings.Split(v, ";")
			if len(p) > 0 {
				t = p[0]
			}
			if len(p) > 1 {
				s = metav1.ConditionStatus(p[1])
			}
			if len(p) > 2 {
				r = p[2]
			}
			if len(p) > 3 {
				m = p[3]
			}
			if t != "" {
				switch s {
				case metav1.ConditionFalse:
					conditions.MarkFalse(vmCtx.VM, t, r, m+"%s", "")
				case metav1.ConditionTrue:
					conditions.MarkTrue(vmCtx.VM, t)
				default:
					conditions.MarkUnknown(vmCtx.VM, t, r, m+"%s", "")
				}
			}
		}
	}

	return nil
}

func reconcileStatusClass(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	if vmopv1util.IsClasslessVM(*vmCtx.VM) {
		vmCtx.VM.Status.Class = nil
	} else if vmCtx.VM.Status.Class == nil {
		// When resize is enabled, don't backfill the class from the spec
		// since we don't know if the class has been applied to the VM.
		// When resize is enabled, this field is updated after a successful
		// resize.
		if !pkgcfg.FromContext(vmCtx.Context).Features.VMResizeCPUMemory {
			vmCtx.VM.Status.Class = &common.LocalObjectRef{
				APIVersion: vmopv1.GroupVersion.String(),
				Kind:       "VirtualMachineClass",
				Name:       vmCtx.VM.Spec.ClassName,
			}
		}
	}

	if pkgcfg.FromContext(vmCtx.Context).Features.VMResizeCPUMemory {
		MarkVMClassConfigurationSynced(vmCtx, vmCtx.VM, k8sClient)
	}

	return nil
}

func reconcileStatusGroup(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error {

	var errs []error

	if err := vmopv1util.UpdateGroupLinkedCondition(
		vmCtx,
		vmCtx.VM,
		k8sClient,
	); err != nil {
		errs = append(errs, err)
	}

	return errs
}

func reconcileStatusHardware(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	config := vmCtx.MoVM.Config
	if config == nil {
		return nil
	}

	// ── CPU status ──────────────────────────────────────────────────────────

	if cpuTotal := config.Hardware.NumCPU; cpuTotal > 0 {
		if vmCtx.VM.Status.Hardware == nil {
			vmCtx.VM.Status.Hardware = &vmopv1.VirtualMachineHardwareStatus{}
		}

		cpuStatus := &vmopv1.VirtualMachineCPUAllocationStatus{
			Total: cpuTotal,
		}

		if a := config.CpuAllocation; a != nil {
			if res := a.Reservation; res != nil && *res > 0 {
				cpuStatus.Reservation = *res
			}
		}

		if pkgcfg.FromContext(vmCtx.Context).Features.VMServiceClasslessVM {
			if a := config.CpuAllocation; a != nil {
				// Nil or -1 Limit means unlimited in vSphere; only surface explicit positive limits.
				if lim := a.Limit; lim != nil && *lim >= 0 {
					cpuStatus.Limit = lim
				}
			}

			if cps := config.Hardware.NumCoresPerSocket; cps != nil {
				cpuStatus.CoresPerSocket = cps
			}

			if st := config.Hardware.SimultaneousThreads; st > 0 {
				cpuStatus.SimultaneousThreads = ptr.To(st)
			}

			if ls := config.LatencySensitivity; ls != nil {
				cpuStatus.LatencySensitivity = string(ls.Level)
			}

			cpuStatus.HotAddEnabled = config.CpuHotAddEnabled
			cpuStatus.IOMMUEnabled = config.Flags.VvtdEnabled
			cpuStatus.NestedHardwareVirtualizationEnabled = config.NestedHVEnabled
			cpuStatus.PerformanceCountersEnabled = config.VPMCEnabled

			if n := config.NumaInfo; n != nil {
				cpuStatus.VNUMA = &vmopv1.VirtualMachineVNUMATopologyStatus{
					CoresPerNumaNode:     n.CoresPerNumaNode,
					AutoCoresPerNumaNode: n.AutoCoresPerNumaNode,
				}
			}
		}

		vmCtx.VM.Status.Hardware.CPU = cpuStatus
	}

	// ── Memory status ────────────────────────────────────────────────────────

	if memTotal := int64(config.Hardware.MemoryMB); memTotal > 0 {
		if vmCtx.VM.Status.Hardware == nil {
			vmCtx.VM.Status.Hardware = &vmopv1.VirtualMachineHardwareStatus{}
		}

		memStatus := &vmopv1.VirtualMachineMemoryAllocationStatus{}

		// vSphere's MemoryMB (and MemoryAllocation.{Reservation,Limit}) are
		// always binary mebibyte counts, not decimal megabytes — convert via
		// virtualmachine.MbToBytes to match every other MemoryMB conversion
		// in this codebase (e.g. pkg/util/vmopv1/compute_overwrite.go's
		// desiredMemoryAllocation and the ConfigSpec.MemoryMB assignment), so
		// status round-trips to the same byte value as spec.memory.
		memStatus.Total = kubeutil.BytesToResource(virtualmachine.MbToBytes(memTotal))

		if a := config.MemoryAllocation; a != nil {
			if res := a.Reservation; res != nil && *res > 0 {
				memStatus.Reservation = kubeutil.BytesToResource(virtualmachine.MbToBytes(*res))
			}
		}

		if pkgcfg.FromContext(vmCtx.Context).Features.VMServiceClasslessVM {
			if a := config.MemoryAllocation; a != nil {
				// Nil or -1 Limit means unlimited in vSphere; only surface explicit positive limits.
				if lim := a.Limit; lim != nil && *lim >= 0 {
					memStatus.Limit = kubeutil.BytesToResource(virtualmachine.MbToBytes(*lim))
				}
			}

			memStatus.ReservationLockedToMax = config.MemoryReservationLockedToMax
			memStatus.HotAddEnabled = config.MemoryHotAddEnabled
		}

		vmCtx.VM.Status.Hardware.Memory = memStatus
	}

	if vmCtx.VM.Status.Hardware != nil {
		vmCtx.VM.Status.Hardware.VGPUs = nil
	}

	for _, d := range config.Hardware.Device {
		switch td := d.(type) {

		//
		// PCI Passthrough
		//
		case *vimtypes.VirtualPCIPassthrough:

			//
			// nVidia vGPU
			//
			if b, ok := td.Backing.(*vimtypes.VirtualPCIPassthroughVmiopBackingInfo); ok {
				migrationType := vmopv1.VirtualMachineVGPUMigrationTypeNone
				if m := b.EnhancedMigrateCapability; m != nil && *m {
					migrationType = vmopv1.VirtualMachineVGPUMigrationTypeEnhanced
				} else if m := b.MigrateSupported; m != nil && *m {
					migrationType = vmopv1.VirtualMachineVGPUMigrationTypeNormal
				}

				if vmCtx.VM.Status.Hardware == nil {
					vmCtx.VM.Status.Hardware = &vmopv1.VirtualMachineHardwareStatus{}
				}

				vmCtx.VM.Status.Hardware.VGPUs = append(
					vmCtx.VM.Status.Hardware.VGPUs,
					vmopv1.VirtualMachineHardwareVGPUStatus{
						Type:          vmopv1.VirtualMachineVGPUTypeNVIDIA,
						Profile:       b.Vgpu,
						MigrationType: migrationType,
					})
			}

		//
		// vTPM
		//
		case *vimtypes.VirtualTPM:
			if vmCtx.VM.Status.Crypto == nil {
				vmCtx.VM.Status.Crypto = &vmopv1.VirtualMachineCryptoStatus{}
			}
			vmCtx.VM.Status.Crypto.HasVTPM = true
		}

	}

	return nil
}

// reconcileComputeConfigSynced sets VirtualMachineConditionComputeConfigSynced by
// running OverwriteSpecComputeConfig as a dry-run against the live vSphere config.
// This follows the same observational pattern as all other status conditions: the
// condition reflects whether the spec is fully synced to the live VM state and is
// refreshed on every reconcile loop regardless of whether a reconfigure was needed.
func reconcileComputeConfigSynced(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	if vmCtx.MoVM.Config == nil {
		return nil
	}

	poweredOn := vmCtx.MoVM.Runtime.PowerState == vimtypes.VirtualMachinePowerStatePoweredOn
	var dryRunCS vimtypes.VirtualMachineConfigSpec
	blocked, blockedPowerOff := vmopv1util.OverwriteSpecComputeConfig(
		*vmCtx.VM, *vmCtx.MoVM.Config, poweredOn, &dryRunCS)

	switch {
	case len(blocked) > 0:
		conditions.MarkFalse(vmCtx.VM,
			vmopv1.VirtualMachineConditionComputeConfigSynced,
			vmopv1.VirtualMachinePrerequisiteNotMetReason,
			"Prerequisites not met: %s",
			strings.Join(blocked, "; "))
	case len(blockedPowerOff) > 0:
		conditions.MarkFalse(vmCtx.VM,
			vmopv1.VirtualMachineConditionComputeConfigSynced,
			vmopv1.VirtualMachinePowerOffRequiredReason,
			"VM power off required to apply: %s",
			strings.Join(blockedPowerOff, ", "))
	case !reflect.DeepEqual(dryRunCS, vimtypes.VirtualMachineConfigSpec{}):
		// Spec compute fields differ from live vSphere state.
		conditions.MarkFalse(vmCtx.VM,
			vmopv1.VirtualMachineConditionComputeConfigSynced,
			vmopv1.VirtualMachineComputeConfigMismatchReason,
			"Spec compute fields differ from the live vSphere configuration")
	default:
		conditions.MarkTrue(vmCtx.VM, vmopv1.VirtualMachineConditionComputeConfigSynced)
	}
	return nil
}

func reconcileStatusPowerState(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	vmCtx.VM.Status.PowerState = vmopv1util.ConvertPowerState(vmCtx.Logger,
		vmCtx.MoVM.Runtime.PowerState)

	return nil
}

// reconcileStatusPlatform updates the VM's status with immutable metadata
// from vCenter, including identifiers (UniqueID, BiosUUID, InstanceUUID)
// and provider-specific information like the creation timestamp and the
// managed object ID of the host the VM runs on.
func reconcileStatusPlatform(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	// TODO(v1alpha6): Deprecate and migrate these fields to the Provider status.
	vmCtx.VM.Status.UniqueID = vmCtx.MoVM.Self.Value
	vmCtx.VM.Status.BiosUUID = vmCtx.MoVM.Summary.Config.Uuid
	vmCtx.VM.Status.InstanceUUID = vmCtx.MoVM.Summary.Config.InstanceUuid

	if vmCtx.VM.Status.Provider == nil {
		vmCtx.VM.Status.Provider = &vmopv1.VirtualMachineProviderStatus{}
	}
	// The creation timestamp is immutable once set.
	if vmCtx.VM.Status.Provider.CreationTimestamp == nil {
		if config := vmCtx.MoVM.Config; config != nil && config.CreateDate != nil {
			vmCtx.VM.Status.Provider.CreationTimestamp = &metav1.Time{Time: *config.CreateDate}
		}
	}

	// The host's managed object ID is what the volume controllers map back to
	// the Supervisor Node a host-local PVC must be provisioned on.
	if host := vmCtx.MoVM.Summary.Runtime.Host; host != nil {
		vmCtx.VM.Status.Provider.HostID = host.Value
	} else {
		vmCtx.VM.Status.Provider.HostID = ""
	}

	return nil
}

func reconcileStatusHardwareVersion(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	hardwareVersion, _ := vimtypes.ParseHardwareVersion(
		vmCtx.MoVM.Summary.Config.HwVersion)
	vmCtx.VM.Status.HardwareVersion = int32(hardwareVersion)

	return nil
}

func reconcileStatusZone(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	vcVM *object.VirtualMachine,
	_ ReconcileStatusData) []error {

	var errs []error

	zoneLabel := vmCtx.VM.Labels[corev1.LabelTopologyZone]
	zoneStatus := vmCtx.VM.Status.Zone

	// The label value is protected by the VM validation webhook for non-privileged users,
	// but in case the value was accidentally changed by like kube-admin relook the zone.
	if zoneLabel == "" || zoneLabel != zoneStatus {
		clusterMoRef, err := vcenter.GetResourcePoolOwnerMoRef(
			vmCtx, vcVM.Client(), vmCtx.MoVM.ResourcePool.Value)
		if err != nil {
			errs = append(errs, err)
		} else {
			zoneName, err := topology.LookupZoneForClusterMoID(
				vmCtx, k8sClient, clusterMoRef.Value)
			if err != nil {
				errs = append(errs, err)
			} else {
				if vmCtx.VM.Labels == nil {
					vmCtx.VM.Labels = map[string]string{}
				}
				vmCtx.VM.Labels[corev1.LabelTopologyZone] = zoneName
				vmCtx.VM.Status.Zone = zoneName
			}
		}
	}

	return errs
}

func reconcileStatusSnapshot(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error {

	var errs []error
	if err := SyncVMSnapshotTreeStatus(vmCtx, k8sClient); err != nil {
		errs = append(errs, err)
	}

	return errs
}

func reconcileStatusGuest(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	data ReconcileStatusData) []error { //nolint:unparam

	var extraConfig map[string]string
	if config := vmCtx.MoVM.Config; config != nil {
		extraConfig = object.OptionValueList(config.ExtraConfig).StringMap()
	}

	if data.NetworkPolicy.InterfaceStatus {
		features := pkgcfg.FromContext(vmCtx).Features
		st, _ := network.FromContext(vmCtx)
		planInput := network.NewPlanInput(vmCtx, st, vmCtx.VM, vmCtx.MoVM)
		planInput.Policy = data.NetworkPolicy
		updateSpecFirstNetworkStatus(
			vmCtx.VM,
			vmCtx.MoVM,
			extraConfig,
			data.NetworkInfo,
			specFirstOptions{
				unitNumbers: features.VMNetworkUnitNumbers,
				policy:      data.NetworkPolicy,
				// The planner's decision for the same observation, so that
				// status reports a change that waits for power-off as the
				// planner defers it, including on a pass that does not plan.
				actions: network.ProposedActions(data.NetworkInfo, planInput),
				emit: func(e interfaceEvent) {
					recorder := vmoprecord.FromContext(vmCtx)
					if e.warning {
						recorder.Warnf(vmCtx.VM, e.reason, "%s", e.message)
					} else {
						recorder.Eventf(vmCtx.VM, e.reason, "%s", e.message)
					}
				},
			})
	} else {
		updateGuestNetworkStatus(
			vmCtx.VM,
			vmCtx.MoVM.Guest,
			extraConfig,
			data.NetworkDeviceKeysToSpecIdxNaming,
			data.NetworkDeviceKeysToUnitNumber)
	}

	if vmCtx.MoVM.Summary.Guest != nil && vmCtx.MoVM.Summary.Guest.HostName != "" {
		if vmCtx.VM.Status.Network == nil {
			vmCtx.VM.Status.Network = &vmopv1.VirtualMachineNetworkStatus{}
		}
		vmCtx.VM.Status.Network.HostName = vmCtx.MoVM.Summary.Guest.HostName
	}
	MarkVMToolsRunningStatusCondition(vmCtx.VM, vmCtx.MoVM.Guest)
	MarkCustomizationInfoCondition(vmCtx.VM, vmCtx.MoVM.Guest)
	MarkBootstrapCondition(vmCtx.VM, extraConfig)

	if config := vmCtx.MoVM.Config; config != nil {
		guestID := vmCtx.MoVM.Config.GuestId
		guestName := vmCtx.MoVM.Config.GuestFullName
		if guestID != "" || guestName != "" {
			if vmCtx.VM.Status.Guest == nil {
				vmCtx.VM.Status.Guest = &vmopv1.VirtualMachineGuestStatus{}
			}
			vmCtx.VM.Status.Guest.GuestID = guestID
			vmCtx.VM.Status.Guest.GuestFullName = guestName
		}
	}

	return nil
}

// reconcileStatusStorage updates the status for all storage-related fields.
func reconcileStatusStorage(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	_ *object.VirtualMachine,
	data ReconcileStatusData) []error {

	var errs []error //nolint:prealloc // variadic append of unknown size; nil result preserved

	updateChangeBlockTracking(vmCtx.VM, vmCtx.MoVM)
	updateVolumeStatus(vmCtx)
	errs = append(errs, updateStorageUsage(vmCtx)...)
	errs = append(errs, reconcileStatusVolumeAttributesClass(vmCtx, k8sClient, data)...)

	return errs
}

func reconcileStatusNodeName(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	vcVM *object.VirtualMachine,
	_ ReconcileStatusData) []error {

	var errs []error

	nodeName, err := getRuntimeHostHostname(
		vmCtx, vcVM, vmCtx.MoVM.Summary.Runtime.Host)
	if err != nil {
		errs = append(errs, err)
	} else {
		vmCtx.VM.Status.NodeName = nodeName
	}

	return errs
}

// updateProbeStatus updates a VM's status with the results of the configured
// readiness probes.
// Please note, this function returns early if the configured probe is TCP.
func reconcileStatusProbe(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	p := vmCtx.VM.Spec.ReadinessProbe
	if p == nil || p.TCPSocket != nil {
		return nil
	}

	var (
		result      probeResult
		resultMsg   string
		extraConfig map[string]string
	)

	if config := vmCtx.MoVM.Config; config != nil {
		extraConfig = object.OptionValueList(config.ExtraConfig).StringMap()
	}

	switch {
	case p.GuestHeartbeat != nil:
		result, resultMsg = updateProbeStatusHeartbeat(vmCtx.VM, vmCtx.MoVM)
	case p.GuestInfo != nil:
		result, resultMsg = updateProbeStatusGuestInfo(vmCtx.VM, extraConfig)
	}

	var cond *metav1.Condition
	switch result {
	case probeResultSuccess:
		cond = conditions.TrueCondition(vmopv1.ReadyConditionType)
	case probeResultFailure:
		cond = conditions.FalseCondition(
			vmopv1.ReadyConditionType, probeReasonNotReady, "%s", resultMsg)
	default:
		cond = conditions.UnknownCondition(
			vmopv1.ReadyConditionType, probeReasonUnknown, "%s", resultMsg)
	}

	// Emit event when the condition is added or its status changes.
	if c := conditions.Get(vmCtx.VM, cond.Type); c == nil || c.Status != cond.Status {
		recorder := vmoprecord.FromContext(vmCtx)
		if cond.Status == metav1.ConditionTrue {
			recorder.Eventf(vmCtx.VM, probeReasonReady, "")
		} else {
			recorder.Eventf(vmCtx.VM, cond.Reason, cond.Message)
		}

		// Log the time when the VM changes its readiness condition.
		pkglog.FromContextOrDefault(vmCtx).Info(
			"VM resource readiness probe condition updated",
			"condition.status", cond.Status,
			"time", cond.LastTransitionTime,
			"reason", cond.Reason)
	}

	conditions.Set(vmCtx.VM, cond)

	return nil
}

func getRuntimeHostHostname(
	ctx context.Context,
	vcVM *object.VirtualMachine,
	host *vimtypes.ManagedObjectReference) (string, error) {

	if host != nil {
		return object.NewHostSystem(vcVM.Client(), *host).ObjectName(ctx)
	}
	return "", nil
}

// extractIPFromAddress extracts the IP address from a string that may contain CIDR notation.
func extractIPFromAddress(address string) string {
	ip, _, err := pkgutil.ParseIP(address)
	if err != nil || ip == nil {
		return ""
	}
	return ip.String()
}

// findInterfaceContainingIP finds the index of the interface that contains the given IP.
func findInterfaceContainingIP(ip string, ifaces []vmopv1.VirtualMachineNetworkInterfaceStatus) int {
	// Normalize the input IP for comparison
	normalizedIP := extractIPFromAddress(ip)
	if normalizedIP == "" {
		return -1
	}
	for i, iface := range ifaces {
		if iface.IP == nil {
			continue
		}
		for _, addr := range iface.IP.Addresses {
			if extractIPFromAddress(addr.Address) == normalizedIP {
				return i
			}
		}
	}
	return -1
}

// primaryIPsInNICData returns true when the per-NIC data from gi.Net[] is
// either absent (nothing to cross-check) or already contains every non-empty
// primary IP. When gi.IpAddress (fast, summary scalar set by vCenter) and
// gi.Net[] (slow, per-NIC data published by VMware Tools) diverge across a
// reconcile loop this returns false, preventing a premature Synced condition.
func primaryIPsInNICData(
	ip4, ip6 string,
	ifaces []vmopv1.VirtualMachineNetworkInterfaceStatus) bool {

	if len(ifaces) == 0 {
		return true
	}
	if ip4 != "" && findInterfaceContainingIP(ip4, ifaces) < 0 {
		return false
	}
	if ip6 != "" && findInterfaceContainingIP(ip6, ifaces) < 0 {
		return false
	}
	return true
}

// extractIPsFromInterface extracts IP addresses of the specified family from an interface.
func extractIPsFromInterface(iface vmopv1.VirtualMachineNetworkInterfaceStatus, isIPv4Required bool, validatePrimaryIP func(string) net.IP) []string {
	var result []string
	if iface.IP == nil {
		return result
	}
	for _, addr := range iface.IP.Addresses {
		ipStr := extractIPFromAddress(addr.Address)
		if ipStr == "" {
			continue
		}
		if a := validatePrimaryIP(ipStr); a != nil {
			if (isIPv4Required && a.To4() != nil) || (!isIPv4Required && a.To4() == nil) {
				result = append(result, ipStr)
			}
		}
	}
	return result
}

func guestNicInfoToInterfaceStatus(
	name string,
	deviceKey int32,
	guestNicInfo *vimtypes.GuestNicInfo) vmopv1.VirtualMachineNetworkInterfaceStatus {

	status := vmopv1.VirtualMachineNetworkInterfaceStatus{
		Name:      name,
		DeviceKey: deviceKey,
	}

	if guestNicInfo.MacAddress != "" {
		status.IP = &vmopv1.VirtualMachineNetworkInterfaceIPStatus{
			MACAddr: guestNicInfo.MacAddress,
		}
	}

	if guestIPConfig := guestNicInfo.IpConfig; guestIPConfig != nil {
		if status.IP == nil {
			status.IP = &vmopv1.VirtualMachineNetworkInterfaceIPStatus{}
		}

		status.IP.AutoConfigurationEnabled = guestIPConfig.AutoConfigurationEnabled
		status.IP.Addresses = convertNetIPConfigInfoIPAddresses(guestIPConfig.IpAddress)

		if guestIPConfig.Dhcp != nil {
			status.IP.DHCP = convertNetDhcpConfigInfo(guestIPConfig.Dhcp)
		}
	}

	if dnsConfig := guestNicInfo.DnsConfig; dnsConfig != nil {
		status.DNS = convertNetDNSConfigInfo(dnsConfig)
	}

	return status
}

func guestIPStackInfoToIPStackStatus(guestIPStack *vimtypes.GuestStackInfo) vmopv1.VirtualMachineNetworkIPStackStatus {
	status := vmopv1.VirtualMachineNetworkIPStackStatus{}

	if dhcpConfig := guestIPStack.DhcpConfig; dhcpConfig != nil {
		status.DHCP = convertNetDhcpConfigInfo(dhcpConfig)
	}

	if dnsConfig := guestIPStack.DnsConfig; dnsConfig != nil {
		status.DNS = convertNetDNSConfigInfo(dnsConfig)
	}

	if ipRouteConfig := guestIPStack.IpRouteConfig; ipRouteConfig != nil {
		status.IPRoutes = convertNetIPRouteConfigInfo(ipRouteConfig)
	}

	status.KernelConfig = convertKeyValueSlice(guestIPStack.IpStackConfig)

	return status
}

func convertNetIPConfigInfoIPAddresses(ipAddresses []vimtypes.NetIpConfigInfoIpAddress) []vmopv1.VirtualMachineNetworkInterfaceIPAddrStatus {
	if len(ipAddresses) == 0 {
		return nil
	}

	out := make([]vmopv1.VirtualMachineNetworkInterfaceIPAddrStatus, 0, len(ipAddresses))
	for _, guestIPAddr := range ipAddresses {
		ipAddrStatus := vmopv1.VirtualMachineNetworkInterfaceIPAddrStatus{
			Address: guestIPAddr.IpAddress,
			Origin:  guestIPAddr.Origin,
			State:   guestIPAddr.State,
		}
		if guestIPAddr.Lifetime != nil {
			ipAddrStatus.Lifetime = metav1.NewTime(*guestIPAddr.Lifetime)
		}

		out = append(out, ipAddrStatus)
	}
	return out
}

func convertNetDNSConfigInfo(dnsConfig *vimtypes.NetDnsConfigInfo) *vmopv1.VirtualMachineNetworkDNSStatus {
	return &vmopv1.VirtualMachineNetworkDNSStatus{
		DHCP:          dnsConfig.Dhcp,
		DomainName:    dnsConfig.DomainName,
		HostName:      dnsConfig.HostName,
		Nameservers:   pkgutil.Dedupe(dnsConfig.IpAddress),
		SearchDomains: pkgutil.Dedupe(dnsConfig.SearchDomain),
	}
}

func convertNetDhcpConfigInfo(dhcpConfig *vimtypes.NetDhcpConfigInfo) *vmopv1.VirtualMachineNetworkDHCPStatus {
	if ipv4, ipv6 := dhcpConfig.Ipv4, dhcpConfig.Ipv6; ipv4 != nil || ipv6 != nil {
		status := &vmopv1.VirtualMachineNetworkDHCPStatus{}

		if ipv4 != nil {
			status.IP4.Enabled = ipv4.Enable
			status.IP4.Config = convertKeyValueSlice(ipv4.Config)
		}
		if ipv6 != nil {
			status.IP6.Enabled = ipv6.Enable
			status.IP6.Config = convertKeyValueSlice(ipv6.Config)
		}

		return status
	}

	return nil
}

func convertNetIPRouteConfigInfo(routeConfig *vimtypes.NetIpRouteConfigInfo) []vmopv1.VirtualMachineNetworkIPRouteStatus {
	if len(routeConfig.IpRoute) == 0 {
		return nil
	}

	// Try to skip routes that are likely not interesting or useful to external users - especially on
	// TKG nodes - that would otherwise just clutter the Status output.
	skipRoute := func(ipRoute vimtypes.NetIpRouteConfigInfoIpRoute) bool {
		network, prefix := ipRoute.Network, ipRoute.PrefixLength

		ip := net.ParseIP(network)
		if ip == nil {
			return true
		}

		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return true
		}

		if ip.To4() != nil {
			return prefix == 32
		}

		return ip.To16() == nil || ip.IsInterfaceLocalMulticast() || ip.IsMulticast()
	}

	out := make([]vmopv1.VirtualMachineNetworkIPRouteStatus, 0, 1)
	for _, ipRoute := range routeConfig.IpRoute {
		if skipRoute(ipRoute) {
			continue
		}

		out = append(out, vmopv1.VirtualMachineNetworkIPRouteStatus{
			Gateway: vmopv1.VirtualMachineNetworkIPRouteGatewayStatus{
				Device:  ipRoute.Gateway.Device,
				Address: ipRoute.Gateway.IpAddress,
			},
			NetworkAddress: fmt.Sprintf("%s/%d", ipRoute.Network, ipRoute.PrefixLength),
		})
	}
	return out
}

func convertKeyValueSlice(s []vimtypes.KeyValue) []common.KeyValuePair {
	if len(s) == 0 {
		return nil
	}

	out := make([]common.KeyValuePair, 0, len(s))
	for i := range s {
		out = append(out, common.KeyValuePair{Key: s[i].Key, Value: s[i].Value})
	}
	return out
}

func MarkVMToolsRunningStatusCondition(
	vm *vmopv1.VirtualMachine,
	guestInfo *vimtypes.GuestInfo) {

	if guestInfo == nil || guestInfo.ToolsRunningStatus == "" {
		conditions.MarkUnknown(vm, vmopv1.VirtualMachineToolsCondition, "NoGuestInfo", "")
		return
	}

	switch guestInfo.ToolsRunningStatus {
	case string(vimtypes.VirtualMachineToolsRunningStatusGuestToolsNotRunning):
		conditions.MarkFalse(vm, vmopv1.VirtualMachineToolsCondition, vmopv1.VirtualMachineToolsNotRunningReason, "VMware Tools is not running")
	case string(vimtypes.VirtualMachineToolsRunningStatusGuestToolsRunning), string(vimtypes.VirtualMachineToolsRunningStatusGuestToolsExecutingScripts):
		conditions.MarkTrue(vm, vmopv1.VirtualMachineToolsCondition)
	default:
		conditions.MarkUnknown(vm, vmopv1.VirtualMachineToolsCondition, "Unknown", "Unexpected VMware Tools running status")
	}
}

func MarkCustomizationInfoCondition(vm *vmopv1.VirtualMachine, guestInfo *vimtypes.GuestInfo) {
	if guestInfo == nil || guestInfo.CustomizationInfo == nil {
		conditions.MarkUnknown(vm, vmopv1.GuestCustomizationCondition, "NoGuestInfo", "")
		return
	}

	switch guestInfo.CustomizationInfo.CustomizationStatus {
	case string(vimtypes.GuestInfoCustomizationStatusTOOLSDEPLOYPKG_IDLE), "":
		conditions.MarkTrue(vm, vmopv1.GuestCustomizationCondition)
	case string(vimtypes.GuestInfoCustomizationStatusTOOLSDEPLOYPKG_PENDING):
		conditions.MarkFalse(vm, vmopv1.GuestCustomizationCondition, vmopv1.GuestCustomizationPendingReason, "")
	case string(vimtypes.GuestInfoCustomizationStatusTOOLSDEPLOYPKG_RUNNING):
		conditions.MarkFalse(vm, vmopv1.GuestCustomizationCondition, vmopv1.GuestCustomizationRunningReason, "")
	case string(vimtypes.GuestInfoCustomizationStatusTOOLSDEPLOYPKG_SUCCEEDED):
		conditions.MarkTrue(vm, vmopv1.GuestCustomizationCondition)
	case string(vimtypes.GuestInfoCustomizationStatusTOOLSDEPLOYPKG_FAILED):
		errorMsg := guestInfo.CustomizationInfo.ErrorMsg
		if errorMsg == "" {
			errorMsg = "vSphere VM Customization failed due to an unknown error."
		}
		conditions.MarkFalse(vm, vmopv1.GuestCustomizationCondition, vmopv1.GuestCustomizationFailedReason, "%s", errorMsg)
	default:
		errorMsg := guestInfo.CustomizationInfo.ErrorMsg
		if errorMsg == "" {
			errorMsg = "Unexpected VM Customization status"
		}
		conditions.MarkFalse(vm, vmopv1.GuestCustomizationCondition, "Unknown", "%s", errorMsg)
	}
}
func MarkReconciliationCondition(vm *vmopv1.VirtualMachine) {
	switch vm.Labels[vmopv1.PausedVMLabelKey] {
	case "devops":
		conditions.MarkFalse(vm, vmopv1.VirtualMachineReconcileReady, vmopv1.VirtualMachineReconcilePausedReason,
			"Virtual Machine reconciliation paused by DevOps")
	case "admin":
		conditions.MarkFalse(vm, vmopv1.VirtualMachineReconcileReady, vmopv1.VirtualMachineReconcilePausedReason,
			"Virtual Machine reconciliation paused by Admin")
	case "both":
		conditions.MarkFalse(vm, vmopv1.VirtualMachineReconcileReady, vmopv1.VirtualMachineReconcilePausedReason,
			"Virtual Machine reconciliation paused by Admin, DevOps")
	default:
		conditions.MarkTrue(vm, vmopv1.VirtualMachineReconcileReady)
	}
}

func MarkBootstrapCondition(
	vm *vmopv1.VirtualMachine,
	extraConfig map[string]string) {

	status, reason, msg, ok := pkgutil.GetBootstrapConditionValues(extraConfig)
	if !ok {
		conditions.Delete(vm, vmopv1.GuestBootstrapCondition)
		return
	}

	if status {
		c := conditions.TrueCondition(vmopv1.GuestBootstrapCondition)
		if reason != "" {
			c.Reason = reason
		}
		c.Message = msg
		conditions.Set(vm, c)
	} else {
		conditions.MarkFalse(vm, vmopv1.GuestBootstrapCondition, reason, "%s", msg)
	}
}

func MarkVMClassConfigurationSynced(
	ctx context.Context,
	vm *vmopv1.VirtualMachine,
	k8sClient ctrlclient.Client) {

	className := vm.Spec.ClassName
	if className == "" {
		conditions.Delete(vm, vmopv1.VirtualMachineClassConfigurationSynced)
		return
	}

	// NOTE: This performs the same checks as vmopv1util.ResizeNeeded() but we can't use
	// just the return value of that function because we need more details, and we want
	// to avoid having to fetch the class if we can.

	lraName, lraUID, lraGeneration, exists := vmopv1util.GetLastResizedAnnotation(*vm)
	if !exists || lraName == "" {
		_, sameClassResize := vm.Annotations[vmopv1.VirtualMachineSameVMClassResizeAnnotation]
		if sameClassResize {
			conditions.MarkFalse(vm, vmopv1.VirtualMachineClassConfigurationSynced, "SameClassResize", "")
		} else {
			// Brownfield VM so just marked as synced.
			conditions.MarkTrue(vm, vmopv1.VirtualMachineClassConfigurationSynced)
		}
		return
	}

	if vm.Spec.ClassName != lraName {
		// Most common need resize case.
		conditions.MarkFalse(vm, vmopv1.VirtualMachineClassConfigurationSynced, "ClassNameChanged", "")
		return
	}

	// Depending on what we did in the prior session update code for this VM, we might already
	// have fetched the class but the way the code is structured today, it isn't very easy for
	// us to pass that to here. So just refetch it again.
	//
	// Note that for this situation we'll only do a resize if the SameVMClassResizeAnnotation
	// is present but use this condition to inform if the class has changed and a user could
	// opt-in to a resize.

	vmClass := vmopv1.VirtualMachineClass{}
	if err := k8sClient.Get(ctx, ctrlclient.ObjectKey{Name: className, Namespace: vm.Namespace}, &vmClass); err != nil {
		if apierrors.IsNotFound(err) {
			conditions.MarkUnknown(vm, vmopv1.VirtualMachineClassConfigurationSynced, "ClassNotFound", "")
		} else {
			conditions.MarkUnknown(vm, vmopv1.VirtualMachineClassConfigurationSynced, err.Error(), "")
		}
		return
	}

	if string(vmClass.UID) == lraUID && vmClass.Generation == lraGeneration {
		conditions.MarkTrue(vm, vmopv1.VirtualMachineClassConfigurationSynced)
	} else {
		conditions.MarkFalse(vm, vmopv1.VirtualMachineClassConfigurationSynced, "ClassUpdated", "")
	}
}

var (
	emptyNetConfig   vmopv1.VirtualMachineNetworkConfigStatus
	emptyIfaceConfig vmopv1.VirtualMachineNetworkConfigInterfaceStatus
)

// UpdateNetworkStatusConfig updates the provided VM's status.network.config
// field with information from the provided bootstrap arguments. This is useful
// for folks booting VMs without bootstrap engines who may wish to manually
// configure the VM's networking with the valid IP configuration for this VM.
func UpdateNetworkStatusConfig(vm *vmopv1.VirtualMachine, args BootstrapArgs) {

	if vm == nil {
		panic("vm is nil")
	}

	// Define the network configuration to update. However, it is not assigned
	// to the VM's status.network.config field unless nc is non-empty before
	// this function ends.
	var nc vmopv1.VirtualMachineNetworkConfigStatus

	// Update the global DNS information.
	{
		hn, dn, ns, sd := args.HostName, args.DomainName, args.DNSServers, args.SearchSuffixes
		lhn, ldn, lns, lsd := len(hn) > 0, len(dn) > 0, len(ns) > 0, len(sd) > 0
		if lhn || ldn || lns || lsd {
			nc.DNS = &vmopv1.VirtualMachineNetworkConfigDNSStatus{}
			if lhn {
				nc.DNS.HostName = hn
			}
			if ldn {
				nc.DNS.DomainName = dn
			}
			if lns {
				nc.DNS.Nameservers = ns
			}
			if lsd {
				nc.DNS.SearchDomains = sd
			}
		}
	}

	// Iterate over each network result.
	for i := range args.NetBootstraps {

		// Declare the interface's config status.
		var ifc vmopv1.VirtualMachineNetworkConfigInterfaceStatus

		// Define a short alias for the indexed result.
		r := args.NetBootstraps[i]

		// Grab a temp copy of the result's IP configuration list to make it
		// more obvious that the purpose of the next three lines of code is not
		// to update the r.IPConfigs directly.
		ipConfigs := args.NetBootstraps[i].IPConfigs

		// The intended DHCP configuration is presented per interface, so if
		// there are no resulting IP configs, but DHCP4 or DHCP6 is configured,
		// go ahead and create a single, fake IP config so the DHCP info can be
		// collected the same way below.
		if len(ipConfigs) == 0 && (r.DHCP4 || r.DHCP6) {
			ipConfigs = []network.NetworkInterfaceIPConfig{{}}
		}

		// If there *are* resulting IP configs, then ensure the field ifc.IP
		// is not nil so avoid an NPE later. We do not initialize this field
		// unless there *are* resulting IP configs to avoid an empty object
		// when printing the VM's status.
		if len(ipConfigs) > 0 {
			ifc.IP = &vmopv1.VirtualMachineNetworkConfigInterfaceIPStatus{}
		}

		// Iterate over each of the result's IP configurations.
		for j := range ipConfigs {
			ipc := ipConfigs[j]

			// Assign the gateways.
			if gw := ipc.Gateway; gw != "" {
				if ipc.IsIPv4 && ifc.IP.Gateway4 == "" {
					ifc.IP.Gateway4 = gw
				} else if !ipc.IsIPv4 && ifc.IP.Gateway6 == "" {
					ifc.IP.Gateway6 = gw
				}
			}

			// Append the IP address.
			if ip := ipc.IPCIDR; ip != "" {
				ifc.IP.Addresses = append(ifc.IP.Addresses, ip)
			}

			// Update DHCP information.
			if v4, v6 := r.DHCP4, r.DHCP6; v4 || v6 {
				ifc.IP.DHCP = &vmopv1.VirtualMachineNetworkConfigDHCPStatus{}
				if v4 {
					ifc.IP.DHCP.IP4 = &vmopv1.VirtualMachineNetworkConfigDHCPOptionsStatus{
						Enabled: v4,
					}
				}
				if v6 {
					ifc.IP.DHCP.IP6 = &vmopv1.VirtualMachineNetworkConfigDHCPOptionsStatus{
						Enabled: v6,
					}
				}
			}

			// Update DNS information.
			{
				ns, sd := r.Nameservers, r.SearchDomains
				if ln, ls := len(ns), len(sd); ln > 0 || ls > 0 {
					ifc.DNS = &vmopv1.VirtualMachineNetworkConfigDNSStatus{}
					if ln > 0 {
						ifc.DNS.Nameservers = ns
					}
					if ls > 0 {
						ifc.DNS.SearchDomains = sd
					}
				}
			}
		}

		if ip := ifc.IP; ip != nil && len(ip.Addresses) > 0 {
			slices.Sort(ifc.IP.Addresses)
		}

		// Only append the interface config if it is not empty.
		if !reflect.DeepEqual(ifc, emptyIfaceConfig) {
			// Do not assign the name until the very end so as to not disrupt
			// the comparison with the empty struct.
			ifc.Name = r.Name

			nc.Interfaces = append(nc.Interfaces, ifc)
		}
	}

	// If the network config ended up empty, then ensure the VM's field
	// status.network.config is nil IFF status.network is non-nil.
	// Otherwise, assign the network config to the VM's status.network.config
	// field.
	if reflect.DeepEqual(nc, emptyNetConfig) {
		if vm.Status.Network != nil {
			vm.Status.Network.Config = nil
		}
	} else {
		if vm.Status.Network == nil {
			vm.Status.Network = &vmopv1.VirtualMachineNetworkStatus{}
		}
		vm.Status.Network.Config = &nc
	}
}

// validatePrimaryIP returns the parsed IP address when ip may be a primary IP
// address, otherwise nil. Local IP addresses, i.e. addresses that are only
// valid on the guest OS, are ignored. Please note this does not include
// private, or RFC 1918 (IPv4) and RFC 4193 (IPv6) addresses, ex. 192.168.0.2.
func validatePrimaryIP(ip string) net.IP {
	if a := net.ParseIP(ip); len(a) > 0 {
		if !a.IsUnspecified() &&
			!a.IsLinkLocalMulticast() &&
			!a.IsLinkLocalUnicast() &&
			!a.IsLoopback() {
			return a
		}
	}
	return nil
}

// updateGuestNetworkStatus updates the provided VM's status.network
// field with information from the guestInfo.
//
// deviceKeyToSpecIdx must be the NAME-RESOLUTION map (ReconcileStatusData.
// NetworkDeviceKeysToSpecIdxNaming), not the authoritative one: its relaxed
// fallback entries keep a Tools-reported entry named when its spec interface
// is a numbered miss (G13). A wrong entry here can only mislabel a status
// entry. deviceKeysToUnitNumber is nil when VMNetworkUnitNumbers is off, in
// which case the status unitNumber field is never written.
func updateGuestNetworkStatus(
	vm *vmopv1.VirtualMachine,
	gi *vimtypes.GuestInfo,
	extraConfig map[string]string,
	deviceKeyToSpecIdx map[int32]int,
	deviceKeysToUnitNumber map[int32]int32) {

	var (
		primaryIP4      string
		primaryIP6      string
		ifaceStatuses   []vmopv1.VirtualMachineNetworkInterfaceStatus
		ipStackStatuses []vmopv1.VirtualMachineNetworkIPStackStatus
	)

	if gi != nil {
		if ip := gi.IpAddress; ip != "" {
			if a := validatePrimaryIP(ip); a != nil {
				if a.To4() != nil {
					primaryIP4 = ip
				} else {
					primaryIP6 = ip
				}
			}
		}

		if len(gi.Net) > 0 {
			var ifaceSpecs []vmopv1.VirtualMachineNetworkInterfaceSpec
			if vm.Spec.Network != nil {
				ifaceSpecs = vm.Spec.Network.Interfaces
			}

			for i := range gi.Net {
				deviceKey := gi.Net[i].DeviceConfigId

				// Skip pseudo devices.
				if deviceKey < 0 {
					continue
				}

				var ifaceName string
				if idx, ok := deviceKeyToSpecIdx[deviceKey]; ok && idx < len(ifaceSpecs) {
					ifaceName = ifaceSpecs[idx].Name
				}

				ifaceStatus := guestNicInfoToInterfaceStatus(
					ifaceName,
					deviceKey,
					&gi.Net[i])

				// Observed unit number for this entry's device; only written
				// when the capability is enabled (non-nil map).
				if u, ok := deviceKeysToUnitNumber[deviceKey]; ok {
					ifaceStatus.UnitNumber = ptr.To(u)
				}

				ifaceStatuses = append(
					ifaceStatuses,
					ifaceStatus)
			}
		}

		if lip := len(gi.IpStack); lip > 0 {
			ipStackStatuses = make([]vmopv1.VirtualMachineNetworkIPStackStatus, lip)
			for i := range gi.IpStack {
				ipStackStatuses[i] = guestIPStackInfoToIPStackStatus(&gi.IpStack[i])
			}
		}
	}

	if bs := vm.Spec.Bootstrap; bs != nil && bs.CloudInit != nil {
		// When CloudInit is used, prefer the local IPs that the VMware datasource publishes.
		if ip4 := extraConfig[constants.CloudInitGuestInfoLocalIPv4Key]; ip4 != "" {
			if a := validatePrimaryIP(ip4); a != nil && a.To4() != nil {
				primaryIP4 = ip4
			}
		}

		if ip6 := extraConfig[constants.CloudInitGuestInfoLocalIPv6Key]; ip6 != "" {
			if a := validatePrimaryIP(ip6); a != nil && a.To4() == nil {
				primaryIP6 = ip6
			}
		}
	}

	// See cloud-init issue: https://github.com/canonical/cloud-init/issues/6851
	// LinuxPrep does not report dual stack IPs. It reports only one primary IP.
	// Fallback when guest-reported primaries are incomplete (common in some dual-stack / cloud-init cases).
	// Same-interface cross-family fill only applies if that interface reports exactly one usable address
	// of the missing family—otherwise we do not guess. The all-empty sole-NIC path uses the same rule
	// per family. Usable addresses exclude loopback, unspecified, and link-local (validatePrimaryIP).
	if len(ifaceStatuses) > 0 {
		switch {
		case primaryIP4 != "" && primaryIP6 == "":
			// Try to find IPv6 on the same interface as IPv4
			if idx := findInterfaceContainingIP(primaryIP4, ifaceStatuses); idx >= 0 {
				ipv6Addrs := extractIPsFromInterface(ifaceStatuses[idx], false, validatePrimaryIP)
				if len(ipv6Addrs) == 1 {
					primaryIP6 = ipv6Addrs[0]
				}
			}
		case primaryIP6 != "" && primaryIP4 == "":
			// Try to find IPv4 on the same interface as IPv6
			if idx := findInterfaceContainingIP(primaryIP6, ifaceStatuses); idx >= 0 {
				ipv4Addrs := extractIPsFromInterface(ifaceStatuses[idx], true, validatePrimaryIP)
				if len(ipv4Addrs) == 1 {
					primaryIP4 = ipv4Addrs[0]
				}
			}
		case primaryIP4 == "" && primaryIP6 == "":
			// Both empty, try first interface, if its the only interface present.
			if len(ifaceStatuses) == 1 {
				ipv4Addrs := extractIPsFromInterface(ifaceStatuses[0], true, validatePrimaryIP)
				ipv6Addrs := extractIPsFromInterface(ifaceStatuses[0], false, validatePrimaryIP)
				if len(ipv4Addrs) == 1 {
					primaryIP4 = ipv4Addrs[0]
				}
				if len(ipv6Addrs) == 1 {
					primaryIP6 = ipv6Addrs[0]
				}
			}
		}
	}

	var (
		lip4 = len(primaryIP4) > 0
		lip6 = len(primaryIP6) > 0
		lip  = len(ipStackStatuses) > 0
		lis  = len(ifaceStatuses) > 0
	)

	if lip4 || lip6 || lip || lis {
		if vm.Status.Network == nil {
			vm.Status.Network = &vmopv1.VirtualMachineNetworkStatus{}
		}
		vm.Status.Network.PrimaryIP4 = primaryIP4
		vm.Status.Network.PrimaryIP6 = primaryIP6
		vm.Status.Network.IPStacks = ipStackStatuses
		vm.Status.Network.Interfaces = ifaceStatuses

		// TODO(akutz) Handle additional situations:
		//             - The VM has IPv4 but not IPv6 and vice versa
		//             - The network may be disabled, not have interfaces, etc.
		if primaryIP4 != "" || primaryIP6 != "" {
			if primaryIPsInNICData(primaryIP4, primaryIP6, ifaceStatuses) {
				c := conditions.TrueCondition(
					vmopv1.VirtualMachineGuestNetworkConfigSynced)
				c.Reason = "Synced"
				c.Message = fmt.Sprintf(
					"IPv4=%q, IPv6=%q", primaryIP4, primaryIP6)
				conditions.Set(vm, c)
			} else {
				conditions.MarkFalse(vm,
					vmopv1.VirtualMachineGuestNetworkConfigSynced,
					"NotSynced",
					"guest primary IPs (IPv4=%q, IPv6=%q)"+
						" not yet reflected in per-NIC data",
					primaryIP4, primaryIP6)
			}
		} else {
			conditions.MarkFalse(
				vm,
				vmopv1.VirtualMachineGuestNetworkConfigSynced,
				"NotSynced",
				"%s",
				"Neither IPv4 nor IPv6 address reported by guest")
		}
	} else if vm.Status.Network != nil {
		if cfg := vm.Status.Network.Config; cfg != nil {
			// Config is the only field we need to preserve.
			vm.Status.Network = &vmopv1.VirtualMachineNetworkStatus{
				Config: cfg,
			}
		} else {
			vm.Status.Network = nil
		}
	}

}

// Reasons used on status.network.interfaces[].conditions in addition to the
// reasons the API and the network package define.
const (
	// NetworkInterfaceGuestReportAmbiguousReason is the GuestInfoValid reason
	// when VMware Tools reports more than one guest record for the device key
	// of the interface's adapter, so no record can be associated with it.
	NetworkInterfaceGuestReportAmbiguousReason = "GuestReportAmbiguous"

	// NetworkInterfaceObservationUnavailableReason is the reason used when the
	// VM's network interfaces and virtual hardware were not observed.
	NetworkInterfaceObservationUnavailableReason = "ObservationUnavailable"

	// NetworkInterfaceConnectionFailedReason is the reason used when the
	// adapter of a running VM reports an unrecoverable connection error, e.g.
	// a card hot-added to a backing the host cannot connect it to (research
	// R5).
	NetworkInterfaceConnectionFailedReason = "ConnectionFailed"
)

// specFirstOptions holds the inputs of the spec-first interface status
// besides the VM and its observation.
type specFirstOptions struct {
	// policy is the network Policy of the pass.
	policy network.Policy

	// unitNumbers is the value of the VMNetworkUnitNumbers feature. Without
	// it, status.network.interfaces[].unitNumber is not written, as the
	// installed CRD does not have the field.
	unitNumbers bool

	// actions are the planner's proposed actions for the observation, from
	// network.ProposedActions. They describe the hardware changes that are
	// waiting for power-off and the adapters that are being removed.
	actions []network.Action

	// emit, when not nil, is called for each interface transition Event.
	emit func(interfaceEvent)
}

// specFirstNetworkStatus is the spec-first assembly of the interface status
// entries of one pass.
type specFirstNetworkStatus struct {
	// interfaces holds one entry per desired interface in spec order,
	// followed by one entry per adapter that no desired interface claims, in
	// device key order.
	interfaces []vmopv1.VirtualMachineNetworkInterfaceStatus

	// eligible holds the indexes in interfaces of the entries whose accepted
	// guest addresses may select the primary IP addresses.
	eligible []int

	// reported is the number of entries with accepted guest information.
	reported int

	// invalidated is true when the guest information of an interface was
	// withheld because its attachment is changing.
	invalidated bool

	// events are the interface transitions to report as Events.
	events []interfaceEvent
}

// interfaceEvent is an Event about a transition of an interface status
// entry.
type interfaceEvent struct {
	warning bool
	reason  string
	message string
}

// Reasons of the Events about interface status transitions.
const (
	// NetworkInterfaceReadyEventReason is used when a desired interface
	// becomes Ready after it was not.
	NetworkInterfaceReadyEventReason = "NetworkInterfaceReady"

	// NetworkInterfacePowerOffRequiredEventReason is used when a network
	// change starts to wait for the VM to be powered off.
	NetworkInterfacePowerOffRequiredEventReason = "NetworkInterfacePowerOffRequired"
)

// transitionEvents returns the Events for the transition of an interface
// status entry from the conditions prev to the conditions cur. Only
// transitions are reported, so an unchanged wait is not reported again on
// every pass:
//
//   - Ready becoming True after it was reported and not True, e.g. once a
//     planned Add or Replace is observed. An entry that is Ready when it is
//     first reported, e.g. after the capability is enabled, is not reported.
//   - HardwareReady becoming False with PowerOffRequired, including for a
//     new entry.
func transitionEvents(subject string, prev, cur []metav1.Condition) []interfaceEvent {
	var out []interfaceEvent
	old, now := conditions.Conditions(prev), conditions.Conditions(cur)

	if r := now.Get(vmopv1.VirtualMachineNetworkInterfaceConditionReady); r != nil &&
		r.Status == metav1.ConditionTrue {

		if p := old.Get(r.Type); p != nil && p.Status != metav1.ConditionTrue {
			out = append(out, interfaceEvent{
				reason:  NetworkInterfaceReadyEventReason,
				message: fmt.Sprintf("%s is ready", subject),
			})
		}
	}

	if h := now.Get(vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady); h != nil &&
		h.Status == metav1.ConditionFalse && h.Reason == network.PlanReasonPowerOffRequired {

		if p := old.Get(h.Type); p == nil || p.Status != h.Status || p.Reason != h.Reason {
			out = append(out, interfaceEvent{
				warning: true,
				reason:  NetworkInterfacePowerOffRequiredEventReason,
				message: h.Message,
			})
		}
	}

	return out
}

// guestNICReports indexes the per-NIC guest information VMware Tools
// reports, together with the facts every guest report depends on.
type guestNICReports struct {
	poweredOn    bool
	toolsRunning bool
	byKey        map[int32][]*vimtypes.GuestNicInfo
}

// guestVerdict is the outcome of validating the guest information for one
// adapter. report is set only when the information is accepted.
type guestVerdict struct {
	condition *metav1.Condition
	report    *vimtypes.GuestNicInfo
}

// updateSpecFirstNetworkStatus updates the provided VM's status.network field
// with one entry per desired interface, in spec order, before any provider
// resource or adapter exists. Each entry is overlaid with the observed
// hardware of the adapter the shared match claims for it, and with the guest
// information VMware Tools reports for that adapter only when the guest
// record's device key and MAC address agree with the adapter. Adapters no
// desired interface claims follow in device key order without a name. Guest
// records for devices that are no longer present are dropped.
//
// The primary IP addresses are selected only from accepted guest addresses on
// eligible interfaces, so a global guest IP address or a cloud-init hint that
// no accepted per-interface report corroborates is not published.
//
// status.network.config and status.network.hostName are owned by other
// contributors and are preserved.
func updateSpecFirstNetworkStatus(
	vm *vmopv1.VirtualMachine,
	moVM mo.VirtualMachine,
	extraConfig map[string]string,
	info *network.Info,
	opts specFirstOptions) {

	reports := newGuestNICReports(moVM)
	st := buildSpecFirstInterfaceStatuses(vm, info, reports, opts)
	if opts.emit != nil {
		for _, e := range st.events {
			opts.emit(e)
		}
	}

	var ipStackStatuses []vmopv1.VirtualMachineNetworkIPStackStatus
	if gi := moVM.Guest; gi != nil && reports.poweredOn && reports.toolsRunning && !st.invalidated {
		for i := range gi.IpStack {
			ipStackStatuses = append(ipStackStatuses, guestIPStackInfoToIPStackStatus(&gi.IpStack[i]))
		}
	}

	primaryIP4, primaryIP6, rejectedIP4, rejectedIP6 := selectSpecFirstPrimaryIPs(
		vm, moVM.Guest, extraConfig, st)

	if primaryIP4 == "" && primaryIP6 == "" &&
		len(ipStackStatuses) == 0 && len(st.interfaces) == 0 {

		if vm.Status.Network != nil {
			if cfg := vm.Status.Network.Config; cfg != nil {
				// Config is the only field we need to preserve.
				vm.Status.Network = &vmopv1.VirtualMachineNetworkStatus{
					Config: cfg,
				}
			} else {
				vm.Status.Network = nil
			}
		}
		if conditions.Has(vm, vmopv1.VirtualMachineGuestNetworkConfigSynced) {
			markGuestNetworkConfigSynced(vm, "", "", "", "")
		}
		return
	}

	if vm.Status.Network == nil {
		vm.Status.Network = &vmopv1.VirtualMachineNetworkStatus{}
	}
	vm.Status.Network.PrimaryIP4 = primaryIP4
	vm.Status.Network.PrimaryIP6 = primaryIP6
	vm.Status.Network.IPStacks = ipStackStatuses
	vm.Status.Network.Interfaces = st.interfaces

	markGuestNetworkConfigSynced(vm, primaryIP4, primaryIP6, rejectedIP4, rejectedIP6)
}

// SeedNetworkInterfaceStatus sets status.network.interfaces of a VM that
// does not exist in vSphere yet to one entry per desired interface, in spec
// order, from info, an observation made without a vSphere VM. Each entry has
// the interface's ProviderReady condition and reports that no adapter is
// present yet, so a pending provider resource is visible before the VM is
// created, including when creation waits for it. The other fields of
// status.network are preserved. It is used only with
// network.Policy.InterfaceStatus.
func SeedNetworkInterfaceStatus(vm *vmopv1.VirtualMachine, info *network.Info) {
	st := buildSpecFirstInterfaceStatuses(vm, info, guestNICReports{}, specFirstOptions{})
	if len(st.interfaces) == 0 {
		if vm.Status.Network != nil {
			vm.Status.Network.Interfaces = nil
		}
		return
	}
	if vm.Status.Network == nil {
		vm.Status.Network = &vmopv1.VirtualMachineNetworkStatus{}
	}
	vm.Status.Network.Interfaces = st.interfaces
}

// markGuestNetworkConfigSynced sets VirtualMachineGuestNetworkConfigSynced
// from the primary IP addresses selected from accepted per-interface guest
// information. Selected addresses are corroborated by construction. A
// rejected address is a global guest address or a cloud-init hint that no
// accepted per-interface report corroborates.
func markGuestNetworkConfigSynced(
	vm *vmopv1.VirtualMachine,
	primaryIP4, primaryIP6, rejectedIP4, rejectedIP6 string) {

	switch {
	case primaryIP4 != "" || primaryIP6 != "":
		c := conditions.TrueCondition(vmopv1.VirtualMachineGuestNetworkConfigSynced)
		c.Reason = "Synced"
		c.Message = fmt.Sprintf("IPv4=%q, IPv6=%q", primaryIP4, primaryIP6)
		conditions.Set(vm, c)
	case rejectedIP4 != "" || rejectedIP6 != "":
		conditions.MarkFalse(vm,
			vmopv1.VirtualMachineGuestNetworkConfigSynced,
			"NotSynced",
			"guest primary IPs (IPv4=%q, IPv6=%q)"+
				" are not corroborated by validated per-NIC guest data",
			rejectedIP4, rejectedIP6)
	default:
		conditions.MarkFalse(vm,
			vmopv1.VirtualMachineGuestNetworkConfigSynced,
			"NotSynced",
			"%s",
			"Neither IPv4 nor IPv6 address reported by guest")
	}
}

// newGuestNICReports indexes the per-NIC guest information of moVM by device
// key. Pseudo devices with a negative key are skipped.
func newGuestNICReports(moVM mo.VirtualMachine) guestNICReports {
	r := guestNICReports{
		poweredOn: moVM.Runtime.PowerState == vimtypes.VirtualMachinePowerStatePoweredOn,
		byKey:     map[int32][]*vimtypes.GuestNicInfo{},
	}

	gi := moVM.Guest
	if gi == nil {
		return r
	}

	switch gi.ToolsRunningStatus {
	case string(vimtypes.VirtualMachineToolsRunningStatusGuestToolsRunning),
		string(vimtypes.VirtualMachineToolsRunningStatusGuestToolsExecutingScripts):
		r.toolsRunning = true
	}

	for i := range gi.Net {
		if key := gi.Net[i].DeviceConfigId; key >= 0 {
			r.byKey[key] = append(r.byKey[key], &gi.Net[i])
		}
	}

	return r
}

// verdict validates the guest information for adapter a. invalidated is true
// when the adapter's attachment is changing, so a report describes the
// previous attachment even when its identity checks pass.
func (r guestNICReports) verdict(
	a network.ObservedAdapter,
	invalidated bool) guestVerdict {

	unknown := func(reason, format string, args ...any) guestVerdict {
		return guestVerdict{condition: conditions.UnknownCondition(
			vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid,
			reason, format, args...)}
	}

	switch {
	case !r.poweredOn:
		return unknown(vmopv1.VirtualMachineNetworkInterfaceVMNotRunningReason,
			"The VM is not running, so guest information cannot be validated")
	case !r.toolsRunning:
		return unknown(vmopv1.VirtualMachineNetworkInterfaceToolsUnavailableReason,
			"VMware Tools is not running, so guest information cannot be validated")
	case invalidated:
		return unknown(vmopv1.VirtualMachineNetworkInterfaceAwaitingGuestReportReason,
			"The attachment of adapter %d is changing; guest information"+
				" for its previous attachment is withheld", a.Key)
	}

	records := r.byKey[a.Key]
	switch len(records) {
	case 0:
		return unknown(vmopv1.VirtualMachineNetworkInterfaceNotReportedReason,
			"VMware Tools has not reported guest information for adapter %d."+
				" The guest may still need to configure it; its intended settings"+
				" are in status.network.config once they are resolved", a.Key)
	case 1:
	default:
		return unknown(NetworkInterfaceGuestReportAmbiguousReason,
			"VMware Tools reported %d guest records for adapter %d",
			len(records), a.Key)
	}

	rec := records[0]
	guestMAC := normalizeMAC(rec.MacAddress)
	switch {
	case guestMAC == "" || a.MAC == "":
		return unknown(vmopv1.VirtualMachineNetworkInterfaceNotReportedReason,
			"The guest information for adapter %d cannot be associated with it"+
				" without both a guest and an adapter MAC address", a.Key)
	case guestMAC != normalizeMAC(a.MAC):
		return guestVerdict{condition: conditions.FalseCondition(
			vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid,
			vmopv1.VirtualMachineNetworkInterfaceMACMismatchReason,
			"VMware Tools reported MAC address %s for adapter %d,"+
				" which has MAC address %s", guestMAC, a.Key, a.MAC)}
	}

	return guestVerdict{
		condition: conditions.TrueCondition(
			vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid),
		report: rec,
	}
}

// normalizeMAC returns the lower-case, colon-separated form of mac.
func normalizeMAC(mac string) string {
	return strings.ToLower(strings.ReplaceAll(mac, "-", ":"))
}

// buildSpecFirstInterfaceStatuses assembles the interface status entries
// from the desired interfaces, the observed hardware in info, the planner's
// proposed actions, and the validated guest reports. Conditions keep their
// last transition time from the VM's current status entry for the same
// interface name, or for an unnamed entry the same device key, when their
// status is unchanged.
func buildSpecFirstInterfaceStatuses(
	vm *vmopv1.VirtualMachine,
	info *network.Info,
	reports guestNICReports,
	opts specFirstOptions) specFirstNetworkStatus {

	prevConditions := map[string][]metav1.Condition{}
	prevAdapterConditions := map[int32][]metav1.Condition{}
	if vm.Status.Network != nil {
		for _, s := range vm.Status.Network.Interfaces {
			switch {
			case s.Name != "":
				prevConditions[s.Name] = s.Conditions
			case s.DeviceKey != 0:
				prevAdapterConditions[s.DeviceKey] = s.Conditions
			}
		}
	}

	var st specFirstNetworkStatus

	if info == nil {
		// Without an observation, every desired interface still has an
		// entry, and its state is unknown.
		if vm.Spec.Network != nil && !vm.Spec.Network.Disabled {
			for _, spec := range vm.Spec.Network.Interfaces {
				st.interfaces = append(st.interfaces, unobservedInterfaceStatus(
					spec.Name, vm.Generation, prevConditions[spec.Name]))
			}
		}
		return st
	}

	adapters := make(map[int32]network.ObservedAdapter, len(info.Adapters))
	for _, a := range info.Adapters {
		adapters[a.Key] = a
	}

	claimed := map[int32]struct{}{}
	for _, iface := range info.Interfaces {
		s, a, ok := desiredInterfaceStatus(iface, adapters, reports.poweredOn, opts.unitNumbers)

		var guest guestVerdict
		if ok {
			claimed[a.Key] = struct{}{}
			guest = reports.verdict(a, iface.AttachmentChange == network.AttachmentChangeReplacement)
			if c := guest.condition; c.Reason == vmopv1.VirtualMachineNetworkInterfaceAwaitingGuestReportReason {
				st.invalidated = true
			}
		} else {
			guest = unmatchedGuestVerdict(iface)
		}

		if guest.report != nil {
			overlayGuestReport(&s, guest.report)
			st.reported++
			if adapterConnected(a, reports.poweredOn) {
				st.eligible = append(st.eligible, len(st.interfaces))
			}
		}

		provider := providerReadyCondition(iface)
		hardware := hardwareReadyCondition(iface, a, ok, reports.poweredOn, opts.policy)
		if action, ok := interfaceAction(opts.actions, iface.Spec.Name); ok {
			hardware = powerOffRequiredCondition(hardware, action, nextPowerOffStep(vm))
			hardware = plannedChangeCondition(hardware, action)
		}
		s.Conditions = interfaceConditions(
			prevConditions[s.Name],
			vm.Generation,
			readyCondition(provider, hardware),
			provider,
			hardware,
			guest.condition)
		st.events = append(st.events, transitionEvents(
			fmt.Sprintf("Network interface %q", s.Name),
			prevConditions[s.Name], s.Conditions)...)

		st.interfaces = append(st.interfaces, s)
	}

	// Adapters that no desired interface claims follow in device key order
	// without a name. When the network is disabled or nil, there are no
	// desired interfaces to corroborate, so their accepted reports remain
	// eligible for the primary IP addresses.
	var unclaimed []network.ObservedAdapter
	for _, a := range info.Adapters {
		if _, ok := claimed[a.Key]; !ok {
			unclaimed = append(unclaimed, a)
		}
	}
	slices.SortStableFunc(unclaimed, func(a, b network.ObservedAdapter) int {
		return cmp.Compare(a.Key, b.Key)
	})
	for _, a := range unclaimed {
		var s vmopv1.VirtualMachineNetworkInterfaceStatus
		overlayHardware(&s, a, reports.poweredOn, opts.unitNumbers)
		if action, ok := adapterAction(opts.actions, a.Key); ok {
			s.Conditions = interfaceConditions(
				prevAdapterConditions[a.Key],
				vm.Generation,
				retiringHardwareCondition(a, info.RetiringInterface[a.Key], action, nextPowerOffStep(vm)))
			st.events = append(st.events, transitionEvents(
				fmt.Sprintf("Adapter %d", a.Key),
				prevAdapterConditions[a.Key], s.Conditions)...)
		}
		if v := reports.verdict(a, false); v.report != nil {
			overlayGuestReport(&s, v.report)
			st.reported++
			if !info.Enabled && adapterConnected(a, reports.poweredOn) {
				st.eligible = append(st.eligible, len(st.interfaces))
			}
		}
		st.interfaces = append(st.interfaces, s)
	}

	return st
}

// unobservedInterfaceStatus returns the status entry of a desired interface
// when the VM's network was not observed.
func unobservedInterfaceStatus(
	name string,
	generation int64,
	prev []metav1.Condition) vmopv1.VirtualMachineNetworkInterfaceStatus {

	const msg = "The VM's network interfaces have not been observed"
	unknown := func(t string) *metav1.Condition {
		return conditions.UnknownCondition(
			t, NetworkInterfaceObservationUnavailableReason, msg)
	}

	return vmopv1.VirtualMachineNetworkInterfaceStatus{
		Name: name,
		Conditions: interfaceConditions(
			prev,
			generation,
			unknown(vmopv1.VirtualMachineNetworkInterfaceConditionReady),
			unknown(vmopv1.VirtualMachineNetworkInterfaceConditionProviderReady),
			unknown(vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady),
			unknown(vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid)),
	}
}

// desiredInterfaceStatus seeds the status entry of a desired interface and
// overlays the hardware of the adapter its match claims. It returns the
// claimed adapter and true when the match claims an observed adapter.
func desiredInterfaceStatus(
	iface network.InterfaceState,
	adapters map[int32]network.ObservedAdapter,
	poweredOn, unitNumbers bool) (vmopv1.VirtualMachineNetworkInterfaceStatus, network.ObservedAdapter, bool) {

	s := vmopv1.VirtualMachineNetworkInterfaceStatus{
		Name: iface.Spec.Name,
	}

	if !network.IsClaim(iface.Match.Kind) {
		return s, network.ObservedAdapter{}, false
	}
	a, ok := adapters[iface.Match.AdapterKey]
	if !ok {
		return s, network.ObservedAdapter{}, false
	}

	overlayHardware(&s, a, poweredOn, unitNumbers)
	return s, a, true
}

// overlayHardware fills the observed hardware fields of s from adapter a. The
// runtime connection state is set only while the VM is powered on, and the
// unit number only when unitNumbers, i.e. the VMNetworkUnitNumbers feature,
// is true.
func overlayHardware(
	s *vmopv1.VirtualMachineNetworkInterfaceStatus,
	a network.ObservedAdapter,
	poweredOn, unitNumbers bool) {

	s.DeviceKey = a.Key
	if unitNumbers && a.UnitNumber != nil {
		s.UnitNumber = ptr.To(*a.UnitNumber)
	}

	hw := &vmopv1.VirtualMachineNetworkInterfaceHardwareStatus{
		MACAddress: a.MAC,
	}
	if a.Connect.Present {
		hw.StartConnected = ptr.To(a.Connect.StartConnected)
		if poweredOn {
			hw.Connected = ptr.To(a.Connect.Connected)
		}
	}
	s.Hardware = hw
}

// overlayGuestReport fills the guest-reported IP and DNS fields of s from an
// accepted guest record.
func overlayGuestReport(
	s *vmopv1.VirtualMachineNetworkInterfaceStatus,
	rec *vimtypes.GuestNicInfo) {

	g := guestNicInfoToInterfaceStatus(s.Name, s.DeviceKey, rec)
	s.IP = g.IP
	s.DNS = g.DNS
}

// adapterConnected returns false when adapter a is observed to be
// disconnected while the VM is powered on. Addresses reported for a
// disconnected adapter are not eligible primary IP addresses.
func adapterConnected(a network.ObservedAdapter, poweredOn bool) bool {
	return !poweredOn || !a.Connect.Present || a.Connect.Connected
}

// unmatchedGuestVerdict returns the GuestInfoValid condition of a desired
// interface that does not claim an adapter.
func unmatchedGuestVerdict(iface network.InterfaceState) guestVerdict {
	if iface.Match.Kind == network.MatchAmbiguous {
		return guestVerdict{condition: conditions.UnknownCondition(
			vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid,
			network.PlanReasonInterfaceMappingAmbiguous,
			"No adapter is definitively matched to associate with guest information")}
	}
	return guestVerdict{condition: conditions.UnknownCondition(
		vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid,
		vmopv1.VirtualMachineNetworkInterfaceDeviceNotPresentReason,
		"No adapter is available to associate with guest information")}
}

// providerReadyCondition returns the ProviderReady condition of a desired
// interface from its provider resolution.
func providerReadyCondition(iface network.InterfaceState) *metav1.Condition {
	const t = vmopv1.VirtualMachineNetworkInterfaceConditionProviderReady

	msg := providerWaitMessage(iface)

	switch iface.Provider.Phase {
	case network.ResolutionReady:
		return conditions.TrueCondition(t)
	case network.ResolutionPending:
		return conditions.FalseCondition(t, network.PlanReasonProviderPending, "%s", msg)
	case network.ResolutionFailed:
		return conditions.FalseCondition(t, network.PlanReasonProviderFailed, "%s", msg)
	case network.ResolutionUnknown:
	}
	return conditions.UnknownCondition(t, network.PlanReasonProviderUnknown, "%s", msg)
}

// hardwareReadyCondition returns the HardwareReady condition of a desired
// interface from its match and attachment-change classification. It
// describes only what observation established, using the same predicates as
// the network readiness of the pass: an adapter whose attachment cannot be
// compared with a Ready target is retained, as the planner retains it.
//
// It is False with HardwarePending while, with policy, the adapter is to be
// replaced because the interface's spec.type requests another adapter type
// (spec 021 G16).
//
// It is also False while the VM is powered on and the adapter reports an
// unrecoverable connection error, because a successful reconfigure does not
// prove a working card (research R5). This is reported only: the planner
// does not replace such an adapter, and network readiness does not wait for
// it, so a card the host cannot connect causes no reconfigure loop.
func hardwareReadyCondition(
	iface network.InterfaceState,
	a network.ObservedAdapter,
	claimed, poweredOn bool,
	policy network.Policy) *metav1.Condition {

	const t = vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady

	providerReady := iface.Provider.Phase == network.ResolutionReady

	switch {
	case iface.Match.Kind == network.MatchAmbiguous:
		return conditions.UnknownCondition(t, network.PlanReasonInterfaceMappingAmbiguous,
			"Adapters %v are all candidates for this interface", iface.Match.Candidates)
	case !claimed:
		return conditions.FalseCondition(t, network.PlanReasonDeviceNotPresent,
			"No adapter has been observed for this interface")
	case iface.AttachmentChange == network.AttachmentChangeReplacement && providerReady:
		return conditions.FalseCondition(t, network.PlanReasonAttachmentPending,
			"Adapter %d of %s is not attached to %s yet; it is still on its"+
				" previous attachment",
			a.Key, iface.Spec.Name, providerResourceDescription(iface))
	case iface.AttachmentChange == network.AttachmentChangeReplacement:
		return conditions.FalseCondition(t, network.PlanReasonReplacementPending,
			"Adapter %d of %s remains on its previous attachment while %s is"+
				" not ready. Once it is ready, the adapter is moved to it;"+
				" restore the previous network in the spec to cancel",
			a.Key, iface.Spec.Name, providerResourceDescription(iface))
	case providerReady && network.AdapterTypeChangePending(iface, a, policy):
		return conditions.FalseCondition(t, network.PlanReasonHardwarePending,
			"Adapter %d is a %s adapter; it is replaced with the %s adapter that"+
				" the interface requests", a.Key, a.Type, iface.Spec.Type)
	case providerReady && a.MAC == "":
		return conditions.FalseCondition(t, network.ReadinessReasonMACAddressPending,
			"Adapter %d does not report a MAC address yet", a.Key)
	case providerReady && iface.Provider.Target != nil &&
		iface.Provider.Target.MAC.Pinned != "" &&
		!strings.EqualFold(iface.Provider.Target.MAC.Pinned, a.MAC):
		return conditions.FalseCondition(t, network.ReadinessReasonMACMismatch,
			"Adapter %d has MAC address %s instead of %s",
			a.Key, a.MAC, iface.Provider.Target.MAC.Pinned)
	case poweredOn && a.Connect.Present &&
		a.Connect.Status == string(vimtypes.VirtualDeviceConnectInfoStatusUnrecoverableError):
		return conditions.FalseCondition(t, NetworkInterfaceConnectionFailedReason,
			"Adapter %d reports an unrecoverable connection error; check that"+
				" its network is available on the VM's host", a.Key)
	case iface.AttachmentChange == network.AttachmentChangeUnchanged, providerReady:
		return conditions.TrueCondition(t)
	}
	return conditions.UnknownCondition(t, network.PlanReasonAttachmentUnknown,
		"The attachment of adapter %d cannot be compared with the desired"+
			" network until the network provider resource is ready", a.Key)
}

// readyCondition returns the Ready condition of a desired interface. It is
// True when both ProviderReady and HardwareReady are True, False with the
// first False prerequisite's reason and message, and otherwise Unknown with
// the first Unknown prerequisite's reason and message. It makes no claim
// about guest information.
func readyCondition(provider, hardware *metav1.Condition) *metav1.Condition {
	const t = vmopv1.VirtualMachineNetworkInterfaceConditionReady

	for _, c := range []*metav1.Condition{provider, hardware} {
		if c.Status == metav1.ConditionFalse {
			return conditions.FalseCondition(t, c.Reason, "%s", c.Message)
		}
	}
	for _, c := range []*metav1.Condition{provider, hardware} {
		if c.Status != metav1.ConditionTrue {
			return conditions.UnknownCondition(t, c.Reason, "%s", c.Message)
		}
	}
	return conditions.TrueCondition(t)
}

// providerWaitMessage returns the message of a ProviderReady condition that
// is not True. It names the interface, the provider resource, and the
// network, says whether the resource is pending, failed, or could not be
// read, and ends with the provider's own message, if any.
func providerWaitMessage(iface network.InterfaceState) string {
	res := providerResourceDescription(iface)

	var b strings.Builder
	switch iface.Provider.Phase {
	case network.ResolutionFailed:
		fmt.Fprintf(&b, "%s cannot use %s, which reports a failure", iface.Spec.Name, res)
	case network.ResolutionUnknown:
		fmt.Fprintf(&b, "The state of %s for %s could not be read", res, iface.Spec.Name)
	case network.ResolutionPending, network.ResolutionReady:
		fmt.Fprintf(&b, "%s is waiting for %s", iface.Spec.Name, res)
	}
	if msg := iface.Provider.Message; msg != "" {
		b.WriteString(": ")
		b.WriteString(msg)
	} else {
		b.WriteString(". Inspect that resource's status")
	}
	return b.String()
}

// providerResourceDescription names the interface's provider resource and its
// network, e.g. "NetworkInterface ns/vm-eth1 of network net-b".
func providerResourceDescription(iface network.InterfaceState) string {
	var b strings.Builder
	if ref := iface.Provider.Ref; ref.Name != "" {
		fmt.Fprintf(&b, "%s %s/%s", network.ProviderResourceKind(ref.Type), ref.Namespace, ref.Name)
	} else {
		b.WriteString("its network provider resource")
	}
	if n := iface.Spec.Network; n != nil && n.Name != "" {
		fmt.Fprintf(&b, " of network %s", n.Name)
	}
	return b.String()
}

// powerOffAdvice is the next action for a change that waits for power-off.
var powerOffAdvice = fmt.Sprintf(
	"Set spec.powerState to %s, wait for the change to apply, then set it to %s",
	vmopv1.VirtualMachinePowerStateOff, vmopv1.VirtualMachinePowerStateOn)

// nextPowerOffStep returns the next action for a change that waits for
// power-off: powerOffAdvice, unless spec.powerState already requests
// PoweredOff, in which case the change applies once the VM is powered off. A
// requested suspend does not apply the change, so it keeps powerOffAdvice.
func nextPowerOffStep(vm *vmopv1.VirtualMachine) string {
	if vm.Spec.PowerState != vmopv1.VirtualMachinePowerStateOff {
		return powerOffAdvice
	}
	return fmt.Sprintf(
		"spec.powerState requests %s; the change applies once the VM is powered off",
		vmopv1.VirtualMachinePowerStateOff)
}

// interfaceAction returns the proposed action for the named desired
// interface.
func interfaceAction(actions []network.Action, name string) (network.Action, bool) {
	for _, a := range actions {
		if a.Interface == name {
			return a, true
		}
	}
	return network.Action{}, false
}

// adapterAction returns the proposed action for the adapter with the given
// key that no desired interface owns.
func adapterAction(actions []network.Action, key int32) (network.Action, bool) {
	for _, a := range actions {
		if a.Interface == "" && a.Adapter == key {
			return a, true
		}
	}
	return network.Action{}, false
}

// powerOffRequiredCondition returns the HardwareReady condition of a desired
// interface whose proposed action is a hardware change the planner defers
// until the VM is powered off. Otherwise, it returns hardware unchanged.
func powerOffRequiredCondition(
	hardware *metav1.Condition,
	action network.Action,
	advice string) *metav1.Condition {

	if action.Kind != network.ActionDeferred || action.Reason != network.PlanReasonPowerOffRequired {
		return hardware
	}
	return conditions.FalseCondition(
		vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady,
		network.PlanReasonPowerOffRequired,
		"%s. %s", capitalize(action.Message), advice)
}

// plannedChangeCondition returns the HardwareReady condition of a desired
// interface whose change the planner cannot make, e.g. an adapter type the
// guest does not support. Otherwise, it returns hardware unchanged.
func plannedChangeCondition(
	hardware *metav1.Condition,
	action network.Action) *metav1.Condition {

	if action.Kind != network.ActionDeferred ||
		action.Reason != network.PlanReasonDeviceChangeFailed {

		return hardware
	}
	return conditions.FalseCondition(
		vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady,
		network.PlanReasonDeviceChangeFailed,
		"%s. Change the interface in the spec", capitalize(action.Message))
}

// MarkNetworkInterfaceDeviceFaults sets HardwareReady, and Ready for a
// desired interface, to False with network.PlanReasonDeviceChangeFailed on
// the status entry of each fault's interface, or, for an adapter that no
// desired interface owns, on the unnamed entry of that adapter. It runs after
// a failed reconfigure, so it overlays the entries built from the
// observation of the same pass. An entry that is not found is skipped.
//
// The next pass rebuilds the entries from a fresh observation and submits
// the change again, so the fault is shown only while the change keeps
// failing. It is used only with network.Policy.InterfaceStatus.
func MarkNetworkInterfaceDeviceFaults(
	vm *vmopv1.VirtualMachine,
	faults []network.DeviceFault) {

	if vm.Status.Network == nil {
		return
	}

	for _, f := range faults {
		for i := range vm.Status.Network.Interfaces {
			s := &vm.Status.Network.Interfaces[i]
			if f.Interface != "" {
				if s.Name != f.Interface {
					continue
				}
			} else if s.Name != "" || s.DeviceKey != f.Adapter {
				continue
			}

			msg := fmt.Sprintf("%s. VM Operator retries the change on the next"+
				" reconcile; correct its cause or revert it in the spec",
				capitalize(f.Message))

			cur := conditions.Conditions(s.Conditions)
			desired := []*metav1.Condition{conditions.FalseCondition(
				vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady,
				network.PlanReasonDeviceChangeFailed, "%s", msg)}
			if cur.Get(vmopv1.VirtualMachineNetworkInterfaceConditionReady) != nil {
				desired = append(desired, conditions.FalseCondition(
					vmopv1.VirtualMachineNetworkInterfaceConditionReady,
					network.PlanReasonDeviceChangeFailed, "%s", msg))
			}
			for _, c := range desired {
				if p := cur.Get(c.Type); p != nil {
					c.ObservedGeneration = p.ObservedGeneration
					if p.Status == c.Status {
						c.LastTransitionTime = p.LastTransitionTime
					}
				}
				cur = cur.Set(c)
			}
			s.Conditions = cur
			break
		}
	}
}

// retiringHardwareCondition returns the HardwareReady condition of an
// adapter that no desired interface owns and that the planner removes, now
// or once the VM is powered off. name is the interface the adapter belonged
// to, if known. Such an entry has no other condition: it is not a desired
// interface, so it is not given ProviderReady, Ready, or GuestInfoValid.
func retiringHardwareCondition(
	a network.ObservedAdapter,
	name string,
	action network.Action,
	advice string) *metav1.Condition {

	const t = vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady

	var b strings.Builder
	fmt.Fprintf(&b, "Adapter %d", a.Key)
	if a.UnitNumber != nil {
		fmt.Fprintf(&b, " at unit number %d", *a.UnitNumber)
	}
	if name != "" {
		fmt.Fprintf(&b, " belonged to network interface %q, which is no longer in the spec", name)
	} else {
		b.WriteString(" is not owned by any network interface")
	}

	if action.Kind == network.ActionDeferred && action.Reason == network.PlanReasonPowerOffRequired {
		return conditions.FalseCondition(t, network.PlanReasonPowerOffRequired,
			"%s; it is removed once the VM is powered off. %s", b.String(), advice)
	}
	return conditions.FalseCondition(t, network.PlanReasonRemovalPending,
		"%s; it is being removed", b.String())
}

// capitalize returns s with its first letter in upper case.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// interfaceConditions returns the desired conditions, sorted with Ready
// first, with observedGeneration set to generation. A condition keeps the
// last transition time of the condition of the same type in prev when its
// status is unchanged, even when its reason or message changed.
func interfaceConditions(
	prev []metav1.Condition,
	generation int64,
	desired ...*metav1.Condition) []metav1.Condition {

	old := conditions.Conditions(prev)
	var out conditions.Conditions
	for _, c := range desired {
		c.ObservedGeneration = generation
		if p := old.Get(c.Type); p != nil && p.Status == c.Status {
			c.LastTransitionTime = p.LastTransitionTime
		}
		out = out.Set(c)
	}
	return out
}

// selectSpecFirstPrimaryIPs selects the primary IP addresses from the
// accepted guest addresses of the eligible interfaces in st. The existing
// preference rules apply, but every candidate must be corroborated: a
// cloud-init local IP hint is preferred over the global guest IP address,
// and either is used only when an eligible interface reports it. When a
// family has no corroborated candidate, the dual-stack fallbacks select from
// the eligible interfaces. It also returns, for each family without a
// selected address, the preferred candidate that was rejected, if any.
func selectSpecFirstPrimaryIPs(
	vm *vmopv1.VirtualMachine,
	gi *vimtypes.GuestInfo,
	extraConfig map[string]string,
	st specFirstNetworkStatus) (primaryIP4, primaryIP6, rejectedIP4, rejectedIP6 string) {

	eligible := make([]vmopv1.VirtualMachineNetworkInterfaceStatus, 0, len(st.eligible))
	for _, i := range st.eligible {
		eligible = append(eligible, st.interfaces[i])
	}

	var candidates4, candidates6 []string
	addCandidate := func(ip string, family int) {
		a := validatePrimaryIP(ip)
		switch {
		case a == nil:
		case a.To4() != nil && family != 6:
			candidates4 = append(candidates4, ip)
		case a.To4() == nil && family != 4:
			candidates6 = append(candidates6, ip)
		}
	}

	if bs := vm.Spec.Bootstrap; bs != nil && bs.CloudInit != nil {
		// When CloudInit is used, prefer the local IPs that the VMware
		// datasource publishes.
		addCandidate(extraConfig[constants.CloudInitGuestInfoLocalIPv4Key], 4)
		addCandidate(extraConfig[constants.CloudInitGuestInfoLocalIPv6Key], 6)
	}
	if gi != nil {
		addCandidate(gi.IpAddress, 0)
	}

	corroborated := func(candidates []string) string {
		for _, ip := range candidates {
			if findInterfaceContainingIP(ip, eligible) >= 0 {
				return ip
			}
		}
		return ""
	}
	primaryIP4 = corroborated(candidates4)
	primaryIP6 = corroborated(candidates6)

	// As in updateGuestNetworkStatus, a fallback fills only a family for
	// which the guest reported no primary address. A rejected candidate is
	// not replaced with an address of a different interface.
	primaryIP4, primaryIP6 = fallbackPrimaryIPs(
		primaryIP4, primaryIP6, eligible,
		len(candidates4) == 0, len(candidates6) == 0, st.reported == 1)

	if primaryIP4 == "" && len(candidates4) > 0 {
		rejectedIP4 = candidates4[0]
	}
	if primaryIP6 == "" && len(candidates6) > 0 {
		rejectedIP6 = candidates6[0]
	}

	return primaryIP4, primaryIP6, rejectedIP4, rejectedIP6
}

// fallbackPrimaryIPs applies the dual-stack fallbacks of
// updateGuestNetworkStatus to the eligible interfaces, for the families that
// fill4 and fill6 permit: a missing family is filled from the interface that
// reports the other family's primary address when it reports exactly one
// usable address of the missing family, and when both are missing, from the
// sole interface with accepted guest information when it is eligible.
func fallbackPrimaryIPs(
	primaryIP4, primaryIP6 string,
	eligible []vmopv1.VirtualMachineNetworkInterfaceStatus,
	fill4, fill6, soleReport bool) (string, string) {

	if len(eligible) == 0 {
		return primaryIP4, primaryIP6
	}

	switch {
	case primaryIP4 != "" && primaryIP6 == "" && fill6:
		if idx := findInterfaceContainingIP(primaryIP4, eligible); idx >= 0 {
			if ips := extractIPsFromInterface(eligible[idx], false, validatePrimaryIP); len(ips) == 1 {
				primaryIP6 = ips[0]
			}
		}
	case primaryIP6 != "" && primaryIP4 == "" && fill4:
		if idx := findInterfaceContainingIP(primaryIP6, eligible); idx >= 0 {
			if ips := extractIPsFromInterface(eligible[idx], true, validatePrimaryIP); len(ips) == 1 {
				primaryIP4 = ips[0]
			}
		}
	case primaryIP4 == "" && primaryIP6 == "" && fill4 && fill6:
		if soleReport && len(eligible) == 1 {
			if ips := extractIPsFromInterface(eligible[0], true, validatePrimaryIP); len(ips) == 1 {
				primaryIP4 = ips[0]
			}
			if ips := extractIPsFromInterface(eligible[0], false, validatePrimaryIP); len(ips) == 1 {
				primaryIP6 = ips[0]
			}
		}
	}

	return primaryIP4, primaryIP6
}

func updateChangeBlockTracking(vm *vmopv1.VirtualMachine, moVM mo.VirtualMachine) {
	if moVM.Config != nil {
		vm.Status.ChangeBlockTracking = moVM.Config.ChangeTrackingEnabled
	} else {
		vm.Status.ChangeBlockTracking = nil
	}
}

func updateStorageUsage(vmCtx pkgctx.VirtualMachineContext) []error {

	var (
		other           int64
		disksUsed       int64
		disksReqd       int64
		vmSnapshotUsed  int64
		volSnapshotUsed int64

		moVM        = vmCtx.MoVM
		vm          = vmCtx.VM
		snapEnabled = pkgcfg.FromContext(vmCtx.Context).Features.VMSnapshots

		errs []error
	)
	// Get the storage consumed by non-disks.
	if moVM.LayoutEx != nil {
		for i := range moVM.LayoutEx.File {
			f := moVM.LayoutEx.File[i]
			switch vimtypes.VirtualMachineFileLayoutExFileType(f.Type) {
			case vimtypes.VirtualMachineFileLayoutExFileTypeDiskDescriptor,
				vimtypes.VirtualMachineFileLayoutExFileTypeDiskExtent,
				vimtypes.VirtualMachineFileLayoutExFileTypeDigestDescriptor,
				vimtypes.VirtualMachineFileLayoutExFileTypeDigestExtent:

				// Skip disks
			case vimtypes.VirtualMachineFileLayoutExFileTypeSnapshotList,
				vimtypes.VirtualMachineFileLayoutExFileTypeSnapshotMemory,
				vimtypes.VirtualMachineFileLayoutExFileTypeSnapshotData:

				// Storage consumed by snapshots is tracked separately from
				// the VM's files if VM Service vmsnapshot feature is enabled.
				// So, only include snapshot files in the VM's total usage
				// if vmsnapshot feature is enabled.
				if !snapEnabled {
					other += f.UniqueSize
				}
			default:
				other += f.UniqueSize
			}
		}
	}

	// Get the storage consumed by disks.
	for i := range vm.Status.Volumes {
		v := vm.Status.Volumes[i]
		if v.Type == vmopv1.VolumeTypeClassic {
			if v.Used != nil {
				i, _ := v.Used.AsInt64()
				disksUsed += i
			}
			if v.Requested != nil {
				i, _ := v.Requested.AsInt64()
				disksReqd += i
			}
		}
	}

	// Get the storage consumed by snapshots.
	if snapEnabled {
		var err error
		vmSnapshotUsed, volSnapshotUsed, err = virtualmachine.GetAllSnapshotSize(vmCtx, moVM)
		if err != nil {
			errs = append(errs,
				fmt.Errorf("failed to compute snapshot size of VM: %w", err),
			)
		}
	}

	if disksReqd == 0 &&
		disksUsed == 0 &&
		other == 0 &&
		vmSnapshotUsed == 0 &&
		volSnapshotUsed == 0 {
		return errs
	}

	if vm.Status.Storage == nil {
		vm.Status.Storage = &vmopv1.VirtualMachineStorageStatus{}
	}

	if disksReqd > 0 {
		if vm.Status.Storage.Requested == nil {
			vm.Status.Storage.Requested = &vmopv1.VirtualMachineStorageStatusRequested{}
		}
		vm.Status.Storage.Requested.Disks = nil
	}
	if disksUsed > 0 || other > 0 {
		if vm.Status.Storage.Used == nil {
			vm.Status.Storage.Used = &vmopv1.VirtualMachineStorageStatusUsed{}
		}
		vm.Status.Storage.Used.Disks = nil
		vm.Status.Storage.Used.Other = nil
	}

	if disksReqd > 0 {
		vm.Status.Storage.Requested.Disks = kubeutil.BytesToResource(disksReqd)
	}
	if disksUsed > 0 {
		vm.Status.Storage.Used.Disks = kubeutil.BytesToResource(disksUsed)
	}

	if other > 0 {
		vm.Status.Storage.Used.Other = kubeutil.BytesToResource(other)
	}

	if vmSnapshotUsed > 0 || volSnapshotUsed > 0 {
		if vm.Status.Storage.Used.Snapshots == nil {
			vm.Status.Storage.Used.Snapshots =
				&vmopv1.VirtualMachineStorageStatusUsedSnapshotDetails{}
		}
		if vmSnapshotUsed > 0 {
			vm.Status.Storage.Used.Snapshots.VM = kubeutil.BytesToResource(vmSnapshotUsed)
		}
		if volSnapshotUsed > 0 {
			vm.Status.Storage.Used.Snapshots.Volume = kubeutil.BytesToResource(volSnapshotUsed)
		}
	}

	vm.Status.Storage.Total = kubeutil.BytesToResource(disksReqd + other)

	return errs
}

func updateVolumeStatus(vmCtx pkgctx.VirtualMachineContext) {
	var (
		moVM         = vmCtx.MoVM
		vm           = vmCtx.VM
		features     = pkgcfg.FromContext(vmCtx.Context).Features
		snapEnabled  = features.VMSnapshots
		allDisksPVCs = features.AllDisksArePVCs
		sharedDisks  = features.VMSharedDisks
	)
	if moVM.Config == nil ||
		moVM.LayoutEx == nil ||
		len(moVM.LayoutEx.Disk) == 0 ||
		len(moVM.LayoutEx.File) == 0 ||
		len(moVM.Config.Hardware.Device) == 0 {

		return
	}

	info, ok := pkgvol.FromContext(vmCtx)
	if !ok {
		info = pkgvol.GetVolumeInfoFromVM(vm, moVM)
	}

	// Filter out disks with invalid paths.
	info.Disks = slices.DeleteFunc(info.Disks, func(
		e pkgvol.VirtualDiskInfo) bool {
		var diskPath object.DatastorePath
		return !diskPath.FromString(e.FileName)
	})

	// Remove stale entries from the status.
	existingDisksInStatus := map[string]int{}
	for i := range vm.Status.Volumes {
		if vol := vm.Status.Volumes[i]; vol.DiskUUID != "" {
			existingDisksInStatus[vol.DiskUUID] = i
		}
	}
	// Collect indices to delete first.
	indicesToDelete := []int{}
	for _, di := range info.Disks {
		if volSpec, ok := info.Volumes[di.Target.String()]; ok {
			if diskIndex, ok := existingDisksInStatus[di.UUID]; ok {
				if volSpec.Name != vm.Status.Volumes[diskIndex].Name {
					indicesToDelete = append(indicesToDelete, diskIndex)
					delete(existingDisksInStatus, di.UUID)
				}
			}
		}
	}
	// Delete in reverse order so that we don't shift indices before deleting
	// next one.
	slices.Sort(indicesToDelete)
	for i := len(indicesToDelete) - 1; i >= 0; i-- {
		vm.Status.Volumes = slices.Delete(
			vm.Status.Volumes,
			indicesToDelete[i],
			indicesToDelete[i]+1,
		)
	}
	// Update existingDisksInStatus with new indexes.
	for i := range vm.Status.Volumes {
		if vol := vm.Status.Volumes[i]; vol.DiskUUID != "" {
			existingDisksInStatus[vol.DiskUUID] = i
		}
	}

	// Update the status.
	existingDisksInConfig := make(map[string]pkgvol.VirtualDiskInfo, len(info.Disks))
	for _, di := range info.Disks {
		existingDisksInConfig[di.UUID] = di

		if diskIndex, ok := existingDisksInStatus[di.UUID]; ok {
			// The disk is already in the list of volume statuses, so update the
			// existing status with the usage information.
			ddi, _ := vmdk.GetVirtualDiskInfoByUUID(
				vmCtx,
				nil,         /* no client since props aren't re-fetched */
				moVM,        /* use props from this object */
				false,       /* do not refetch props */
				snapEnabled, /* exclude disks related to snapshots */
				di.UUID)
			vm.Status.Volumes[diskIndex].Used = kubeutil.BytesToResource(ddi.UniqueSize)
			if ddi.CryptoKey.ProviderID != "" || ddi.CryptoKey.KeyID != "" {
				vm.Status.Volumes[diskIndex].Crypto = &vmopv1.VirtualMachineVolumeCryptoStatus{
					ProviderID: ddi.CryptoKey.ProviderID,
					KeyID:      ddi.CryptoKey.KeyID,
				}
			}
			// ProvisioningMode is set later in a single pass for all volumes
			// (both classic and managed); DiskMode and SharingMode may also
			// be overridden there if vSphere reports an explicit value.
			// This is for a rare case when VM is upgraded from v1alpha3 to
			// v1alpha4+. Since vm.status.volume.requested was introduced in
			// v1alpha4. So we need to patch it if it's missing from status for
			// Classic disk. Managed disk is taken care of in volume controller.
			if !di.FCD && vm.Status.Volumes[diskIndex].Requested == nil {
				vm.Status.Volumes[diskIndex].Requested = kubeutil.BytesToResource(di.CapacityInBytes)
			}

			if allDisksPVCs || sharedDisks {

				// Update target ID info.
				vm.Status.Volumes[diskIndex].UnitNumber = di.UnitNumber
				if c, ok := info.Controllers[di.ControllerKey]; ok {
					vm.Status.Volumes[diskIndex].ControllerBusNumber = &c.Bus
					vm.Status.Volumes[diskIndex].ControllerType = c.Type
				}
				if diskMode, err := pkgutil.GetVolumeDiskModeFromDiskMode(di.DiskMode); err == nil {
					vm.Status.Volumes[diskIndex].DiskMode = diskMode
				}
				if sharingMode, err := pkgutil.GetVolumeSharingModeFromDiskSharing(di.Sharing); err == nil {
					vm.Status.Volumes[diskIndex].SharingMode = sharingMode
				}
			}

			// Classic disk should be converted to PVC in the end.
			if allDisksPVCs {
				if di.FCD && vm.Status.Volumes[diskIndex].Type == vmopv1.VolumeTypeClassic {
					vm.Status.Volumes[diskIndex].Type = vmopv1.VolumeTypeManaged
				}
			}

		} else if !di.FCD {

			var volName string
			if volSpec, ok := info.Volumes[di.Target.String()]; ok {
				volName = volSpec.Name
			} else {
				volName = pkgutil.GeneratePVCName("disk", di.UUID)
			}

			// The disk is a classic, non-FCD that must be added to the list
			// of volume statuses.
			ddi, _ := vmdk.GetVirtualDiskInfoByUUID(
				vmCtx,
				nil,         /* no client since props aren't re-fetched */
				moVM,        /* use props from this object */
				false,       /* do not refetch props */
				snapEnabled, /* exclude disks related to snapshots */
				di.UUID)

			volStatus := vmopv1.VirtualMachineVolumeStatus{
				Name:      volName,
				Type:      vmopv1.VolumeTypeClassic,
				Attached:  true,
				DiskUUID:  di.UUID,
				Limit:     kubeutil.BytesToResource(di.CapacityInBytes),
				Requested: kubeutil.BytesToResource(di.CapacityInBytes),
				Used:      kubeutil.BytesToResource(ddi.UniqueSize),
			}

			if allDisksPVCs || sharedDisks {

				volStatus.UnitNumber = di.UnitNumber
				if c, ok := info.Controllers[di.ControllerKey]; ok {
					volStatus.ControllerBusNumber = &c.Bus
					volStatus.ControllerType = c.Type
				}
				if diskMode, err := pkgutil.GetVolumeDiskModeFromDiskMode(di.DiskMode); err == nil {
					volStatus.DiskMode = diskMode
				}
				if sharingMode, err := pkgutil.GetVolumeSharingModeFromDiskSharing(di.Sharing); err == nil {
					volStatus.SharingMode = sharingMode
				}
			}

			if ddi.CryptoKey.ProviderID != "" || ddi.CryptoKey.KeyID != "" {
				volStatus.Crypto = &vmopv1.VirtualMachineVolumeCryptoStatus{
					ProviderID: ddi.CryptoKey.ProviderID,
					KeyID:      ddi.CryptoKey.KeyID,
				}
			}
			// ProvisioningMode is set later in a single pass for all volumes
			// (both classic and managed); DiskMode and SharingMode may also
			// be overridden there if vSphere reports an explicit value.
			vm.Status.Volumes = append(vm.Status.Volumes, volStatus)
		}
	}

	// Remove any status entries for classic disks that no longer exist in
	// config.hardware.device.
	vm.Status.Volumes = slices.DeleteFunc(vm.Status.Volumes,
		func(e vmopv1.VirtualMachineVolumeStatus) bool {
			switch e.Type {
			case vmopv1.VolumeTypeClassic:
				_, keep := existingDisksInConfig[e.DiskUUID]
				return !keep
			default:
				return false
			}
		})

	// Update disk attachment properties for ALL volumes (classic and managed).
	// This is done in a single pass, after both loops above, because managed
	// volumes are populated separately by the volume/batch-attach controllers
	// from CnsNodeVMBatchAttachment (or the legacy CnsNodeVmAttachment) status,
	// neither of which includes DiskMode, SharingMode, or ProvisioningMode. We
	// backfill those properties here by matching DiskUUID with vSphere disk
	// info, reusing existingDisksInConfig built above.
	for i := range vm.Status.Volumes {
		vol := &vm.Status.Volumes[i]
		if vol.DiskUUID == "" {
			continue
		}

		di, ok := existingDisksInConfig[vol.DiskUUID]
		if !ok {
			vmCtx.Logger.V(4).Info("No disk info found for volume",
				"volumeName", vol.Name,
				"volumeType", vol.Type,
				"diskUUID", vol.DiskUUID)
			continue
		}

		// Populate disk attachment properties from vSphere disk info. Only
		// override DiskMode/SharingMode when vSphere reports an explicit,
		// non-empty value; an empty value here does not necessarily mean
		// the disk is unset, and the AllDisksArePVCs/VMSharedDisks path
		// above already defaults those cases to Persistent/None.
		if di.DiskMode != "" {
			if diskMode, err := pkgutil.GetVolumeDiskModeFromDiskMode(di.DiskMode); err == nil {
				vol.DiskMode = diskMode
			}
		}
		if di.Sharing != "" {
			if sharingMode, err := pkgutil.GetVolumeSharingModeFromDiskSharing(di.Sharing); err == nil {
				vol.SharingMode = sharingMode
			}
		}
		if provMode := pkgutil.GetVolumeProvisioningMode(di.ThinProvisioned, di.EagerlyScrub); provMode != "" {
			vol.ProvisioningMode = provMode
		}
	}

	// This sort order is consistent with the logic from the volumes controller.
	vmopv1.SortVirtualMachineVolumeStatuses(vm.Status.Volumes)
}

type probeResult uint8

const (
	probeResultUnknown probeResult = iota
	probeResultSuccess
	probeResultFailure
)

const (
	probeReasonReady    string = "Ready"
	probeReasonNotReady string = "NotReady"
	probeReasonUnknown  string = "Unknown"
)

func heartbeatValue(value string) int {
	switch value {
	case string(vmopv1.GreenHeartbeatStatus):
		return 3
	case string(vmopv1.YellowHeartbeatStatus):
		return 2
	case string(vmopv1.RedHeartbeatStatus):
		return 1
	case string(vmopv1.GrayHeartbeatStatus):
		return 0
	default:
		return -1
	}
}

func updateProbeStatusHeartbeat(
	vm *vmopv1.VirtualMachine,
	moVM mo.VirtualMachine) (probeResult, string) {

	chb := string(moVM.GuestHeartbeatStatus)
	mhb := string(vm.Spec.ReadinessProbe.GuestHeartbeat.ThresholdStatus)
	chv := heartbeatValue(chb)
	if chv < 0 {
		return probeResultUnknown, ""
	}
	if mhv := heartbeatValue(mhb); chv < mhv {
		return probeResultFailure, fmt.Sprintf(
			"heartbeat status %q is below threshold", chb)
	}
	return probeResultSuccess, ""
}

func updateProbeStatusGuestInfo(
	vm *vmopv1.VirtualMachine,
	extraConfig map[string]string) (probeResult, string) { //nolint:unparam

	if len(vm.Spec.ReadinessProbe.GuestInfo) == 0 {
		return probeResultUnknown, ""
	}

	for _, gi := range vm.Spec.ReadinessProbe.GuestInfo {
		key := fmt.Sprintf("guestinfo.%s", gi.Key)

		actualVal, ok := extraConfig[key]
		if !ok {
			return probeResultFailure, ""
		}

		if gi.Value == "" {
			// Matches everything.
			continue
		}

		expectedValRx, err := regexp.Compile(gi.Value)
		if err != nil {
			// Treat an invalid expressions as a wildcard too.
			continue
		}

		if !expectedValRx.MatchString(actualVal) {
			return probeResultFailure, ""
		}
	}

	return probeResultSuccess, ""
}

// SyncVMSnapshotTreeStatus syncs whole snapshot tree by
// recursively updating snapshots' childrenList status
// and updates the VM's current and root snapshots status.
func SyncVMSnapshotTreeStatus(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client) error {
	vmCtx.Logger.V(4).Info("Syncing snapshot tree status")

	if err := updateSnapshotTreeChildrenStatus(vmCtx, k8sClient); err != nil {
		return err
	}

	if err := updateCurrentSnapshotStatus(vmCtx, k8sClient); err != nil {
		return err
	}

	return updateRootSnapshots(vmCtx, k8sClient)
}

// updateSnapshotTreeChildrenStatus updates Status.Children for
// every snapshot in the VM's snapshot tree.
func updateSnapshotTreeChildrenStatus(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client) error {
	mo := vmCtx.MoVM
	if mo.Snapshot == nil || len(mo.Snapshot.RootSnapshotList) == 0 {
		return nil
	}

	for _, root := range mo.Snapshot.RootSnapshotList {
		if _, err := updateSnapshotChildrenStatus(vmCtx, k8sClient, root); err != nil {
			return err
		}
	}
	return nil
}

// updateSnapshotChildrenStatus returns the LocalObjectRef
// for the current snapshot (if CR exists),
// and ensures its Status.Children is up-to-date.
func updateSnapshotChildrenStatus(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	node vimtypes.VirtualMachineSnapshotTree,
) (*vmopv1.VirtualMachineSnapshotReference, error) {
	curSnapshot, err := getSnapshotCR(vmCtx, k8sClient, node.Name)
	if err != nil {
		return nil, err
	}

	if curSnapshot == nil {
		// If the current snapshot custom resource is not found,
		// it means it's an Unmanaged snapshot.
		// Nothing to update here.
		vmCtx.Logger.V(4).Info("VirtualMachineSnapshot not found, skipping",
			"snapshotName", node.Name)
		return nil, nil
	}

	// Recurse into children and collect their refs (only if their CRs exist).
	children := make([]vmopv1.VirtualMachineSnapshotReference, 0, len(node.ChildSnapshotList))
	for _, child := range node.ChildSnapshotList {
		ref, err := updateSnapshotChildrenStatus(vmCtx, k8sClient, child)
		if err != nil {
			return nil, err
		}

		if ref != nil {
			children = append(children, *ref)
		} else {
			vmCtx.Logger.V(4).Info(
				"VirtualMachineSnapshot not found, adding an Unmanaged reference",
				"snapshotName", child.Name)
			children = append(children, vmopv1.VirtualMachineSnapshotReference{
				Type: vmopv1.VirtualMachineSnapshotReferenceTypeUnmanaged,
			})
		}
	}

	if !sameChildrenList(curSnapshot.Status.Children, children) {
		patch := ctrlclient.MergeFrom(curSnapshot.DeepCopy())
		curSnapshot.Status.Children = children
		if err := k8sClient.Status().Patch(vmCtx, curSnapshot, patch); err != nil {
			return nil, fmt.Errorf("failed to update snapshot children status %q: %w",
				curSnapshot.Name, err)
		}
	}

	// Return this node's reference to the parent.
	curSnapshotRef := &vmopv1.VirtualMachineSnapshotReference{
		Type: vmopv1.VirtualMachineSnapshotReferenceTypeManaged,
		Name: curSnapshot.Name,
	}

	return curSnapshotRef, nil
}

// getSnapshotCR gets the snapshot custom resource by name.
// If the snapshot custom resource is not found, it returns nil.
// Return other errors otherwise.
func getSnapshotCR(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client,
	snapshotName string,
) (*vmopv1.VirtualMachineSnapshot, error) {

	vmSnapshot := &vmopv1.VirtualMachineSnapshot{}
	objKey := ctrlclient.ObjectKey{
		Name:      snapshotName,
		Namespace: vmCtx.VM.Namespace,
	}

	if err := k8sClient.Get(vmCtx, objKey, vmSnapshot); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get VirtualMachineSnapshot %q: %w",
				snapshotName, err)
		}

		vmCtx.Logger.V(4).Info("VirtualMachineSnapshot not found, the snapshot might be Unmanaged",
			"snapshotName", snapshotName)
		return nil, nil
	}

	return vmSnapshot, nil
}

// updateCurrentSnapshotStatus updates the VM status to reflect the
// current snapshot on the VM.
func updateCurrentSnapshotStatus(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client) error {

	vmCtx.Logger.V(5).Info("Updating current snapshot in VM status")

	vm := vmCtx.VM

	// If VM has no snapshots, clear the status.
	if vmCtx.MoVM.Snapshot == nil {
		if vm.Status.CurrentSnapshot != nil {
			vmCtx.Logger.V(4).Info("VM has no snapshots, clearing status.currentSnapshot")
			vm.Status.CurrentSnapshot = nil
		}
		return nil
	}

	// If VM has no current snapshot, clear the status.
	if vmCtx.MoVM.Snapshot.CurrentSnapshot == nil {
		if vm.Status.CurrentSnapshot != nil {
			vmCtx.Logger.V(4).Info("VM has no current snapshot, clearing status.currentSnapshot")
			vm.Status.CurrentSnapshot = nil
		}
		return nil
	}

	// Get the current snapshot reference from vCenter.
	currentSnapMoref := vmCtx.MoVM.Snapshot.CurrentSnapshot

	// Find the snapshot name by traversing the snapshot tree.
	snapshot, err := virtualmachine.FindSnapshot(vmCtx.MoVM, currentSnapMoref.Value)
	if err != nil || snapshot == nil {
		vmCtx.Logger.V(4).Info("Could not find snapshot name in tree",
			"snapshotRef", currentSnapMoref.Value)
		// Clear the status if we can't find the snapshot name.
		if vm.Status.CurrentSnapshot != nil {
			vm.Status.CurrentSnapshot = nil
		}
		return nil
	}

	vmCtx.Logger.V(5).Info("Found snapshot name in tree",
		"snapshotName", snapshot.Name,
		"snapshotRef", currentSnapMoref.Value)

	// Check if there's a VirtualMachineSnapshot custom resource with this name.
	vmSnapshot, err := getSnapshotCR(vmCtx, k8sClient, snapshot.Name)
	if err != nil {
		return err
	}

	if vmSnapshot == nil {
		vmCtx.Logger.V(4).Info("VirtualMachineSnapshot not found, adding an Unmanaged reference",
			"snapshotName", snapshot.Name)
		vm.Status.CurrentSnapshot = &vmopv1.VirtualMachineSnapshotReference{
			Type: vmopv1.VirtualMachineSnapshotReferenceTypeUnmanaged,
		}
		return nil
	}

	// If the snapshot is being deleted, don't update the status.
	if !vmSnapshot.DeletionTimestamp.IsZero() {
		vmCtx.Logger.Error(nil, "VM points to a snapshot that is marked for deletion",
			"snapshotName", snapshot.Name)
		return nil
	}

	// Update the status to reflect the current snapshot name.
	vm.Status.CurrentSnapshot = &vmopv1.VirtualMachineSnapshotReference{
		Type: vmopv1.VirtualMachineSnapshotReferenceTypeManaged,
		Name: vmSnapshot.Name,
	}

	return nil
}

// updateRootSnapshots updates the VM status to reflect the
// root snapshots on the VM.
func updateRootSnapshots(
	vmCtx pkgctx.VirtualMachineContext,
	k8sClient ctrlclient.Client) error {
	vmCtx.Logger.V(4).Info("Updating root snapshots in VM status")

	vm := vmCtx.VM
	// If VM has no snapshots, clear the root snapshots from the status.
	if vmCtx.MoVM.Snapshot == nil {
		if len(vm.Status.RootSnapshots) > 0 {
			vmCtx.Logger.V(4).Info("VM has no snapshots, clearing status.rootSnapshots")
			vm.Status.RootSnapshots = nil
		}
		return nil
	}

	// If VM has no root snapshots, clear the root snapshots from the status.
	if len(vmCtx.MoVM.Snapshot.RootSnapshotList) == 0 {
		if len(vm.Status.RootSnapshots) > 0 {
			vmCtx.Logger.V(4).Info("VM has no root snapshots, clearing status.rootSnapshots")
			vm.Status.RootSnapshots = nil
		}
		return nil
	}

	// Refresh the root snapshots from the VM mo
	var newRootSnapshots []vmopv1.VirtualMachineSnapshotReference
	for _, rootSnapshot := range vmCtx.MoVM.Snapshot.RootSnapshotList {
		rootSnapshotCR, err := getSnapshotCR(vmCtx, k8sClient, rootSnapshot.Name)
		if err != nil {
			return err
		}

		if rootSnapshotCR == nil {
			vmCtx.Logger.V(4).Info("VirtualMachineSnapshot not found, adding an Unmanaged reference",
				"snapshotName", rootSnapshot.Name)
			newRootSnapshots = append(newRootSnapshots, vmopv1.VirtualMachineSnapshotReference{
				Type: vmopv1.VirtualMachineSnapshotReferenceTypeUnmanaged,
			})
			continue
		}

		newRootSnapshots = append(newRootSnapshots, vmopv1.VirtualMachineSnapshotReference{
			Type: vmopv1.VirtualMachineSnapshotReferenceTypeManaged,
			Name: rootSnapshotCR.Name,
		})
	}

	vm.Status.RootSnapshots = newRootSnapshots

	return nil
}

// sameChildrenList checks if two lists of VirtualMachineSnapshotReference
// are the same regardless of the order.
func sameChildrenList(a, b []vmopv1.VirtualMachineSnapshotReference) bool {
	if len(a) != len(b) {
		return false
	}

	m := sets.New[vmopv1.VirtualMachineSnapshotReference]()
	for i := range a {
		m.Insert(a[i])
	}
	for i := range b {
		if !m.Has(b[i]) {
			return false
		}
	}
	return true
}

// reconcileStatusController updates the VM's status.hardware.controllers field
// with information about all the controller types.
func reconcileStatusController(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	var (
		vm   = vmCtx.VM
		moVM = vmCtx.MoVM
	)

	if moVM.Config == nil || len(moVM.Config.Hardware.Device) == 0 {
		return nil
	}

	if vm.Status.Hardware == nil {
		vm.Status.Hardware = &vmopv1.VirtualMachineHardwareStatus{}
	}

	// Map controller's device key to virtual controller status.
	controllerKeyMap := make(map[int32]*vmopv1.VirtualControllerStatus)

	// Collect all the controllers.
	for _, device := range moVM.Config.Hardware.Device {
		var cs *vmopv1.VirtualControllerStatus

		switch ctrl := device.(type) {
		case *vimtypes.VirtualIDEController:
			cs = &vmopv1.VirtualControllerStatus{
				BusNumber: ctrl.BusNumber,
				Type:      vmopv1.VirtualControllerTypeIDE,
			}

		case vimtypes.BaseVirtualSCSIController:
			scsiCtrl := ctrl.GetVirtualSCSIController()
			cs = &vmopv1.VirtualControllerStatus{
				BusNumber: scsiCtrl.BusNumber,
				Type:      vmopv1.VirtualControllerTypeSCSI,
			}

		case vimtypes.BaseVirtualSATAController:
			sataCtrl := ctrl.GetVirtualSATAController()
			cs = &vmopv1.VirtualControllerStatus{
				BusNumber: sataCtrl.BusNumber,
				Type:      vmopv1.VirtualControllerTypeSATA,
			}

		case *vimtypes.VirtualNVMEController:
			cs = &vmopv1.VirtualControllerStatus{
				BusNumber: ctrl.BusNumber,
				Type:      vmopv1.VirtualControllerTypeNVME,
			}
		}

		if cs != nil {
			deviceKey := device.GetVirtualDevice().Key
			cs.DeviceKey = deviceKey
			controllerKeyMap[deviceKey] = cs
		}
	}

	// Collect all devices attached to controllers.
	for _, device := range moVM.Config.Hardware.Device {

		var (
			unitNumber    *int32
			controllerKey int32
			deviceType    vmopv1.VirtualDeviceType
		)

		switch dev := device.(type) {
		case *vimtypes.VirtualDisk:
			vdi := pkgutil.GetVirtualDiskInfo(dev)
			unitNumber = vdi.UnitNumber
			controllerKey = vdi.ControllerKey
			deviceType = vmopv1.VirtualDeviceTypeDisk

		case *vimtypes.VirtualCdrom:
			cdi := pkgutil.GetVirtualCdromInfo(dev)
			unitNumber = cdi.UnitNumber
			controllerKey = cdi.ControllerKey
			deviceType = vmopv1.VirtualDeviceTypeCDROM
		}

		// skip devices that are not attached nor owned by the controllers
		if _, ok := controllerKeyMap[controllerKey]; !ok ||
			unitNumber == nil || deviceType == "" {
			continue
		}

		deviceStatus := vmopv1.VirtualDeviceStatus{
			Type:       deviceType,
			UnitNumber: *unitNumber,
		}
		controllerKeyMap[controllerKey].Devices = append(
			controllerKeyMap[controllerKey].Devices, deviceStatus)

	}

	// Convert map to slice and sort for consistent output.
	var (
		ctlStatusesIndex int
		ctlStatuses      = make([]vmopv1.VirtualControllerStatus, len(controllerKeyMap))
	)
	for _, cs := range controllerKeyMap {

		// Sort the device statuses by type and unit number.
		slices.SortFunc(cs.Devices, func(a, b vmopv1.VirtualDeviceStatus) int {
			if a.Type != b.Type {
				return strings.Compare(string(a.Type), string(b.Type))
			}
			return int(a.UnitNumber - b.UnitNumber)
		})

		ctlStatuses[ctlStatusesIndex] = *cs
		ctlStatusesIndex++
	}

	// Sort controllers by type and then by bus number
	slices.SortFunc(ctlStatuses, func(a, b vmopv1.VirtualControllerStatus) int {
		if a.Type != b.Type {
			return strings.Compare(string(a.Type), string(b.Type))
		}
		return int(a.BusNumber - b.BusNumber)
	})

	vm.Status.Hardware.Controllers = ctlStatuses

	return nil
}

// reconcileStatusExtraConfig populates status.ExtraConfig with the
// first-class advanced VMX keys and spec.advanced.extraConfig bag keys
// currently observed on the VM, and sets ExtraConfigSynced from that same
// observed state: True once it fully matches spec.advanced and no power
// cycle is pending, or False with a specific reason (PowerOffRequired,
// PowerCyclePending, or ExtraConfigMismatch for a pending change that is
// neither) otherwise. It always reflects moVM as fetched at the start of
// this reconcile, so the condition is only ever set from vSphere's confirmed
// state — never optimistically from a configSpec this reconcile is still in
// the process of applying.
//
// This function is the sole source of the condition for every case except a
// real Reconfigure task failure, which only extraconfig.OnResult can see (it
// runs after the Reconfigure attempt, with the resulting error). So there is
// no correctness dependency between the two on ordering or on OnResult
// running in the same pass: whichever last touches the condition this cycle
// wins, and both independently agree on non-error cases.
func reconcileStatusExtraConfig(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	vm := vmCtx.VM
	moVM := vmCtx.MoVM
	if moVM.Config == nil {
		return nil
	}

	observed := pkgutil.OptionValues(moVM.Config.ExtraConfig)
	managedKeys := extraconfig.LoadVMManagedKeys(observed)

	var statusEC []common.KeyValuePair
	for _, k := range vmopv1util.SortedAdvancedVMXKeys() {
		if v, ok := observed.GetString(k); ok && v != "" {
			statusEC = append(statusEC, common.KeyValuePair{Key: k, Value: v})
		}
	}

	// Bag keys have no fixed candidate list like first-class keys do (their
	// names are arbitrary), so the previously-tracked managedKeys marker is
	// normally what tells us which keys to look up in observed. That marker
	// is empty until this reconciler has applied a given bag key at least
	// once, so also check any bag key currently requested in spec — covering
	// a key that already exists on the VM (e.g. pre-set by the class) before
	// this reconciler has ever applied it, matching how a first-class key's
	// current value is reported regardless of whether it matches desired.
	bagKeyCandidates := extraconfig.SpecBagKeys(vm.Spec.Advanced)
	for _, k := range managedKeys {
		bagKeyCandidates[k] = true
	}
	for _, k := range sets.List(sets.KeySet(bagKeyCandidates)) {
		if v, ok := observed.GetString(k); ok && v != "" {
			statusEC = append(statusEC, common.KeyValuePair{Key: k, Value: v})
		}
	}
	vm.Status.ExtraConfig = statusEC

	// Comparing spec.advanced against observed below is only meaningful once
	// this VM has been through the one-time VMServiceClasslessVM schema-upgrade
	// backfill (pkg/providers/vsphere/upgrade/virtualmachine/backfill). Before
	// that, spec.advanced may still be nil/zero for a field a VM Class already
	// applied directly to vSphere, and comparing against it here would
	// misreport a pending clear for a value nothing actually wants cleared.
	fv := vmopv1util.ParseFeatureVersion(vm.Annotations[pkgconst.UpgradedToFeatureVersionAnnotationKey])
	if !fv.Has(vmopv1util.FeatureVersionTelcoVMServiceAPI) {
		return nil
	}

	poweredOn := vm.Status.PowerState == vmopv1.VirtualMachinePowerStateOn

	// A prior cycle may have left vmx.reboot.powerCycle=TRUE on the VM: the
	// value already matches (so it won't appear in semanticResult below), but
	// the change only takes effect once the guest actually reboots. While the
	// VM is on, that flag — not value-matching alone — is authoritative for
	// "synced". Once the VM is off, all config is applied and ESXi clears the
	// flag automatically on next boot, so it's no longer treated as pending.
	var powerCycleOnVM bool
	if poweredOn {
		_, powerCycleOnVM = observed.GetString(constants.ExtraConfigReservedKeyVMXRebootPowerCycle)
	}

	// Diff spec.advanced against observed (scoped to only its own keys, via a
	// nil existingEC, so an unrelated reconciler's pending change can't be
	// mistaken for an ExtraConfig mismatch) and route it by vmxmode, mirroring
	// extraconfig.Reconcile's use of the same diff.
	applied, deferred, powerCyclePending := extraconfig.VMExtraConfigDiff(
		vmCtx, vm, observed, managedKeys, nil)

	switch {
	case len(deferred) > 0:
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineExtraConfigSynced,
			vmopv1.VirtualMachinePowerOffRequiredReason,
			"VM power off required to apply: %s", strings.Join(deferred, ", "))
	case powerCyclePending || powerCycleOnVM:
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineExtraConfigSynced,
			vmopv1.VirtualMachinePowerCyclePendingReason,
			"Applied changes take effect on next power cycle")
	case len(applied) == 0:
		conditions.MarkTrue(vm, vmopv1.VirtualMachineExtraConfigSynced)
	default:
		// A genuine pending change that is neither deferred nor
		// power-cycle-mode (e.g. a bag key just added). Mark it explicitly
		// rather than leaving a stale True or a stale reason from a prior
		// cycle in place — it resolves to True on the reconcile after this
		// one's Reconfigure completes and a fresh Properties() read
		// confirms it.
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineExtraConfigSynced,
			vmopv1.VirtualMachineExtraConfigMismatchReason,
			"Spec extraconfig differs from the live vSphere configuration")
	}

	return nil
}

// reconcileStatusNetworkExtraConfig appends NIC-level ExtraConfig entries
// (first-class VMXNet3 fields and spec.network.interfaces[].advancedProperties
// bag keys) onto status.ExtraConfig, populates the device-spec status fields
// (VNUMANodeID, VMXNet3), and sets NetworkConfigSynced from that same
// observed state. It always reflects moVM as fetched at the start of this
// reconcile, so the condition is only ever set from vSphere's confirmed
// state — never optimistically from a configSpec this reconcile is still in
// the process of applying, and never by mutating vmCtx.MoVM's device objects
// (see ReconcileNICFields's dryRun).
//
// It must run after reconcileStatusExtraConfig, since that function resets
// status.ExtraConfig via assignment — this one only appends.
//
// This function is the sole source of the condition for every case except a
// real Reconfigure task failure, which only networkextraconfig.OnResult can
// see (it runs after the Reconfigure attempt, with the resulting error). So
// there is no correctness dependency between the two on ordering or on
// OnResult running in the same pass: whichever last touches the condition
// this cycle wins, and both independently agree on non-error cases.
func reconcileStatusNetworkExtraConfig(
	vmCtx pkgctx.VirtualMachineContext,
	_ ctrlclient.Client,
	_ *object.VirtualMachine,
	_ ReconcileStatusData) []error { //nolint:unparam

	vm := vmCtx.VM
	moVM := vmCtx.MoVM
	if moVM.Config == nil || vm.Spec.Network == nil {
		return nil
	}

	configInfo := *moVM.Config
	observed := pkgutil.OptionValues(configInfo.ExtraConfig)
	poweredOn := vm.Status.PowerState == vmopv1.VirtualMachinePowerStateOn
	// Use the same interface-to-adapter mapping as the config path so the
	// condition and status describe the adapters that NIC tuning targets.
	matcher := networkextraconfig.NICMatcherFromContext(vmCtx, vm.Spec.Network.Interfaces, configInfo.Hardware.Device)

	overlay, blocked, blockedPowerOff := reconcileStatusNetworkExtraConfigInterfaces(
		vmCtx, moVM, configInfo, observed, matcher)

	// Diff the assembled overlay against observed (scoped to only this NIC
	// set's own keys, via a nil existingEC, so an unrelated reconciler's
	// pending change can't be mistaken for a NIC ExtraConfig mismatch) and
	// route it by vmxmode, mirroring networkextraconfig.Reconcile's use of
	// the same diff.
	applied, deferred, powerCyclePending := networkextraconfig.NICExtraConfigDiff(
		vmCtx, observed, overlay, nil, poweredOn)
	blockedPowerOff = append(blockedPowerOff, deferred...)

	// A prior cycle may have left vmx.reboot.powerCycle=TRUE on the VM: see
	// reconcileStatusExtraConfig's powerCycleOnVM for the same reasoning.
	var powerCycleOnVM bool
	if poweredOn {
		_, powerCycleOnVM = observed.GetString(constants.ExtraConfigReservedKeyVMXRebootPowerCycle)
	}

	switch {
	case len(blocked) > 0:
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineNetworkConfigSynced,
			vmopv1.VirtualMachinePrerequisiteNotMetReason,
			"Prerequisites not met: %s", strings.Join(blocked, "; "))
	case len(blockedPowerOff) > 0:
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineNetworkConfigSynced,
			vmopv1.VirtualMachinePowerOffRequiredReason,
			"VM power off required to apply: %s", strings.Join(blockedPowerOff, ", "))
	case powerCyclePending || powerCycleOnVM:
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineNetworkConfigSynced,
			vmopv1.VirtualMachinePowerCyclePendingReason,
			"Applied changes take effect on next power cycle")
	case len(applied) == 0:
		conditions.MarkTrue(vm, vmopv1.VirtualMachineNetworkConfigSynced)
	default:
		// A genuine pending change that is neither deferred nor
		// power-cycle-mode (e.g. a bag key just added). Mark it explicitly
		// rather than leaving a stale True or a stale reason from a prior
		// cycle in place — it resolves to True on the reconcile after this
		// one's Reconfigure completes and a fresh Properties() read
		// confirms it.
		conditions.MarkFalse(
			vm,
			vmopv1.VirtualMachineNetworkConfigSynced,
			vmopv1.VirtualMachineNetworkConfigMismatchReason,
			"Spec network interfaces ExtraConfig differs from the live vSphere configuration")
	}

	return nil
}

// reconcileStatusNetworkExtraConfigInterfaces iterates vm.Spec.Network.Interfaces,
// updating vm.Status.ExtraConfig and vm.Status.Network.Interfaces[i] in place
// for each spec interface with a matched hardware device. It returns the
// assembled desired-state overlay for the diff in reconcileStatusNetworkExtraConfig,
// plus any prerequisite/power-off blockers collected along the way.
func reconcileStatusNetworkExtraConfigInterfaces(
	vmCtx pkgctx.VirtualMachineContext,
	moVM mo.VirtualMachine,
	configInfo vimtypes.VirtualMachineConfigInfo,
	observed pkgutil.OptionValues,
	matcher networkextraconfig.NICDeviceMatcher,
) (overlay pkgutil.OptionValues, blocked, blockedPowerOff []string) {

	vm := vmCtx.VM
	sortedNICKeys := vmopv1util.SortedVMXNet3NICKeys()
	log := pkglog.FromContextOrDefault(vmCtx)

	for i, iface := range vm.Spec.Network.Interfaces {
		matchedDev := matcher(iface, i)
		if matchedDev == nil {
			log.V(4).Info("no hardware device for spec NIC; skipping status update", "interfaceName", iface.Name, "specIdx", i)
			continue
		}

		namespaceIdx, ok := networkextraconfig.EthernetDeviceIndex(matchedDev)
		if !ok {
			continue
		}
		devKey := matchedDev.GetVirtualDevice().Key
		mkKey := fmt.Sprintf(constants.NICExtraConfigManagedKeysKeyFmt, namespaceIdx)
		managed := extraconfig.LoadDeviceManagedKeys(observed, mkKey)
		prefix := vmopv1util.EthernetExtraConfigPrefix(devKey)

		overlay = append(overlay, networkextraconfig.DesiredNICExtraConfig(vmCtx, iface, devKey, managed)...)

		// First-class ExtraConfig fields: expand template keys with the
		// device's namespace index to get the live VMX key.
		for _, tmplKey := range sortedNICKeys {
			fullKey := fmt.Sprintf(tmplKey, namespaceIdx)
			if v, found := observed.GetString(fullKey); found && v != "" {
				vm.Status.ExtraConfig = append(vm.Status.ExtraConfig,
					common.KeyValuePair{Key: fullKey, Value: v})
			}
		}

		// Managed bag keys. Same "also check spec-requested keys" reasoning
		// as reconcileStatusExtraConfig's bagKeyCandidates.
		bagKeyCandidates := networkextraconfig.NICSpecBagKeys(vmCtx, iface)
		bagKeyCandidates.Insert(managed...)
		for _, k := range sets.List(bagKeyCandidates) {
			fullKey := prefix + k
			if v, found := observed.GetString(fullKey); found && v != "" {
				vm.Status.ExtraConfig = append(vm.Status.ExtraConfig,
					common.KeyValuePair{Key: fullKey, Value: v})
			}
		}

		// Device-spec fields in status.network.interfaces[i].
		updateInterfaceStatus(vm, iface, matchedDev, moVM)

		// Device-spec Blocked/PowerOffRequired reasons, dry-run: never
		// mutates matchedDev (and therefore never mutates vmCtx.MoVM).
		b, bpo := networkextraconfig.ReconcileNICFields(*vm, iface, matchedDev, configInfo, &vimtypes.VirtualMachineConfigSpec{}, true)
		blocked = append(blocked, b...)
		blockedPowerOff = append(blockedPowerOff, bpo...)
	}

	return overlay, blocked, blockedPowerOff
}

// updateInterfaceStatus populates the device-spec status fields
// (VNUMANodeID, VMXNet3) for interface i in vm.Status.Network.Interfaces.
func updateInterfaceStatus(
	vm *vmopv1.VirtualMachine,
	iface vmopv1.VirtualMachineNetworkInterfaceSpec,
	matchedDev vimtypes.BaseVirtualDevice,
	moVM mo.VirtualMachine,
) {
	if vm.Status.Network == nil {
		return
	}

	// Find the matching status entry by interface name.
	idx := slices.IndexFunc(vm.Status.Network.Interfaces, func(s vmopv1.VirtualMachineNetworkInterfaceStatus) bool {
		return s.Name == iface.Name
	})
	if idx == -1 {
		return
	}
	statusIface := &vm.Status.Network.Interfaces[idx]

	vdev := matchedDev.GetVirtualDevice()

	// VNUMANodeID: reflect observed device NumaNode; nil or negative means no affinity.
	numaNode := vdev.NumaNode
	if numaNode != nil && *numaNode >= 0 {
		statusIface.VNUMANodeID = numaNode
	} else {
		statusIface.VNUMANodeID = nil
	}

	// VMXNet3-specific status.
	vmxnet3Dev, isVMXNet3 := matchedDev.(*vimtypes.VirtualVmxnet3)
	if !isVMXNet3 {
		statusIface.VMXNet3 = nil
		return
	}

	vmxnet3Status := &vmopv1.VirtualMachineNetworkInterfaceVMXNet3Status{
		UPTv2Enabled: vmxnet3Dev.Uptv2Enabled,
	}

	// UPTv2 runtime state from moVM.Runtime.Device.
	for _, rdi := range moVM.Runtime.Device {
		if rdi.Key != vdev.Key {
			continue
		}
		ethState, ok := rdi.RuntimeState.(*vimtypes.VirtualMachineDeviceRuntimeInfoVirtualEthernetCardRuntimeState)
		if !ok {
			break
		}
		vmxnet3Status.UPTv2Active = ethState.Uptv2Active
		vmxnet3Status.UPTv2InactiveReasonVM = ethState.Uptv2InactiveReasonVm
		vmxnet3Status.UPTv2InactiveReasonOther = ethState.Uptv2InactiveReasonOther
		break
	}

	statusIface.VMXNet3 = vmxnet3Status
}
