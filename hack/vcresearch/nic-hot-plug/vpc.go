// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

// The VPC experiments repeat R1/R14, R2/R3, R4, R10, and R11 against NSX VPC
// subnet ports. The probe VMs are not managed by VM Operator. Each VPC card
// gets its own SubnetPort CR, created on the Supervisor through -sv: a
// command that runs its single argument as a shell script on a control plane
// VM with an admin kubeconfig. NSX state is read from the NSX Manager given
// by the NSX_HOST, NSX_USER, and NSX_PASS environment variables.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// vpcPort is a ready SubnetPort and the DVPG that carries its subnet.
type vpcPort struct {
	Name     string
	UID      string
	AttachID string
	MAC      string
	CIDR     string // For example 172.26.0.28/27.
	Gateway  string
	LS       string
	PGKey    string
	PGName   string
	Switch   string
	SubnetID string // The DVPG's config.subnetId.
}

func (p vpcPort) IP() string {
	ip, _, _ := strings.Cut(p.CIDR, "/")
	return ip
}

func (p vpcPort) String() string {
	return fmt.Sprintf("%s uid=%s attach=%s mac=%s ip=%s gw=%s pg=%s(%s)", p.Name, p.UID, p.AttachID, p.MAC, p.CIDR, p.Gateway, p.PGKey, p.PGName)
}

// kubectl runs a script on the Supervisor control plane.
func (r *runner) kubectl(ctx context.Context, script, stdin string) (string, error) {
	if r.cfg.sv == "" {
		return "", errors.New("-sv is required for VPC experiments")
	}

	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(cctx, r.cfg.sv, script) //nolint:gosec // The command is operator-supplied.
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()

	return strings.TrimSpace(string(out)), err
}

