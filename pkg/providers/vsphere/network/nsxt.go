// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"

	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
)

const (
	// VPCInterfaceRestoredAnnotation is the annotation that NSX puts on the VM
	// when an interface is restored. The value of the annotation is the interface
	// names of the restored interfaces, like "eth0, eth2".
	VPCInterfaceRestoredAnnotation = "nsx/reconfigure-nic"
)

type nsxOpaqueBacking struct {
	vimtypes.ManagedObjectReference // Won't be set.
	logicalSwitchUID                string
}

// NSX-T/VPC provides us with the logical switch UID, not the opaque network
// MoRef, so implement a simpler version of govmomi's OpaqueNetwork here.
var _ object.NetworkReference = &nsxOpaqueBacking{}

func newNSXOpaqueNetwork(lsUID string) *nsxOpaqueBacking {
	return &nsxOpaqueBacking{
		logicalSwitchUID: lsUID,
	}
}

func (n nsxOpaqueBacking) GetInventoryPath() string {
	return ""
}

// EthernetCardBackingInfo returns the VirtualDeviceBackingInfo for this Network.
func (n nsxOpaqueBacking) EthernetCardBackingInfo(ctx context.Context) (vimtypes.BaseVirtualDeviceBackingInfo, error) {
	summary, err := n.Summary(ctx)
	if err != nil {
		return nil, err
	}

	backing := &vimtypes.VirtualEthernetCardOpaqueNetworkBackingInfo{
		OpaqueNetworkId:   summary.OpaqueNetworkId,
		OpaqueNetworkType: summary.OpaqueNetworkType,
	}

	return backing, nil
}

func (n nsxOpaqueBacking) Summary(_ context.Context) (*vimtypes.OpaqueNetworkSummary, error) {
	return &vimtypes.OpaqueNetworkSummary{
		OpaqueNetworkId:   n.logicalSwitchUID,
		OpaqueNetworkType: "nsx.LogicalSwitch",
	}, nil
}

var (
	// uuidToDVPGCache contains the cache used look up the CCR's DPVG for a
	// given LogicalSwitchUUID.
	uuidToDVPGCache sync.Map

	clearUUIDToDVPGCache sync.Once
)

func searchNsxtNetworkReference(
	ctx context.Context,
	ccr *object.ClusterComputeResource,
	networkID string) (object.NetworkReference, error) {

	clearUUIDToDVPGCache.Do(func() {
		// Start goroutine to periodically clear the cache.
		go func() {
			logger := ctrl.Log.WithName("nsx-dvpg-cache-clearer")
			ticker := time.NewTicker(time.Minute * 60)
			for range ticker.C {
				logger.Info("Clearing NSX LogicalSwitchUUID to DVPG cache")
				uuidToDVPGCache.Clear()
			}
		}()
	})

	key := ccr.Reference().Value

	if c, ok := uuidToDVPGCache.Load(key); ok {
		cc := c.(map[string]vimtypes.ManagedObjectReference)
		if dvpg, ok := cc[networkID]; ok {
			return object.NewDistributedVirtualPortgroup(ccr.Client(), dvpg), nil
		}
	}

	// On either miss - CCR or UUID not found - try to refresh the DVPGs for the CCR,
	// and always store the latest results in the cache. We could  CompareAndSwap()
	// instead but let's have the latest win.
	uuidsToDPVG, err := getDVPGsForCCR(ctx, ccr)
	if err != nil {
		return nil, err
	}
	uuidToDVPGCache.Store(key, uuidsToDPVG)

	if dvpg, ok := uuidsToDPVG[networkID]; ok {
		return object.NewDistributedVirtualPortgroup(ccr.Client(), dvpg), nil
	}

	return nil, fmt.Errorf("no DVPG with NSX network ID %q found", networkID)
}

