// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"strings"

	"github.com/vmware/govmomi/object"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// ErrClearUnsupported is returned when a device change needs to clear an
// Ethernet card field. The pinned SDK omits an empty string field from the
// request, so assigning an empty value does not send the explicit clear the
// vSphere API requires, and no validated serializer exists yet. A caller
// must defer such a change rather than send an edit that silently keeps the
// old value.
var ErrClearUnsupported = errors.New(
	"clearing an Ethernet card field is not supported because an empty value is omitted from the request")

// AddInput holds what BuildAdd needs to build a new Ethernet card.
type AddInput struct {
	// Interface is the name of the interface the card is for. It is used in
	// error messages.
	Interface string

	// Target is the ready provider attachment of the interface.
	Target *Attachment

	// Backing is the Ethernet card backing of the target network. The card
	// takes ownership of it.
	Backing vimtypes.BaseVirtualDeviceBackingInfo

	// UnitNumber places the card at a unit number when not nil. The card's
	// controller key is left for vSphere to resolve.
	UnitNumber *int32
}

// BuildAdd builds a new Ethernet card for an interface: a VMXNET3 card with
// the target's backing and external ID, and the target's pinned MAC address
// as a manual address or else a generated address that vSphere assigns. The
// MAC address is written as given. The card carries no key and no
// connection information, so vSphere applies its connection defaults.
func BuildAdd(in AddInput) (vimtypes.BaseVirtualDevice, error) {
	if in.Target == nil {
		return nil, fmt.Errorf("network interface %q has no target attachment", in.Interface)
	}
	if in.Backing == nil {
		return nil, fmt.Errorf("network interface %q has no Ethernet card backing", in.Interface)
	}

	// TODO(T037): With Policy.AdapterTypes, honor an explicit spec.type, add
	// an explicit default Connectable, and fold in compatible NIC tuning.
	ethDev, err := object.EthernetCardTypes().CreateEthernetCard("vmxnet3", in.Backing)
	if err != nil {
		return nil, fmt.Errorf("unable to create Ethernet card for network interface %q: %w",
			in.Interface, err)
	}

	ethCard := ethDev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	if in.Target.ExternalID.Op == IntentSet {
		ethCard.ExternalId = in.Target.ExternalID.Value
	}
	if mac := in.Target.MAC.Pinned; mac != "" {
		ethCard.MacAddress = mac
		ethCard.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
	} else {
		ethCard.AddressType = string(vimtypes.VirtualEthernetCardMacTypeGenerated)
	}

	if in.UnitNumber != nil {
		unitNumber := *in.UnitNumber
		ethCard.UnitNumber = &unitNumber
	}

	return ethDev, nil
}

// AttachmentEditInput holds what BuildAttachmentEdit needs to edit an
// adapter's attachment.
type AttachmentEditInput struct {
	// Target is the ready provider attachment to apply.
	Target *Attachment

	// Backing is a complete, fresh Ethernet card backing of the target
	// network. It is required only when the adapter's backing changes, and
	// the edited card takes ownership of it.
	Backing vimtypes.BaseVirtualDeviceBackingInfo

	// PowerState is the VM's current power state. The runtime connection is
	// changed only while the VM is powered on.
	PowerState vimtypes.VirtualMachinePowerState

	// Reconnect applies the reconnect half of the connection policy in the
	// same edit: the adapter is connected while the VM is powered on, starts
	// connected, and allows guest control. Previous connection settings are
	// not restored. When false, the adapter's connection settings are kept.
	Reconnect bool
}

