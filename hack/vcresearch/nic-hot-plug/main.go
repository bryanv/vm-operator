// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Command nic-hot-plug runs the real-vCenter experiments listed under
// "Required experiments" in
// .sdd/specs/021-network-interface-reconcile/research.md (R2-R6, R8, R10,
// R12, and R14, plus the follow-ups R2G, R5X, R8C, and R10S). It talks to vCenter directly and does not need a Supervisor
// or VM Operator; the experiments that need one (R9, R11, and the operator
// halves of R3/R6) are out of scope here.
//
// The VPC experiments (VPCENV, VPC1, VPC2, VPC4, VPC10, VPC11, and VPC11R; see
// vpc.go) repeat R1/R14, R2/R3, R4, R10, and the platform half of R11 on NSX
// VPC subnet ports. They create SubnetPort CRs through -sv and read NSX
// state from the NSX Manager named by NSX_HOST, NSX_USER, and NSX_PASS.
//
// The re-customization experiments (RCG, RCE, RCCI, and RCW; see
// recustomize.go) cover R13 / Q10: configuring the guest network after a NIC
// change on a running VM. RCG and RCE use guest customization on a LinuxPrep
// guest, RCCI uses Cloud-Init metadata, and RCW uses a Windows guest. They need
// a peer VM with a DHCP server and take -tag, -rc-mode, and -rc-host.
//
// Each experiment makes linked clones of a powered-off base VM snapshot. The
// base VM must run a Linux guest with open-vm-tools and systemd-networkd and
// accept guest operations with -guest-user/-guest-password. Every request is
// traced to -out/<experiment>/trace so the exact ConfigSpec sent on the wire
// is part of the evidence.
//
// Usage:
//
//	go run ./hack/vcresearch/nic-hot-plug \
//	  -url 'https://user:pass@vcenter.example.com/sdk' -insecure \
//	  -datacenter dc -cluster dc-cluster -host 10.0.0.1 \
//	  -folder nic-hot-plug-research -base nichp-base -base-snapshot base \
//	  -net-a network-1 -net-b nichp-pg-b -net-c primary \
//	  -guest-password '...' -out ./results -exp R10,R2
//
// Connection flags fall back to the standard GOVC_* environment variables.
//
// This program is disposable: delete it once research.md records the
// findings.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/guest/toolbox"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/task"
	"github.com/vmware/govmomi/vim25/debug"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"

	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
)

// emptySentinel marks a string field the raw request writer must serialize
// as an explicit empty element. The typed marshaller omits empty strings
// because of the omitempty tags, so a Go zero value cannot express "clear".
const emptySentinel = "NICHP-EXPLICIT-EMPTY"

type config struct {
	url, username, password string
	insecure                bool

	datacenter, cluster, host, datastore string
	folder, base, baseSnapshot           string

	netA, netB, netC string

	guestUser, guestPassword string

	sv, ns                          string
	vpcPeer, vpcSubnetB, vpcSubnetC string

	tag    string
	rcMode string
	rcHost int

	out  string
	exps string
	keep bool
}

func envOr(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}

	return ""
}

func parseFlags() config {
	var c config

	flag.StringVar(&c.url, "url", envOr("GOVC_URL"), "vCenter SDK URL")
	flag.StringVar(&c.username, "username", envOr("GOVC_USERNAME"), "vCenter user")
	flag.StringVar(&c.password, "password", envOr("GOVC_PASSWORD"), "vCenter password")
	flag.BoolVar(&c.insecure, "insecure", envOr("GOVC_INSECURE") != "", "skip TLS verification")
	flag.StringVar(&c.datacenter, "datacenter", envOr("GOVC_DATACENTER"), "datacenter")
	flag.StringVar(&c.cluster, "cluster", "", "cluster holding the probe VMs (DRS is disabled per VM)")
	flag.StringVar(&c.host, "host", "", "ESX host the probe VMs are pinned to")
	flag.StringVar(&c.datastore, "datastore", envOr("GOVC_DATASTORE"), "datastore")
	flag.StringVar(&c.folder, "folder", "", "VM folder for the probe VMs")
	flag.StringVar(&c.base, "base", "", "powered-off base VM to clone")
	flag.StringVar(&c.baseSnapshot, "base-snapshot", "base", "snapshot of -base used for linked clones")
	flag.StringVar(&c.netA, "net-a", "", "first distributed portgroup")
	flag.StringVar(&c.netB, "net-b", "", "second distributed portgroup on the same switch as -net-a")
	flag.StringVar(&c.netC, "net-c", "", "distributed portgroup on a different switch")
	flag.StringVar(&c.guestUser, "guest-user", "root", "guest user for guest operations")
	flag.StringVar(&c.guestPassword, "guest-password", "", "guest password for guest operations")
	flag.StringVar(&c.sv, "sv", "", "command that runs its argument as a shell script on a Supervisor control plane VM (VPC experiments)")
	flag.StringVar(&c.ns, "ns", "", "namespace for the VPC experiments' SubnetPorts")
	flag.StringVar(&c.vpcPeer, "vpc-peer", "", "IP of a peer on the default VPC subnet set (VPC experiments)")
	flag.StringVar(&c.vpcSubnetB, "vpc-subnet-b", "subnet-b", "second VPC Subnet")
	flag.StringVar(&c.vpcSubnetC, "vpc-subnet-c", "subnet-c", "third VPC Subnet")
	flag.StringVar(&c.tag, "tag", "", "suffix for probe VM names, so that runs against several bases can overlap")
	flag.StringVar(&c.rcMode, "rc-mode", "", "variant of the re-customization experiments (see recustomize.go)")
	flag.IntVar(&c.rcHost, "rc-host", 10, "first host number of the re-customization experiments' test addresses")
	flag.StringVar(&c.out, "out", "nic-hot-plug-results", "output directory")
	flag.StringVar(&c.exps, "exp", "R10", "comma-separated experiments to run")
	flag.BoolVar(&c.keep, "keep", false, "keep probe VMs")
	flag.Parse()

	return c
}