type subnetPortJSON struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
		Finalizers        []string          `json:"finalizers"`
		Annotations       map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Subnet          string `json:"subnet"`
		SubnetSet       string `json:"subnetSet"`
		AddressBindings []struct {
			IPAddress  string `json:"ipAddress"`
			MACAddress string `json:"macAddress"`
		} `json:"addressBindings"`
	} `json:"spec"`
	Status struct {
		Attachment struct {
			ID string `json:"id"`
		} `json:"attachment"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
		NetworkInterfaceConfig struct {
			IPAddresses []struct {
				Gateway   string `json:"gateway"`
				IPAddress string `json:"ipAddress"`
			} `json:"ipAddresses"`
			LogicalSwitchUUID string `json:"logicalSwitchUUID"`
			MACAddress        string `json:"macAddress"`
		} `json:"networkInterfaceConfig"`
	} `json:"status"`
}

func (s subnetPortJSON) ready() (bool, string) {
	for _, c := range s.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True", c.Reason + ": " + c.Message
		}
	}

	return false, "no Ready condition"
}

func (s subnetPortJSON) summary() string {
	ok, why := s.ready()
	ip := ""
	if len(s.Status.NetworkInterfaceConfig.IPAddresses) > 0 {
		ip = s.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress
	}

	return fmt.Sprintf("%s uid=%s subnet=%q subnetSet=%q bindings=%v ready=%v (%s) attach=%s mac=%s ip=%s ls=%s deleting=%v finalizers=%v",
		s.Metadata.Name, s.Metadata.UID, s.Spec.Subnet, s.Spec.SubnetSet, s.Spec.AddressBindings, ok, why,
		s.Status.Attachment.ID, s.Status.NetworkInterfaceConfig.MACAddress, ip,
		s.Status.NetworkInterfaceConfig.LogicalSwitchUUID, s.Metadata.DeletionTimestamp != "", s.Metadata.Finalizers)
}

func (r *runner) getSubnetPort(ctx context.Context, name string) (subnetPortJSON, bool, error) {
	var sp subnetPortJSON

	out, err := r.kubectl(ctx, fmt.Sprintf("kubectl -n %s get subnetport %s -o json", r.cfg.ns, name), "")
	if err != nil {
		if strings.Contains(out, "NotFound") {
			return sp, false, nil
		}

		return sp, false, fmt.Errorf("%w: %s", err, out)
	}

	if err := json.Unmarshal([]byte(out), &sp); err != nil {
		return sp, false, fmt.Errorf("%w: %s", err, out)
	}

	return sp, true, nil
}

func (r *runner) logSubnetPort(ctx context.Context, label, name string) {
	sp, ok, err := r.getSubnetPort(ctx, name)

	switch {
	case err != nil:
		r.logf("[%s] subnetport %s: %v", label, name, err)
	case !ok:
		r.logf("[%s] subnetport %s: not found", label, name)
	default:
		r.logf("[%s] subnetport %s", label, sp.summary())
	}
}

// subnetPortOpts describes a SubnetPort to create.
type subnetPortOpts struct {
	kind    string // Subnet or SubnetSet.
	network string
	mac     string // Optional address binding MAC.
	ip      string // Optional address binding IP.

	// attachmentRef is an optional nsx.vmware.com/attachment_ref
	// annotation, as VM Operator sets it: virtualmachine/<vm>/<interface>.
	attachmentRef string
}

// applySubnetPort creates or updates a SubnetPort without waiting.
func (r *runner) applySubnetPort(ctx context.Context, name string, o subnetPortOpts) (string, error) {
	field := "subnetSet"
	if o.kind == "Subnet" {
		field = "subnet"
	}

	bindings := ""
	if o.mac != "" || o.ip != "" {
		bindings = "  addressBindings:\n  - "
		var parts []string
		if o.ip != "" {
			parts = append(parts, "ipAddress: "+o.ip)
		}
		if o.mac != "" {
			parts = append(parts, fmt.Sprintf("macAddress: %q", o.mac))
		}
		bindings += strings.Join(parts, "\n    ") + "\n"
	}

	annotations := ""
	if o.attachmentRef != "" {
		annotations = fmt.Sprintf("  annotations:\n    nsx.vmware.com/attachment_ref: %s\n", o.attachmentRef)
	}

	manifest := fmt.Sprintf(`apiVersion: crd.nsx.vmware.com/v1alpha1
kind: SubnetPort
metadata:
  name: %s
  namespace: %s
%s  labels:
    nichp-research: "true"
spec:
  %s: %s
%s`, name, r.cfg.ns, annotations, field, o.network, bindings)

	r.logf("apply subnetport %s %s=%s bindings mac=%q ip=%q attachment_ref=%q", name, field, o.network, o.mac, o.ip, o.attachmentRef)

	return r.kubectl(ctx, "kubectl apply -f -", manifest)
}

// createSubnetPort creates a SubnetPort and waits for it to be ready.
func (r *runner) createSubnetPort(ctx context.Context, name string, o subnetPortOpts) (vpcPort, error) {
	start := time.Now()

	if out, err := r.applySubnetPort(ctx, name, o); err != nil {
		return vpcPort{}, fmt.Errorf("apply %s: %w: %s", name, err, out)
	}

	r.subnetPorts = append(r.subnetPorts, name)

	return r.waitSubnetPort(ctx, name, start, 2*time.Minute)
}

func (r *runner) waitSubnetPort(ctx context.Context, name string, start time.Time, timeout time.Duration) (vpcPort, error) {
	last := ""

	for time.Since(start) < timeout {
		sp, ok, err := r.getSubnetPort(ctx, name)
		if err == nil && ok {
			if s := sp.summary(); s != last {
				r.logf("[subnetport +%s] %s", time.Since(start).Round(time.Second), s)
				last = s
			}

			if ready, _ := sp.ready(); ready && sp.Status.Attachment.ID != "" && sp.Status.NetworkInterfaceConfig.LogicalSwitchUUID != "" {
				p := vpcPort{
					Name:     name,
					UID:      sp.Metadata.UID,
					AttachID: sp.Status.Attachment.ID,
					MAC:      strings.ToLower(sp.Status.NetworkInterfaceConfig.MACAddress),
					LS:       sp.Status.NetworkInterfaceConfig.LogicalSwitchUUID,
				}

				if a := sp.Status.NetworkInterfaceConfig.IPAddresses; len(a) > 0 {
					p.CIDR, p.Gateway = a[0].IPAddress, a[0].Gateway
				}

				if err := r.resolveVPCPortgroup(ctx, &p); err != nil {
					return p, err
				}

				r.logf("subnetport ready in %s: %s", time.Since(start).Round(time.Second), p)

				return p, nil
			}
		}

		time.Sleep(2 * time.Second)
	}

	return vpcPort{}, fmt.Errorf("timed out waiting for subnetport %s", name)
}

// deleteSubnetPort deletes a SubnetPort and reports how long it took to go
// away, or what still holds it.
func (r *runner) deleteSubnetPort(ctx context.Context, name string, wait time.Duration) {
	start := time.Now()
	out, err := r.kubectl(ctx, fmt.Sprintf("kubectl -n %s delete subnetport %s --wait=false", r.cfg.ns, name), "")
	r.logf("delete subnetport %s: %v %s", name, err, out)

	last := ""

	for time.Since(start) < wait {
		sp, ok, err := r.getSubnetPort(ctx, name)
		if err == nil && !ok {
			r.logf("subnetport %s gone after %s", name, time.Since(start).Round(time.Second))
			return
		}

		if err == nil {
			if s := sp.summary(); s != last {
				r.logf("[delete +%s] %s", time.Since(start).Round(time.Second), s)
				last = s
			}
		}

		time.Sleep(2 * time.Second)
	}

	r.logf("subnetport %s still present after %s", name, wait)
}

// resolveVPCPortgroup finds the DVPG whose logical switch is the port's, as
// getNetworkInterfaceBacking does for VM Operator.
func (r *runner) resolveVPCPortgroup(ctx context.Context, p *vpcPort) error {
	v, err := r.viewDVPGs(ctx)
	if err != nil {
		return err
	}

	for _, pg := range v {
		if pg.Config.LogicalSwitchUuid != p.LS {
			continue
		}

		p.PGKey = pg.Self.Value
		p.PGName = pg.Name
		p.SubnetID = pg.Config.SubnetId

		var dvs mo.DistributedVirtualSwitch
		if err := property.DefaultCollector(r.c.Client).RetrieveOne(ctx, *pg.Config.DistributedVirtualSwitch, []string{"uuid"}, &dvs); err != nil {
			return err
		}

		p.Switch = dvs.Uuid

		return nil
	}

	return fmt.Errorf("no DVPG for logical switch %s", p.LS)
}

func (r *runner) viewDVPGs(ctx context.Context) ([]mo.DistributedVirtualPortgroup, error) {
	cv, err := view.NewManager(r.c.Client).CreateContainerView(ctx, r.c.ServiceContent.RootFolder, []string{"DistributedVirtualPortgroup"}, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cv.Destroy(ctx) }()

	var pgs []mo.DistributedVirtualPortgroup
	err = cv.Retrieve(ctx, []string{"DistributedVirtualPortgroup"}, []string{"name", "config"}, &pgs)

	return pgs, err
}

// vpcCard builds a card the way VM Operator does for a VPC interface: a DVPG
// backing that names only the switch and portgroup, the attachment ID as the
// external ID, and the SubnetPort MAC as a manual MAC.
func vpcCard(kind string, p vpcPort, key int32, unit *int32, mac string) vimtypes.BaseVirtualDevice {
	backing := &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
		Port: vimtypes.DistributedVirtualSwitchPortConnection{SwitchUuid: p.Switch, PortgroupKey: p.PGKey},
	}

	if kind == "" {
		kind = "vmxnet3"
	}

	dev, err := object.EthernetCardTypes().CreateEthernetCard(kind, backing)
	if err != nil {
		panic(err)
	}

	card := dev.(vimtypes.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	card.Key = key
	card.UnitNumber = unit
	card.ExternalId = p.AttachID

	switch mac {
	case "generated":
		card.AddressType = string(vimtypes.VirtualEthernetCardMacTypeGenerated)
	case "":
		card.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
		card.MacAddress = p.MAC
	default:
		card.AddressType = string(vimtypes.VirtualEthernetCardMacTypeManual)
		card.MacAddress = mac
	}

	card.Connectable = &vimtypes.VirtualDeviceConnectInfo{Connected: true, StartConnected: true, AllowGuestControl: true}

	return dev
}

func addSpec(devs ...vimtypes.BaseVirtualDevice) vimtypes.VirtualMachineConfigSpec {
	var spec vimtypes.VirtualMachineConfigSpec

	for _, d := range devs {
		spec.DeviceChange = append(spec.DeviceChange, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd,
			Device:    d,
		})
	}

	return spec
}

func removeAddSpec(old, add vimtypes.BaseVirtualDevice) vimtypes.VirtualMachineConfigSpec {
	return vimtypes.VirtualMachineConfigSpec{DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove, Device: old},
		&vimtypes.VirtualDeviceConfigSpec{Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd, Device: add},
	}}
}

// setVPCBacking points the card at the port's subnet with a portgroup-only
// backing and the port's attachment ID. It omits the subnet ID, as VM
// Operator does when it changes a card's backing (devices.go, nsxt.go):
// the observed card carries the previous subnet's ID.
func setVPCBacking(c *vimtypes.VirtualEthernetCard, p vpcPort) {
	c.Backing = &vimtypes.VirtualEthernetCardDistributedVirtualPortBackingInfo{
		Port: vimtypes.DistributedVirtualSwitchPortConnection{SwitchUuid: p.Switch, PortgroupKey: p.PGKey},
	}
	c.ExternalId = p.AttachID
	c.SubnetId = ""
}

// vpcClone clones the base with no NICs and adds the given VPC cards while
// powered off.
func (r *runner) vpcClone(ctx context.Context, suffix string, cards ...vimtypes.BaseVirtualDevice) (*object.VirtualMachine, error) {
	vm, err := r.clone(ctx, suffix, nil)
	if err != nil {
		return nil, err
	}

	if len(cards) > 0 {
		r.reconfigure(ctx, vm, addSpec(cards...))
	}

	return vm, nil
}

// ---------------------------------------------------------------------------
// NSX.

func (r *runner) nsxGet(ctx context.Context, path string, out any) error {
	host := os.Getenv("NSX_HOST")
	if host == "" {
		return errors.New("NSX_HOST is not set")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+path, nil) //nolint:gosec // The NSX host is operator-supplied.
	if err != nil {
		return err
	}

	req.SetBasicAuth(os.Getenv("NSX_USER"), os.Getenv("NSX_PASS"))

	hc := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // Disposable testbed.
	}

	res, err := hc.Do(req) //nolint:gosec // The NSX host is operator-supplied.
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()

	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("NSX %s: %s: %s", path, res.Status, strings.TrimSpace(string(b)))
	}

	return json.Unmarshal(b, out)
}

type nsxBinding struct {
	Source  string `json:"source"`
	Binding struct {
		IP  string `json:"ip_address"`
		MAC string `json:"mac_address"`
	} `json:"binding"`
}

// nsxPort summarizes NSX's view of an attachment: the VPC subnet port that
// owns it, the realized attachment state, address bindings, and the VIFs
// (VNICs) bound to it.
func (r *runner) nsxPort(ctx context.Context, attachID string) string {
	if attachID == "" {
		return "no attachment"
	}

	var search struct {
		Results []struct {
			Path        string `json:"path"`
			DisplayName string `json:"display_name"`
			AdminState  string `json:"admin_state"`
		} `json:"results"`
	}

	q := url.QueryEscape("resource_type:VpcSubnetPort AND attachment.id:" + attachID)
	if err := r.nsxGet(ctx, "/policy/api/v1/search/query?query="+q, &search); err != nil {
		return "search error: " + err.Error()
	}

	var parts []string

	if len(search.Results) == 0 {
		parts = append(parts, "no NSX port")
	}

	for _, p := range search.Results {
		var st struct {
			Attachment struct {
				State     string `json:"state"`
				Attachers []struct {
					Entity string `json:"entity"`
				} `json:"attachers"`
			} `json:"attachment"`
			Realized   []nsxBinding `json:"realized_bindings"`
			Discovered []nsxBinding `json:"discovered_bindings"`
			Duplicate  []nsxBinding `json:"duplicate_bindings"`
		}

		s := fmt.Sprintf("port=%s admin=%s", p.DisplayName, p.AdminState)

		if err := r.nsxGet(ctx, "/policy/api/v1"+p.Path+"/state", &st); err != nil {
			s += " state-error=" + err.Error()
		} else {
			var att []string
			for _, a := range st.Attachment.Attachers {
				e := a.Entity
				if i := strings.LastIndex(e, "/"); i >= 0 {
					e = e[i+1:]
				}
				att = append(att, e)
			}

			b := func(bs []nsxBinding) string {
				out := make([]string, 0, len(bs))
				for _, x := range bs {
					out = append(out, fmt.Sprintf("%s:%s/%s", x.Source, x.Binding.IP, x.Binding.MAC))
				}
				return strings.Join(out, ",")
			}

			s += fmt.Sprintf(" attach=%s attachers=%v realized=[%s] discovered=[%s] duplicate=[%s]",
				st.Attachment.State, att, b(st.Realized), b(st.Discovered), b(st.Duplicate))
		}

		parts = append(parts, s)
	}

	var vifs struct {
		Results []struct {
			OwnerVM   string `json:"owner_vm_id"`
			DeviceKey string `json:"device_key"`
			MAC       string `json:"mac_address"`
		} `json:"results"`
	}

	if err := r.nsxGet(ctx, "/api/v1/fabric/vifs?lport_attachment_id="+attachID, &vifs); err != nil {
		parts = append(parts, "vif error: "+err.Error())
	} else {
		var vs []string
		for _, v := range vifs.Results {
			vs = append(vs, fmt.Sprintf("vm=%s key=%s mac=%s", v.OwnerVM, v.DeviceKey, v.MAC))
		}

		parts = append(parts, fmt.Sprintf("vifs=[%s]", strings.Join(vs, "; ")))
	}

	return strings.Join(parts, " ")
}

func (r *runner) logNSX(ctx context.Context, label string, ports ...vpcPort) {
	for _, p := range ports {
		r.logf("[%s] nsx %s (%s): %s", label, p.Name, p.AttachID, r.nsxPort(ctx, p.AttachID))
	}
}

// ---------------------------------------------------------------------------
// Guest helpers.

// ifByMAC returns the guest interface name with the MAC.
func (r *runner) ifByMAC(ctx context.Context, vm *object.VirtualMachine, mac string) string {
	out, _ := r.guestRun(ctx, vm, fmt.Sprintf(`for i in /sys/class/net/e*; do [ "$(cat $i/address)" = "%s" ] && basename $i; done; true`, strings.ToLower(mac)))
	return strings.TrimSpace(out)
}

// ping pings the target from the interface with the MAC and logs the result.
func (r *runner) ping(ctx context.Context, vm *object.VirtualMachine, label, mac, target string) bool {
	ifname := r.ifByMAC(ctx, vm, mac)
	if ifname == "" {
		r.logf("[%s] PING %s: no guest interface with MAC %s", label, target, mac)
		return false
	}

	out, err := r.guestRun(ctx, vm, fmt.Sprintf("ping -c 3 -W 1 -I %s %s >/dev/null 2>&1 && echo ok || echo fail; ip neigh show dev %s | head -3", ifname, target, ifname))
	ok := err == nil && strings.HasPrefix(out, "ok")
	r.logf("[%s] PING %s via %s (%s): %v | %s", label, target, ifname, mac, ok, strings.ReplaceAll(out, "\n", " ; "))

	return ok
}

// waitPing retries ping until it succeeds or the timeout passes.
func (r *runner) waitPing(ctx context.Context, vm *object.VirtualMachine, label, mac, target string, timeout time.Duration) (time.Duration, bool) {
	start := time.Now()

	for time.Since(start) < timeout {
		if r.ping(ctx, vm, label, mac, target) {
			return time.Since(start), true
		}

		time.Sleep(3 * time.Second)
	}

	return time.Since(start), false
}

// configureVPC writes a static address for the port keyed to the MAC the
// guest will see. The guest MAC is the hardware MAC, which may differ from
// the SubnetPort's.
func (r *runner) configureVPC(ctx context.Context, vm *object.VirtualMachine, guestMAC string, p vpcPort) {
	if err := r.setStaticIP(ctx, vm, strings.ToLower(guestMAC), p.CIDR); err != nil {
		r.logf("set static IP %s on %s: %v", p.CIDR, guestMAC, err)
	}
}

// waitGuestIf waits up to a minute for the guest to show an interface with
// the MAC.
func (r *runner) waitGuestIf(ctx context.Context, vm *object.VirtualMachine, mac string) (time.Duration, bool) {
	const timeout = time.Minute

	start := time.Now()

	for time.Since(start) < timeout {
		if r.ifByMAC(ctx, vm, mac) != "" {
			return time.Since(start), true
		}

		time.Sleep(2 * time.Second)
	}

	return time.Since(start), false
}

func hwMACByKey(o obs, key int32) string {
	return strings.ToLower(nicByKey(o, key).MAC)
}

func (r *runner) cleanupSubnetPorts(ctx context.Context) {
	for _, name := range r.subnetPorts {
		_, _ = r.kubectl(ctx, fmt.Sprintf("kubectl -n %s delete subnetport %s --ignore-not-found --wait=false", r.cfg.ns, name), "")
	}

	r.subnetPorts = nil
}