// BuildAttachmentEdit edits the adapter's single mutable copy in c so that
// the adapter is attached to the target, and returns that copy.
//
// The copy keeps the adapter's concrete type, key, controller key, unit
// number, PCI slot, and every field that other reconcilers own, such as
// NUMA, VMXNET3 and UPT fields, resource allocation, and wake-on-LAN. The
// backing is kept when it identifies the target network and is otherwise
// replaced with the input's fresh backing. The external ID follows the
// target's intent, and the address type and MAC address follow the MAC
// transition table in replacement.md.
//
// Every input is validated before the copy is made, so on error c is
// unchanged unless another contributor already edits the adapter. A change
// that needs to clear the external ID, i.e. a Clear intent while the adapter
// has one, returns an error wrapping ErrClearUnsupported. When the backing
// changes, the adapter's subnet ID is omitted, which resets it. A change of
// the effective MAC address while the VM is powered on returns
// ErrLiveMACChange: research GV found that the guest is not notified of it,
// so it is applied powered off or by replacing the adapter.
func BuildAttachmentEdit(
	c *DeviceChanges,
	observed ObservedAdapter,
	in AttachmentEditInput) (vimtypes.BaseVirtualDevice, error) {

	e, err := validateAttachmentEdit(observed, in.Target, in.PowerState)
	if err != nil {
		return nil, err
	}
	if !e.sameBacking && in.Backing == nil {
		return nil, fmt.Errorf(
			"cannot edit device %d: its backing changes and no Ethernet card backing is given",
			observed.Key)
	}

	dev, err := c.Edit(observed)
	if err != nil {
		return nil, err
	}
	ethCard := dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()

	if !e.sameBacking {
		ethCard.Backing = in.Backing

		// A subnet ID belongs to the previous backing and must not be
		// transplanted onto the new one. It cannot be cleared on the wire,
		// but omitting it on a backing change is the valid reset: vCenter
		// never reads it back on a VDS adapter (research R10), and on an
		// NSX VPC adapter, which reads it back, the omitted ID takes the new
		// portgroup's while restating the old one fails (research, VPC
		// testbed). NSX-T (NCP) was not validated; usesAttachmentEdit
		// never plans an attachment Edit for it.
		ethCard.SubnetId = ""
	}

	if e.externalID != nil {
		ethCard.ExternalId = *e.externalID
	}

	// The copy restates the observed address type and MAC address unless the
	// transition changes them: omitting a vSphere-managed MAC address would
	// make vCenter assign a new one (research R10).
	switch {
	case e.mac.pinned != "":
		ethCard.MacAddress = e.mac.pinned
		ethCard.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
	case e.mac.reassign:
		// The validated manual-to-managed payload: assigned, with the MAC
		// address omitted, so vCenter assigns a new one (research R10).
		ethCard.MacAddress = ""
		ethCard.AddressType = string(vimtypes.VirtualEthernetCardMacTypeAssigned)
	}

	if in.Reconnect {
		connect := connectInfo(ethCard)
		if in.PowerState == vimtypes.VirtualMachinePowerStatePoweredOn {
			connect.Connected = true
		}
		connect.StartConnected = true
		connect.AllowGuestControl = true
	}

	return dev, nil
}

// ErrLiveMACChange is returned by BuildAttachmentEdit for an Edit that would
// change the effective MAC address of a running VM.
var ErrLiveMACChange = errors.New("the MAC address of a running VM cannot be changed by an edit")

// attachmentEdit is the validated outcome of an attachment Edit, before any
// device is copied.
type attachmentEdit struct {
	sameBacking bool
	externalID  *string
	mac         macChange
}

// macChange is the address change of an attachment Edit. Both fields are
// empty when the observed address type and MAC address are kept.
type macChange struct {
	// pinned is the provider-pinned MAC address to write with a manual
	// address type.
	pinned string

	// reassign is true when a manual MAC address becomes vSphere-managed.
	reassign bool
}

// changes reports whether the change gives the adapter a different MAC
// address than observed.
func (m macChange) changes(observedMAC string) bool {
	return m.reassign || (m.pinned != "" && !strings.EqualFold(m.pinned, observedMAC))
}

// ValidateAttachmentEdit reports whether BuildAttachmentEdit can edit the
// observed adapter to attach it to target in the given power state, without
// copying any device or needing the target's backing. The planner uses it to
// decide between an Edit and a replacement before composing device changes,
// so status, which plans without backings, sees the same decision.
func ValidateAttachmentEdit(
	observed ObservedAdapter,
	target *Attachment,
	powerState vimtypes.VirtualMachinePowerState) error {

	_, err := validateAttachmentEdit(observed, target, powerState)
	return err
}

func validateAttachmentEdit(
	observed ObservedAdapter,
	target *Attachment,
	powerState vimtypes.VirtualMachinePowerState) (attachmentEdit, error) {

	have, err := observedEthernetCard(observed)
	if err != nil {
		return attachmentEdit{}, err
	}
	if target == nil {
		return attachmentEdit{}, fmt.Errorf("cannot edit device %d: no target attachment", observed.Key)
	}

	e := attachmentEdit{sameBacking: backingUnchanged(*target, observed)}

	if e.externalID, err = externalIDEdit(observed.Key, target.ExternalID, have.ExternalId); err != nil {
		return attachmentEdit{}, err
	}

	e.mac = macEdit(target.MAC, have.AddressType)
	if powerState == vimtypes.VirtualMachinePowerStatePoweredOn && e.mac.changes(have.MacAddress) {
		return attachmentEdit{}, fmt.Errorf("cannot edit device %d: %w", observed.Key, ErrLiveMACChange)
	}

	return e, nil
}

