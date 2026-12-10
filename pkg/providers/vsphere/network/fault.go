// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"

	"github.com/vmware/govmomi/fault"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// DeviceFault is a failed reconfigure's fault that names one network device
// change of the plan.
type DeviceFault struct {
	// Interface is the name of the desired interface whose device change
	// failed. It is empty for an adapter that no desired interface owns.
	Interface string

	// Adapter is the device key of the observed adapter the failed change
	// edits or removes. It is zero for the added card of an Add.
	Adapter int32

	// Message describes the failed change and the fault.
	Message string
}

// AttributeDeviceFaults returns the faults in err, the error of a reconfigure
// whose device changes were deviceChanges, that name one of the network
// device changes of plan. A fault names a device change only when it is an
// InvalidDeviceSpec, or a fault derived from it, whose deviceIndex refers to
// an ethernet card in deviceChanges. Research R5 recorded this shape for a
// rejected live Remove+Add.
//
// deviceChanges must be the device changes that were submitted, after every
// contributor to the reconfigure appended its own, because deviceIndex
// refers to them and not to the plan's order. An ethernet card change that
// no action of plan carries, e.g. a NIC tuning Edit of an unchanged adapter,
// is attributed to the desired interface that claims the adapter.
//
// Other faults, e.g. a generic configuration fault or a fault on a disk, are
// not attributed: they do not show which device change failed. It performs
// no I/O. It returns nil when err is nil or nothing is attributed.
func AttributeDeviceFaults(
	info *Info,
	plan *Plan,
	deviceChanges []vimtypes.BaseVirtualDeviceConfigSpec,
	err error) []DeviceFault {

	if err == nil || plan == nil {
		return nil
	}

	var out []DeviceFault
	seen := map[DeviceFault]struct{}{}
	fault.In(err, func(
		f vimtypes.BaseMethodFault,
		localizedMessage string,
		_ []vimtypes.LocalizableMessage) bool {

		ids, ok := f.(vimtypes.BaseInvalidDeviceSpec)
		if !ok {
			return false
		}
		i := int(ids.GetInvalidDeviceSpec().DeviceIndex)
		if i < 0 || i >= len(deviceChanges) || deviceChanges[i] == nil {
			return false
		}
		spec := deviceChanges[i].GetVirtualDeviceConfigSpec()
		if spec == nil || spec.Device == nil {
			return false
		}
		if _, ok := spec.Device.(vimtypes.BaseVirtualEthernetCard); !ok {
			return false
		}

		df, ok := attributeDeviceChange(info, plan, spec)
		if !ok {
			return false
		}
		if localizedMessage == "" {
			localizedMessage = err.Error()
		}
		df.Message = fmt.Sprintf("%s failed: %s", df.Message, localizedMessage)

		key := DeviceFault{Interface: df.Interface, Adapter: df.Adapter}
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			out = append(out, df)
		}
		return false
	})

	return out
}

// attributeDeviceChange returns the DeviceFault, without the fault's own
// message, for the ethernet card change spec.
func attributeDeviceChange(
	info *Info,
	plan *Plan,
	spec *vimtypes.VirtualDeviceConfigSpec) (DeviceFault, bool) {

	key := spec.Device.GetVirtualDevice().Key

	switch spec.Operation {
	case vimtypes.VirtualDeviceConfigSpecOperationAdd:
		// An added card carries the plan's temporary key.
		for _, a := range plan.Actions {
			if a.DeviceKey == key && (a.Kind == ActionAdd || a.Kind == ActionReplace) {
				return DeviceFault{Interface: a.Interface, Adapter: a.Adapter, Message: a.Message}, true
			}
		}
		return DeviceFault{}, false
	case vimtypes.VirtualDeviceConfigSpecOperationEdit,
		vimtypes.VirtualDeviceConfigSpecOperationRemove:
	default:
		return DeviceFault{}, false
	}

	for _, a := range plan.Actions {
		if a.Adapter == key && a.changes() && a.Kind != ActionAdd {
			return DeviceFault{Interface: a.Interface, Adapter: a.Adapter, Message: a.Message}, true
		}
	}

	if info != nil {
		for _, iface := range info.Interfaces {
			if IsClaim(iface.Match.Kind) && iface.Match.AdapterKey == key {
				return DeviceFault{
					Interface: iface.Spec.Name,
					Adapter:   key,
					Message: fmt.Sprintf("change adapter %d of network interface %q",
						key, iface.Spec.Name),
				}, true
			}
		}
	}
	return DeviceFault{}, false
}
