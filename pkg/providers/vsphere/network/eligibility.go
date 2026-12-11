// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"reflect"
	"slices"

	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// Eligibility answers whether a live network device change is supported for
// one VM. It is built from the VM's VirtualMachineConfigOption for its
// hardware version and execution environment, and from its guest ID.
//
// vCenter does not enforce the guest descriptor (research R1, R14): it
// accepts a hot-add on a guest whose descriptor does not support PCI hot
// plug, and a hot-remove the guest does not acknowledge fails only after
// about a minute and leaves the device in place. VM Operator therefore
// decides eligibility itself, and an unknown answer is unsupported.
//
// The zero value knows nothing, so every verdict is unsupported.
type Eligibility struct {
	option  *vimtypes.VirtualMachineConfigOption
	guestID string
	err     error
}

// Verdict is the answer to one eligibility question.
type Verdict struct {
	// Supported is true when the change can be applied live.
	Supported bool

	// Message explains why the change is not supported. It is empty when
	// Supported is true.
	Message string
}

// NewEligibility returns the Eligibility of a VM with the given guest ID
// from its configuration option.
func NewEligibility(
	option *vimtypes.VirtualMachineConfigOption,
	guestID string) Eligibility {

	return Eligibility{option: option, guestID: guestID}
}

// UnknownEligibility returns an Eligibility for a VM whose configuration
// option could not be resolved. Every verdict is unsupported and names err.
func UnknownEligibility(err error) Eligibility {
	return Eligibility{err: err}
}

// HotAdd reports whether a device of the given concrete type, e.g.
// "VirtualVmxnet3", can be added while the VM is powered on. It requires the
// device option's plugAndPlay and the guest descriptor's supportsHotPlugPCI.
func (e Eligibility) HotAdd(deviceType string) Verdict {
	if v, ok := e.guestHotPlug(); !ok {
		return v
	}
	opt, v, ok := e.deviceOption(deviceType)
	if !ok {
		return v
	}
	if !opt.PlugAndPlay {
		return unsupported("%s devices cannot be hot-added", deviceType)
	}
	return Verdict{Supported: true}
}

// HotRemove reports whether a device of the given concrete type can be
// removed while the VM is powered on. It requires the device option's
// hotRemoveSupported and the guest descriptor's supportsHotPlugPCI: a guest
// that does not support PCI hot plug does not acknowledge the removal.
func (e Eligibility) HotRemove(deviceType string) Verdict {
	if v, ok := e.guestHotPlug(); !ok {
		return v
	}
	opt, v, ok := e.deviceOption(deviceType)
	if !ok {
		return v
	}
	if !opt.HotRemoveSupported {
		return unsupported("%s devices cannot be hot-removed", deviceType)
	}
	return Verdict{Supported: true}
}

// EthernetCard reports whether the VM's guest supports adapters of the given
// concrete type, e.g. "VirtualE1000e", in any power state. It requires the
// type in the guest descriptor's supportedEthernetCard, which vCenter does
// not enforce (research R14): an adapter of an unsupported type is added, but
// the guest has no interface for it.
func (e Eligibility) EthernetCard(deviceType string) Verdict {
	d, v, ok := e.guestDescriptor()
	if !ok {
		return v
	}
	if !slices.Contains(d.SupportedEthernetCard, deviceType) {
		return unsupported("guest ID %s does not support %s adapters", e.guestID, deviceType)
	}
	return Verdict{Supported: true}
}

// guestHotPlug returns true when the guest descriptor of the VM's guest ID
// supports PCI hot plug. Otherwise it returns the unsupported verdict.
func (e Eligibility) guestHotPlug() (Verdict, bool) {
	d, v, ok := e.guestDescriptor()
	if !ok {
		return v, false
	}
	if !d.SupportsHotPlugPCI {
		return unsupported(
			"guest ID %s does not support PCI hot plug", e.guestID), false
	}
	return Verdict{}, true
}

// guestDescriptor returns the guest descriptor of the VM's guest ID.
// Otherwise it returns the unsupported verdict.
func (e Eligibility) guestDescriptor() (*vimtypes.GuestOsDescriptor, Verdict, bool) {
	if e.err != nil {
		return nil, unsupported(
			"the VM's configuration options could not be read: %v", e.err), false
	}
	if e.option == nil {
		return nil, unsupported("the VM's configuration options are not known"), false
	}
	if e.guestID == "" {
		return nil, unsupported("the VM's guest ID is not known"), false
	}
	for i := range e.option.GuestOSDescriptor {
		if d := &e.option.GuestOSDescriptor[i]; d.Id == e.guestID {
			return d, Verdict{}, true
		}
	}
	return nil, unsupported(
		"the VM's configuration options do not describe guest ID %s", e.guestID), false
}

// deviceOption returns the device option for the given concrete device type.
func (e Eligibility) deviceOption(
	deviceType string) (*vimtypes.VirtualDeviceOption, Verdict, bool) {

	for _, o := range e.option.HardwareOptions.VirtualDeviceOption {
		if o == nil {
			continue
		}
		if opt := o.GetVirtualDeviceOption(); opt.Type == deviceType {
			return opt, Verdict{}, true
		}
	}
	return nil, unsupported(
		"the VM's configuration options do not describe %s devices", deviceType), false
}

func unsupported(format string, args ...any) Verdict {
	return Verdict{Message: fmt.Sprintf(format, args...)}
}

// DeviceTypeName returns the concrete vSphere type name of dev, e.g.
// "VirtualVmxnet3", as used by VirtualDeviceOption.Type. It returns an empty
// string for nil.
func DeviceTypeName(dev vimtypes.BaseVirtualDevice) string {
	if dev == nil {
		return ""
	}
	t := reflect.TypeOf(dev)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}

// addDeviceTypeName returns the concrete type name of the card BuildPlan
// builds for a planned Add: the type spec.type names, VMXNET3 by default
// (CardTypeForInterfaceType).
func addDeviceTypeName(iface InterfaceState) string {
	return cardDeviceTypeName(CardTypeForInterfaceType(iface.Spec.Type))
}
