// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"errors"
	"fmt"

	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"

	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	pkgcfg "github.com/vmware-tanzu/vm-operator/pkg/config"
	pkgctx "github.com/vmware-tanzu/vm-operator/pkg/context"
	vmopv1util "github.com/vmware-tanzu/vm-operator/pkg/util/vmopv1"
)

// ActionKind is the kind of change the planner proposes for a desired
// interface or an observed adapter.
type ActionKind string

const (
	// ActionNoOp keeps the interface's current hardware as it is.
	ActionNoOp ActionKind = "NoOp"

	// ActionAdd adds a new adapter for the interface.
	ActionAdd ActionKind = "Add"

	// ActionEdit edits the interface's matched adapter in place.
	ActionEdit ActionKind = "Edit"

	// ActionRemove removes an adapter that no desired interface owns.
	ActionRemove ActionKind = "Remove"

	// ActionReplace removes the interface's matched adapter and adds a new one
	// in the same reconfigure.
	ActionReplace ActionKind = "Replace"

	// ActionDeferred means a change is needed but cannot be planned or applied
	// on this pass.
	ActionDeferred ActionKind = "Deferred"
)

// Stable reasons carried by planned actions. Where an interface condition
// reason exists for the same situation, the planner uses its value.
const (
	// PlanReasonAttachmentUnchanged is used for a NoOp whose matched adapter
	// already has the desired attachment.
	PlanReasonAttachmentUnchanged = "AttachmentUnchanged"

	// PlanReasonAttachmentUnknown is used for a NoOp whose matched adapter is
	// retained because its applied attachment cannot be compared with the
	// desired one.
	PlanReasonAttachmentUnknown = "AttachmentUnknown"

	// PlanReasonProviderPending is used when the interface's provider
	// resource is not ready.
	PlanReasonProviderPending = vmopv1.VirtualMachineNetworkInterfaceProviderPendingReason

	// PlanReasonProviderFailed is used when the interface's provider outcome
	// is a terminal failure.
	PlanReasonProviderFailed = "ProviderFailed"

	// PlanReasonProviderUnknown is used when the interface's provider outcome
	// could not be read.
	PlanReasonProviderUnknown = "ProviderUnknown"

	// PlanReasonReplacementPending is used when the matched adapter remains
	// on its previous attachment while the replacement provider resource is
	// pending.
	PlanReasonReplacementPending = vmopv1.VirtualMachineNetworkInterfaceReplacementPendingReason

	// PlanReasonDeviceNotPresent is used for an Add because no adapter exists
	// for the interface.
	PlanReasonDeviceNotPresent = vmopv1.VirtualMachineNetworkInterfaceDeviceNotPresentReason

	// PlanReasonAttachmentPending is used for an Edit or Replace because the
	// matched adapter is not attached to the desired network.
	PlanReasonAttachmentPending = vmopv1.VirtualMachineNetworkInterfaceAttachmentPendingReason

	// PlanReasonRemovalPending is used for a Remove of an adapter that no
	// desired interface owns.
	PlanReasonRemovalPending = vmopv1.VirtualMachineNetworkInterfaceRemovalPendingReason

	// PlanReasonInterfaceMappingAmbiguous is used when several adapters are
	// candidates for the interface.
	PlanReasonInterfaceMappingAmbiguous = "InterfaceMappingAmbiguous"

	// PlanReasonPowerOffRequired is used when a hardware change cannot be
	// applied in the VM's current power state.
	PlanReasonPowerOffRequired = vmopv1.VirtualMachinePowerOffRequiredReason

	// PlanReasonNetworkChangesNotAllowed is used when the dispatch path this
	// plan is built for does not apply network changes.
	PlanReasonNetworkChangesNotAllowed = "NetworkChangesNotAllowed"

	// PlanReasonBackingUnavailable is used when the ethernet card backing of
	// a Ready interface was not resolved, so no device can be built for it.
	PlanReasonBackingUnavailable = "BackingUnavailable"

	// PlanReasonDeviceChangeFailed is used when the device change for an
	// action could not be composed.
	PlanReasonDeviceChangeFailed = "DeviceChangeFailed"

	// PlanReasonHardwarePending means that the interface's adapter is
	// replaced because its spec.type requests another adapter type.
	PlanReasonHardwarePending = vmopv1.VirtualMachineNetworkInterfaceHardwarePendingReason
)

// Action is one planned outcome for a desired interface or for an observed
// adapter that no desired interface owns.
type Action struct {
	// Kind is the planned action.
	Kind ActionKind

	// Proposed is the hardware action a Deferred action stands for. It is
	// empty for other kinds and when no hardware action can be proposed yet,
	// e.g. while the interface's provider resource is pending.
	Proposed ActionKind

	// Interface is the name of the desired interface. It is empty for an
	// adapter that no desired interface owns.
	Interface string

	// Adapter is the device key of the existing adapter the action keeps,
	// edits, removes, or replaces. It is zero when no adapter is involved.
	Adapter int32

	// DeviceKey is the temporary device key of the adapter an Add or Replace
	// adds. It is zero for other kinds.
	DeviceKey int32

	// Reason is a stable reason for the action.
	Reason string

	// Message is a human-readable message for the action.
	Message string
}

// changes reports whether the action carries a hardware change.
func (a Action) changes() bool {
	switch a.Kind {
	case ActionAdd, ActionEdit, ActionRemove, ActionReplace:
		return true
	case ActionNoOp, ActionDeferred:
	}
	return false
}

// Plan is the planner's result for one network observation. It holds one
// action per desired interface, in spec order, followed by one action per
// adapter to remove, in observed device order, and the device changes that
// implement the actions that are not deferred.
type Plan struct {
	// Identity is the identity of the observation the plan was built from.
	Identity ObservationIdentity

	// Actions are the planned actions.
	Actions []Action

	changes *DeviceChanges
}