// BuildDisconnect edits the adapter's single mutable copy in c so that the
// adapter is disconnected while its replacement attachment is pending, and
// returns that copy. The adapter is not connected, does not start
// connected, and does not allow guest control; its attachment and every
// other field are kept. The runtime connection is meaningful only while the
// VM is powered on, but it is reported as not connected in every power
// state, so it is cleared regardless.
func BuildDisconnect(
	c *DeviceChanges,
	observed ObservedAdapter) (vimtypes.BaseVirtualDevice, error) {

	if _, err := observedEthernetCard(observed); err != nil {
		return nil, err
	}

	dev, err := c.Edit(observed)
	if err != nil {
		return nil, err
	}
	ethCard := dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()

	connect := connectInfo(ethCard)
	connect.Connected = false
	connect.StartConnected = false
	connect.AllowGuestControl = false

	return dev, nil
}

// observedEthernetCard returns the observed adapter's device as a read-only
// Ethernet card.
func observedEthernetCard(observed ObservedAdapter) (*vimtypes.VirtualEthernetCard, error) {
	if observed.device == nil {
		return nil, fmt.Errorf("cannot edit device %d: the observed device is not available",
			observed.Key)
	}
	ethDev, ok := observed.device.(vimtypes.BaseVirtualEthernetCard)
	if !ok {
		return nil, fmt.Errorf("cannot edit device %d: %T is not an Ethernet card",
			observed.Key, observed.device)
	}
	return ethDev.GetVirtualEthernetCard(), nil
}

// backingUnchanged reports whether the adapter's backing already identifies
// the target network, so the observed backing must be kept. An NSX segment
// is identified by its external ID rather than by the portgroup that carries
// it, so its backing changes only when the external ID changes.
func backingUnchanged(target Attachment, observed ObservedAdapter) bool {
	if target.Backing.Kind == BackingKindNSXSegment {
		switch target.ExternalID.Op {
		case IntentSet:
			have := observed.Attachment.ExternalID
			return have.Op == IntentSet && have.Value == target.ExternalID.Value
		case IntentUnknown, IntentKeep, IntentClear:
		}
		return true
	}
	return backingMatches(target.Backing, observed)
}

// externalIDEdit returns the external ID to write, or nil to keep the
// adapter's external ID, observed. Clearing an external ID the adapter does
// not have keeps it.
func externalIDEdit(key int32, intent FieldIntent, observed string) (*string, error) {
	switch intent.Op {
	case IntentKeep:
		return nil, nil
	case IntentSet:
		if intent.Value != "" {
			value := intent.Value
			return &value, nil
		}
		// An empty value is a clear.
		if observed == "" {
			return nil, nil
		}
	case IntentClear:
		if observed == "" {
			return nil, nil
		}
	case IntentUnknown:
		return nil, fmt.Errorf("cannot edit device %d: the target external ID is not known", key)
	default:
		return nil, fmt.Errorf("cannot edit device %d: invalid external ID intent %d", key, intent.Op)
	}
	return nil, fmt.Errorf("cannot edit device %d: its external ID must be cleared: %w",
		key, ErrClearUnsupported)
}

// macEdit applies the MAC transition table in replacement.md.
func macEdit(target MACPolicy, observedAddressType string) macChange {
	if target.Pinned != "" {
		// Write the destination's MAC address without adopting the old one.
		return macChange{pinned: target.Pinned}
	}

	// A vSphere-managed MAC address. Keep a Generated or Assigned address
	// with its address type; vSphere reports a requested Generated address
	// as Assigned. A manual address belongs to the previous provider and
	// must not be kept as if it were vSphere-managed.
	if strings.EqualFold(observedAddressType, string(vimtypes.VirtualEthernetCardMacTypeManual)) {
		return macChange{reassign: true}
	}
	return macChange{}
}

// connectInfo returns the card's connection information, allocating it when
// missing.
func connectInfo(ethCard *vimtypes.VirtualEthernetCard) *vimtypes.VirtualDeviceConnectInfo {
	if ethCard.Connectable == nil {
		ethCard.Connectable = &vimtypes.VirtualDeviceConnectInfo{}
	}
	return ethCard.Connectable
}
