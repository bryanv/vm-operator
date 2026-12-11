// Copyright (c) 2025 Broadcom. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package virtualmachine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	capiutil "sigs.k8s.io/cluster-api/util"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	netopv1alpha1 "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vpcv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"

	ncpv1alpha1 "github.com/vmware-tanzu/vm-operator/external/ncp/api/v1alpha1"

	vmopv1a2 "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha6"
	vmopv1common "github.com/vmware-tanzu/vm-operator/api/v1alpha6/common"
	"github.com/vmware-tanzu/vm-operator/test/e2e/framework"
	"github.com/vmware-tanzu/vm-operator/test/e2e/infrastructure/vsphere/vcenter"
	"github.com/vmware-tanzu/vm-operator/test/e2e/infrastructure/vsphere/wcp"
	"github.com/vmware-tanzu/vm-operator/test/e2e/manifestbuilders"
	"github.com/vmware-tanzu/vm-operator/test/e2e/utils"
	"github.com/vmware-tanzu/vm-operator/test/e2e/vmservice/common"
	e2eConfig "github.com/vmware-tanzu/vm-operator/test/e2e/vmservice/config"
	"github.com/vmware-tanzu/vm-operator/test/e2e/vmservice/consts"
	"github.com/vmware-tanzu/vm-operator/test/e2e/vmservice/lib/vmoperator"
	"github.com/vmware-tanzu/vm-operator/test/e2e/vmservice/skipper"
	"github.com/vmware-tanzu/vm-operator/test/e2e/vmservice/vmservice"
	"github.com/vmware-tanzu/vm-operator/test/e2e/wcpframework"
)

type VMNetworkSpecInput struct {
	SkipCleanup      bool
	Config           *e2eConfig.E2EConfig
	ClusterProxy     wcpframework.WCPClusterProxyInterface
	WCPClient        wcp.WorkloadManagementAPI
	ArtifactFolder   string
	WCPNamespaceName string
}