type runner struct {
	cfg    config
	c      *govmomi.Client
	finder *find.Finder

	cluster *object.ClusterComputeResource
	host    *object.HostSystem
	pool    *object.ResourcePool
	ds      *object.Datastore
	folder  *object.Folder
	base    *object.VirtualMachine
	snap    vimtypes.ManagedObjectReference

	nets map[string]object.NetworkReference

	created     []*object.VirtualMachine
	subnetPorts []string
	trace       *traceProvider
	exp         string
	log         io.Writer
	step        int
}

func main() {
	cfg := parseFlags()

	if err := os.MkdirAll(cfg.out, 0o750); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	r := &runner{cfg: cfg, nets: map[string]object.NetworkReference{}}
	ctx := context.Background()

	// The SOAP client decides whether to trace when it is created, so the
	// provider must be installed before connecting. begin() retargets it.
	r.trace = &traceProvider{dir: filepath.Join(cfg.out, "trace-setup")}
	_ = os.MkdirAll(r.trace.dir, 0o750)
	debug.SetProvider(r.trace)

	if err := r.connect(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	defer func() {
		if !cfg.keep {
			r.cleanup(ctx)
		}
	}()

	experiments := map[string]func(context.Context) error{
		"ENV":  r.runEnv,
		"FU":   r.runFU,
		"R2":   r.runR2,
		"R2G":  r.runR2G,
		"R3":   r.runR3,
		"R4":   r.runR4,
		"R5":   r.runR5,
		"R5X":  r.runR5X,
		"R6":   r.runR6,
		"R8":   r.runR8,
		"R8C":  r.runR8C,
		"R10":  r.runR10,
		"R10S": r.runR10S,
		"R12":  r.runR12,
		"R14":  r.runR14,
		"GV":   r.runGV,
		"GVS":  r.runGVS,
		"GVM":  r.runGVM,
		"GVB":  r.runGVB,

		"RCG":  r.runRCG,
		"RCE":  r.runRCE,
		"RCCI": r.runRCCI,
		"RCW":  r.runRCW,

		"VPCENV": r.runVPCENV,
		"VPC1":   r.runVPC1,
		"VPC2":   r.runVPC2,
		"VPC4":   r.runVPC4,
		"VPC10":  r.runVPC10,
		"VPC11":  r.runVPC11,
		"VPC11R": r.runVPC11R,
	}

	for _, id := range strings.Split(cfg.exps, ",") {
		id = strings.TrimSpace(id)

		fn, ok := experiments[id]
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown experiment %q\n", id)
			continue
		}

		if err := r.begin(id); err != nil {
			fmt.Fprintln(os.Stderr, err)
			continue
		}

		if err := fn(ctx); err != nil {
			r.logf("EXPERIMENT %s ERROR: %v", id, err)
		}

		r.end(ctx)
	}
}

func (r *runner) connect(ctx context.Context) error {
	u, err := soap.ParseURL(r.cfg.url)
	if err != nil {
		return err
	}

	if u.User == nil || u.User.Username() == "" {
		u.User = url.UserPassword(r.cfg.username, r.cfg.password)
	}

	r.c, err = govmomi.NewClient(ctx, u, r.cfg.insecure)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}

	r.finder = find.NewFinder(r.c.Client, true)

	dc, err := r.finder.DatacenterOrDefault(ctx, r.cfg.datacenter)
	if err != nil {
		return err
	}

	r.finder.SetDatacenter(dc)

	if r.cluster, err = r.finder.ClusterComputeResource(ctx, r.cfg.cluster); err != nil {
		return err
	}

	if r.host, err = r.finder.HostSystem(ctx, r.cfg.host); err != nil {
		return err
	}

	if r.pool, err = r.cluster.ResourcePool(ctx); err != nil {
		return err
	}

	if r.ds, err = r.finder.DatastoreOrDefault(ctx, r.cfg.datastore); err != nil {
		return err
	}

	if r.folder, err = r.finder.Folder(ctx, r.cfg.folder); err != nil {
		return err
	}

	if r.base, err = r.finder.VirtualMachine(ctx, r.cfg.base); err != nil {
		return err
	}

	snap, err := r.base.FindSnapshot(ctx, r.cfg.baseSnapshot)
	if err != nil {
		return err
	}

	r.snap = *snap

	for _, n := range []string{r.cfg.netA, r.cfg.netB, r.cfg.netC} {
		if n == "" {
			continue
		}

		ref, err := r.finder.Network(ctx, n)
		if err != nil {
			return err
		}

		r.nets[n] = ref
	}

	return nil
}