// DeviceChanges returns the device changes that implement the plan. It is
// never nil. Later contributors to the same reconfigure, such as NIC tuning,
// must edit the devices through it.
func (p *Plan) DeviceChanges() *DeviceChanges {
	if p.changes == nil {
		p.changes = NewDeviceChanges()
	}
	return p.changes
}

// InterfaceAction returns the action planned for the named desired
// interface.
func (p *Plan) InterfaceAction(name string) (Action, bool) {
	for _, a := range p.Actions {
		if a.Interface == name {
			return a, true
		}
	}
	return Action{}, false
}

// adapterAction returns the action planned for the adapter with the given
// key that no desired interface owns.
func (p *Plan) adapterAction(key int32) (Action, bool) {
	for _, a := range p.Actions {
		if a.Interface == "" && a.Adapter == key {
			return a, true
		}
	}
	return Action{}, false
}

// PlanInput holds everything BuildPlan needs besides the observation.
type PlanInput struct {
	// Policy holds the capability-dependent choices for the pass.
	Policy Policy

	// PowerState is the VM's current vSphere power state. Hardware changes
	// are applied only while the VM is powered off unless Policy.LiveChanges
	// permits them.
	PowerState vimtypes.VirtualMachinePowerState

	// ApplyChanges is true when the dispatch path the plan is built for
	// applies network hardware changes. Today the powered-off update path
	// always applies them, while the powered-off resize path applies them
	// only with MutableNetworks.
	ApplyChanges bool

	// MutableNetworks is the value of the MutableNetworks feature. Without
	// it, an adapter that carries a previous provider resource's attachment
	// for the same interface name is replaced rather than edited, as today.
	MutableNetworks bool

	// UnitNumbers is the value of the VMNetworkUnitNumbers feature. With it,
	// an added card is placed at its interface's declared unit number, the
	// only adapter MatchInterfaces will claim for a numbered interface.
	UnitNumbers bool

	// CardBackings holds the ethernet card backing of each Ready interface,
	// keyed by interface name. See EthernetCardBackings. A Ready interface
	// without one cannot be added or edited.
	CardBackings map[string]vimtypes.BaseVirtualDeviceBackingInfo

	// DesiredPowerState is the VM's spec.powerState. While the VM is powered
	// on, a requested power-off or suspend defers every live change, so the
	// change cannot postpone the transition.
	DesiredPowerState vmopv1.VirtualMachinePowerState

	// ProviderType is the configured network provider type of the
	// Supervisor. Live changes are applied only when it and every desired
	// interface's provider are known: VDS, named, NSX-T, or NSX VPC (research
	// R1, R5, R14, and the VPC testbed).
	ProviderType pkgcfg.NetworkProviderType

	// Eligibility returns the VM's live-change Eligibility. It is called at
	// most once per plan, and only when Policy.LiveChanges is true and the
	// plan has a change that could be applied while the VM is powered on. A
	// nil Eligibility makes every live change unsupported.
	Eligibility func() Eligibility
}

// NewPlanInput returns the PlanInput for a pass over vm and moVM, with the
// policy, power states, and features of the pass and the Eligibility of st.
// ApplyChanges is true and CardBackings is nil; callers that dispatch device
// changes set the backings. Every caller uses it, so status and the planner
// decide with the same inputs.
func NewPlanInput(
	ctx context.Context,
	st *ReconcileState,
	vm *vmopv1.VirtualMachine,
	moVM mo.VirtualMachine) PlanInput {

	features := pkgcfg.FromContext(ctx).Features
	in := PlanInput{
		Policy:            PolicyFromContext(ctx),
		PowerState:        moVM.Runtime.PowerState,
		DesiredPowerState: vm.Spec.PowerState,
		ApplyChanges:      true,
		MutableNetworks:   features.MutableNetworks,
		UnitNumbers:       features.VMNetworkUnitNumbers,
		ProviderType:      pkgcfg.FromContext(ctx).NetworkProviderType,
	}
	if st != nil {
		in.Policy = st.Policy
		in.Eligibility = st.Eligibility
	}
	return in
}

// EthernetCardBackings resolves the ethernet card backing of every Ready
// interface whose network backing Prepare resolved, keyed by interface name.
// Unlike BuildPlan, it performs vCenter I/O. A failure for one interface is
// joined into the returned error, and the interface is absent from the map.
func EthernetCardBackings(
	ctx context.Context,
	vm *vmopv1.VirtualMachine,
	info *Info) (map[string]vimtypes.BaseVirtualDeviceBackingInfo, error) {

	if info == nil {
		return nil, nil
	}

	ctx = pkgctx.WithVCOpID(ctx, vm, "ethernetCardBackings")

	var errs []error
	out := map[string]vimtypes.BaseVirtualDeviceBackingInfo{}
	for _, iface := range info.Interfaces {
		r := iface.Provider
		if r.Phase != ResolutionReady || r.backing == nil {
			continue
		}
		backing, err := r.backing.EthernetCardBackingInfo(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf(
				"unable to get Ethernet card backing info for network interface %q (%s): %w",
				iface.Spec.Name, r.backing.Reference().Value, err))
			continue
		}
		out[iface.Spec.Name] = backing
	}

	return out, errors.Join(errs...)
}