func VMNetworkSpec(ctx context.Context, inputGetter func() VMNetworkSpecInput) {
	const (
		specName = "vm-networking"
	)

	var (
		input            VMNetworkSpecInput
		config           *e2eConfig.E2EConfig
		clusterProxy     framework.ClusterProxyInterface
		svClusterClient  ctrlclient.Client
		clusterResources *e2eConfig.Resources
		vmName           string

		linuxVMIName string
	)

	BeforeEach(func() {
		input = inputGetter()
		Expect(input.Config).ToNot(BeNil(), "Invalid argument. input.E2EConfig can't be nil when calling %s spec", specName)
		Expect(input.Config.InfraConfig).ToNot(BeNil(), "Invalid argument. input.E2EConfig.InfraConfig can't be nil when calling %s spec", specName)
		skipper.SkipUnlessInfraIs(input.Config.InfraConfig.InfraName, consts.WCP)

		Expect(input.ClusterProxy).ToNot(BeNil(), "Invalid argument. input.SVClusterProxy can't be nil when calling %s spec", specName)
		Expect(input.WCPNamespaceName).ToNot(BeEmpty(), "Invalid argument. input.WCPNamespaceName can't be empty when calling %s spec", specName)
		Expect(os.MkdirAll(input.ArtifactFolder, 0755)).To(Succeed(), "Invalid argument. input.ArtifactFolder can't be created for %s spec", specName)

		config = input.Config
		clusterResources = config.InfraConfig.ManagementClusterConfig.Resources
		clusterProxy = input.ClusterProxy
		svClusterClient = clusterProxy.GetClient()
		cancelPodWatches := framework.WatchPodLogsAndEventsInNamespaces(ctx, []string{config.GetVariable("VMOPNamespace")}, clusterProxy.GetRESTConfig(), filepath.Join(input.ArtifactFolder, specName))
		DeferCleanup(cancelPodWatches)

		linuxImageDisplayName := vmservice.GetDefaultImageDisplayName(clusterResources)
		vmName = fmt.Sprintf("%s-%s", specName, capiutil.RandomString(4))

		linuxVMIName = vmoperator.WaitForVirtualMachineImageName(ctx, &config.Config, svClusterClient, input.WCPNamespaceName, linuxImageDisplayName)
	})

	It("honors requested NIC models on create and later addition",
		Label("core-functional", "experimental"), func() {
			caps := config.SupervisorCapabilities
			if !caps[consts.VMServiceClasslessVMCapabilityName] && !caps[consts.VMNetworkInterfaceUnitNumbersCapabilityName] {
				Skip("The VM CRD does not expose the NIC type")
			}
			By("Creating a powered-off VM with an E1000e")
			vm := &vmopv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1.VirtualMachinePowerStateOff,
					Network: &vmopv1.VirtualMachineNetworkSpec{
						Interfaces: []vmopv1.VirtualMachineNetworkInterfaceSpec{
							{Name: "eth0", Type: vmopv1.VirtualMachineNetworkInterfaceTypeE1000e},
						},
					},
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vm, input.SkipCleanup)
			Expect(vm.Spec.Network.Interfaces).To(HaveLen(1))
			Expect(vm.Spec.Network.Interfaces[0].Type).To(Equal(vmopv1.VirtualMachineNetworkInterfaceTypeE1000e))

			id := vmoperator.WaitForVirtualMachineMOID(ctx, config, svClusterClient, vm.Namespace, vm.Name)
			ref := types.ManagedObjectReference{Type: "VirtualMachine", Value: id}
			vcClient := vcenter.NewVimClientFromKubeconfigWithLogout(ctx, clusterProxy.GetKubeconfigPath())
			collector := property.DefaultCollector(vcClient)

			By("Checking that vCenter created an E1000e")
			Eventually(func(g Gomega) {
				cards, err := getEthCards(ctx, collector, ref)
				g.Expect(err).ToNot(HaveOccurred(), "read the initial NICs of %s", vmName)
				g.Expect(cards).To(ConsistOf(BeAssignableToTypeOf(&types.VirtualE1000e{})))
			}, config.GetIntervals("default", "wait-virtual-machine-creation")...).Should(Succeed())

			By("Adding an E1000 to the VM spec")
			// Admission can reject network changes until the schema upgrade completes.
			Eventually(func(g Gomega) {
				current, err := utils.GetVirtualMachine(ctx, svClusterClient, vm.Namespace, vm.Name)
				g.Expect(err).ToNot(HaveOccurred(), "get VM %s", vmName)
				network := current.Spec.Network
				g.Expect(network).ToNot(BeNil())
				if len(network.Interfaces) == 1 {
					patch := ctrlclient.MergeFrom(current.DeepCopy())
					network.Interfaces = append(network.Interfaces, vmopv1.VirtualMachineNetworkInterfaceSpec{
						Name: "eth1",
						Type: vmopv1.VirtualMachineNetworkInterfaceTypeE1000,
					})
					g.Expect(svClusterClient.Patch(ctx, current, patch)).To(Succeed(), "add E1000 to VM %s", vmName)
				}
				interfaces := current.Spec.Network.Interfaces
				g.Expect(interfaces).To(HaveLen(2))
				g.Expect(interfaces[0].Type).To(Equal(vmopv1.VirtualMachineNetworkInterfaceTypeE1000e))
				g.Expect(interfaces[1].Type).To(Equal(vmopv1.VirtualMachineNetworkInterfaceTypeE1000))
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed())

			By("Checking both NIC models in vCenter")
			Eventually(func(g Gomega) {
				cards, err := getEthCards(ctx, collector, ref)
				g.Expect(err).ToNot(HaveOccurred(), "read NICs of VM %s", vmName)
				g.Expect(cards).To(ConsistOf(
					BeAssignableToTypeOf(&types.VirtualE1000e{}),
					BeAssignableToTypeOf(&types.VirtualE1000{}),
				))
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed())
		})

	It("Should allow network interface to be added to VirtualMachine when mutability cap is enabled", Label("smoke"), func() {
		vmToCreate := &vmopv1a2.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: input.WCPNamespaceName,
				Name:      vmName,
			},
			Spec: vmopv1a2.VirtualMachineSpec{
				ImageName:    linuxVMIName,
				ClassName:    clusterResources.VMClassName,
				StorageClass: clusterResources.StorageClassName,
				PowerState:   vmopv1a2.VirtualMachinePowerStateOff,
			},
		}
		vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)

		vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoID := vmoperator.WaitForVirtualMachineMOID(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		// With classless VMs or NIC unit numbers enabled, the webhook denies
		// interface changes until the VM has been upgraded.
		vmoperator.WaitForVirtualMachineUpgraded(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoRef := types.ManagedObjectReference{Type: "VirtualMachine", Value: vmMoID}

		vCenterClient := vcenter.NewVimClientFromKubeconfigWithLogout(ctx, clusterProxy.GetKubeconfigPath())
		propCollector := property.DefaultCollector(vCenterClient)

		var vmMO mo.VirtualMachine
		Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
		ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
		Expect(ethCards).To(HaveLen(1), "VM config should have one EthernetCard")

		By("Add second network interface to VM Spec")

		Expect(vmoperator.PatchVirtualMachineWithRetry(ctx, svClusterClient, input.WCPNamespaceName, vmName,
			func(vm *vmopv1.VirtualMachine) error {
				if vm.Spec.Network == nil {
					return fmt.Errorf("VM should have a network spec")
				}

				// The patch may be retried against a freshly fetched VM, so
				// adding the interface has to be idempotent.
				for _, iface := range vm.Spec.Network.Interfaces {
					if iface.Name == "eth1" {
						return nil
					}
				}

				if len(vm.Spec.Network.Interfaces) != 1 {
					return fmt.Errorf("VM should have one network interface, got %d",
						len(vm.Spec.Network.Interfaces))
				}

				vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces,
					vmopv1.VirtualMachineNetworkInterfaceSpec{
						Name: "eth1",
					})
				return nil
			},
			ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed(),
			"failed to update VirtualMachine %s to add second network interface", vmName)

		By("Wait for VM to be reconfigured with second EthernetCard")
		Eventually(func(g Gomega) {
			g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
			ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
			g.Expect(ethCards).To(HaveLen(2), "VM should have two EthernetCards configured")
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VM reconfigured with second EthernetCard")

		By("Power on VM")
		vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

		By("Powered On VM should still have two EthernetCards configured")
		Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
		ethCards = object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
		Expect(ethCards).To(HaveLen(2), "VM config should have two EthernetCards")
	})

	It("Should allow network interface to be moved to a different subnet when mutability cap is enabled", Label("smoke"), func() {
		if !vmoperator.IsNetworkNsxtVPC(ctx, svClusterClient, config) {
			Skip("Test requires VPC networking environment to create SubnetSet")
		}

		subnetSetName := "custom-subnetset"

		By("Creating custom SubnetSet")
		Eventually(func(g Gomega) {
			subnetSet, err := manifestbuilders.DHCPSubnetOrSubnetSet(manifestbuilders.SubnetOrSubnetSet{
				Kind:      utils.SubnetSetKind,
				Name:      subnetSetName,
				Namespace: input.WCPNamespaceName,
			}, true)
			g.Expect(err).NotTo(HaveOccurred(), "failed to build SubnetSet")
			g.Expect(svClusterClient.Create(ctx, subnetSet)).To(Succeed(), "failed to create SubnetSet %s", subnetSetName)
		}, config.GetIntervals("default", "wait-subnet-creation")...).Should(Succeed(), "Timed out in creating SubnetSet")
		vmservice.VerifySubnetOrSubnetSetCreation(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)

		DeferCleanup(func() {
			vmoperator.DeleteSubnetOrSubnetSet(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)
			vmoperator.WaitForSubnetOrSubnetSetToBeDeleted(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)
		})

		vmToCreate := &vmopv1a2.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: input.WCPNamespaceName,
				Name:      vmName,
			},
			Spec: vmopv1a2.VirtualMachineSpec{
				ImageName:    linuxVMIName,
				ClassName:    clusterResources.VMClassName,
				StorageClass: clusterResources.StorageClassName,
				PowerState:   vmopv1a2.VirtualMachinePowerStateOff,
			},
		}
		vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)

		vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoID := vmoperator.WaitForVirtualMachineMOID(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		// With classless VMs or NIC unit numbers enabled, the webhook denies
		// interface changes until the VM has been upgraded.
		vmoperator.WaitForVirtualMachineUpgraded(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoRef := types.ManagedObjectReference{Type: "VirtualMachine", Value: vmMoID}

		vCenterClient := vcenter.NewVimClientFromKubeconfigWithLogout(ctx, clusterProxy.GetKubeconfigPath())
		propCollector := property.DefaultCollector(vCenterClient)

		var vmMO mo.VirtualMachine
		Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
		ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
		Expect(ethCards).To(HaveLen(1), "VM config should have one EthernetCard")

		By("Change network interface to a different subnet")

		Expect(vmoperator.PatchVirtualMachineWithRetry(ctx, svClusterClient, input.WCPNamespaceName, vmName,
			func(vm *vmopv1.VirtualMachine) error {
				if vm.Spec.Network == nil {
					return fmt.Errorf("VM should have a network spec")
				}
				if len(vm.Spec.Network.Interfaces) != 1 {
					return fmt.Errorf("VM should have one network interface, got %d",
						len(vm.Spec.Network.Interfaces))
				}

				// Change the network name to the custom SubnetSet
				vm.Spec.Network.Interfaces[0].Network.Name = subnetSetName
				vm.Spec.Network.Interfaces[0].Network.Kind = utils.SubnetSetKind
				vm.Spec.Network.Interfaces[0].Network.APIVersion = "crd.nsx.vmware.com/v1alpha1"

				return nil
			},
			ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed(),
			"failed to update VirtualMachine %s to change subnet", vmName)

		By("Wait for VM to be reconfigured with updated EthernetCard")
		Eventually(func(g Gomega) {
			g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
			ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
			g.Expect(ethCards).To(HaveLen(1), "VM should still have one EthernetCard configured")
			// We can add validation here to actually check the ethCard.  For now, just validate that
			// the reconfiguring the NIC to connect to a different network succeeds.
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VM reconfigured with updated EthernetCard")

		By("Power on VM")
		vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

		By("Powered On VM should still have one EthernetCard configured")
		Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
		ethCards = object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
		Expect(ethCards).To(HaveLen(1), "VM config should have one EthernetCard")
	})

	Context("External network interfaces", Label("experimental"), func() {
		var (
			adminClient   ctrlclient.Client
			propCollector *property.Collector
		)

		BeforeEach(func() {
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.BringYourOwnNetworkInterfaceCapabilityName)
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)

			// Only privileged users may set an interface's ExternalRef.
			adminProxy, err := input.ClusterProxy.(*common.VMServiceClusterProxy).NewAdminClusterProxy(ctx)
			Expect(err).ToNot(HaveOccurred(), "failed to create admin cluster proxy")
			DeferCleanup(adminProxy.Dispose)
			adminClient, err = adminProxy.GetAdminClient()
			Expect(err).ToNot(HaveOccurred(), "failed to get admin client")

			vCenterClient := vcenter.NewVimClientFromKubeconfigWithLogout(ctx, clusterProxy.GetKubeconfigPath())
			propCollector = property.DefaultCollector(vCenterClient)
		})

		// createExternalNetIf has a privileged user create a network interface
		// CR that is not owned by any VM. Call it before creating the VM that
		// references the CR, so the VM is deleted first during cleanup.
		createExternalNetIf := func(suffix string) (ctrlclient.Object, *vmopv1common.LocalObjectRef) {
			GinkgoHelper()

			netIf, ref := newExternalNetworkInterface(ctx, config, svClusterClient, input.WCPNamespaceName, vmName+"-"+suffix)
			DeferCleanup(func(ctx context.Context) {
				Expect(ctrlclient.IgnoreNotFound(adminClient.Delete(ctx, netIf))).To(Succeed(),
					"failed to delete external network interface %s", netIf.GetName())
			})
			Expect(adminClient.Create(ctx, netIf)).To(Succeed(), "failed to create external network interface %s", netIf.GetName())

			return netIf, ref
		}

		// createVM has a privileged user create a VM with the given interfaces.
		// It does not wait for the VM to be created in vCenter.
		createVM := func(
			interfaces []vmopv1.VirtualMachineNetworkInterfaceSpec,
			powerState vmopv1.VirtualMachinePowerState) {

			GinkgoHelper()

			vm := &vmopv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   powerState,
					Network: &vmopv1.VirtualMachineNetworkSpec{
						Interfaces: interfaces,
					},
				},
			}
			Expect(adminClient.Create(ctx, vm)).To(Succeed(), "failed to create VirtualMachine %s", vmName)
			vmoperator.DeferCleanupVirtualMachine(config, svClusterClient, clusterProxy.GetKubeconfigPath(),
				input.WCPNamespaceName, vmName, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		}

		// createVMWithExternalInterface creates a VM with one managed interface,
		// then has a privileged user add a second, external interface.
		createVMWithExternalInterface := func() (types.ManagedObjectReference, ctrlclient.Object) {
			GinkgoHelper()

			netIf, ref := createExternalNetIf("external")

			createVM(
				[]vmopv1.VirtualMachineNetworkInterfaceSpec{
					{
						Name: "eth0",
					},
				},
				vmopv1.VirtualMachinePowerStateOff)

			moRef := vmoperator.WaitForVirtualMachineMoRef(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachineUpgraded(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			expectEthCards(ctx, config, propCollector, moRef, false)

			By("Add external network interface to VM Spec as a privileged user")
			Expect(vmoperator.PatchVirtualMachineWithRetry(ctx, adminClient, input.WCPNamespaceName, vmName,
				func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil {
						return fmt.Errorf("VM should have a network spec")
					}

					// The patch may be retried against a freshly fetched VM,
					// so the interface must not be added twice.
					for _, iface := range vm.Spec.Network.Interfaces {
						if iface.Name == "eth1" ||
							(iface.ExternalRef != nil && ref != nil && *iface.ExternalRef == *ref) {
							return nil
						}
					}

					vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces,
						vmopv1.VirtualMachineNetworkInterfaceSpec{
							Name:        "eth1",
							ExternalRef: ref,
						},
					)
					return nil
				},
				ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed(),
				"failed to add external network interface to VirtualMachine %s", vmName)

			By("Second EthernetCard should be backed by the external network interface, not a new managed one")
			expectEthCardsBackedByExternal(ctx, config, svClusterClient, propCollector, moRef,
				input.WCPNamespaceName, vmName, 2, netIf)
			expectExternalInterfaceAssociated(ctx, config, svClusterClient, netIf, vmName, "eth1")

			return moRef, netIf
		}

		It("Should create a VirtualMachine with mixed interfaces once its external network interfaces exist", func() {
			// The first external interface does not exist when the VM is created.
			missingNetIf, missingRef := newExternalNetworkInterface(ctx, config, svClusterClient, input.WCPNamespaceName, vmName+"-external1")
			DeferCleanup(func(ctx context.Context) {
				Expect(ctrlclient.IgnoreNotFound(adminClient.Delete(ctx, missingNetIf))).To(Succeed(),
					"failed to delete external network interface %s", missingNetIf.GetName())
			})
			readyNetIf, readyRef := createExternalNetIf("external2")

			createVM(
				[]vmopv1.VirtualMachineNetworkInterfaceSpec{
					{
						Name: "eth0",
					},
					{
						Name:        "eth1",
						ExternalRef: missingRef,
					},
					{
						Name:        "eth2",
						ExternalRef: readyRef,
					},
				},
				vmopv1.VirtualMachinePowerStateOff)

			By("VM should report its network is not ready while an external network interface is missing")
			vmoperator.WaitOnVirtualMachineCondition(ctx, config, svClusterClient, input.WCPNamespaceName, vmName,
				metav1.Condition{
					Type:   vmopv1.VirtualMachineConditionNetworkReady,
					Status: metav1.ConditionFalse,
					Reason: "NotReady",
				})
			vm, err := utils.GetVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName)
			Expect(err).ToNot(HaveOccurred(), "failed to get VirtualMachine %s", vmName)
			Expect(vm.Status.UniqueID).To(BeEmpty(), "VM should not be created without its external network interface")

			By("Create the missing external network interface without editing the VM")
			Expect(adminClient.Create(ctx, missingNetIf)).To(Succeed(), "failed to create external network interface %s", missingNetIf.GetName())

			By("VM should recover and be created with three EthernetCards")
			moRef := vmoperator.WaitForVirtualMachineMoRef(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitOnVirtualMachineCondition(ctx, config, svClusterClient, input.WCPNamespaceName, vmName,
				metav1.Condition{
					Type:   vmopv1.VirtualMachineConditionNetworkReady,
					Status: metav1.ConditionTrue,
				})

			By("EthernetCards should be backed by the external network interfaces, with only eth0 managed")
			expectEthCardsBackedByExternal(ctx, config, svClusterClient, propCollector, moRef,
				input.WCPNamespaceName, vmName, 3, missingNetIf, readyNetIf)
			expectExternalInterfaceAssociated(ctx, config, svClusterClient, missingNetIf, vmName, "eth1")
			expectExternalInterfaceAssociated(ctx, config, svClusterClient, readyNetIf, vmName, "eth2")

			By("Delete VM")
			vmoperator.DeleteVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("External network interfaces should still exist, unchanged")
			expectExternalInterfaceReleased(ctx, config, svClusterClient, missingNetIf)
			expectExternalInterfaceReleased(ctx, config, svClusterClient, readyNetIf)
		})

		It("Should power on and power cycle a VirtualMachine with an external network interface", func() {
			netIf, ref := createExternalNetIf("external")

			createVM(
				[]vmopv1.VirtualMachineNetworkInterfaceSpec{
					{
						Name:        "eth0",
						ExternalRef: ref,
					},
				},
				vmopv1.VirtualMachinePowerStateOn)
			moRef := vmoperator.WaitForVirtualMachineMoRef(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("VM should power on with a connected EthernetCard backed by the external network interface")
			vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
			vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			expectEthCards(ctx, config, propCollector, moRef, true)
			expectEthCardsBackedByExternal(ctx, config, svClusterClient, propCollector, moRef,
				input.WCPNamespaceName, vmName, 1, netIf)
			expectExternalInterfaceAssociated(ctx, config, svClusterClient, netIf, vmName, "eth0")

			By("Power off VM")
			vmoperator.PowerOffVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("External network interface should remain associated while powered off")
			expectEthCards(ctx, config, propCollector, moRef, false)
			expectExternalInterfaceAssociated(ctx, config, svClusterClient, netIf, vmName, "eth0")

			By("Power on VM again")
			vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			expectEthCards(ctx, config, propCollector, moRef, true)
			expectExternalInterfaceAssociated(ctx, config, svClusterClient, netIf, vmName, "eth0")
		})

		It("Should allow an external network interface to be added to and removed from a VirtualMachine", func() {
			moRef, netIf := createVMWithExternalInterface()

			By("Remove external network interface from VM Spec")
			Expect(vmoperator.PatchVirtualMachineWithRetry(ctx, svClusterClient, input.WCPNamespaceName, vmName,
				func(vm *vmopv1.VirtualMachine) error {
					// The patch may be retried against a freshly fetched VM, so a
					// removal that already committed must be a no-op.
					if vm.Spec.Network == nil {
						return fmt.Errorf("VM should have a network spec")
					}
					if len(vm.Spec.Network.Interfaces) == 1 && vm.Spec.Network.Interfaces[0].Name == "eth0" {
						return nil
					}
					if len(vm.Spec.Network.Interfaces) != 2 {
						return fmt.Errorf("VM should have two network interfaces, got %d", len(vm.Spec.Network.Interfaces))
					}
					vm.Spec.Network.Interfaces = vm.Spec.Network.Interfaces[:1]
					return nil
				},
				ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed(),
				"failed to remove external network interface from VirtualMachine %s", vmName)

			By("VM should be reconfigured with one EthernetCard")
			expectEthCards(ctx, config, propCollector, moRef, false)

			By("External network interface should still exist and no longer be associated with the VM")
			expectExternalInterfaceReleased(ctx, config, svClusterClient, netIf)

			By("Delete VM")
			vmoperator.DeleteVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("External network interface should still exist after the VM is deleted")
			expectExternalInterfaceReleased(ctx, config, svClusterClient, netIf)
		})

		It("Should release an external network interface when the VirtualMachine is deleted", func() {
			_, netIf := createVMWithExternalInterface()

			By("Delete VM while it still references the external network interface")
			vmoperator.DeleteVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("External network interface should still exist and no longer be associated with the VM")
			expectExternalInterfaceReleased(ctx, config, svClusterClient, netIf)
		})

		It("Should not allow a non-privileged user to set an external network interface", func() {
			vm := &vmopv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1.VirtualMachinePowerStateOff,
					Network: &vmopv1.VirtualMachineNetworkSpec{
						Interfaces: []vmopv1.VirtualMachineNetworkInterfaceSpec{
							{Name: "eth0"},
						},
					},
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vm, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			// The webhook rejects the reference before the CR needs to exist.
			_, externalRef := newExternalNetworkInterface(ctx, config, svClusterClient, input.WCPNamespaceName, vmName+"-external")

			Eventually(func() error {
				return vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName,
					func(vm *vmopv1.VirtualMachine) error {
						if vm.Spec.Network == nil {
							return fmt.Errorf("VM should have a network spec")
						}
						vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces,
							vmopv1.VirtualMachineNetworkInterfaceSpec{Name: "eth1", ExternalRef: externalRef})
						return nil
					},
					ctrlclient.MergeFromWithOptimisticLock{})
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(
				MatchError(ContainSubstring("only privileged users may set an external network interface")),
				"non-privileged user should not be able to set an external network interface")
		})
	})

	// Spec 021 T018: status, boot options, and device reconciliation share one
	// mapping between network interfaces and Ethernet cards. Two interfaces on
	// the same network cannot be told apart by their backing, so this checks
	// that each guest-reported status entry names a distinct interface and
	// points at a distinct card whose MAC address it reports.
	It("Should name each network interface status after the Ethernet card it is matched to", Label("experimental"), func() {
		skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)

		vmToCreate := &vmopv1a2.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: input.WCPNamespaceName,
				Name:      vmName,
			},
			Spec: vmopv1a2.VirtualMachineSpec{
				ImageName:    linuxVMIName,
				ClassName:    clusterResources.VMClassName,
				StorageClass: clusterResources.StorageClassName,
				PowerState:   vmopv1a2.VirtualMachinePowerStateOff,
			},
		}
		vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)

		vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmoperator.WaitForVirtualMachineMOID(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoID := vmoperator.GetVirtualMachineMOID(ctx, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoRef := types.ManagedObjectReference{Type: "VirtualMachine", Value: vmMoID}

		vCenterClient := vcenter.NewVimClientFromKubeconfig(ctx, clusterProxy.GetKubeconfigPath())
		propCollector := property.DefaultCollector(vCenterClient)

		By("Add a second network interface on the same network")

		key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}
		Eventually(func(g Gomega) {
			vm := &vmopv1.VirtualMachine{}
			g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
			g.Expect(vm.Spec.Network).ToNot(BeNil())
			g.Expect(vm.Spec.Network.Interfaces).To(HaveLen(1))

			eth1 := *vm.Spec.Network.Interfaces[0].DeepCopy()
			eth1.Name = "eth1"
			// The copy carries eth0's MAC address and the unit number the
			// schema-upgrade backfill recorded, which admission would reject
			// as duplicates. Let vSphere and admission assign them.
			eth1.MACAddr = ""
			eth1.UnitNumber = nil
			vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, eth1)
			g.Expect(svClusterClient.Update(ctx, vm)).To(Succeed())
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out updating VirtualMachine %s to add second network interface", vmName)

		By("Wait for VM to be reconfigured with second EthernetCard")
		var vmMO mo.VirtualMachine
		Eventually(func(g Gomega) {
			g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
			ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
			g.Expect(ethCards).To(HaveLen(2), "VM should have two EthernetCards configured")
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VM reconfigured with second EthernetCard")

		By("Power on VM")
		vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

		By("Each status interface names a distinct interface and the card whose MAC address it reports")
		Eventually(func(g Gomega) {
			g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
			macByKey := map[int32]string{}
			for _, dev := range object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil)) {
				ethCard := dev.(types.BaseVirtualEthernetCard).GetVirtualEthernetCard()
				macByKey[ethCard.Key] = ethCard.MacAddress
			}
			g.Expect(macByKey).To(HaveLen(2))

			vm := &vmopv1.VirtualMachine{}
			g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
			g.Expect(vm.Status.Network).ToNot(BeNil())

			keyByName := map[string]int32{}
			for _, iface := range vm.Status.Network.Interfaces {
				if iface.DeviceKey < 0 {
					continue
				}
				mac, ok := macByKey[iface.DeviceKey]
				g.Expect(ok).To(BeTrue(), "status interface %q has device key %d, which is not an EthernetCard", iface.Name, iface.DeviceKey)
				g.Expect(iface.IP).ToNot(BeNil())
				g.Expect(strings.EqualFold(iface.IP.MACAddr, mac)).To(BeTrue(),
					"status interface %q reports MAC %q but its device %d has MAC %q", iface.Name, iface.IP.MACAddr, iface.DeviceKey, mac)
				g.Expect(keyByName).ToNot(HaveKey(iface.Name), "status interface name %q is used twice", iface.Name)
				keyByName[iface.Name] = iface.DeviceKey
			}
			g.Expect(keyByName).To(HaveLen(2))
			g.Expect(keyByName).To(HaveKey(vm.Spec.Network.Interfaces[0].Name))
			g.Expect(keyByName).To(HaveKey("eth1"))
			g.Expect(keyByName[vm.Spec.Network.Interfaces[0].Name]).ToNot(Equal(keyByName["eth1"]))
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VM status interfaces named after their EthernetCards")
	})

	// Spec 021 T020 (G2): an interface whose provider resource cannot become
	// ready is data, not a reconcile failure. A running VM stays running and
	// can still be powered off, VirtualMachineNetworkReady names the
	// interface, and only the transition from powered off to powered on is
	// blocked until the interface is ready or removed.
	It("Should power off but not power on a VM with a pending network interface", Label("experimental"), func() {
		skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)

		const pendingInterfaceName = "ethpending"
		missingNetworkName := fmt.Sprintf("%s-missing-%s", specName, capiutil.RandomString(4))

		vmToCreate := &vmopv1a2.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: input.WCPNamespaceName,
				Name:      vmName,
			},
			Spec: vmopv1a2.VirtualMachineSpec{
				ImageName:    linuxVMIName,
				ClassName:    clusterResources.VMClassName,
				StorageClass: clusterResources.StorageClassName,
				PowerState:   vmopv1a2.VirtualMachinePowerStateOn,
			},
		}
		vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
		vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)

		key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}

		By("Add a network interface whose network does not exist")
		Eventually(func(g Gomega) {
			g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
				if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 || vm.Spec.Network.Interfaces[0].Network == nil {
					return fmt.Errorf("expected one network interface with a network, got %+v", vm.Spec.Network)
				}
				pending := *vm.Spec.Network.Interfaces[0].DeepCopy()
				pending.Name = pendingInterfaceName
				// The same provider type as the first interface, so its
				// provider resource is created, but it never becomes ready.
				pending.Network.Name = missingNetworkName
				pending.MACAddr = ""
				pending.UnitNumber = nil
				vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, pending)
				return nil
			}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out adding the pending network interface to VirtualMachine %s", vmName)

		By("The VM stays running and reports the pending interface")
		Eventually(func(g Gomega) {
			vm := &vmopv1.VirtualMachine{}
			g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
			g.Expect(vm.Status.PowerState).To(Equal(vmopv1.VirtualMachinePowerStateOn))
			c := meta.FindStatusCondition(vm.Status.Conditions, vmopv1.VirtualMachineConditionNetworkReady)
			g.Expect(c).ToNot(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Message).To(ContainSubstring(pendingInterfaceName))
		}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report its pending network interface", vmName)

		By("Power off the VM while the interface is pending")
		vmoperator.PowerOffVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

		By("Power on stays blocked while the interface is pending")
		vmoperator.UpdateVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
		Consistently(func(g Gomega) {
			vm := &vmopv1.VirtualMachine{}
			g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
			g.Expect(vm.Status.PowerState).To(Equal(vmopv1.VirtualMachinePowerStateOff))
			c := meta.FindStatusCondition(vm.Status.Conditions, vmopv1.VirtualMachineConditionNetworkReady)
			g.Expect(c).ToNot(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Message).To(ContainSubstring(pendingInterfaceName))
		}, config.GetIntervals("default", "consistent-virtual-machine-condition")...).Should(Succeed(), "VirtualMachine %s powered on with a pending network interface", vmName)

		By("Remove the pending interface")
		Eventually(func(g Gomega) {
			g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
				if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 2 {
					return fmt.Errorf("expected two network interfaces, got %+v", vm.Spec.Network)
				}
				vm.Spec.Network.Interfaces = vm.Spec.Network.Interfaces[:1]
				return nil
			}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out removing the pending network interface from VirtualMachine %s", vmName)

		By("The VM powers on once its network is ready")
		vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
		Eventually(func(g Gomega) {
			vm := &vmopv1.VirtualMachine{}
			g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
			c := meta.FindStatusCondition(vm.Status.Conditions, vmopv1.VirtualMachineConditionNetworkReady)
			g.Expect(c).ToNot(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
		}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s network is not ready", vmName)
	})

	// Spec 021 T021 (G8): a provider resource that no interface references
	// any longer is retired once the VM's hardware no longer uses its
	// attachment, while the resources of the remaining interfaces are kept.
	It("Should delete the provider resource of a removed network interface once its Ethernet card is gone", Label("experimental"), func() {
		skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)

		const addedInterfaceName = "eth1"

		vmToCreate := &vmopv1a2.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: input.WCPNamespaceName,
				Name:      vmName,
			},
			Spec: vmopv1a2.VirtualMachineSpec{
				ImageName:    linuxVMIName,
				ClassName:    clusterResources.VMClassName,
				StorageClass: clusterResources.StorageClassName,
				PowerState:   vmopv1a2.VirtualMachinePowerStateOff,
			},
		}
		vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
		vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmoperator.WaitForVirtualMachineMOID(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoID := vmoperator.GetVirtualMachineMOID(ctx, svClusterClient, input.WCPNamespaceName, vmName)
		vmMoRef := types.ManagedObjectReference{Type: "VirtualMachine", Value: vmMoID}

		vCenterClient := vcenter.NewVimClientFromKubeconfig(ctx, clusterProxy.GetKubeconfigPath())
		propCollector := property.DefaultCollector(vCenterClient)

		By("The first network interface has one provider resource")
		var firstResources map[string]k8stypes.UID
		Eventually(func(g Gomega) {
			var err error
			firstResources, err = ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(firstResources).To(HaveLen(1))
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VirtualMachine %s does not have one network provider resource", vmName)

		By("Add a second network interface on the same network")
		Eventually(func(g Gomega) {
			g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
				if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 {
					return fmt.Errorf("expected one network interface, got %+v", vm.Spec.Network)
				}
				added := *vm.Spec.Network.Interfaces[0].DeepCopy()
				added.Name = addedInterfaceName
				added.MACAddr = ""
				added.UnitNumber = nil
				vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, added)
				return nil
			}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out adding a network interface to VirtualMachine %s", vmName)

		By("Wait for the second EthernetCard and provider resource")
		var addedResources map[string]k8stypes.UID
		Eventually(func(g Gomega) {
			var vmMO mo.VirtualMachine
			g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
			ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
			g.Expect(ethCards).To(HaveLen(2), "VM should have two EthernetCards configured")

			resources, err := ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(resources).To(HaveLen(2))
			addedResources = map[string]k8stypes.UID{}
			for name, uid := range resources {
				if _, ok := firstResources[name]; !ok {
					addedResources[name] = uid
				}
			}
			g.Expect(addedResources).To(HaveLen(1))
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VirtualMachine %s was not reconfigured with a second network interface", vmName)

		By("Power on the VM")
		vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

		By("Power off the VM and remove the second network interface")
		vmoperator.PowerOffVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
		Eventually(func(g Gomega) {
			g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
				if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 2 {
					return fmt.Errorf("expected two network interfaces, got %+v", vm.Spec.Network)
				}
				vm.Spec.Network.Interfaces = vm.Spec.Network.Interfaces[:1]
				return nil
			}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out removing a network interface from VirtualMachine %s", vmName)

		By("Power on the VM")
		vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

		By("The removed interface's provider resource is deleted and the remaining one is kept")
		Eventually(func(g Gomega) {
			var vmMO mo.VirtualMachine
			g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config"}, &vmMO)).To(Succeed())
			ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
			g.Expect(ethCards).To(HaveLen(1), "VM should have one EthernetCard configured")

			resources, err := ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(resources).To(Equal(firstResources))
		}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "VirtualMachine %s still has the provider resource of its removed network interface", vmName)
	})

	// Spec 021 T024: with network hot plug, every desired interface has a
	// status entry as soon as it is desired. A pending interface's entry has
	// no observed device key or hardware and reports HardwareReady=False,
	// while the ready interface reports its observed hardware without
	// depending on VMware Tools.
	Context("Spec-first network interface status", func() {
		It("Should report a status entry for a pending network interface immediately", Label("experimental"), func() {
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.NetworkHotPlugCapabilityName)

			const pendingInterfaceName = "ethpending"
			missingNetworkName := fmt.Sprintf("%s-missing-%s", specName, capiutil.RandomString(4))

			vmToCreate := &vmopv1a2.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1a2.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1a2.VirtualMachinePowerStateOn,
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)

			key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}

			var firstInterfaceName string
			By("Add a network interface whose network does not exist")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 || vm.Spec.Network.Interfaces[0].Network == nil {
						return fmt.Errorf("expected one network interface with a network, got %+v", vm.Spec.Network)
					}
					firstInterfaceName = vm.Spec.Network.Interfaces[0].Name
					pending := *vm.Spec.Network.Interfaces[0].DeepCopy()
					pending.Name = pendingInterfaceName
					// The same provider type as the first interface, so its
					// provider resource is created, but it never becomes ready.
					pending.Network.Name = missingNetworkName
					pending.MACAddr = ""
					pending.UnitNumber = nil
					vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, pending)
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out adding the pending network interface to VirtualMachine %s", vmName)

			By("Both interfaces have status entries, and the pending one has no hardware")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())

				ifaces := vm.Status.Network.Interfaces
				g.Expect(len(ifaces)).To(BeNumerically(">=", 2))
				g.Expect(ifaces[0].Name).To(Equal(firstInterfaceName))
				g.Expect(ifaces[1].Name).To(Equal(pendingInterfaceName))

				ready := ifaces[0]
				g.Expect(ready.DeviceKey).ToNot(BeZero())
				g.Expect(ready.Hardware).ToNot(BeNil())
				g.Expect(ready.Hardware.MACAddress).ToNot(BeEmpty())
				c := meta.FindStatusCondition(ready.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady)
				g.Expect(c).ToNot(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionTrue))

				pending := ifaces[1]
				g.Expect(pending.DeviceKey).To(BeZero())
				g.Expect(pending.UnitNumber).To(BeNil())
				g.Expect(pending.Hardware).To(BeNil())
				g.Expect(pending.IP).To(BeNil())
				c = meta.FindStatusCondition(pending.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionHardwareReady)
				g.Expect(c).ToNot(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(c.Reason).To(Equal(vmopv1.VirtualMachineNetworkInterfaceDeviceNotPresentReason))
				c = meta.FindStatusCondition(pending.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionReady)
				g.Expect(c).ToNot(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionFalse))

				// Spec 021 T025: the pending interface's ProviderReady
				// condition names it, and status.network.config describes
				// only the interfaces whose configuration is settled.
				c = meta.FindStatusCondition(pending.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionProviderReady)
				g.Expect(c).ToNot(BeNil())
				g.Expect(c.Status).ToNot(Equal(metav1.ConditionTrue))
				g.Expect(c.Message).To(ContainSubstring(pendingInterfaceName))
				if cfg := vm.Status.Network.Config; cfg != nil {
					for _, ic := range cfg.Interfaces {
						g.Expect(ic.Name).ToNot(Equal(pendingInterfaceName),
							"status.network.config describes the pending interface")
					}
				}
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report a status entry for its pending network interface", vmName)
		})

		// Spec 021 T033: with network hot plug, adding or removing an
		// interface of a running VM whose guest supports PCI hot plug is
		// applied live, without a power cycle, and leaves the other
		// adapter's identity unchanged. Status reports the removed adapter
		// only until it is gone (T025).
		It("Should add and remove a network interface of a running VM without a power cycle", Label("experimental"), func() {
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.NetworkHotPlugCapabilityName)

			const addedInterfaceName = "eth1"

			vmToCreate := &vmopv1a2.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1a2.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1a2.VirtualMachinePowerStateOn,
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
			vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}
			vmMoRef := types.ManagedObjectReference{
				Type:  "VirtualMachine",
				Value: vmoperator.GetVirtualMachineMOID(ctx, svClusterClient, input.WCPNamespaceName, vmName),
			}
			propCollector := property.DefaultCollector(vcenter.NewVimClientFromKubeconfig(ctx, clusterProxy.GetKubeconfigPath()))
			bootTime := runningVMBootTime(ctx, propCollector, vmMoRef)

			var (
				firstName string
				firstKey  int32
				firstMAC  string
			)
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())
				g.Expect(vm.Status.Network.Interfaces).To(HaveLen(1))
				s := vm.Status.Network.Interfaces[0]
				g.Expect(s.Hardware).ToNot(BeNil())
				firstName, firstKey, firstMAC = s.Name, s.DeviceKey, s.Hardware.MACAddress
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report its network interface", vmName)

			By("Add a second network interface on the same network while the VM is running")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 {
						return fmt.Errorf("expected one network interface, got %+v", vm.Spec.Network)
					}
					added := *vm.Spec.Network.Interfaces[0].DeepCopy()
					added.Name = addedInterfaceName
					added.MACAddr = ""
					added.UnitNumber = nil
					vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, added)
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out adding a network interface to VirtualMachine %s", vmName)

			By("The interface is added live and is Ready")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.PowerState).To(Equal(vmopv1.VirtualMachinePowerStateOn))
				g.Expect(vm.Status.Network).ToNot(BeNil())
				s := networkInterfaceStatus(vm, addedInterfaceName)
				g.Expect(s).ToNot(BeNil())
				g.Expect(s.Hardware).ToNot(BeNil())
				g.Expect(s.Hardware.Connected).To(HaveValue(BeTrue()))
				c := meta.FindStatusCondition(s.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionReady)
				g.Expect(c).ToNot(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
				expectInterfaceUnchanged(g, vm, firstName, firstKey, firstMAC)
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s added interface is not Ready", vmName)
			Expect(runningVMBootTime(ctx, propCollector, vmMoRef)).To(Equal(bootTime), "the VM was power-cycled")

			By("Repeated reconciliation changes nothing")
			var addedKey int32
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				s := networkInterfaceStatus(vm, addedInterfaceName)
				g.Expect(s).ToNot(BeNil())
				addedKey = s.DeviceKey
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed())
			Consistently(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())
				g.Expect(vm.Status.Network.Interfaces).To(HaveLen(2))
				s := networkInterfaceStatus(vm, addedInterfaceName)
				g.Expect(s).ToNot(BeNil())
				g.Expect(s.DeviceKey).To(Equal(addedKey))
				expectInterfaceUnchanged(g, vm, firstName, firstKey, firstMAC)
			}, config.GetIntervals("default", "consistent-virtual-machine-condition")...).Should(Succeed(), "VirtualMachine %s network interfaces changed again", vmName)

			By("Remove the added interface while the VM is running")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 2 {
						return fmt.Errorf("expected two network interfaces, got %+v", vm.Spec.Network)
					}
					vm.Spec.Network.Interfaces = vm.Spec.Network.Interfaces[:1]
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out removing a network interface from VirtualMachine %s", vmName)

			By("The adapter is removed live and its status entry and the cleanup condition are gone")
			Eventually(func(g Gomega) {
				var vmMO mo.VirtualMachine
				g.Expect(propCollector.RetrieveOne(ctx, vmMoRef, []string{"config.hardware.device"}, &vmMO)).To(Succeed())
				ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
				g.Expect(ethCards).To(HaveLen(1), "VM should have one EthernetCard configured")

				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.PowerState).To(Equal(vmopv1.VirtualMachinePowerStateOn))
				g.Expect(vm.Status.Network).ToNot(BeNil())
				for _, s := range vm.Status.Network.Interfaces {
					g.Expect(s.Name).ToNot(BeEmpty(), "unexpected status entry for an unowned adapter %d", s.DeviceKey)
				}
				g.Expect(meta.FindStatusCondition(vm.Status.Conditions, vmopv1.VirtualMachineConditionNetworkResourcesCleanedUp)).To(BeNil())
				expectInterfaceUnchanged(g, vm, firstName, firstKey, firstMAC)
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s still has its removed adapter", vmName)
			Expect(runningVMBootTime(ctx, propCollector, vmMoRef)).To(Equal(bootTime), "the VM was power-cycled")
		})

		// Spec 021 T037: with network hot plug, an adapter whose type
		// differs from an explicit spec.type is replaced at the same unit
		// number. VMXNET3 and E1000e are replaced live, without a power
		// cycle, on a guest that supports PCI hot plug and both types.
		// Clearing the type afterward keeps the replaced adapter.
		It("Should replace the adapter of a running VM when its type changes", Label("experimental"), func() {
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.NetworkHotPlugCapabilityName)

			vmToCreate := &vmopv1a2.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1a2.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1a2.VirtualMachinePowerStateOn,
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
			vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}
			vmMoRef := types.ManagedObjectReference{
				Type:  "VirtualMachine",
				Value: vmoperator.GetVirtualMachineMOID(ctx, svClusterClient, input.WCPNamespaceName, vmName),
			}
			propCollector := property.DefaultCollector(vcenter.NewVimClientFromKubeconfig(ctx, clusterProxy.GetKubeconfigPath()))
			bootTime := runningVMBootTime(ctx, propCollector, vmMoRef)

			oldCard := onlyEthernetCard(Default, ctx, propCollector, vmMoRef)
			oldUnit := oldCard.GetVirtualDevice().UnitNumber
			Expect(oldUnit).ToNot(BeNil(), "the VM's adapter has no unit number")

			// Change to the other type of the pair research R14 validated.
			var (
				newType     vmopv1.VirtualMachineNetworkInterfaceType
				newCardType types.BaseVirtualDevice
			)
			switch oldCard.(type) {
			case *types.VirtualVmxnet3:
				newType, newCardType = vmopv1.VirtualMachineNetworkInterfaceTypeE1000e, &types.VirtualE1000e{}
			case *types.VirtualE1000e:
				newType, newCardType = vmopv1.VirtualMachineNetworkInterfaceTypeVMXNet3, &types.VirtualVmxnet3{}
			default:
				Skip(fmt.Sprintf("Test requires a VMXNET3 or E1000e adapter, not %T", oldCard))
			}

			By("Request another adapter type while the VM is running")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 {
						return fmt.Errorf("expected one network interface, got %+v", vm.Spec.Network)
					}
					vm.Spec.Network.Interfaces[0].Type = newType
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out changing the network interface type of VirtualMachine %s", vmName)

			By("The adapter is replaced live at its unit number and the interface is Ready")
			var newKey int32
			Eventually(func(g Gomega) {
				card := onlyEthernetCard(g, ctx, propCollector, vmMoRef)
				g.Expect(card).To(BeAssignableToTypeOf(newCardType))
				g.Expect(card.GetVirtualDevice().UnitNumber).To(Equal(oldUnit))
				newKey = card.GetVirtualDevice().Key

				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.PowerState).To(Equal(vmopv1.VirtualMachinePowerStateOn))
				g.Expect(vm.Status.Network).ToNot(BeNil())
				g.Expect(vm.Status.Network.Interfaces).To(HaveLen(1))
				s := vm.Status.Network.Interfaces[0]
				c := meta.FindStatusCondition(s.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionReady)
				g.Expect(c).ToNot(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s adapter was not replaced with the requested type", vmName)
			Expect(runningVMBootTime(ctx, propCollector, vmMoRef)).To(Equal(bootTime), "the VM was power-cycled")

			By("Clearing the type keeps the replaced adapter")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 {
						return fmt.Errorf("expected one network interface, got %+v", vm.Spec.Network)
					}
					vm.Spec.Network.Interfaces[0].Type = ""
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out clearing the network interface type of VirtualMachine %s", vmName)
			Consistently(func(g Gomega) {
				card := onlyEthernetCard(g, ctx, propCollector, vmMoRef)
				g.Expect(card).To(BeAssignableToTypeOf(newCardType))
				g.Expect(card.GetVirtualDevice().Key).To(Equal(newKey))
			}, config.GetIntervals("default", "consistent-virtual-machine-condition")...).Should(Succeed(), "VirtualMachine %s adapter changed again", vmName)
		})

		// Spec 021 T029: for an attachment change applied while the VM is
		// powered off, the power cycle is the revalidation signal. Status
		// accepts no guest NIC data while the VM is off, and accepts only
		// a report that matches the adapter after power-on.
		It("Should not report stale guest data across a powered-off attachment change", Label("experimental"), func() {
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.NetworkHotPlugCapabilityName)
			if !vmoperator.IsNetworkNsxtVPC(ctx, svClusterClient, config) {
				Skip("Test requires VPC networking environment to create SubnetSet")
			}

			const subnetSetName = "poweroff-subnetset"

			By("Creating custom SubnetSet")
			Eventually(func(g Gomega) {
				subnetSet, err := manifestbuilders.DHCPSubnetOrSubnetSet(manifestbuilders.SubnetOrSubnetSet{
					Kind:      utils.SubnetSetKind,
					Name:      subnetSetName,
					Namespace: input.WCPNamespaceName,
				}, true)
				g.Expect(err).NotTo(HaveOccurred(), "failed to build SubnetSet")
				g.Expect(svClusterClient.Create(ctx, subnetSet)).To(Succeed(), "failed to create SubnetSet %s", subnetSetName)
			}, config.GetIntervals("default", "wait-subnet-creation")...).Should(Succeed(), "Timed out in creating SubnetSet")
			vmservice.VerifySubnetOrSubnetSetCreation(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)

			DeferCleanup(func() {
				vmoperator.DeleteSubnetOrSubnetSet(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)
				vmoperator.WaitForSubnetOrSubnetSetToBeDeleted(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)
			})

			vmToCreate := &vmopv1a2.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1a2.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1a2.VirtualMachinePowerStateOn,
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
			vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}

			var (
				interfaceName string
				oldIP4        string
				oldMAC        string
				oldUnit       *int32
				oldResources  map[string]k8stypes.UID
			)

			By("The interface has accepted guest data and the VM has a primary IP")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())
				g.Expect(vm.Status.Network.Interfaces).To(HaveLen(1))
				s := vm.Status.Network.Interfaces[0]
				g.Expect(interfaceGuestInfoValid(&s)).To(Equal(metav1.ConditionTrue))
				g.Expect(s.IP).ToNot(BeNil())
				g.Expect(vm.Status.Network.PrimaryIP4).ToNot(BeEmpty())
				interfaceName = s.Name
				oldIP4 = vm.Status.Network.PrimaryIP4
				g.Expect(s.Hardware).ToNot(BeNil())
				oldMAC = s.Hardware.MACAddress
				oldUnit = s.UnitNumber
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report guest data for its interface", vmName)

			var err error
			oldResources, err = ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
			Expect(err).ToNot(HaveOccurred(), "failed to list the network provider resources of VirtualMachine %s", vmName)
			Expect(oldResources).ToNot(BeEmpty())

			By("Power off the VM")
			vmoperator.PowerOffVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("The powered-off VM reports no guest data and no primary IP")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())
				s := networkInterfaceStatus(vm, interfaceName)
				g.Expect(s).ToNot(BeNil())
				g.Expect(s.IP).To(BeNil())
				g.Expect(interfaceGuestInfoValid(s)).To(Equal(metav1.ConditionUnknown))
				g.Expect(vm.Status.Network.PrimaryIP4).To(BeEmpty())
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s still reports guest data while powered off", vmName)

			By("Move the interface to the custom SubnetSet while the VM is off")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 || vm.Spec.Network.Interfaces[0].Network == nil {
						return fmt.Errorf("expected one network interface with a network, got %+v", vm.Spec.Network)
					}
					vm.Spec.Network.Interfaces[0].Network.Name = subnetSetName
					vm.Spec.Network.Interfaces[0].Network.Kind = utils.SubnetSetKind
					vm.Spec.Network.Interfaces[0].Network.APIVersion = "crd.nsx.vmware.com/v1alpha1"
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out moving the interface of VirtualMachine %s", vmName)

			By("Power on the VM")
			vmoperator.PowerOnVirtualMachineAndWait(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			By("The guest report for the new attachment is accepted and the primary IP changes")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())
				s := networkInterfaceStatus(vm, interfaceName)
				g.Expect(s).ToNot(BeNil())
				g.Expect(interfaceGuestInfoValid(s)).To(Equal(metav1.ConditionTrue))
				g.Expect(s.Hardware).ToNot(BeNil())
				g.Expect(s.IP).ToNot(BeNil())
				g.Expect(strings.EqualFold(s.IP.MACAddr, s.Hardware.MACAddress)).To(BeTrue(),
					"guest MAC %q is not the adapter MAC %q", s.IP.MACAddr, s.Hardware.MACAddress)
				g.Expect(vm.Status.Network.PrimaryIP4).ToNot(BeEmpty())
				g.Expect(vm.Status.Network.PrimaryIP4).ToNot(Equal(oldIP4))

				// The attachment change is a replacement: the guest sees a
				// new adapter at the same unit number.
				// vSphere reuses the device key of a same-unit
				// replacement, but the new SubnetPort brings a new MAC
				// address.
				g.Expect(s.Hardware).ToNot(BeNil())
				g.Expect(s.Hardware.MACAddress).ToNot(Equal(oldMAC), "the adapter was not replaced")
				if oldUnit != nil {
					g.Expect(s.UnitNumber).To(Equal(oldUnit), "the replacement is at a different unit number")
				}
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report guest data for the new attachment", vmName)

			By("The old network provider resource is retired")
			Eventually(func(g Gomega) {
				current, err := ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(current).To(HaveLen(len(oldResources)))
				for k, uid := range oldResources {
					g.Expect(current[k]).ToNot(Equal(uid), "old provider resource %s is still owned by the VM", k)
				}
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s still owns its old provider resource", vmName)
		})

		// Spec 021 T033: with network hot plug, re-pointing an interface of a
		// running VM replaces its adapter at the same unit number without a
		// power cycle, where the guest supports PCI hot plug. The guest sees
		// a new adapter, and status accepts only a guest report that matches
		// it, so the old adapter's address is not attributed to it.
		It("Should replace the adapter of a re-pointed interface of a running VM", Label("experimental"), func() {
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.MutableNetworksCapabilityName)
			skipper.SkipUnlessSupervisorCapabilityEnabled(config.SupervisorCapabilities, consts.NetworkHotPlugCapabilityName)
			if !vmoperator.IsNetworkNsxtVPC(ctx, svClusterClient, config) {
				Skip("Test requires VPC networking environment to create SubnetSet")
			}

			const subnetSetName = "live-subnetset"

			By("Creating custom SubnetSet")
			Eventually(func(g Gomega) {
				subnetSet, err := manifestbuilders.DHCPSubnetOrSubnetSet(manifestbuilders.SubnetOrSubnetSet{
					Kind:      utils.SubnetSetKind,
					Name:      subnetSetName,
					Namespace: input.WCPNamespaceName,
				}, true)
				g.Expect(err).NotTo(HaveOccurred(), "failed to build SubnetSet")
				g.Expect(svClusterClient.Create(ctx, subnetSet)).To(Succeed(), "failed to create SubnetSet %s", subnetSetName)
			}, config.GetIntervals("default", "wait-subnet-creation")...).Should(Succeed(), "Timed out in creating SubnetSet")
			vmservice.VerifySubnetOrSubnetSetCreation(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)

			DeferCleanup(func() {
				vmoperator.DeleteSubnetOrSubnetSet(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)
				vmoperator.WaitForSubnetOrSubnetSetToBeDeleted(ctx, config, svClusterClient, input.WCPNamespaceName, subnetSetName, utils.SubnetSetKind)
			})

			vmToCreate := &vmopv1a2.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: input.WCPNamespaceName,
					Name:      vmName,
				},
				Spec: vmopv1a2.VirtualMachineSpec{
					ImageName:    linuxVMIName,
					ClassName:    clusterResources.VMClassName,
					StorageClass: clusterResources.StorageClassName,
					PowerState:   vmopv1a2.VirtualMachinePowerStateOn,
				},
			}
			vmoperator.CreateVirtualMachine(ctx, config, clusterProxy, vmToCreate, false)
			vmoperator.WaitForVirtualMachineToExist(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)
			vmoperator.WaitForVirtualMachinePowerState(ctx, config, svClusterClient, input.WCPNamespaceName, vmName, vmopv1.VirtualMachinePowerStateOn)
			vmoperator.WaitForVirtualMachineIP(ctx, config, svClusterClient, input.WCPNamespaceName, vmName)

			key := ctrlclient.ObjectKey{Name: vmName, Namespace: input.WCPNamespaceName}
			vmMoRef := types.ManagedObjectReference{
				Type:  "VirtualMachine",
				Value: vmoperator.GetVirtualMachineMOID(ctx, svClusterClient, input.WCPNamespaceName, vmName),
			}
			propCollector := property.DefaultCollector(vcenter.NewVimClientFromKubeconfig(ctx, clusterProxy.GetKubeconfigPath()))
			bootTime := runningVMBootTime(ctx, propCollector, vmMoRef)

			var (
				interfaceName string
				oldIP4        string
				oldMAC        string
				oldUnit       *int32
				oldResources  map[string]k8stypes.UID
			)

			By("The interface has accepted guest data and the VM has a primary IP")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.Network).ToNot(BeNil())
				g.Expect(vm.Status.Network.Interfaces).To(HaveLen(1))
				s := vm.Status.Network.Interfaces[0]
				g.Expect(interfaceGuestInfoValid(&s)).To(Equal(metav1.ConditionTrue))
				g.Expect(vm.Status.Network.PrimaryIP4).ToNot(BeEmpty())
				interfaceName = s.Name
				oldIP4 = vm.Status.Network.PrimaryIP4
				g.Expect(s.Hardware).ToNot(BeNil())
				oldMAC = s.Hardware.MACAddress
				oldUnit = s.UnitNumber
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report guest data for its interface", vmName)

			var err error
			oldResources, err = ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
			Expect(err).ToNot(HaveOccurred(), "failed to list the network provider resources of VirtualMachine %s", vmName)
			Expect(oldResources).ToNot(BeEmpty())

			By("Move the interface to the custom SubnetSet while the VM is running")
			Eventually(func(g Gomega) {
				g.Expect(vmoperator.PatchVirtualMachine(ctx, svClusterClient, input.WCPNamespaceName, vmName, func(vm *vmopv1.VirtualMachine) error {
					if vm.Spec.Network == nil || len(vm.Spec.Network.Interfaces) != 1 || vm.Spec.Network.Interfaces[0].Network == nil {
						return fmt.Errorf("expected one network interface with a network, got %+v", vm.Spec.Network)
					}
					vm.Spec.Network.Interfaces[0].Network.Name = subnetSetName
					vm.Spec.Network.Interfaces[0].Network.Kind = utils.SubnetSetKind
					vm.Spec.Network.Interfaces[0].Network.APIVersion = "crd.nsx.vmware.com/v1alpha1"
					return nil
				}, ctrlclient.MergeFromWithOptimisticLock{})).To(Succeed())
			}, config.GetIntervals("default", "wait-virtual-machine-resize")...).Should(Succeed(), "Timed out moving the interface of VirtualMachine %s", vmName)

			By("The adapter is replaced live at the same unit number and the guest report for it is accepted")
			Eventually(func(g Gomega) {
				vm := &vmopv1.VirtualMachine{}
				g.Expect(svClusterClient.Get(ctx, key, vm)).To(Succeed())
				g.Expect(vm.Status.PowerState).To(Equal(vmopv1.VirtualMachinePowerStateOn))
				g.Expect(vm.Status.Network).ToNot(BeNil())
				s := networkInterfaceStatus(vm, interfaceName)
				g.Expect(s).ToNot(BeNil())
				// vSphere reuses the device key of a same-unit
				// replacement, but the new SubnetPort brings a new MAC
				// address.
				g.Expect(s.Hardware).ToNot(BeNil())
				g.Expect(s.Hardware.MACAddress).ToNot(Equal(oldMAC), "the adapter was not replaced")
				if oldUnit != nil {
					g.Expect(s.UnitNumber).To(Equal(oldUnit), "the replacement is at a different unit number")
				}
				g.Expect(interfaceGuestInfoValid(s)).To(Equal(metav1.ConditionTrue))
				g.Expect(s.Hardware).ToNot(BeNil())
				g.Expect(s.IP).ToNot(BeNil())
				g.Expect(strings.EqualFold(s.IP.MACAddr, s.Hardware.MACAddress)).To(BeTrue(),
					"guest MAC %q is not the adapter MAC %q", s.IP.MACAddr, s.Hardware.MACAddress)
				g.Expect(vm.Status.Network.PrimaryIP4).ToNot(BeEmpty())
				g.Expect(vm.Status.Network.PrimaryIP4).ToNot(Equal(oldIP4))
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s does not report the replaced adapter", vmName)
			Expect(runningVMBootTime(ctx, propCollector, vmMoRef)).To(Equal(bootTime), "the VM was power-cycled")

			By("The old network provider resource is retired")
			Eventually(func(g Gomega) {
				current, err := ownedNetworkProviderResources(ctx, svClusterClient, input.WCPNamespaceName, vmName)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(current).To(HaveLen(len(oldResources)))
				for k, uid := range oldResources {
					g.Expect(current[k]).ToNot(Equal(uid), "old provider resource %s is still owned by the VM", k)
				}
			}, config.GetIntervals("default", "wait-virtual-machine-condition-update")...).Should(Succeed(), "VirtualMachine %s still owns its old provider resource", vmName)
		})
	})
}