// begin starts an experiment: a fresh output directory, a log file, and a
// SOAP trace directory.
func (r *runner) begin(id string) error {
	r.exp = id
	r.step = 0
	dir := filepath.Join(r.cfg.out, id)

	if err := os.MkdirAll(filepath.Join(dir, "trace"), 0o750); err != nil {
		return err
	}

	f, err := os.Create(filepath.Join(dir, "log.txt")) //nolint:gosec // The output directory is operator-supplied.
	if err != nil {
		return err
	}

	r.log = io.MultiWriter(os.Stdout, f)
	r.trace.Flush()
	r.trace.dir = filepath.Join(dir, "trace")
	r.logf("=== %s start %s", id, time.Now().UTC().Format(time.RFC3339))

	return nil
}

func (r *runner) end(ctx context.Context) {
	r.logf("=== %s end %s", r.exp, time.Now().UTC().Format(time.RFC3339))
	debug.Flush()

	if !r.cfg.keep {
		r.cleanup(ctx)
	}
}

// traceProvider writes SOAP traces into a directory that can be changed
// between experiments.
type traceProvider struct {
	dir   string
	files []io.Closer
}

func (t *traceProvider) NewFile(name string) io.WriteCloser {
	f, err := os.Create(filepath.Join(t.dir, name)) //nolint:gosec // The trace directory is operator-supplied.
	if err != nil {
		panic(err)
	}

	t.files = append(t.files, f)

	return f
}

func (t *traceProvider) Flush() {
	for _, f := range t.files {
		_ = f.Close()
	}

	t.files = nil
}

func (r *runner) logf(format string, args ...any) {
	line := fmt.Sprintf("%s %s", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...))

	if r.log == nil {
		fmt.Println(line)
		return
	}

	_, _ = fmt.Fprintln(r.log, line)
}

// stepf logs a numbered step heading so traces can be correlated with the
// log by timestamp.
func (r *runner) stepf(format string, args ...any) {
	r.step++
	r.logf("--- step %d: %s", r.step, fmt.Sprintf(format, args...))
}

func (r *runner) cleanup(ctx context.Context) {
	for _, vm := range r.created {
		if t, err := vm.PowerOff(ctx); err == nil {
			_ = t.Wait(ctx)
		}

		if t, err := vm.Destroy(ctx); err == nil {
			_ = t.Wait(ctx)
		}
	}

	r.created = nil

	r.cleanupSubnetPorts(ctx)
}

// ---------------------------------------------------------------------------
// Probe VMs.

type nicSpec struct {
	kind    string // vmxnet3 or e1000e.
	network string
	mac     string // Manual MAC when non-empty.
	extID   string
	unit    *int32
}

func (r *runner) backing(ctx context.Context, network string) (vimtypes.BaseVirtualDeviceBackingInfo, error) {
	ref, ok := r.nets[network]
	if !ok {
		return nil, fmt.Errorf("unknown network %q", network)
	}

	return ref.EthernetCardBackingInfo(ctx)
}

func (r *runner) newCard(ctx context.Context, n nicSpec, key int32) (vimtypes.BaseVirtualEthernetCard, error) {
	b, err := r.backing(ctx, n.network)
	if err != nil {
		return nil, err
	}

	kind := n.kind
	if kind == "" {
		kind = "vmxnet3"
	}

	dev, err := object.EthernetCardTypes().CreateEthernetCard(kind, b)
	if err != nil {
		return nil, err
	}

	card := dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	card.Key = key
	card.UnitNumber = n.unit
	card.ExternalId = n.extID

	if n.mac != "" {
		card.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
		card.MacAddress = n.mac
	} else {
		card.AddressType = string(vimtypes.VirtualEthernetCardMacTypeGenerated)
	}

	return dev.(vimtypes.BaseVirtualEthernetCard), nil
}