// ProposedActions returns the actions BuildPlan decides for info before it
// composes any device change: one action per desired interface, in spec
// order, followed by one action per adapter that no desired interface owns,
// in observed device order, each already deferred when its hardware change
// cannot be applied on this pass. BuildPlan can still defer an Add, Edit, or
// Replace afterward with PlanReasonDeviceChangeFailed when its card cannot
// be built.
//
// It is the planner's decision without composition, so status can describe
// the same decision without building device changes, e.g. that a change
// waits for power-off. Like BuildPlan, it performs no I/O and never mutates
// info. It returns nil when info is nil.
func ProposedActions(info *Info, in PlanInput) []Action {
	if info == nil {
		return nil
	}

	var actions []Action
	for _, iface := range info.Interfaces {
		actions = append(actions, decideInterface(info, iface, in))
	}
	for _, a := range info.Adapters {
		if action, ok := decideAdapter(info, a); ok {
			actions = append(actions, action)
		}
	}
	eligibility := memoizedEligibility(in.Eligibility)
	for i := range actions {
		actions[i] = deferIfBlocked(info, actions[i], in, eligibility)
	}
	return actions
}

// memoizedEligibility returns a function that calls fn at most once. A nil
// fn yields an Eligibility whose every verdict is unsupported.
func memoizedEligibility(fn func() Eligibility) func() Eligibility {
	var (
		done bool
		e    Eligibility
	)
	return func() Eligibility {
		if !done {
			if fn != nil {
				e = fn()
			} else {
				e = UnknownEligibility(errNoEligibilityResolver)
			}
			done = true
		}
		return e
	}
}

// BuildPlan plans the network hardware changes for an observation. It is a
// pure function: it performs no Kubernetes or vCenter I/O, and it never
// mutates info or the devices info refers to.
//
// It first decides one action per desired interface and per adapter that no
// desired interface owns, then defers the hardware changes that cannot be
// applied on this pass, and finally composes the device changes for the
// remaining actions. Removals are composed in observed device order before
// any other change, and the other changes follow in spec order.
//
// With every Policy field false, the device changes match what
// ReconcileNetworkInterfaces produces today for the same claims.
func BuildPlan(info *Info, in PlanInput) *Plan {
	p := &Plan{changes: NewDeviceChanges()}
	if info == nil {
		return p
	}
	p.Identity = info.Identity

	adapters := make(map[int32]ObservedAdapter, len(info.Adapters))
	for _, a := range info.Adapters {
		adapters[a.Key] = a
	}

	// Decide and defer.
	p.Actions = ProposedActions(info, in)

	// Compose. Build the new cards first so that an action whose card cannot
	// be built is deferred before its removal is composed. Only interface
	// actions, which come first and in spec order, add or edit devices, so
	// an action's index is also its interface's index.
	newCards := make([]vimtypes.BaseVirtualDevice, len(p.Actions))
	for i, action := range p.Actions {
		switch action.Kind {
		case ActionAdd, ActionReplace, ActionEdit:
			if action.Kind == ActionEdit && restoreEdit(info.Interfaces[i], in) {
				// A restore Edit edits the observed card and takes the
				// backing itself, so no new card is built.
				continue
			}
			// With ReplaceAttachments, a replacement keeps the adapter type it
			// replaces, as the in-place edit it supersedes did, unless
			// spec.type requests another type (replacementCardType). Any
			// other card is of the type spec.type names, VMXNET3 by default.
			cardType := CardTypeForInterfaceType(info.Interfaces[i].Spec.Type)
			if action.Kind == ActionReplace && in.Policy.ReplaceAttachments {
				name, ok := replacementCardType(info.Interfaces[i], adapters[action.Adapter], in)
				if !ok {
					p.Actions[i] = deferred(action, PlanReasonDeviceChangeFailed, fmt.Sprintf(
						"%s waits because replacing an adapter of type %s is not supported",
						action.Message, adapters[action.Adapter].Type))
					continue
				}
				cardType = name
			}
			card, err := buildPlannedAdd(info.Interfaces[i], in, cardType)
			if err != nil {
				p.Actions[i] = deferred(action, PlanReasonDeviceChangeFailed, err.Error())
				continue
			}
			if action.Kind == ActionReplace && in.Policy.ReplaceAttachments {
				pinToReplacedUnit(card, adapters[action.Adapter])
			}
			newCards[i] = card
		case ActionNoOp, ActionRemove, ActionDeferred:
		}
	}

	// Remove in observed device order.
	removing := map[int32]int{}
	for i, action := range p.Actions {
		switch action.Kind {
		case ActionRemove, ActionReplace:
			removing[action.Adapter] = i
		case ActionNoOp, ActionAdd, ActionEdit, ActionDeferred:
		}
	}
	for _, a := range info.Adapters {
		i, ok := removing[a.Key]
		if !ok {
			continue
		}
		// Only adapters that are not edited are removed, so this fails only
		// when the observed device is not available. A Replace whose removal
		// fails must not add its new card either.
		if err := p.changes.Remove(a); err != nil {
			p.Actions[i] = deferred(p.Actions[i], PlanReasonDeviceChangeFailed, err.Error())
		}
	}

	for i, action := range p.Actions {
		switch action.Kind {
		case ActionAdd, ActionReplace:
			p.Actions[i].DeviceKey = p.changes.Add(newCards[i])
		case ActionEdit:
			var err error
			if iface := info.Interfaces[i]; restoreEdit(iface, in) {
				// As before, a restore Edit keeps the adapter's connection
				// settings.
				_, err = BuildAttachmentEdit(p.changes, adapters[action.Adapter], AttachmentEditInput{
					Target:     iface.Provider.Target,
					Backing:    in.CardBackings[iface.Spec.Name],
					PowerState: in.PowerState,
				})
			} else {
				err = p.legacyAttachmentEdit(adapters[action.Adapter], newCards[i])
			}
			if err != nil {
				p.Actions[i] = deferred(action, PlanReasonDeviceChangeFailed, err.Error())
			}
		case ActionNoOp, ActionRemove, ActionDeferred:
		}
	}

	return p
}