func getDVPGsForCCR(
	ctx context.Context,
	ccr *object.ClusterComputeResource) (map[string]vimtypes.ManagedObjectReference, error) {

	var obj mo.ClusterComputeResource
	if err := ccr.Properties(ctx, ccr.Reference(), []string{"network"}, &obj); err != nil {
		return nil, err
	}

	var dvpgsMoRefs []vimtypes.ManagedObjectReference
	for _, n := range obj.Network {
		if n.Type == "DistributedVirtualPortgroup" {
			dvpgsMoRefs = append(dvpgsMoRefs, n.Reference())
		}
	}

	if len(dvpgsMoRefs) == 0 {
		return nil, nil
	}

	var dvpgs []mo.DistributedVirtualPortgroup
	err := property.DefaultCollector(ccr.Client()).Retrieve(ctx, dvpgsMoRefs, []string{"config.logicalSwitchUuid"}, &dvpgs)
	if err != nil {
		return nil, err
	}

	uuidToDPVG := make(map[string]vimtypes.ManagedObjectReference, len(dvpgs))
	for _, dvpg := range dvpgs {
		if uuid := dvpg.Config.LogicalSwitchUuid; uuid != "" {
			uuidToDPVG[uuid] = dvpg.Reference()
		}
	}

	return uuidToDPVG, nil
}

// restoredInterfaceNames parses the value of the
// VPCInterfaceRestoredAnnotation. nsx-operator appends the name of each
// restored interface, which it takes from the SubnetPort's attachment
// reference, separated by ", ". It returns nil when the value names no
// interface, i.e. it is empty or "true".
func restoredInterfaceNames(value string) map[string]struct{} {
	if v := strings.TrimSpace(value); v == "" || strings.EqualFold(v, "true") {
		return nil
	}
	names := map[string]struct{}{}
	for _, name := range strings.Split(value, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names[name] = struct{}{}
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// restoreNamed reports whether the restore annotation covers the interface.
func (info *Info) restoreNamed(name string) bool {
	if !info.RestoreRequested {
		return false
	}
	if info.restoredInterfaces == nil {
		return true
	}
	_, ok := info.restoredInterfaces[name]
	return ok
}

// RestoreChanges returns the device changes of the plan's live VPC restore
// Edits (restoreEdit), which are applied in their own reconfigure ahead of
// the VM's other changes so that no other change can block them. It returns
// nothing when the plan has none.
func (p *Plan) RestoreChanges(info *Info) []vimtypes.BaseVirtualDeviceConfigSpec {
	if p == nil || info == nil {
		return nil
	}

	restored := map[string]struct{}{}
	for _, iface := range info.Interfaces {
		if iface.Match.Kind == MatchRestored {
			restored[iface.Spec.Name] = struct{}{}
		}
	}

	keys := map[int32]struct{}{}
	for _, a := range p.Actions {
		if _, ok := restored[a.Interface]; ok && a.Kind == ActionEdit {
			keys[a.Adapter] = struct{}{}
		}
	}
	if len(keys) == 0 {
		return nil
	}

	var out []vimtypes.BaseVirtualDeviceConfigSpec
	for _, spec := range p.DeviceChanges().Specs() {
		s := spec.GetVirtualDeviceConfigSpec()
		if _, ok := keys[s.Device.GetVirtualDevice().Key]; ok &&
			s.Operation == vimtypes.VirtualDeviceConfigSpecOperationEdit {
			out = append(out, spec)
		}
	}
	return out
}

// RestorePending reports whether the VPC restore that the
// VPCInterfaceRestoredAnnotation requests may still need an Edit, so the
// annotation must be kept: the observation is incomplete, the SubnetPort of
// a VPC interface the annotation names is not Ready yet, or an interface
// still claims a restored adapter (MatchRestored). Once a restore Edit is
// applied, the adapter carries the new attachment and identity matching
// claims it instead.
func RestorePending(info *Info) bool {
	if info == nil || !info.Complete {
		return true
	}
	for _, iface := range info.Interfaces {
		if iface.Match.Kind == MatchRestored {
			return true
		}
		if iface.Provider.Ref.Type == pkgcfg.NetworkProviderTypeVPC &&
			iface.Provider.Phase != ResolutionReady && info.restoreNamed(iface.Spec.Name) {
			return true
		}
	}
	return false
}