// clone makes a linked clone of the base snapshot with exactly the given
// NICs, pinned to the configured host with DRS disabled for the VM.
func (r *runner) clone(ctx context.Context, suffix string, nics []nicSpec) (*object.VirtualMachine, error) {
	name := fmt.Sprintf("nichp-%s-%s", strings.ToLower(r.exp), suffix)
	if r.cfg.tag != "" {
		name += "-" + r.cfg.tag
	}

	var baseMo mo.VirtualMachine
	if err := r.base.Properties(ctx, r.base.Reference(), []string{"config.hardware.device"}, &baseMo); err != nil {
		return nil, err
	}

	var changes []vimtypes.BaseVirtualDeviceConfigSpec

	for _, d := range object.VirtualDeviceList(baseMo.Config.Hardware.Device).SelectByType((*vimtypes.VirtualEthernetCard)(nil)) {
		changes = append(changes, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove,
			Device:    d,
		})
	}

	for i, n := range nics {
		card, err := r.newCard(ctx, n, int32(-100-i))
		if err != nil {
			return nil, err
		}

		changes = append(changes, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd,
			Device:    card.(vimtypes.BaseVirtualDevice),
		})
	}

	hostRef := r.host.Reference()
	poolRef := r.pool.Reference()
	dsRef := r.ds.Reference()
	spec := vimtypes.VirtualMachineCloneSpec{
		Location: vimtypes.VirtualMachineRelocateSpec{
			Host:         &hostRef,
			Pool:         &poolRef,
			Datastore:    &dsRef,
			DiskMoveType: string(vimtypes.VirtualMachineRelocateDiskMoveOptionsCreateNewChildDiskBacking),
		},
		Snapshot: &r.snap,
		Config: &vimtypes.VirtualMachineConfigSpec{
			DeviceChange: changes,
		},
	}

	t, err := r.base.Clone(ctx, r.folder, name, spec)
	if err != nil {
		return nil, err
	}

	info, err := t.WaitForResult(ctx)
	if err != nil {
		return nil, fmt.Errorf("clone %s: %w", name, err)
	}

	vm := object.NewVirtualMachine(r.c.Client, info.Result.(vimtypes.ManagedObjectReference))
	vm.InventoryPath = name
	r.created = append(r.created, vm)

	vmRef := vm.Reference()
	ct, err := r.cluster.Reconfigure(ctx, &vimtypes.ClusterConfigSpecEx{
		DrsVmConfigSpec: []vimtypes.ClusterDrsVmConfigSpec{{
			ArrayUpdateSpec: vimtypes.ArrayUpdateSpec{Operation: vimtypes.ArrayUpdateOperationAdd},
			Info:            &vimtypes.ClusterDrsVmConfigInfo{Key: vmRef, Enabled: ptr.To(false)},
		}},
	}, true)
	if err == nil {
		err = ct.Wait(ctx)
	}

	if err != nil {
		r.logf("warning: could not disable DRS for %s: %v", name, err)
	}

	r.logf("cloned %s (%s)", name, vmRef.Value)

	return vm, nil
}

func (r *runner) powerOn(ctx context.Context, vm *object.VirtualMachine) error {
	t, err := vm.PowerOn(ctx)
	if err != nil {
		return err
	}

	return t.Wait(ctx)
}

func (r *runner) powerOff(ctx context.Context, vm *object.VirtualMachine) error {
	t, err := vm.PowerOff(ctx)
	if err != nil {
		return err
	}

	return t.Wait(ctx)
}

// shutdown asks the guest to shut down and waits for power-off, falling back
// to a hard power-off.
func (r *runner) shutdown(ctx context.Context, vm *object.VirtualMachine) error {
	if err := vm.ShutdownGuest(ctx); err == nil {
		wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()

		if err := vm.WaitForPowerState(wctx, vimtypes.VirtualMachinePowerStatePoweredOff); err == nil {
			return nil
		}
	}

	return r.powerOff(ctx, vm)
}

// waitTools waits for Tools to run and guest operations to authenticate.
func (r *runner) waitTools(ctx context.Context, vm *object.VirtualMachine) error {
	deadline := time.Now().Add(5 * time.Minute)

	for time.Now().Before(deadline) {
		if _, err := r.guestRun(ctx, vm, "true"); err == nil {
			return nil
		}

		time.Sleep(5 * time.Second)
	}

	return errors.New("timed out waiting for guest operations")
}

// ---------------------------------------------------------------------------
// Observation.

type nicObs struct {
	Type       string
	Key        int32
	Unit       string
	Slot       string
	AddrType   string
	MAC        string
	ExtID      string
	SubnetID   string
	Backing    string
	PortKey    string
	Connected  string
	StartConn  string
	GuestCtl   string
	ConnStatus string
}

func (n nicObs) String() string {
	return fmt.Sprintf("%s key=%d unit=%s slot=%s addr=%s mac=%s ext=%q subnet=%q backing=%s port=%s conn=%s/%s/%s status=%s",
		n.Type, n.Key, n.Unit, n.Slot, n.AddrType, n.MAC, n.ExtID, n.SubnetID, n.Backing, n.PortKey,
		n.Connected, n.StartConn, n.GuestCtl, n.ConnStatus)
}

type guestNicObs struct {
	MAC       string
	DeviceKey int32
	Network   string
	Connected bool
	IPs       []string
}

func (g guestNicObs) String() string {
	return fmt.Sprintf("dev=%d mac=%s net=%q connected=%v ips=%v", g.DeviceKey, g.MAC, g.Network, g.Connected, g.IPs)
}