// decideInterface decides the action for one desired interface, before
// eligibility is considered.
func decideInterface(info *Info, iface InterfaceState, in PlanInput) Action {
	r := iface.Provider
	m := iface.Match
	action := Action{Interface: iface.Spec.Name}

	claimed := isClaim(m.Kind)
	if claimed {
		action.Adapter = m.AdapterKey
	}

	switch r.Phase {
	case ResolutionFailed, ResolutionUnknown:
		reason := PlanReasonProviderFailed
		if r.Phase == ResolutionUnknown {
			reason = PlanReasonProviderUnknown
		}
		action.Reason = reason
		action.Message = r.Message
		if claimed {
			// The matched adapter is retained as it is.
			action.Kind = ActionNoOp
		} else {
			action.Kind = ActionDeferred
		}
		return action

	case ResolutionPending:
		action.Message = r.Message
		if !claimed {
			// The interface keeps its place in the spec and its provider
			// resource until the resource is ready.
			action.Kind = ActionDeferred
			action.Reason = PlanReasonProviderPending
			return action
		}
		action.Kind = ActionNoOp
		action.Reason = PlanReasonProviderPending
		if iface.AttachmentChange == AttachmentChangeReplacement {
			// The old adapter stays connected until the new attachment is
			// applied: without an operation record, a pending replacement is
			// not disconnected (owner decision, 2026-11-30).
			action.Reason = PlanReasonReplacementPending
		}
		return action

	case ResolutionReady:
	}

	switch m.Kind {
	case MatchNone:
		// The new card is of the type spec.type names (BuildPlan).
		action.Kind = ActionAdd
		action.Reason = PlanReasonDeviceNotPresent
		action.Message = fmt.Sprintf("add an adapter for network interface %q", iface.Spec.Name)
		return action

	case MatchAmbiguous:
		action.Kind = ActionDeferred
		action.Reason = PlanReasonInterfaceMappingAmbiguous
		action.Message = m.Evidence
		return action

	case MatchUnitNumber, MatchRecord, MatchIdentity, MatchRestored, MatchOrphan, MatchPositional:
	}

	// An explicit spec.type that differs from the matched adapter's type is a
	// Replace, decided before any attachment-only Edit (G16).
	if a, ok := info.adapter(m.AdapterKey); ok && typeReplacement(iface, a, in) {
		return typeReplaceAction(action, iface, a)
	}

	switch iface.AttachmentChange {
	case AttachmentChangeUnchanged:
		action.Kind = ActionNoOp
		action.Reason = PlanReasonAttachmentUnchanged
	case AttachmentChangeUnknown:
		action.Kind = ActionNoOp
		action.Reason = PlanReasonAttachmentUnknown
		action.Message = fmt.Sprintf(
			"the attachment of adapter %d cannot be compared with the desired attachment",
			m.AdapterKey)
	case AttachmentChangeReplacement:
		action.Reason = PlanReasonAttachmentPending
		if attachmentEditAllowed(iface, in) {
			action.Kind = ActionEdit
			action.Message = fmt.Sprintf(
				"edit adapter %d to attach network interface %q to its desired network",
				m.AdapterKey, iface.Spec.Name)
		} else {
			action.Kind = ActionReplace
			action.Message = fmt.Sprintf(
				"replace adapter %d with an adapter attached to the desired network of network interface %q",
				m.AdapterKey, iface.Spec.Name)
		}
	}

	return action
}

// attachmentEditAllowed reports whether an attachment replacement on an
// adapter claimed by a match of the given kind may be planned as an Edit of
// that adapter. Otherwise the adapter is replaced at the same unit number, so
// the guest sees a new adapter (owner decision, 2026-11-30).
//
// Only two Edits remain:
//
//   - The live VPC restore Edit (restoreEdit), which keeps the adapter's MAC
//     address and allocation.
//   - Today's same-name orphan edit, planned only with MutableNetworks, the
//     only case today's code lists the orphaned provider resources. With
//     Policy.ReplaceAttachments it is replaced too, so every attachment
//     change is applied the same way.
//
// A positional claim never permits an Edit: replacement.md forbids inferring
// an in-place change of an adapter's attachment from position alone.
func attachmentEditAllowed(iface InterfaceState, in PlanInput) bool {
	switch iface.Match.Kind {
	case MatchOrphan:
		return in.MutableNetworks && !in.Policy.ReplaceAttachments
	case MatchRestored:
		return restoreEdit(iface, in)
	case MatchUnitNumber, MatchRecord, MatchIdentity:
		return false
	case MatchPositional:
		// Never; see above.
		return false
	case MatchNone, MatchAmbiguous:
	}
	return false
}

// restoreEdit reports whether the interface's attachment replacement is the
// live Edit of a VPC restore. After an NSX restore, the recreated SubnetPort
// keeps the adapter's MAC address but has a new attachment ID, and possibly a
// new segment. While the VM is powered on, the claimed adapter is edited in
// place to the new attachment, keeping its MAC address and connection
// settings, as VM Operator has always done. The Edit is exempt from the live
// change policy (deferLive). While the VM is powered off, the adapter is
// replaced as before.
func restoreEdit(iface InterfaceState, in PlanInput) bool {
	return iface.Match.Kind == MatchRestored &&
		in.PowerState == vimtypes.VirtualMachinePowerStatePoweredOn
}