// interfaceGuestInfoValid returns the status of the GuestInfoValid condition
// of a network interface status entry, or an empty status when it has none.
func interfaceGuestInfoValid(
	s *vmopv1.VirtualMachineNetworkInterfaceStatus) metav1.ConditionStatus {

	c := meta.FindStatusCondition(s.Conditions, vmopv1.VirtualMachineNetworkInterfaceConditionGuestInfoValid)
	if c == nil {
		return ""
	}
	return c.Status
}

// networkInterfaceStatus returns the status entry of the named network
// interface, or nil.
func networkInterfaceStatus(
	vm *vmopv1.VirtualMachine,
	name string) *vmopv1.VirtualMachineNetworkInterfaceStatus {

	for i := range vm.Status.Network.Interfaces {
		if vm.Status.Network.Interfaces[i].Name == name {
			return &vm.Status.Network.Interfaces[i]
		}
	}
	return nil
}

// ownedNetworkProviderResources returns the UIDs of the network provider
// resources the VM owns, keyed by kind and name. A provider resource kind that
// the cluster does not serve is skipped.
func ownedNetworkProviderResources(
	ctx context.Context,
	c ctrlclient.Client,
	namespace, vmName string) (map[string]k8stypes.UID, error) {

	lists := []ctrlclient.ObjectList{
		&netopv1alpha1.NetworkInterfaceList{},
		&ncpv1alpha1.VirtualNetworkInterfaceList{},
		&vpcv1alpha1.SubnetPortList{},
	}

	out := map[string]k8stypes.UID{}
	for _, list := range lists {
		if err := c.List(ctx, list, ctrlclient.InNamespace(namespace)); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("failed to list %T: %w", list, err)
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return nil, fmt.Errorf("failed to extract %T: %w", list, err)
		}
		for _, item := range items {
			obj, ok := item.(ctrlclient.Object)
			if !ok {
				continue
			}
			for _, ref := range obj.GetOwnerReferences() {
				if ref.Kind == "VirtualMachine" && ref.Name == vmName {
					out[fmt.Sprintf("%T/%s", obj, obj.GetName())] = obj.GetUID()
					break
				}
			}
		}
	}
	return out, nil
}