type obs struct {
	Power         string
	ChangeVersion string
	NICs          []nicObs
	Tools         string
	GuestIP       string
	GuestNICs     []guestNicObs
}

func boolStr(b bool) string {
	if b {
		return "T"
	}

	return "F"
}

func (r *runner) observe(ctx context.Context, vm *object.VirtualMachine) (obs, []vimtypes.BaseVirtualDevice, error) {
	var m mo.VirtualMachine

	err := vm.Properties(ctx, vm.Reference(), []string{
		"config.hardware.device", "config.changeVersion", "runtime.powerState",
		"guest.toolsRunningStatus", "guest.ipAddress", "guest.net",
	}, &m)
	if err != nil {
		return obs{}, nil, err
	}

	o := obs{Power: string(m.Runtime.PowerState)}

	if m.Config != nil {
		o.ChangeVersion = m.Config.ChangeVersion
	}

	if m.Guest != nil {
		o.Tools = m.Guest.ToolsRunningStatus
		o.GuestIP = m.Guest.IpAddress

		for _, g := range m.Guest.Net {
			gn := guestNicObs{MAC: g.MacAddress, DeviceKey: g.DeviceConfigId, Network: g.Network, Connected: g.Connected}

			if g.IpConfig != nil {
				for _, ip := range g.IpConfig.IpAddress {
					gn.IPs = append(gn.IPs, fmt.Sprintf("%s/%d", ip.IpAddress, ip.PrefixLength))
				}
			}

			o.GuestNICs = append(o.GuestNICs, gn)
		}
	}

	var cards []vimtypes.BaseVirtualDevice

	for _, d := range m.Config.Hardware.Device {
		ec, ok := d.(vimtypes.BaseVirtualEthernetCard)
		if !ok {
			continue
		}

		cards = append(cards, d)
		card := ec.GetVirtualEthernetCard()
		n := nicObs{
			Type:     strings.TrimPrefix(fmt.Sprintf("%T", d), "*types."),
			Key:      card.Key,
			Unit:     "nil",
			Slot:     "nil",
			AddrType: card.AddressType,
			MAC:      card.MacAddress,
			ExtID:    card.ExternalId,
			SubnetID: card.SubnetId,
		}

		if card.UnitNumber != nil {
			n.Unit = fmt.Sprint(*card.UnitNumber)
		}

		if s, ok := card.SlotInfo.(*vimtypes.VirtualDevicePciBusSlotInfo); ok {
			n.Slot = fmt.Sprint(s.PciSlotNumber)
		}

		switch b := card.Backing.(type) {
		case *vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo:
			n.Backing = "dvpg:" + b.Port.PortgroupKey
			n.PortKey = b.Port.PortKey
		case *vimtypes.VirtualEthernetCardNetworkBackingInfo:
			n.Backing = "net:" + b.DeviceName
		case *vimtypes.VirtualEthernetCardOpaqueNetworkBackingInfo:
			n.Backing = "opaque:" + b.OpaqueNetworkId
		default:
			n.Backing = fmt.Sprintf("%T", b)
		}

		if c := card.Connectable; c != nil {
			n.Connected, n.StartConn, n.GuestCtl, n.ConnStatus = boolStr(c.Connected), boolStr(c.StartConnected), boolStr(c.AllowGuestControl), c.Status
		}

		o.NICs = append(o.NICs, n)
	}

	return o, cards, nil
}

func (r *runner) logObs(ctx context.Context, vm *object.VirtualMachine, label string) (obs, []vimtypes.BaseVirtualDevice) {
	o, cards, err := r.observe(ctx, vm)
	if err != nil {
		r.logf("[%s] observe error: %v", label, err)
		return o, nil
	}

	r.logf("[%s] power=%s changeVersion=%s tools=%s guestIP=%s", label, o.Power, o.ChangeVersion, o.Tools, o.GuestIP)

	for _, n := range o.NICs {
		r.logf("[%s]   hw %s", label, n)
	}

	for _, g := range o.GuestNICs {
		r.logf("[%s]   guest %s", label, g)
	}

	return o, cards
}

// cardByKey returns a typed deep copy of the observed card with the key.
func cardByKey(cards []vimtypes.BaseVirtualDevice, key int32) vimtypes.BaseVirtualDevice {
	for _, c := range cards {
		if c.GetVirtualDevice().Key == key {
			cp, err := vimtypes.DeepCopy(c)
			if err != nil {
				panic(err)
			}

			return cp
		}
	}

	return nil
}

func firstCard(cards []vimtypes.BaseVirtualDevice) vimtypes.BaseVirtualDevice {
	if len(cards) == 0 {
		return nil
	}

	cp, err := vimtypes.DeepCopy(cards[0])
	if err != nil {
		panic(err)
	}

	return cp
}