// typeReplacement reports whether the adapter a that iface claims is
// replaced because the interface's spec.type requests another adapter type
// (spec 021 G16, adapterTypeMismatch). It requires Policy.AdapterTypes and
// Policy.ReplaceAttachments, since a type change is a same-unit replacement.
// A live VPC restore Edit is applied first; a type change follows on a later
// pass.
func typeReplacement(iface InterfaceState, a ObservedAdapter, in PlanInput) bool {
	return AdapterTypeChangePending(iface, a, in.Policy) && !restoreEdit(iface, in)
}

// AdapterTypeChangePending reports whether, with policy, the adapter a that
// iface claims is to be replaced because the interface's spec.type requests
// another adapter type (spec 021 G16).
func AdapterTypeChangePending(iface InterfaceState, a ObservedAdapter, policy Policy) bool {
	return policy.AdapterTypes && policy.ReplaceAttachments &&
		isClaim(iface.Match.Kind) && adapterTypeMismatch(iface.Spec.Type, a.Type)
}

// typeReplaceAction makes action the Replace of adapter a with an adapter of
// the type that iface's spec.type requests. An attachment change of the same
// interface is applied by the same replacement: the new card is built with
// the ready target attachment.
func typeReplaceAction(action Action, iface InterfaceState, a ObservedAdapter) Action {
	action.Kind = ActionReplace
	action.Reason = PlanReasonHardwarePending
	action.Message = fmt.Sprintf(
		"replace %s adapter %d of network interface %q with a %s adapter",
		a.Type, a.Key, iface.Spec.Name, iface.Spec.Type)
	if iface.AttachmentChange == AttachmentChangeReplacement {
		action.Reason = PlanReasonAttachmentPending
		action.Message += " attached to its desired network"
	}
	return action
}

// replacementCardType returns the govmomi name of the card type that
// replaces adapter a of iface at the same unit number, and false when a
// cannot be replaced.
//
// Without Policy.AdapterTypes, the replacement keeps a's type, and only the
// types whose replacement research R14 validated can be replaced
// (ReplacementCardType). With Policy.AdapterTypes, every type VM Operator
// builds can be replaced, and the replacement is of the type spec.type
// requests, or keeps a's type when spec.type accepts it. Whether the
// replacement can be applied live is decided separately (liveReplaceVerdict).
func replacementCardType(iface InterfaceState, a ObservedAdapter, in PlanInput) (string, bool) {
	if !in.Policy.AdapterTypes {
		return ReplacementCardType(a.Type)
	}
	observed, ok := interfaceTypeOfDevice(a.Type)
	if !ok {
		return "", false
	}
	if typeReplacement(iface, a, in) {
		return CardTypeForInterfaceType(iface.Spec.Type), true
	}
	return CardTypeForInterfaceType(observed), true
}

// guestAdapterTypeVerdict returns whether the VM's guest supports the
// adapter type that an Add, or a replacement for spec.type, builds with
// Policy.AdapterTypes. vCenter accepts an adapter type the guest does not
// support, and the guest then has no interface for it (research R14), so VM
// Operator checks the guest descriptor itself, in every power state. VMXNET3
// cards, which VM Operator has always built, and replacements that keep the
// adapter's type are not checked.
func guestAdapterTypeVerdict(
	info *Info,
	action Action,
	in PlanInput,
	eligibility func() Eligibility) Verdict {

	supported := Verdict{Supported: true}
	if !in.Policy.AdapterTypes {
		return supported
	}
	iface, ok := info.interfaceNamed(action.Interface)
	if !ok {
		return supported
	}
	switch action.Kind {
	case ActionAdd:
	case ActionReplace:
		if a, ok := info.adapter(action.Adapter); !ok || !typeReplacement(iface, a, in) {
			return supported
		}
	case ActionNoOp, ActionEdit, ActionRemove, ActionDeferred:
		return supported
	}
	card := CardTypeForInterfaceType(iface.Spec.Type)
	if card == "vmxnet3" {
		return supported
	}
	return eligibility().EthernetCard(cardDeviceTypeName(card))
}

// adapter returns the observed adapter with the given device key.
func (info *Info) adapter(key int32) (ObservedAdapter, bool) {
	for _, a := range info.Adapters {
		if a.Key == key {
			return a, true
		}
	}
	return ObservedAdapter{}, false
}

// interfaceNamed returns the desired interface with the given name.
func (info *Info) interfaceNamed(name string) (InterfaceState, bool) {
	for _, iface := range info.Interfaces {
		if iface.Spec.Name == name {
			return iface, true
		}
	}
	return InterfaceState{}, false
}

// decideAdapter decides the action for an adapter that no desired interface
// claims. Protected adapters are never removed.
func decideAdapter(info *Info, a ObservedAdapter) (Action, bool) {
	d, ok := info.Disposition[a.Key]
	if !ok {
		// An adapter without a disposition has not been matched, so it is
		// protected.
		return Action{}, false
	}

	switch d {
	case AdapterDispositionUnclaimed, AdapterDispositionRetiring:
		return Action{
			Kind:    ActionRemove,
			Adapter: a.Key,
			Reason:  PlanReasonRemovalPending,
			Message: fmt.Sprintf("remove adapter %d that no network interface owns", a.Key),
		}, true
	case AdapterDispositionClaimed, AdapterDispositionProtected:
	}
	return Action{}, false
}