// runningVMBootTime returns the boot time of a running vSphere VM. A VM that
// keeps its boot time was not power-cycled.
func runningVMBootTime(
	ctx context.Context,
	pc *property.Collector,
	ref types.ManagedObjectReference) time.Time {

	GinkgoHelper()

	var vmMO mo.VirtualMachine
	Expect(pc.RetrieveOne(ctx, ref, []string{"runtime.bootTime"}, &vmMO)).To(Succeed(), "failed to get the boot time of VM %s", ref.Value)
	Expect(vmMO.Runtime.BootTime).ToNot(BeNil(), "VM %s has no boot time", ref.Value)
	return *vmMO.Runtime.BootTime
}

// onlyEthernetCard returns the only Ethernet card of a vSphere VM.
func onlyEthernetCard(
	g Gomega,
	ctx context.Context,
	pc *property.Collector,
	ref types.ManagedObjectReference) types.BaseVirtualDevice {

	GinkgoHelper()

	var vmMO mo.VirtualMachine
	g.Expect(pc.RetrieveOne(ctx, ref, []string{"config.hardware.device"}, &vmMO)).To(Succeed(), "failed to get the devices of VM %s", ref.Value)
	g.Expect(vmMO.Config).ToNot(BeNil(), "VM %s has no config", ref.Value)
	ethCards := object.VirtualDeviceList(vmMO.Config.Hardware.Device).SelectByType((*types.VirtualEthernetCard)(nil))
	g.Expect(ethCards).To(HaveLen(1), "VM %s should have one EthernetCard configured", ref.Value)
	return ethCards[0]
}

// expectInterfaceUnchanged checks that the named network interface still
// reports the given adapter and MAC address.
func expectInterfaceUnchanged(
	g Gomega,
	vm *vmopv1.VirtualMachine,
	name string,
	deviceKey int32,
	mac string) {

	s := networkInterfaceStatus(vm, name)
	g.Expect(s).ToNot(BeNil(), "no status entry for network interface %s", name)
	g.Expect(s.DeviceKey).To(Equal(deviceKey), "network interface %s has another adapter", name)
	g.Expect(s.Hardware).ToNot(BeNil())
	g.Expect(s.Hardware.MACAddress).To(Equal(mac), "network interface %s has another MAC address", name)
}