// portConnectee reports which VM device a DV port is connected to.
func (r *runner) portConnectee(ctx context.Context, portgroupKey, portKey string) string {
	if portKey == "" {
		return "-"
	}

	var pg mo.DistributedVirtualPortgroup

	pc := property.DefaultCollector(r.c.Client)
	if err := pc.RetrieveOne(ctx, vimtypes.ManagedObjectReference{Type: "DistributedVirtualPortgroup", Value: portgroupKey}, []string{"config.distributedVirtualSwitch"}, &pg); err != nil {
		return "err:" + err.Error()
	}

	dvs := object.NewDistributedVirtualSwitch(r.c.Client, *pg.Config.DistributedVirtualSwitch)

	ports, err := dvs.FetchDVPorts(ctx, &vimtypes.DistributedVirtualSwitchPortCriteria{PortKey: []string{portKey}})
	if err != nil {
		return "err:" + err.Error()
	}

	if len(ports) == 0 {
		return "no-port"
	}

	p := ports[0]
	if p.Connectee == nil {
		return fmt.Sprintf("pg=%s unconnected", p.PortgroupKey)
	}

	ref := ""
	if p.Connectee.ConnectedEntity != nil {
		ref = p.Connectee.ConnectedEntity.Value
	}

	return fmt.Sprintf("pg=%s connectee=%s/%s type=%s", p.PortgroupKey, ref, p.Connectee.NicKey, p.Connectee.Type)
}

func (r *runner) logPorts(ctx context.Context, label string, o obs) {
	for _, n := range o.NICs {
		if strings.HasPrefix(n.Backing, "dvpg:") {
			r.logf("[%s]   port %s -> %s", label, n.PortKey, r.portConnectee(ctx, strings.TrimPrefix(n.Backing, "dvpg:"), n.PortKey))
		}
	}
}

// ---------------------------------------------------------------------------
// Reconfiguration.

type outcome struct {
	err      error
	duration time.Duration
}

func (o outcome) String() string {
	if o.err != nil {
		return fmt.Sprintf("FAILED after %s: %s", o.duration.Round(time.Millisecond), faultString(o.err))
	}

	return fmt.Sprintf("success in %s", o.duration.Round(time.Millisecond))
}

func faultString(err error) string {
	var te task.Error
	if errors.As(err, &te) {
		var b strings.Builder

		fmt.Fprintf(&b, "%T: %s", te.Fault(), te.LocalizedMessage)

		if te.Description != nil {
			fmt.Fprintf(&b, " [%s]", te.Description.Message)
		}

		for _, m := range te.LocalizedMethodFault.Fault.GetMethodFault().FaultMessage {
			fmt.Fprintf(&b, " {%s: %s}", m.Key, m.Message)
		}

		return b.String()
	}

	if soap.IsSoapFault(err) {
		f := soap.ToSoapFault(err)
		return fmt.Sprintf("soap %T: %s", f.VimFault(), f.String)
	}

	if soap.IsVimFault(err) {
		return fmt.Sprintf("vim %T: %v", soap.ToVimFault(err), err)
	}

	return err.Error()
}

func describeChanges(changes []vimtypes.BaseVirtualDeviceConfigSpec) string {
	parts := make([]string, 0, len(changes))

	for _, c := range changes {
		s := c.GetVirtualDeviceConfigSpec()
		d := s.Device.GetVirtualDevice()
		extra := ""

		if ec, ok := s.Device.(vimtypes.BaseVirtualEthernetCard); ok {
			card := ec.GetVirtualEthernetCard()
			extra = fmt.Sprintf(" addr=%s mac=%s ext=%q subnet=%q", card.AddressType, card.MacAddress, card.ExternalId, card.SubnetId)

			if card.Connectable != nil {
				extra += fmt.Sprintf(" conn=%s/%s/%s", boolStr(card.Connectable.Connected), boolStr(card.Connectable.StartConnected), boolStr(card.Connectable.AllowGuestControl))
			}

			switch b := card.Backing.(type) {
			case *vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo:
				extra += fmt.Sprintf(" backing=dvpg:%s port=%q", b.Port.PortgroupKey, b.Port.PortKey)
			case *vimtypes.VirtualEthernetCardNetworkBackingInfo:
				extra += fmt.Sprintf(" backing=net:%q", b.DeviceName)
			}
		}

		unit := "nil"
		if d.UnitNumber != nil {
			unit = fmt.Sprint(*d.UnitNumber)
		}

		parts = append(parts, fmt.Sprintf("%s %T key=%d unit=%s%s", s.Operation, s.Device, d.Key, unit, extra))
	}

	return strings.Join(parts, "; ")
}

func (r *runner) reconfigure(ctx context.Context, vm *object.VirtualMachine, spec vimtypes.VirtualMachineConfigSpec) {
	r.logf("reconfigure: %s", describeChanges(spec.DeviceChange))
	start := time.Now()

	t, err := vm.Reconfigure(ctx, spec)
	if err == nil {
		_, err = t.WaitForResult(ctx)
	}

	r.logf("reconfigure result: %s", outcome{err: err, duration: time.Since(start)})
}