// deferIfBlocked defers an action whose hardware change cannot be applied on
// this pass.
func deferIfBlocked(
	info *Info,
	action Action,
	in PlanInput,
	eligibility func() Eligibility) Action {

	if !action.changes() {
		return action
	}

	if v := guestAdapterTypeVerdict(info, action, in, eligibility); !v.Supported {
		// A power-off would not help.
		return deferred(action, PlanReasonDeviceChangeFailed, fmt.Sprintf(
			"%s waits because %s", action.Message, v.Message))
	}

	switch in.PowerState {
	case vimtypes.VirtualMachinePowerStatePoweredOff:
	case vimtypes.VirtualMachinePowerStatePoweredOn:
		if d, ok := deferLive(info, action, in, eligibility); ok {
			return d
		}
	case vimtypes.VirtualMachinePowerStateSuspended:
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s requires the VM to be powered off", action.Message))
	default:
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s requires the VM to be powered off, and its power state %q is not known",
			action.Message, in.PowerState))
	}

	if !in.ApplyChanges {
		return deferred(action, PlanReasonNetworkChangesNotAllowed, fmt.Sprintf(
			"%s is not applied on this path", action.Message))
	}

	switch action.Kind {
	case ActionAdd, ActionEdit, ActionReplace:
		if in.CardBackings[action.Interface] == nil {
			return deferred(action, PlanReasonBackingUnavailable, fmt.Sprintf(
				"%s requires the Ethernet card backing of its network, which is not resolved",
				action.Message))
		}
	case ActionNoOp, ActionRemove, ActionDeferred:
	}

	return action
}

// deferLive returns the deferred action and true when action, a hardware
// change of a powered-on VM, cannot be applied live on this pass:
//
//   - Without Policy.LiveChanges, every change waits for power-off, as
//     before network hot plug.
//   - When spec.powerState requests power-off or suspend, every change waits,
//     so it cannot postpone the transition.
//   - An Add needs the destination card type to be hot-addable, and a Remove
//     needs the observed card type to be hot-removable, both on a guest that
//     supports PCI hot plug (Eligibility). An unknown answer is unsupported.
//   - A Replace, i.e. an attachment or adapter type change, needs both: the
//     observed card type hot-removable and the replacement card type
//     hot-addable. With Policy.ReplaceAttachments the replacement keeps the
//     observed type, unless spec.type requests another one with
//     Policy.AdapterTypes (G16). Only the pairs research R14 validated are
//     replaced live: VMXNET3 and E1000e, to the same type or to each other.
//     It is applied as a Remove and an Add at the same unit number in one
//     task, so the guest sees a new adapter (owner decision, 2026-11-30). Without
//     Policy.ReplaceAttachments the replacement is a card of the type
//     spec.type names at a unit number vSphere picks, so it waits for
//     power-off, as before. A Replace
//     of an adapter whose type cannot be replaced is left to BuildPlan,
//     which defers it with PlanReasonDeviceChangeFailed, since a power-off
//     would not help.
//   - A live Replace waits for power-off when the adapter is claimed only by
//     position, the weakest match evidence, which never happens with
//     VMNetworkUnitNumbers once unit numbers are backfilled. A Replace whose
//     new card keeps the adapter's MAC address is applied live: vSphere
//     reuses the device key (research R14), so until Tools reports again, a
//     guest report for the removed adapter passes the identity checks, but
//     the guest's NIC report empties for 10 to 30 seconds after a hot-plug
//     (R1) and then reflects the guest's own state, so the window is short
//     (owner decision, 2026-12-10).
//   - An Edit other than the VPC restore Edit is never applied live: an
//     attachment Edit can change the effective MAC address, of which the
//     guest is not notified (research GV), and every attachment change is a
//     Replace with Policy.ReplaceAttachments anyway.
//   - VDS, named, NSX VPC, and NSX-T networks are validated live (research
//     R1, R5, R14, and the VPC testbed; NSX-T is taken to behave as VPC, its
//     other flavor), so an Add or Remove waits for power-off only when the
//     configured provider or a desired interface's provider is unknown. The
//     SR-IOV is not validated, so an SR-IOV adapter
//     is never added or removed live. SR-IOV adapters also report
//     plugAndPlay=false, but hotRemoveSupported=true.
//
// A numbered Add never targets an occupied unit number: MatchInterfaces
// claims the adapter at an interface's unit number before any other pass, so
// an Add is planned only when no adapter is there. This matters live, where
// research R5 found that a Remove+Add whose Add targets an occupied unit
// fails on the host after the old card is removed.
func deferLive(
	info *Info,
	action Action,
	in PlanInput,
	eligibility func() Eligibility) (Action, bool) {

	if action.Kind == ActionEdit {
		for _, iface := range info.Interfaces {
			if iface.Spec.Name == action.Interface && restoreEdit(iface, in) {
				// A VPC restore is applied live regardless of the live change
				// policy and of a requested power state, as before.
				return action, false
			}
		}
	}

	if !in.Policy.LiveChanges {
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s requires the VM to be powered off", action.Message)), true
	}
	if d := in.DesiredPowerState; d != "" && d != vmopv1.VirtualMachinePowerStateOn {
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s is applied once the requested power state %s is reached and the VM is powered off",
			action.Message, in.DesiredPowerState)), true
	}

	if v := liveValidated(info, action, in); !v.Supported {
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s requires the VM to be powered off because %s", action.Message, v.Message)), true
	}

	var v Verdict
	switch action.Kind {
	case ActionAdd:
		var iface InterfaceState
		for _, i := range info.Interfaces {
			if i.Spec.Name == action.Interface {
				iface = i
				break
			}
		}
		v = eligibility().HotAdd(addDeviceTypeName(iface))
	case ActionRemove:
		var dev vimtypes.BaseVirtualDevice
		for _, a := range info.Adapters {
			if a.Key == action.Adapter {
				dev = a.device
				break
			}
		}
		if dev == nil {
			v = unsupported("adapter %d is not observed", action.Adapter)
		} else {
			v = eligibility().HotRemove(DeviceTypeName(dev))
		}
	case ActionReplace:
		if !in.Policy.ReplaceAttachments {
			return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
				"%s requires the VM to be powered off", action.Message)), true
		}
		var replaceable bool
		if v, replaceable = liveReplaceVerdict(info, action, in, eligibility); !replaceable {
			// BuildPlan defers it with PlanReasonDeviceChangeFailed.
			return action, false
		}
	case ActionEdit:
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s requires the VM to be powered off", action.Message)), true
	case ActionNoOp, ActionDeferred:
		return action, false
	}

	if !v.Supported {
		return deferred(action, PlanReasonPowerOffRequired, fmt.Sprintf(
			"%s requires the VM to be powered off because %s", action.Message, v.Message)), true
	}
	return action, false
}