func editSpec(devs ...vimtypes.BaseVirtualDevice) vimtypes.VirtualMachineConfigSpec {
	var spec vimtypes.VirtualMachineConfigSpec

	for _, d := range devs {
		spec.DeviceChange = append(spec.DeviceChange, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationEdit,
			Device:    d,
		})
	}

	return spec
}

// rawReconfigure serializes the spec with the typed marshaller, replaces
// every sentinel string element with an explicit empty element, and posts
// the request directly. This is the only way to put <externalId></externalId>
// on the wire with the pinned govmomi.
func (r *runner) rawReconfigure(ctx context.Context, vm *object.VirtualMachine, spec vimtypes.VirtualMachineConfigSpec) outcome {
	r.logf("raw reconfigure: %s", describeChanges(spec.DeviceChange))
	start := time.Now()

	sc := r.c.Client.Client
	req := &vimtypes.ReconfigVM_Task{This: vm.Reference(), Spec: spec}
	env := soap.Envelope{Body: &methods.ReconfigVM_TaskBody{Req: req}}

	if sc.Cookie != nil {
		env.Header = &soap.Header{Cookie: sc.Cookie()}
	}

	b, err := xml.Marshal(env)
	if err != nil {
		return outcome{err: err}
	}

	body := regexp.MustCompile(`<(\w+)>`+emptySentinel+`</\w+>`).ReplaceAll(b, []byte("<$1></$1>"))

	dir := filepath.Join(r.cfg.out, r.exp, "trace")
	_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("raw-%d.req.xml", time.Now().UnixNano())), body, 0o600)

	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, sc.URL().String(), bytes.NewReader(append([]byte(xml.Header), body...)))
	if err != nil {
		return outcome{err: err}
	}

	hreq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	hreq.Header.Set("SOAPAction", //nolint:canonicalheader // The SOAP header name as govmomi sends it.
		fmt.Sprintf("%s/%s", sc.Namespace, sc.Version))

	resBody := &methods.ReconfigVM_TaskBody{}
	resEnv := soap.Envelope{Body: resBody}

	err = sc.Do(ctx, hreq, func(res *http.Response) error {
		raw, _ := io.ReadAll(res.Body)
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("raw-%d.res.xml", time.Now().UnixNano())), raw, 0o600)

		dec := xml.NewDecoder(bytes.NewReader(raw))
		dec.TypeFunc = sc.Types

		if err := dec.Decode(&resEnv); err != nil {
			return err
		}

		if f := resBody.Fault(); f != nil {
			return soap.WrapSoapFault(f)
		}

		return nil
	})
	if err != nil {
		o := outcome{err: err, duration: time.Since(start)}
		r.logf("raw reconfigure result: %s", o)

		return o
	}

	t := object.NewTask(r.c.Client, resBody.Res.Returnval)
	_, err = t.WaitForResult(ctx)
	o := outcome{err: err, duration: time.Since(start)}
	r.logf("raw reconfigure result: %s", o)

	return o
}

// ---------------------------------------------------------------------------
// Guest.

func (r *runner) toolbox(ctx context.Context, vm *object.VirtualMachine) (*toolbox.Client, error) {
	auth := &vimtypes.NamePasswordAuthentication{Username: r.cfg.guestUser, Password: r.cfg.guestPassword}
	return toolbox.NewClient(ctx, r.c.Client, vm.Reference(), auth)
}

func (r *runner) guestRun(ctx context.Context, vm *object.VirtualMachine, script string) (string, error) {
	tc, err := r.toolbox(ctx, vm)
	if err != nil {
		return "", err
	}

	var out bytes.Buffer

	// The toolbox client joins Args with spaces into one command line, so the
	// script must be quoted for the guest shell.
	quoted := "'" + strings.ReplaceAll(script, "'", `'\''`) + "'"
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"-c", quoted}, Stdout: &out, Stderr: &out}

	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	err = tc.Run(rctx, cmd)

	return strings.TrimSpace(out.String()), err
}

func (r *runner) logGuest(ctx context.Context, vm *object.VirtualMachine, label, script string) string {
	out, err := r.guestRun(ctx, vm, script)
	if err != nil {
		r.logf("[%s] guest error: %v (%s)", label, err, out)
		return out
	}

	for _, l := range strings.Split(out, "\n") {
		r.logf("[%s]   %s", label, l)
	}

	return out
}

// guestNetState reports links, drivers, PCI addresses, and addresses.
const guestNetState = `for i in /sys/class/net/e*; do n=$(basename $i); ` +
	`echo "$n mac=$(cat $i/address) oper=$(cat $i/operstate) carrier=$(cat $i/carrier 2>/dev/null) ` +
	`drv=$(basename $(readlink $i/device/driver) 2>/dev/null) pci=$(basename $(readlink $i/device) 2>/dev/null) ` +
	`ip=$(ip -4 -o addr show dev $n | awk '{print $4}' | tr '\n' ,)"; done`

// setStaticIP writes a systemd-networkd unit binding the address to the MAC
// so it survives link and driver changes.
func (r *runner) setStaticIP(ctx context.Context, vm *object.VirtualMachine, mac, cidr string) error {
	name := strings.ReplaceAll(mac, ":", "")
	unit := fmt.Sprintf("[Match]\nMACAddress=%s\n\n[Network]\nAddress=%s\nDHCP=no\nLinkLocalAddressing=no\n", mac, cidr)
	script := fmt.Sprintf("printf '%%s' '%s' > /etc/systemd/network/10-nichp-%s.network && networkctl reload && sleep 2 && networkctl reconfigure $(ip -o link | awk -F': ' '/%s/{print $2}') ; true",
		unit, name, mac)

	_, err := r.guestRun(ctx, vm, script)

	return err
}

// watchGuest polls guest.net and logs each change until the predicate holds
// or the timeout passes. It returns the elapsed time when the predicate held.
func (r *runner) watchGuest(ctx context.Context, vm *object.VirtualMachine, label string, timeout time.Duration, done func(obs) bool) (time.Duration, bool) {
	start := time.Now()
	last := ""

	for time.Since(start) < timeout {
		o, _, err := r.observe(ctx, vm)
		if err == nil {
			parts := make([]string, 0, len(o.GuestNICs))
			for _, g := range o.GuestNICs {
				parts = append(parts, g.String())
			}

			cur := fmt.Sprintf("tools=%s guestIP=%s nics=[%s]", o.Tools, o.GuestIP, strings.Join(parts, " | "))
			if cur != last {
				r.logf("[%s +%s] %s", label, time.Since(start).Round(time.Second), cur)
				last = cur
			}

			if done != nil && done(o) {
				return time.Since(start), true
			}
		}

		time.Sleep(time.Second)
	}

	return time.Since(start), false
}

func guestHasIP(mac, ip string) func(obs) bool {
	return func(o obs) bool {
		for _, g := range o.GuestNICs {
			if strings.EqualFold(g.MAC, mac) {
				for _, a := range g.IPs {
					if strings.HasPrefix(a, ip+"/") {
						return true
					}
				}
			}
		}

		return false
	}
}

func guestNICCount(n int) func(obs) bool {
	return func(o obs) bool { return len(o.GuestNICs) == n }
}

// ---------------------------------------------------------------------------
// Environment.

func (r *runner) runEnv(ctx context.Context) error {
	about := r.c.ServiceContent.About
	r.logf("vCenter %s build %s, API %s; session API %s", about.Version, about.Build, about.ApiVersion, r.c.Client.Version)

	var h mo.HostSystem
	if err := r.host.Properties(ctx, r.host.Reference(), []string{"config.product"}, &h); err == nil {
		r.logf("ESX %s build %s", h.Config.Product.Version, h.Config.Product.Build)
	}

	var base mo.VirtualMachine
	if err := r.base.Properties(ctx, r.base.Reference(), []string{"config.version", "config.guestId", "config.firmware"}, &base); err == nil {
		r.logf("base VM %s guestId=%s firmware=%s", base.Config.Version, base.Config.GuestId, base.Config.Firmware)
	}

	eb, err := r.cluster.EnvironmentBrowser(ctx)
	if err != nil {
		return err
	}

	for _, hw := range []string{"vmx-15", "vmx-21", "vmx-23"} {
		opt, err := eb.QueryConfigOption(ctx, &vimtypes.EnvironmentBrowserConfigOptionQuerySpec{Key: hw})
		if err != nil {
			r.logf("%s: %v", hw, err)
			continue
		}

		var noHotPlug []string

		for _, g := range opt.GuestOSDescriptor {
			if !g.SupportsHotPlugPCI {
				noHotPlug = append(noHotPlug, g.Id)
			}

			if g.Id == "vmwarePhoton64Guest" || g.Id == "winNTGuest" || g.Id == "windows2022srvNext_64Guest" || g.Id == "ubuntu64Guest" {
				r.logf("%s guest %s supportsHotPlugPCI=%v supportedEthernetCard=%v recommended=%s", hw, g.Id, g.SupportsHotPlugPCI, g.SupportedEthernetCard, g.RecommendedEthernetCard)
			}
		}

		sort.Strings(noHotPlug)
		r.logf("%s: %d of %d guest descriptors have supportsHotPlugPCI=false: %v", hw, len(noHotPlug), len(opt.GuestOSDescriptor), noHotPlug)

		for _, d := range opt.HardwareOptions.VirtualDeviceOption {
			do := d.GetVirtualDeviceOption()
			if !strings.Contains(do.Type, "Vmxnet") && !strings.Contains(do.Type, "E1000") && !strings.Contains(do.Type, "Sriov") && !strings.Contains(do.Type, "Pcnet") && !strings.Contains(do.Type, "Vrdma") {
				continue
			}

			r.logf("%s device %s plugAndPlay=%v hotRemoveSupported=%v", hw, do.Type, do.PlugAndPlay, do.HotRemoveSupported)
		}
	}

	return nil
}