// liveReplaceVerdict returns whether a Replace, with Policy.ReplaceAttachments,
// can be applied while the VM is powered on (see deferLive). It returns false
// as its second result when the observed adapter cannot be replaced at all,
// which BuildPlan reports instead.
func liveReplaceVerdict(
	info *Info,
	action Action,
	in PlanInput,
	eligibility func() Eligibility) (Verdict, bool) {

	a, found := info.adapter(action.Adapter)
	iface, _ := info.interfaceNamed(action.Interface)
	switch {
	case !found || a.device == nil:
		return unsupported("adapter %d is not observed", action.Adapter), true
	case iface.Match.Kind == MatchPositional:
		return unsupported("adapter %d is matched to network interface %q only by its position",
			action.Adapter, action.Interface), true
	}
	card, ok := replacementCardType(iface, a, in)
	if !ok {
		return Verdict{}, false
	}
	// Only the pairs research R14 validated are replaced live: VMXNET3 and
	// E1000e, to the same type or to each other.
	dest := cardDeviceTypeName(card)
	_, sourceValidated := ReplacementCardType(a.Type)
	_, destValidated := ReplacementCardType(dest)
	if !sourceValidated || !destValidated {
		return unsupported("replacing a %s adapter with a %s adapter is not validated while the VM is powered on",
			a.Type, dest), true
	}
	if v := eligibility().HotRemove(a.Type); !v.Supported {
		return v, true
	}
	return eligibility().HotAdd(dest), true
}

// liveValidated reports whether action is a change of a kind that has been
// validated live: on a known network provider and not on an SR-IOV adapter.
func liveValidated(info *Info, action Action, in PlanInput) Verdict {
	known := func(t pkgcfg.NetworkProviderType) bool {
		switch t {
		case pkgcfg.NetworkProviderTypeVDS, pkgcfg.NetworkProviderTypeNamed,
			pkgcfg.NetworkProviderTypeNSXT, pkgcfg.NetworkProviderTypeVPC:
			return true
		}
		return false
	}
	if !known(in.ProviderType) {
		return unsupported("the network provider %q is not known", in.ProviderType)
	}
	for _, iface := range info.Interfaces {
		if t := iface.Provider.Ref.Type; t != "" && !known(t) {
			return unsupported("network interface %q uses the unknown network provider %q",
				iface.Spec.Name, t)
		}
	}
	if action.Kind == ActionRemove {
		for _, a := range info.Adapters {
			if a.Key == action.Adapter {
				if _, ok := a.device.(*vimtypes.VirtualSriovEthernetCard); ok {
					return unsupported("SR-IOV adapters cannot be removed live")
				}
				break
			}
		}
	}
	return Verdict{Supported: true}
}

func deferred(action Action, reason, message string) Action {
	action.Proposed = action.Kind
	action.Kind = ActionDeferred
	action.Reason = reason
	action.Message = message
	action.DeviceKey = 0
	return action
}

// legacyAttachmentEdit composes today's same-name orphan edit: it changes the
// matched adapter's backing, address type, MAC address, and external ID to
// those of the new card, and clears its subnet ID, keeping its concrete type,
// key, and every other field.
func (p *Plan) legacyAttachmentEdit(a ObservedAdapter, newCard vimtypes.BaseVirtualDevice) error {
	dev, err := p.changes.Edit(a)
	if err != nil {
		return err
	}

	ethDev := dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	newEthDev := newCard.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()

	ethDev.Backing = newEthDev.Backing
	ethDev.AddressType = newEthDev.AddressType
	ethDev.MacAddress = newEthDev.MacAddress
	ethDev.ExternalId = newEthDev.ExternalId

	// Clear SubnetID when the backing changes to ensure we don't have a
	// mismatch between the subnet ID and the port group specified in the
	// backing. The subnetID is populated by the platform automatically when
	// the network adapter is connected to a subnet.
	ethDev.SubnetId = ""

	return nil
}

// pinToReplacedUnit places a replacement card at the unit number of the
// adapter it replaces, unless the card already has one, so that the guest
// keeps the adapter's position (spec G3). Removing the old card in the same
// task frees the unit (research R14).
func pinToReplacedUnit(card vimtypes.BaseVirtualDevice, replaced ObservedAdapter) {
	dev := card.GetVirtualDevice()
	if dev.UnitNumber != nil || replaced.UnitNumber == nil {
		return
	}
	unitNumber := *replaced.UnitNumber
	dev.UnitNumber = &unitNumber
}

// buildPlannedAdd builds the new card for a Ready interface with BuildAdd.
// With VMNetworkUnitNumbers, the card is placed at the interface's declared
// unit number, if any. Today's update path never places an added card, so
// vSphere could otherwise choose a different unit number, and the next pass
// would replace the card again.
func buildPlannedAdd(
	iface InterfaceState,
	in PlanInput,
	cardType string) (vimtypes.BaseVirtualDevice, error) {

	add := AddInput{
		Interface: iface.Spec.Name,
		Target:    iface.Provider.Target,
		Backing:   in.CardBackings[iface.Spec.Name],
		CardType:  cardType,
	}
	// An SR-IOV interface is unnumbered (vmopv1util.NICInterfaceUnitNumber).
	add.UnitNumber = vmopv1util.NICInterfaceUnitNumber(&iface.Spec, in.UnitNumbers)
	return BuildAdd(add)
}

func isClaim(kind MatchKind) bool {
	switch kind {
	case MatchUnitNumber, MatchRecord, MatchIdentity, MatchRestored, MatchOrphan, MatchPositional:
		return true
	case MatchNone, MatchAmbiguous:
	}
	return false
}

// DeviceChanges is the single owner of the network device changes of one
// reconfigure. It holds one deep copy per edited or removed device key, so
// the observed devices are never mutated, and it assigns each added device a
// distinct temporary key.
type DeviceChanges struct {
	// removes holds the copies of the removed devices in the order they were
	// removed.
	removes []vimtypes.BaseVirtualDevice
	removed map[int32]struct{}

	// order holds the keys of the edited and added devices in the order
	// they were first edited or added.
	order   []int32
	devices map[int32]vimtypes.BaseVirtualDevice
	added   map[int32]struct{}

	nextKey int32
}

// firstTemporaryKey is the first temporary key assigned to an added device.
const firstTemporaryKey int32 = -100

// NewDeviceChanges returns an empty DeviceChanges.
func NewDeviceChanges() *DeviceChanges {
	return &DeviceChanges{
		removed: map[int32]struct{}{},
		devices: map[int32]vimtypes.BaseVirtualDevice{},
		added:   map[int32]struct{}{},
		nextKey: firstTemporaryKey,
	}
}

// Edit returns the single mutable copy of the adapter's device, deep-copying
// the observed device on first use. It fails if the device is being removed.
func (c *DeviceChanges) Edit(a ObservedAdapter) (vimtypes.BaseVirtualDevice, error) {
	if _, ok := c.removed[a.Key]; ok {
		return nil, fmt.Errorf("cannot edit device %d because it is being removed", a.Key)
	}
	if dev, ok := c.devices[a.Key]; ok {
		return dev, nil
	}
	dev, err := copyDevice(a.device)
	if err != nil {
		return nil, fmt.Errorf("cannot edit device %d: %w", a.Key, err)
	}
	c.devices[a.Key] = dev
	c.order = append(c.order, a.Key)
	return dev, nil
}

// Add adds a new device, assigns it a distinct temporary key, and returns
// that key. The device is owned by c from then on.
func (c *DeviceChanges) Add(dev vimtypes.BaseVirtualDevice) int32 {
	key := c.nextKey
	c.nextKey--
	dev.GetVirtualDevice().Key = key
	c.devices[key] = dev
	c.added[key] = struct{}{}
	c.order = append(c.order, key)
	return key
}

// Remove removes the adapter's device. Removing a device twice has no
// further effect. It fails if the device is being edited.
func (c *DeviceChanges) Remove(a ObservedAdapter) error {
	if _, ok := c.removed[a.Key]; ok {
		return nil
	}
	if _, ok := c.devices[a.Key]; ok {
		return fmt.Errorf("cannot remove device %d because it is being edited", a.Key)
	}
	dev, err := copyDevice(a.device)
	if err != nil {
		return fmt.Errorf("cannot remove device %d: %w", a.Key, err)
	}
	c.removes = append(c.removes, dev)
	c.removed[a.Key] = struct{}{}
	return nil
}

// Lookup returns the mutable copy of the edited or added device with the
// given key.
func (c *DeviceChanges) Lookup(key int32) (vimtypes.BaseVirtualDevice, bool) {
	dev, ok := c.devices[key]
	return dev, ok
}

// Removed reports whether the device with the given key is being removed.
func (c *DeviceChanges) Removed(key int32) bool {
	_, ok := c.removed[key]
	return ok
}

// Len returns the number of device changes.
func (c *DeviceChanges) Len() int {
	return len(c.removes) + len(c.order)
}

// Specs returns the device change specs: the removals first, then the edits
// and additions in the order they were first made.
func (c *DeviceChanges) Specs() []vimtypes.BaseVirtualDeviceConfigSpec {
	if c.Len() == 0 {
		return nil
	}

	specs := make([]vimtypes.BaseVirtualDeviceConfigSpec, 0, c.Len())
	for _, dev := range c.removes {
		specs = append(specs, &vimtypes.VirtualDeviceConfigSpec{
			Device:    dev,
			Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove,
		})
	}
	for _, key := range c.order {
		op := vimtypes.VirtualDeviceConfigSpecOperationEdit
		if _, ok := c.added[key]; ok {
			op = vimtypes.VirtualDeviceConfigSpecOperationAdd
		}
		specs = append(specs, &vimtypes.VirtualDeviceConfigSpec{
			Device:    c.devices[key],
			Operation: op,
		})
	}
	return specs
}

// copyDevice returns a deep copy of a device that keeps its concrete type.
// The device is wrapped in a device config spec because the copy facility
// round-trips its argument through JSON, which records the concrete type of
// an interface-typed field but not of the root value.
func copyDevice(dev vimtypes.BaseVirtualDevice) (vimtypes.BaseVirtualDevice, error) {
	if dev == nil {
		return nil, errors.New("the observed device is not available")
	}
	spec, err := vimtypes.DeepCopy(vimtypes.VirtualDeviceConfigSpec{Device: dev})
	if err != nil {
		return nil, fmt.Errorf("failed to copy device: %w", err)
	}
	if spec.Device == nil {
		return nil, errors.New("failed to copy device")
	}
	return spec.Device, nil
}
