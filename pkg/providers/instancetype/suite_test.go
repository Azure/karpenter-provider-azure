/*
Portions Copyright (c) Microsoft Corporation.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package instancetype_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/object"
	corestatus "github.com/awslabs/operatorpkg/status"
	"github.com/blang/semver/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	clock "k8s.io/utils/clock/testing"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"

	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	sdkerrors "github.com/Azure/azure-sdk-for-go-extensions/pkg/errors"
	"github.com/Azure/azure-sdk-for-go/profiles/latest/compute/mgmt/compute"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/computelimit/armcomputelimit"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork"
	"github.com/Azure/skewer"
	"github.com/alecthomas/units"

	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/bootstrap"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/instance"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/labels"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"

	"github.com/Azure/karpenter-provider-azure/pkg/apis"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/cloudprovider"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclass/status"
	"github.com/Azure/karpenter-provider-azure/pkg/fake"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/instancetype"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/loadbalancer"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/localdns"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/pricing"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/quota"
	"github.com/Azure/karpenter-provider-azure/pkg/test"
	. "github.com/Azure/karpenter-provider-azure/pkg/test/expectations"
	"github.com/Azure/karpenter-provider-azure/pkg/utils"
	nodeclaimutils "github.com/Azure/karpenter-provider-azure/pkg/utils/nodeclaim"
	"github.com/Azure/karpenter-provider-azure/pkg/utils/zones"
)

var ctx context.Context
var ctxBootstrap context.Context
var testOptions *options.Options
var stop context.CancelFunc
var env *coretest.Environment
var azureEnv, azureEnvNonZonal, azureEnvBootstrap *test.Environment
var fakeClock *clock.FakeClock
var coreProvisioner, coreProvisionerNonZonal, coreProvisionerBootstrap *provisioning.Provisioner
var cluster, clusterNonZonal, clusterBootstrap *state.Cluster
var cloudProvider, cloudProviderNonZonal, cloudProviderBootstrap *cloudprovider.CloudProvider

var fakeZone1 = zones.MakeAKSLabelZoneFromARMZone(fake.Region, "1")

var defaultTestSKU = fake.MakeSKU("Standard_D2_v3")

func TestAzure(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)

	ctx = coreoptions.ToContext(ctx, coretest.Options())
	ctx, stop = context.WithCancel(ctx) //nolint:gosec // G118: stop is called in AfterSuite
	testOptions = test.Options()
	ctx = options.ToContext(ctx, testOptions)
	ctxBootstrap = options.ToContext(ctx, test.Options(test.OptionsFields{
		ProvisionMode: lo.ToPtr(consts.ProvisionModeBootstrappingClient),
	}))

	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...))

	azureEnv = test.NewEnvironment(ctx, env)
	azureEnvNonZonal = test.NewEnvironmentNonZonal(ctx, env)
	azureEnvBootstrap = test.NewEnvironment(ctxBootstrap, env)

	fakeClock = &clock.FakeClock{}
	cloudProvider = cloudprovider.New(azureEnv.InstanceTypesProvider, azureEnv.VMInstanceProvider, azureEnv.AKSMachineProvider, events.NewRecorder(&record.FakeRecorder{}), env.Client, azureEnv.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)
	cloudProviderNonZonal = cloudprovider.New(azureEnvNonZonal.InstanceTypesProvider, azureEnvNonZonal.VMInstanceProvider, azureEnvNonZonal.AKSMachineProvider, events.NewRecorder(&record.FakeRecorder{}), env.Client, azureEnvNonZonal.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)
	cloudProviderBootstrap = cloudprovider.New(azureEnvBootstrap.InstanceTypesProvider, azureEnvBootstrap.VMInstanceProvider, azureEnvBootstrap.AKSMachineProvider, events.NewRecorder(&record.FakeRecorder{}), env.Client, azureEnvBootstrap.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctxBootstrap).LegacyNodeRepair)

	cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
	clusterNonZonal = state.NewCluster(fakeClock, env.Client, cloudProviderNonZonal)
	clusterBootstrap = state.NewCluster(fakeClock, env.Client, cloudProviderBootstrap)
	coreProvisioner = provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))
	coreProvisionerNonZonal = provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), cloudProviderNonZonal, clusterNonZonal, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))
	coreProvisionerBootstrap = provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), cloudProviderBootstrap, clusterBootstrap, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))

	RunSpecs(t, "Provider/Azure")
}

var _ = BeforeSuite(func() {
})

var _ = AfterSuite(func() {
	stop()
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = Describe("InstanceType Provider", func() {
	var nodeClass *v1beta1.AKSNodeClass
	var nodePool *karpv1.NodePool

	BeforeEach(func() {
		// Reset testOptions and ctx in case a test edited them
		// TODO: It would be nice to find a cleaner way to edit ctx/options in these tests...
		testOptions = test.Options()
		ctx = options.ToContext(ctx, testOptions)

		nodeClass = test.AKSNodeClass(test.WithVersionBasedDefaults(env.Version))
		test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)

		nodePool = coretest.NodePool(karpv1.NodePool{
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				},
			},
		})

		cluster.Reset()
		clusterNonZonal.Reset()
		clusterBootstrap.Reset()
		azureEnv.Reset(ctx)
		azureEnvNonZonal.Reset(ctx)
		azureEnvBootstrap.Reset(ctx)
	})

	AfterEach(func() {
		cloudProvider.WaitForInstancePromises()
		ExpectCleanedUp(ctx, env.Client)
	})

	Context("ProvisionMode = BootstrappingClient", func() {
		// Suggestion: ideally, we want to reuse all tests with just ProvisionMode changed to BootstrappingClient. It needs refactor to allow efficient reuse.
		// However, not all tests are applicable. E.g., custom data tests are not useful as it is faked, unlike Scriptless.
		It("should provision the node and CSE", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisionedAndWaitForPromises(ctx, env.Client, clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap, azureEnvBootstrap, pod)
			ExpectCSEProvisioned(azureEnvBootstrap)
			ExpectScheduled(ctx, env.Client, pod)
		})
		It("should not reattempt creation of a vm thats been created before, and also not CSE", func() {
			// This test is more like a sanity check of the current intended behavior. The design of the behavior can be changed if intended.
			nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"karpenter.sh/nodepool": nodePool.Name},
				},
				Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Name: nodeClass.Name}},
			})
			vmName := instance.GenerateResourceName(nodeClaim.Name)
			vm := &armcompute.VirtualMachine{
				Name:     lo.ToPtr(vmName),
				ID:       lo.ToPtr(fake.MkVMID(options.FromContext(ctx).NodeResourceGroup, vmName)),
				Location: lo.ToPtr(fake.Region),
				Zones:    []*string{lo.ToPtr("fantasy-zone")},
				Properties: &armcompute.VirtualMachineProperties{
					TimeCreated: lo.ToPtr(time.Now()),
					HardwareProfile: &armcompute.HardwareProfile{
						VMSize: lo.ToPtr(armcompute.VirtualMachineSizeTypesBasicA3),
					},
				},
			}
			azureEnvBootstrap.VirtualMachinesAPI.Instances.Store(lo.FromPtr(vm.ID), *vm)
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			_, err := cloudProviderBootstrap.Create(ctx, nodeClaim) // Async routine can still be ran in the background after this point
			Expect(err).ToNot(HaveOccurred())

			ExpectCSENotProvisioned(azureEnvBootstrap)
		})
	})

	Context("AKS memory reservations", func() {
		DescribeTable("should provision a pod that fits the AKS reservation but not the legacy estimate", func(provisionMode string) {
			provisionCtx, provisionEnv := ctx, azureEnv
			provisionCluster, provisionCloudProvider, provisioner := cluster, cloudProvider, coreProvisioner
			if provisionMode == consts.ProvisionModeBootstrappingClient {
				provisionCtx, provisionEnv = ctxBootstrap, azureEnvBootstrap
				provisionCluster, provisionCloudProvider, provisioner = clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap
			}
			nodeClass.Spec.MaxPods = lo.ToPtr(int32(30))
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
				karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2_v3"},
				})
			ExpectApplied(provisionCtx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod(coretest.PodOptions{ResourceRequirements: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("100m"),
					v1.ResourceMemory: resource.MustParse("6Gi"),
				},
			}})
			ExpectProvisionedAndWaitForPromises(provisionCtx, env.Client, provisionCluster, provisionCloudProvider, provisioner, provisionEnv, pod)
			node := ExpectScheduled(provisionCtx, env.Client, pod)
			Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal("Standard_D2_v3"))
			if provisionMode == consts.ProvisionModeAKSScriptless {
				customData := ExpectDecodedCustomData(provisionEnv)
				ExpectKubeReservedResources(customData, "cpu=100m", "memory=650Mi", "pid=1000")
				ExpectHardEvictionThresholds(customData, "100Mi")
			}
		},
			Entry("scriptless", consts.ProvisionModeAKSScriptless),
			Entry("bootstrap client", consts.ProvisionModeBootstrappingClient),
		)

	})

	// Attention: tests under "ProvisionMode = AKSScriptless" are not applicable to ProvisionMode = AKSMachineAPI option.
	// Due to different assumptions, not all tests can be shared. Add tests for AKS machine instances in a different Context/file.
	// If ProvisionMode = AKSScriptless is no longer supported, their code/tests will be replaced with ProvisionMode = AKSMachineAPI.
	//
	// These tests specifically are added to ProvisionMode = AKSMachineAPI in cloudprovider module to reflect its end-to-end nature.
	// Suggestion: move these tests there too(?)
	Context("ProvisionMode = AKSScriptless", func() {
		Context("Subnet", func() {
			It("should use the VNET_SUBNET_ID", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
				nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop()
				Expect(nic).NotTo(BeNil())
				Expect(lo.FromPtr(nic.Interface.Properties.IPConfigurations[0].Properties.Subnet.ID)).To(Equal("/subscriptions/12345678-1234-1234-1234-123456789012/resourceGroups/test-resourceGroup/providers/Microsoft.Network/virtualNetworks/aks-vnet-12345678/subnets/aks-subnet"))
			})
			It("should produce all required azure cni labels", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				decodedString := ExpectDecodedCustomData(azureEnv)
				Expect(decodedString).To(SatisfyAll(
					ContainSubstring("kubernetes.azure.com/ebpf-dataplane=cilium"),
					ContainSubstring("kubernetes.azure.com/network-subnet=aks-subnet"),
					ContainSubstring("kubernetes.azure.com/nodenetwork-vnetguid=a519e60a-cac0-40b2-b883-084477fe6f5c"),
					ContainSubstring("kubernetes.azure.com/podnetwork-type=overlay"),
					ContainSubstring("kubernetes.azure.com/azure-cni-overlay=true"),
				))
			})
			It("should include stateless CNI label for kubernetes 1.34+ set to true", func() {
				// Set kubernetes version to 1.34.0
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.34.0")
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				decodedString := ExpectDecodedCustomData(azureEnv)
				Expect(decodedString).To(SatisfyAll(
					ContainSubstring("kubernetes.azure.com/network-stateless-cni=true"),
				))
			})
			It("should include stateless CNI label for kubernetes < 1.34 set to false", func() {
				// Set kubernetes version to 1.33.0
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.33.0")
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
				decodedString := ExpectDecodedCustomData(azureEnv)
				Expect(decodedString).To(SatisfyAll(
					ContainSubstring("kubernetes.azure.com/network-stateless-cni=false"),
				))

			})
			It("should use the subnet specified in the nodeclass", func() {
				nodeClass.Spec.VNETSubnetID = lo.ToPtr("/subscriptions/12345678-1234-1234-1234-123456789012/resourceGroups/sillygeese/providers/Microsoft.Network/virtualNetworks/karpenter/subnets/nodeclassSubnet")
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop()
				Expect(nic).NotTo(BeNil())
				Expect(lo.FromPtr(nic.Interface.Properties.IPConfigurations[0].Properties.Subnet.ID)).To(Equal("/subscriptions/12345678-1234-1234-1234-123456789012/resourceGroups/sillygeese/providers/Microsoft.Network/virtualNetworks/karpenter/subnets/nodeclassSubnet"))
			})
		})
		Context("VM Creation Failures", func() {
			It("should not reattempt creation of a vm thats been created before", func() {
				nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{"karpenter.sh/nodepool": nodePool.Name},
					},
					Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Name: nodeClass.Name}},
				})
				vmName := instance.GenerateResourceName(nodeClaim.Name)
				vm := &armcompute.VirtualMachine{
					Name:     lo.ToPtr(vmName),
					ID:       lo.ToPtr(fake.MkVMID(options.FromContext(ctx).NodeResourceGroup, vmName)),
					Location: lo.ToPtr(fake.Region),
					Zones:    []*string{lo.ToPtr("fantasy-zone")}, // Makes sure we do not get a match from the existing set of zones
					Properties: &armcompute.VirtualMachineProperties{
						TimeCreated: lo.ToPtr(time.Now()),
						HardwareProfile: &armcompute.HardwareProfile{
							VMSize: lo.ToPtr(armcompute.VirtualMachineSizeTypesBasicA3),
						},
					},
				}
				azureEnv.VirtualMachinesAPI.Instances.Store(lo.FromPtr(vm.ID), *vm)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				_, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
				Expect(err).ToNot(HaveOccurred()) // Without the GET in instance.CreateVirtualMachine this will fail
			})
			It("should delete the network interface on failure to create the vm", func() {
				ErrMsg := "test error"
				ErrCode := fmt.Sprint(http.StatusNotFound)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: ErrCode,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(ErrCode, ErrMsg),
						},
					},
				)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				// We should have created a nic for the vm
				Expect(azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				// The nic we used in the vm create, should be cleaned up if the vm call fails
				nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop()
				Expect(nic).NotTo(BeNil())
				_, ok := azureEnv.NetworkInterfacesAPI.NetworkInterfaces.Load(lo.FromPtr(nic.Interface.ID))
				Expect(ok).To(Equal(false))

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				pod = coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should fail to provision when LowPriorityCoresQuota errors are hit, then switch capacity type and succeed", func() {
				LowPriorityCoresQuotaErrorMessage := "Operation could not be completed as it results in exceeding approved Low Priority Cores quota. Additional details - Deployment Model: Resource Manager, Location: westus2, Current Limit: 0, Current Usage: 0, Additional Required: 32, (Minimum) New Limit Required: 32. Submit a request for Quota increase at https://aka.ms/ProdportalCRP/#blade/Microsoft_Azure_Capacity/UsageAndQuota.ReactView/Parameters/%7B%22subscriptionId%22:%(redacted)%22,%22command%22:%22openQuotaApprovalBlade%22,%22quotas%22:[%7B%22location%22:%22westus2%22,%22providerId%22:%22Microsoft.Compute%22,%22resourceName%22:%22LowPriorityCores%22,%22quotaRequest%22:%7B%22properties%22:%7B%22limit%22:32,%22unit%22:%22Count%22,%22name%22:%7B%22value%22:%22LowPriorityCores%22%7D%7D%7D%7D]%7D by specifying parameters listed in the ‘Details’ section for deployment to succeed. Please read more about quota limits at https://docs.microsoft.com/en-us/azure/azure-supportability/per-vm-quota-requests"
				// Create nodepool that has both ondemand and spot capacity types enabled
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      karpv1.CapacityTypeLabelKey,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot}})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				// Set the LowPriorityCoresQuota error to be returned when creating the vm
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OperationNotAllowed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OperationNotAllowed, LowPriorityCoresQuotaErrorMessage),
						},
					},
				)
				// Create a pod that should fail to schedule
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Expect that on-demand nodes are selected if spot capacity is unavailable, and the nodepool uses both spot + on-demand
				nodes, err := env.KubernetesInterface.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(len(nodes.Items)).To(Equal(1))
				Expect(nodes.Items[0].Labels[karpv1.CapacityTypeLabelKey]).To(Equal(karpv1.CapacityTypeOnDemand))
			})

			It("should fail to provision when OverconstrainedZonalAllocation errors are hit, then switch zone and succeed", func() {
				OverconstrainedZonalAllocationErrorMessage := "Allocation failed. VM(s) with the following constraints cannot be allocated, because the condition is too restrictive. Please remove some constraints and try again."
				// Create nodepool that has both ondemand and spot capacity types enabled
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      karpv1.CapacityTypeLabelKey,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot}})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				// Set the OverconstrainedZonalAllocation error to be returned when creating the vm
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OverconstrainedZonalAllocationRequest,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OverconstrainedZonalAllocationRequest, OverconstrainedZonalAllocationErrorMessage),
						},
					},
				)

				// Create a pod that should fail to schedule
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				// ensure that initial zone was made unavailable
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				initialVMSize := string(*vm.Properties.HardwareProfile.VMSize)
				initialCapacityType := instance.GetCapacityTypeFromVM(&vm)
				zone, err := zones.MakeAKSLabelZoneFromVM(&vm)
				Expect(err).ToNot(HaveOccurred())
				ExpectUnavailable(azureEnv, fake.MakeSKU(initialVMSize), zone, karpv1.CapacityTypeSpot)

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(initialVMSize))
				Expect(node.Labels[karpv1.CapacityTypeLabelKey]).To(Equal(initialCapacityType))
				Expect(node.Labels[v1.LabelTopologyZone]).ToNot(Equal(zone))
				Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelPlacementScope, v1beta1.PlacementScopeZonal))
			})

			It("should fail to provision when OverconstrainedAllocation errors are hit, then switch capacity type and succeed", func() {
				OverconstrainedAllocationErrorMessage := "Allocation failed. VM(s) with the following constraints cannot be allocated, because the condition is too restrictive."
				// Create nodepool that has both ondemand and spot capacity types enabled
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      karpv1.CapacityTypeLabelKey,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot},
					},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1beta1.LabelPlacementScope,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{v1beta1.PlacementScopeZonal},
					},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				// Set the OverconstrainedAllocationError error to be returned when creating the vm
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OverconstrainedAllocationRequest,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OverconstrainedAllocationRequest, OverconstrainedAllocationErrorMessage),
						},
					},
				)

				// Create a pod that should fail to schedule
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				initialVMSize := string(*vm.Properties.HardwareProfile.VMSize)
				initialCapacityType := instance.GetCapacityTypeFromVM(&vm)
				_, err := zones.MakeAKSLabelZoneFromVM(&vm)
				Expect(err).ToNot(HaveOccurred())

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(initialVMSize))
				Expect(node.Labels[karpv1.CapacityTypeLabelKey]).ToNot(Equal(initialCapacityType))
				Expect(node.Labels[karpv1.CapacityTypeLabelKey]).To(Equal(karpv1.CapacityTypeOnDemand))
				Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelPlacementScope, v1beta1.PlacementScopeZonal))
			})

			DescribeTable("should handle InvalidAvailabilityZone without bypassing placement requirements", func(bootstrap, allowRegional bool) {
				testCtx, testEnv := ctx, azureEnv
				testCluster, testProvider, testProvisioner := cluster, cloudProvider, coreProvisioner
				if bootstrap {
					testCtx, testEnv = ctxBootstrap, azureEnvBootstrap
					testCluster, testProvider, testProvisioner = clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap
				}
				allowedZones := []string{fakeZone1}
				if allowRegional {
					allowedZones = append(allowedZones, zones.Regional)
				}
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{defaultTestSKU.GetName()},
					},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: karpv1.CapacityTypeLabelKey, Operator: v1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand},
					},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: allowedZones,
					},
				)
				ExpectApplied(testCtx, env.Client, nodePool, nodeClass)
				testEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(&azcore.ResponseError{
					ErrorCode: "InvalidAvailabilityZone",
					RawResponse: &http.Response{
						Body: createSDKErrorBody("InvalidAvailabilityZone", "The requested availability zone is not supported."),
					},
				})

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(testCtx, env.Client, testCluster, testProvider, testProvisioner, testEnv, pod)
				ExpectNotScheduled(testCtx, env.Client, pod)
				vm := testEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				zone, err := zones.MakeAKSLabelZoneFromVM(&vm)
				Expect(err).ToNot(HaveOccurred())
				Expect(zone).To(Equal(fakeZone1))
				ExpectUnavailable(testEnv, defaultTestSKU, fakeZone1, karpv1.CapacityTypeOnDemand)
				ExpectUnavailable(testEnv, defaultTestSKU, fakeZone1, karpv1.CapacityTypeSpot)
				Expect(testEnv.UnavailableOfferingsCache.IsUnavailable(defaultTestSKU, zones.Regional, karpv1.CapacityTypeOnDemand)).To(BeFalse())

				otherSKU := fake.MakeSKU("Standard_D2_v5")
				Expect(testEnv.UnavailableOfferingsCache.IsUnavailable(otherSKU, fakeZone1, karpv1.CapacityTypeOnDemand)).To(BeFalse())
				testEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				ExpectProvisionedAndWaitForPromises(testCtx, env.Client, testCluster, testProvider, testProvisioner, testEnv, pod)
				if !allowRegional {
					ExpectNotScheduled(testCtx, env.Client, pod)
					Expect(testEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
				} else {
					node := ExpectScheduled(testCtx, env.Client, pod)
					Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(defaultTestSKU.GetName()))
					Expect(node.Labels[v1.LabelTopologyZone]).To(Equal(zones.Regional))
					Expect(node.Labels[v1beta1.LabelPlacementScope]).To(Equal(v1beta1.PlacementScopeRegional))
				}

				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{otherSKU.GetName()},
					},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{fakeZone1},
					},
				)
				ExpectApplied(testCtx, env.Client, nodePool)
				otherPod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{
					v1.LabelInstanceTypeStable: otherSKU.GetName(), v1.LabelTopologyZone: fakeZone1,
				}})
				ExpectProvisionedAndWaitForPromises(testCtx, env.Client, testCluster, testProvider, testProvisioner, testEnv, otherPod)
				node := ExpectScheduled(testCtx, env.Client, otherPod)
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(otherSKU.GetName()))
				Expect(node.Labels[v1.LabelTopologyZone]).To(Equal(fakeZone1))
			},
				Entry("scriptless with regional fallback", false, true),
				Entry("scriptless with a required zone", false, false),
				Entry("bootstrapping client with regional fallback", true, true),
				Entry("bootstrapping client with a required zone", true, false),
			)

			It("should fail to provision when AllocationFailure errors are hit, then switch placement and succeed", func() {
				// Create nodepool that has both ondemand and spot capacity types enabled
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2_v3", "Standard_D64s_v3"}})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				// Set the AllocationFailed error to be returned when creating the vm
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.AllocationFailed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.AllocationFailed, "Allocation failed. We do not have sufficient capacity for the requested VM size in this region."),
						},
					},
				)

				// Create a pod that should fail to schedule
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				// ensure that initial VM size was made unavailable
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				initialVMSize := *vm.Properties.HardwareProfile.VMSize
				zone, err := zones.MakeAKSLabelZoneFromVM(&vm)
				Expect(err).ToNot(HaveOccurred())
				ExpectUnavailable(azureEnv, fake.MakeSKU(string(initialVMSize)), zone, karpv1.CapacityTypeSpot)

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(string(initialVMSize)))
				Expect(node.Labels[v1.LabelTopologyZone]).To(Equal(zones.Regional))
			})

			It("should fail to provision when AllocationFailure errors are hit and regional placement is unavailable", func() {
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2_v3"}})
				sku := fake.MakeSKU("Standard_D2_v3")
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "RegionalUnavailable", sku, zones.Regional, karpv1.CapacityTypeSpot)
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "RegionalUnavailable", sku, zones.Regional, karpv1.CapacityTypeOnDemand)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.AllocationFailed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.AllocationFailed, "Allocation failed. We do not have sufficient capacity for the requested VM size in this region."),
						},
					},
				)

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				zone, err := zones.MakeAKSLabelZoneFromVM(&vm)
				Expect(err).ToNot(HaveOccurred())
				ExpectUnavailable(azureEnv, sku, zone, karpv1.CapacityTypeSpot)
				ExpectUnavailable(azureEnv, sku, zone, karpv1.CapacityTypeOnDemand)
				ExpectUnavailable(azureEnv, sku, zones.Regional, karpv1.CapacityTypeSpot)
				ExpectUnavailable(azureEnv, sku, zones.Regional, karpv1.CapacityTypeOnDemand)

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(0))
			})

			It("should fail to provision when VM SKU family vCPU quota exceeded error is returned, and succeed when it is gone", func() {
				familyVCPUQuotaExceededErrorMessage := "Operation could not be completed as it results in exceeding approved standardDLSv5Family Cores quota. Additional details - Deployment Model: Resource Manager, Location: westus2, Current Limit: 100, Current Usage: 96, Additional Required: 32, (Minimum) New Limit Required: 128. Submit a request for Quota increase at https://aka.ms/ProdportalCRP/#blade/Microsoft_Azure_Capacity/UsageAndQuota.ReactView/Parameters/%7B%22subscriptionId%22:%(redacted)%22,%22command%22:%22openQuotaApprovalBlade%22,%22quotas%22:[%7B%22location%22:%22westus2%22,%22providerId%22:%22Microsoft.Compute%22,%22resourceName%22:%22standardDLSv5Family%22,%22quotaRequest%22:%7B%22properties%22:%7B%22limit%22:128,%22unit%22:%22Count%22,%22name%22:%7B%22value%22:%22standardDLSv5Family%22%7D%7D%7D%7D]%7D by specifying parameters listed in the ‘Details’ section for deployment to succeed. Please read more about quota limits at https://docs.microsoft.com/en-us/azure/azure-supportability/per-vm-quota-requests"
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OperationNotAllowed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OperationNotAllowed, familyVCPUQuotaExceededErrorMessage),
						},
					},
				)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				// We should have created a nic for the vm
				Expect(azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				// The nic we used in the vm create, should be cleaned up if the vm call fails
				nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop()
				Expect(nic).NotTo(BeNil())
				_, ok := azureEnv.NetworkInterfacesAPI.NetworkInterfaces.Load(lo.FromPtr(nic.Interface.ID))
				Expect(ok).To(Equal(false))

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				pod = coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should fail to provision when VM SKU family vCPU quota limit is zero, and succeed when its gone", func() {
				familyVCPUQuotaIsZeroErrorMessage := "Operation could not be completed as it results in exceeding approved standardDLSv5Family Cores quota. Additional details - Deployment Model: Resource Manager, Location: westus2, Current Limit: 0, Current Usage: 0, Additional Required: 32, (Minimum) New Limit Required: 32. Submit a request for Quota increase at https://aka.ms/ProdportalCRP/#blade/Microsoft_Azure_Capacity/UsageAndQuota.ReactView/Parameters/%7B%22subscriptionId%22:%(redacted)%22,%22command%22:%22openQuotaApprovalBlade%22,%22quotas%22:[%7B%22location%22:%22westus2%22,%22providerId%22:%22Microsoft.Compute%22,%22resourceName%22:%22standardDLSv5Family%22,%22quotaRequest%22:%7B%22properties%22:%7B%22limit%22:128,%22unit%22:%22Count%22,%22name%22:%7B%22value%22:%22standardDLSv5Family%22%7D%7D%7D%7D]%7D by specifying parameters listed in the ‘Details’ section for deployment to succeed. Please read more about quota limits at https://docs.microsoft.com/en-us/azure/azure-supportability/per-vm-quota-requests"
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OperationNotAllowed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OperationNotAllowed, familyVCPUQuotaIsZeroErrorMessage),
						},
					},
				)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
				// We should have created a nic for the vm
				Expect(azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				// The nic we used in the vm create, should be cleaned up if the vm call fails
				nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop()
				Expect(nic).NotTo(BeNil())
				_, ok := azureEnv.NetworkInterfacesAPI.NetworkInterfaces.Load(lo.FromPtr(nic.Interface.ID))
				Expect(ok).To(Equal(false))

				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(nil)
				pod = coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})

			It("should return ICE if Total Regional Cores Quota errors are hit", func() {
				regionalVCPUQuotaExceededErrorMessage := "Operation could not be completed as it results in exceeding approved Total Regional Cores quota. Additional details - Deployment Model: Resource Manager, Location: uksouth, Current Limit: 100, Current Usage: 100, Additional Required: 64, (Minimum) New Limit Required: 164. Submit a request for Quota increase at https://aka.ms/ProdportalCRP/#blade/Microsoft_Azure_Capacity/UsageAndQuota.ReactView/Parameters/%7B%22subscriptionId%22:%(redacted)%22,%22command%22:%22openQuotaApprovalBlade%22,%22quotas%22:[%7B%22location%22:%22uksouth%22,%22providerId%22:%22Microsoft.Compute%22,%22resourceName%22:%22cores%22,%22quotaRequest%22:%7B%22properties%22:%7B%22limit%22:164,%22unit%22:%22Count%22,%22name%22:%7B%22value%22:%22cores%22%7D%7D%7D%7D]%7D by specifying parameters listed in the ‘Details’ section for deployment to succeed. Please read more about quota limits at https://docs.microsoft.com/en-us/azure/azure-supportability/regional-quota-requests"
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OperationNotAllowed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OperationNotAllowed, regionalVCPUQuotaExceededErrorMessage),
						},
					},
				)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							karpv1.NodePoolLabelKey: nodePool.Name,
						},
					},
					Spec: karpv1.NodeClaimSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Name:  nodeClass.Name,
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
						},
					},
				})
				claim, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
				Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
				Expect(claim).To(BeNil())

			})
		})

		Context("additional-tags", func() {
			It("should add additional tags to the node", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
					AdditionalTags: map[string]string{
						"karpenter.azure.com/test-tag": "test-value",
					},
				}))

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Tags).To(Equal(map[string]*string{
					"karpenter.azure.com_test-tag": lo.ToPtr("test-value"),
					"karpenter.azure.com_cluster":  lo.ToPtr("test-cluster"),
					"compute.aks.billing":          lo.ToPtr("linux"),
					"karpenter.sh_nodepool":        lo.ToPtr(nodePool.Name),
				}))

				nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop()
				Expect(nic).NotTo(BeNil())
				Expect(nic.Interface.Tags).To(Equal(map[string]*string{
					"karpenter.azure.com_test-tag": lo.ToPtr("test-value"),
					"karpenter.azure.com_cluster":  lo.ToPtr("test-cluster"),
					"compute.aks.billing":          lo.ToPtr("linux"),
					"karpenter.sh_nodepool":        lo.ToPtr(nodePool.Name),
				}))
			})
		})

		DescribeTable("Filtering by LocalDNS",
			func(localDNSMode v1beta1.LocalDNSMode, k8sVersion string, shouldIncludeD2s, shouldIncludeD4s bool) {
				if localDNSMode != "" {
					// Create complete LocalDNS configuration with all required fields
					// Note: VnetDNS and KubeDNS overrides must contain both "." and "cluster.local" zones
					nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
						Mode: localDNSMode,
						VnetDNSOverrides: []v1beta1.LocalDNSZoneOverride{
							{
								Zone:               ".",
								QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
								Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
								ForwardDestination: v1beta1.LocalDNSForwardDestinationVnetDNS,
								ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
								MaxConcurrent:      lo.ToPtr(int32(100)),
								CacheDuration:      karpv1.MustParseNillableDuration("1h"),
								ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
								ServeStale:         v1beta1.LocalDNSServeStaleVerify,
							},
							{
								Zone:               "cluster.local",
								QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
								Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
								ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
								ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
								MaxConcurrent:      lo.ToPtr(int32(100)),
								CacheDuration:      karpv1.MustParseNillableDuration("1h"),
								ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
								ServeStale:         v1beta1.LocalDNSServeStaleVerify,
							},
						},
						KubeDNSOverrides: []v1beta1.LocalDNSZoneOverride{
							{
								Zone:               ".",
								QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
								Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
								ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
								ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
								MaxConcurrent:      lo.ToPtr(int32(100)),
								CacheDuration:      karpv1.MustParseNillableDuration("1h"),
								ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
								ServeStale:         v1beta1.LocalDNSServeStaleVerify,
							},
							{
								Zone:               "cluster.local",
								QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
								Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
								ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
								ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
								MaxConcurrent:      lo.ToPtr(int32(100)),
								CacheDuration:      karpv1.MustParseNillableDuration("1h"),
								ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
								ServeStale:         v1beta1.LocalDNSServeStaleVerify,
							},
						},
					}
				}
				test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)
				if k8sVersion != "" {
					nodeClass.Status.KubernetesVersion = lo.ToPtr(k8sVersion)
				}
				// Mirror what the resolver would do: set Status.LocalDNSState=Enabled
				// when the resolution would land on Enabled. The test instance-type
				// provider uses a nil resolver, so Status is the only path to
				// surface Enabled.
				setEnabledStatus := func() {
					nodeClass.Status.LocalDNSState = lo.ToPtr(v1beta1.LocalDNSStateEnabled)
				}
				switch localDNSMode {
				case v1beta1.LocalDNSModeRequired:
					setEnabledStatus()
				case v1beta1.LocalDNSModeDisabled:
					// no status needed; Disabled mode -> false
				case v1beta1.LocalDNSModePreferred:
					threshold := semver.MustParse("1.36.0")
					parsed, perr := semver.ParseTolerant(strings.TrimPrefix(k8sVersion, "v"))
					if perr == nil && parsed.GTE(threshold) {
						setEnabledStatus()
					}
				}
				ExpectApplied(ctx, env.Client, nodeClass)
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(instanceTypes).ShouldNot(BeEmpty())

				getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

				if shouldIncludeD2s {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))),
						"Standard_D2s_v3 (2 vCPUs) should be included")
				} else {
					Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))),
						"Standard_D2s_v3 (2 vCPUs) should be excluded")
				}

				if shouldIncludeD4s {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D4s_v3"))),
						"Standard_D4s_v3 (4 vCPUs) should be included")
				}
			},
			Entry("when LocalDNS is required - filters to 4+ vCPUs and 244+ MiB",
				v1beta1.LocalDNSModeRequired, "", false, true),
			// Preferred never filters: a SKU below the LocalDNS floor stays a valid
			// candidate and simply runs without LocalDNS (resolved per node at
			// launch). Filtering here would strip every candidate from a NodePool
			// pinned to small SKUs, which is not what Preferred means in AKS.
			Entry("when LocalDNS is preferred with k8s >= 1.36 - includes all SKUs",
				v1beta1.LocalDNSModePreferred, "1.36.0", true, true),
			Entry("when LocalDNS is preferred with k8s < 1.36 - includes all SKUs",
				v1beta1.LocalDNSModePreferred, "1.35.0", true, true),
			Entry("when LocalDNS is disabled - includes all SKUs",
				v1beta1.LocalDNSModeDisabled, "", true, true),
			Entry("when LocalDNS is not set - includes all SKUs",
				v1beta1.LocalDNSMode(""), "", true, true),
		)

		Context("Cache invalidation with LocalDNS", func() {
			It("should return different instance type lists when LocalDNS mode changes", func() {
				// First, get instance types with LocalDNS disabled
				nodeClassDisabled := test.AKSNodeClass()
				nodeClassDisabled.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode: v1beta1.LocalDNSModeDisabled,
					VnetDNSOverrides: []v1beta1.LocalDNSZoneOverride{
						{
							Zone:               ".",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationVnetDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
						{
							Zone:               "cluster.local",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
					},
					KubeDNSOverrides: []v1beta1.LocalDNSZoneOverride{
						{
							Zone:               ".",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
						{
							Zone:               "cluster.local",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
					},
				}
				nodeClassDisabled.Status.LocalDNSState = lo.ToPtr(v1beta1.LocalDNSStateDisabled)
				instanceTypesDisabled, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClassDisabled)
				Expect(err).ToNot(HaveOccurred())

				// Now get instance types with LocalDNS required
				nodeClassEnabled := test.AKSNodeClass()
				nodeClassEnabled.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode: v1beta1.LocalDNSModeRequired,
					VnetDNSOverrides: []v1beta1.LocalDNSZoneOverride{
						{
							Zone:               ".",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationVnetDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
						{
							Zone:               "cluster.local",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
					},
					KubeDNSOverrides: []v1beta1.LocalDNSZoneOverride{
						{
							Zone:               ".",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
						{
							Zone:               "cluster.local",
							QueryLogging:       v1beta1.LocalDNSQueryLoggingError,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(100)),
							CacheDuration:      karpv1.MustParseNillableDuration("1h"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("30m"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
					},
				}
				nodeClassEnabled.Status.LocalDNSState = lo.ToPtr(v1beta1.LocalDNSStateEnabled)
				ExpectApplied(ctx, env.Client, nodeClassEnabled)
				instanceTypesEnabled, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClassEnabled)
				Expect(err).ToNot(HaveOccurred())

				// The lists should be different sizes
				Expect(len(instanceTypesEnabled)).To(BeNumerically("<", len(instanceTypesDisabled)),
					"LocalDNS Required should filter out small SKUs")

				getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

				// Verify that small SKUs (< 4 vCPUs) are present when disabled but absent when enabled
				Expect(instanceTypesDisabled).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))),
					"Standard_D2s_v3 (2 vCPUs) should be included when LocalDNS is disabled")
				Expect(instanceTypesEnabled).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))),
					"Standard_D2s_v3 (2 vCPUs) should be excluded when LocalDNS is required")

				// Verify that large SKUs (>= 4 vCPUs) are present in both
				Expect(instanceTypesDisabled).Should(ContainElement(WithTransform(getName, Equal("Standard_D4s_v3"))),
					"Standard_D4s_v3 (4 vCPUs) should be included when LocalDNS is disabled")
				Expect(instanceTypesEnabled).Should(ContainElement(WithTransform(getName, Equal("Standard_D4s_v3"))),
					"Standard_D4s_v3 (4 vCPUs) should be included when LocalDNS is required")
			})
		})

		DescribeTable("Filtering by ArtifactStreaming",
			func(artifactStreaming *v1beta1.ArtifactStreaming, shouldIncludeArm64 bool) {
				nodeClass.Spec.ArtifactStreaming = artifactStreaming
				test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)
				ExpectApplied(ctx, env.Client, nodeClass)
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(instanceTypes).ShouldNot(BeEmpty())

				getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

				if shouldIncludeArm64 {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D16plds_v5"))),
						"ARM64 instance type Standard_D16plds_v5 should be included")
				} else {
					Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_D16plds_v5"))),
						"ARM64 instance type Standard_D16plds_v5 should be excluded")
				}

				// AMD64 instance types should always be included regardless of artifact streaming setting
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))),
					"AMD64 instance type Standard_D2s_v3 should always be included")
			},
			Entry("when artifact streaming is not set (default) - includes ARM64",
				nil, true),
			Entry("when artifact streaming is explicitly enabled - excludes ARM64",
				&v1beta1.ArtifactStreaming{Enabled: lo.ToPtr(true)}, false),
			Entry("when artifact streaming is explicitly disabled - includes ARM64",
				&v1beta1.ArtifactStreaming{Enabled: lo.ToPtr(false)}, true),
		)

		DescribeTable("Filtering architecture by image family",
			func(imageFamily string, shouldIncludeArm64 bool) {
				nodeClass.Spec.ImageFamily = lo.ToPtr(imageFamily)
				test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)
				ExpectApplied(ctx, env.Client, nodeClass)
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(instanceTypes).ShouldNot(BeEmpty())

				getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }
				if shouldIncludeArm64 {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D16plds_v5"))))
				} else {
					Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_D16plds_v5"))))
				}
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
			},
			Entry("Ubuntu supports ARM64", v1beta1.Ubuntu2204ImageFamily, true),
			Entry("Windows2022 excludes ARM64", v1beta1.Windows2022ImageFamily, false),
			Entry("Windows2025 excludes ARM64", v1beta1.Windows2025ImageFamily, false),
		)

		Context("Ephemeral Disk", func() {
			var originalOptions *options.Options
			BeforeEach(func() {
				originalOptions = options.FromContext(ctx)
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						UseSIG: lo.ToPtr(true),
					}))

				// Repopilate instance types based on above ctx
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			})

			AfterEach(func() {
				ctx = options.ToContext(ctx, originalOptions)
				// Clean up instance types
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			})

			Context("FindMaxEphemeralSizeGBAndPlacement(sku *skewer.SKU) -> maximumSizeGB, *placement", func() {
				DescribeTable("should return the maximum eligible ephemeral disk capacity in integer decimal GB",
					func(sku *skewer.SKU, expectedSizeGB int64, expectedPlacement *armcompute.DiffDiskPlacement) {
						sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
						Expect(sizeGB).To(Equal(expectedSizeGB))
						Expect(placement).To(Equal(expectedPlacement))
					},
					Entry("B20ms uses its larger resource disk", fake.MakeSKU("Standard_B20ms"), int64(171), lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)),
					Entry("D128ds v6 is capped before decimal-GB conversion", fake.MakeSKU("Standard_D128ds_v6"), int64(2190), lo.ToPtr(armcompute.DiffDiskPlacementNvmeDisk)),
					Entry("D16plds v5 uses its larger resource disk", fake.MakeSKU("Standard_D16plds_v5"), int64(644), lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)),
					Entry("D2as v6 does not support ephemeral", fake.MakeSKU("Standard_D2as_v6"), int64(0), nil),
					Entry("NC24ads A100 v4 ignores ineligible NVMe", fake.MakeSKU("Standard_NC24ads_A100_v4"), int64(274), lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)),
					Entry("D64s v3 uses cache", fake.MakeSKU("Standard_D64s_v3"), int64(1717), lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)),
					Entry("D2s v3 converts its 50 GiB cache to decimal GB", fake.MakeSKU("Standard_D2s_v3"), int64(53), lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)),
					Entry("A0 does not support ephemeral", fake.MakeSKU("Standard_A0"), int64(0), nil),
					Entry("D2 v2 does not support ephemeral", fake.MakeSKU("Standard_D2_v2"), int64(0), nil),
					Entry("nil SKU", nil, int64(0), nil),
				)

				It("should report the larger eligible resource disk instead of the first cache disk", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "CacheDisk,ResourceDisk")
					sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(50*int64(units.GiB), 10))
					sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(75*int64(units.GiB)/int64(units.MiB), 10))

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(80)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)))
				})
				It("should choose the largest eligible placement before applying the label cap", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "CacheDisk,ResourceDisk")
					sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(2040*int64(units.GiB)+512*int64(units.MiB), 10))
					sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(2041*int64(units.GiB)/int64(units.MiB), 10))

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(2190)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)))
				})
				It("should ignore capacity from an ineligible placement", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "ResourceDisk")
					sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(200*int64(units.GiB), 10))
					sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(100*int64(units.GiB)/int64(units.MiB), 10))

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(107)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)))
				})
				DescribeTable("should reject capacity when placement metadata has no recognized tokens",
					func(placements string) {
						sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", placements)
						sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(200*int64(units.GiB), 10))
						sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(100*int64(units.GiB)/int64(units.MiB), 10))

						sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
						Expect(sizeGB).To(BeZero())
						Expect(placement).To(BeNil())
					},
					Entry("unknown token", "NvmeDiskV2"),
					Entry("empty value", ""),
				)
				It("should reject capacity when placement metadata has a nil value", func() {
					sku := withSKUCapabilityValue(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", nil)

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(BeZero())
					Expect(placement).To(BeNil())
				})
				It("should retain cache and resource fallback when placement metadata is absent", func() {
					sku := withoutEphemeralOSDiskPlacementCapability(fake.MakeSKU("Standard_D64s_v3"))

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(1717)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)))
				})
				It("should infer resource capacity when absent placement metadata has a larger resource disk", func() {
					sku := withoutEphemeralOSDiskPlacementCapability(fake.MakeSKU("Standard_D64s_v3"))
					sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(50*int64(units.GiB), 10))
					sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(75*int64(units.GiB)/int64(units.MiB), 10))

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(80)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)))
				})
				It("should ignore unknown placement tokens alongside a known placement", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "CacheDisk,NvmeDiskV2")
					sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(200*int64(units.GiB), 10))
					sku = withSKUCapability(sku, "NvmeDiskSizeInMiB", strconv.FormatInt(500*int64(units.GiB)/int64(units.MiB), 10))

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(214)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)))
				})
				It("should cap a parseable oversized placement without overflowing", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "ResourceDisk")
					sku = withSKUCapability(sku, "CachedDiskBytes", "0")
					sku = withSKUCapability(sku, "MaxResourceVolumeMB", "9223372036854775807")

					sizeGB, placement := instancetype.FindMaxEphemeralSizeGBAndPlacement(sku)
					Expect(sizeGB).To(Equal(int64(2190)))
					Expect(placement).To(Equal(lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)))
				})
			})
			Context("OS disk placement resolution", func() {
				DescribeTable("should not select an ephemeral placement when Managed is requested",
					func(skuName string, sizeGiB int32) {
						testNodeClass := test.AKSNodeClass(test.WithManagedOSDiskSizeGB(sizeGiB))

						sku := fake.MakeSKU(skuName)
						profile := resolveOSDiskProfile(sku, testNodeClass)
						Expect(profile.Placement).To(BeNil())
						Expect(profile.Type).To(Equal(armcontainerservice.OSDiskTypeManaged))
					},
					Entry("cache disk", "Standard_D2s_v3", int32(50)),
					Entry("resource disk fallback", "Standard_B20ms", int32(128)),
					Entry("NVMe disk", "Standard_D128ds_v6", int32(128)),
				)
				DescribeTable("should keep fit boundaries independent from legacy label values",
					func(skuName string, maxSizeGiB int32, expectedPlacement armcompute.DiffDiskPlacement) {
						testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(maxSizeGiB))
						profile := resolveOSDiskProfile(fake.MakeSKU(skuName), testNodeClass)
						Expect(profile.Placement).ToNot(BeNil())
						Expect(*profile.Placement).To(Equal(expectedPlacement))

						testNodeClass.Spec.OSDiskSizeGB = lo.ToPtr(maxSizeGiB + 1)
						profile = resolveOSDiskProfile(fake.MakeSKU(skuName), testNodeClass)
						Expect(profile.Placement).To(BeNil())
					},
					Entry("D2s v3 fits 50 GiB but not 51 GiB", "Standard_D2s_v3", int32(50), armcompute.DiffDiskPlacementCacheDisk),
					Entry("B20ms fits 160 GiB but not 161 GiB", "Standard_B20ms", int32(160), armcompute.DiffDiskPlacementResourceDisk),
					Entry("D16plds v5 fits 600 GiB but not 601 GiB", "Standard_D16plds_v5", int32(600), armcompute.DiffDiskPlacementResourceDisk),
					Entry("NC24ads A100 v4 fits 256 GiB but not 257 GiB", "Standard_NC24ads_A100_v4", int32(256), armcompute.DiffDiskPlacementCacheDisk),
				)
				DescribeTable("should enforce the global ephemeral OS disk size limit",
					func(sizeGiB int32, expectEphemeral bool) {
						testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(sizeGiB))
						profile := resolveOSDiskProfile(fake.MakeSKU("Standard_D128ds_v6"), testNodeClass)
						Expect(profile.Type).To(Equal(lo.Ternary(expectEphemeral, armcontainerservice.OSDiskTypeEphemeral, armcontainerservice.OSDiskTypeManaged)))
					},
					Entry("2040 GiB", int32(2040), true),
					Entry("2041 GiB", int32(2041), false),
				)
				DescribeTable("should select only eligible placements in AKS order",
					func(placements string, expected armcompute.DiffDiskPlacement) {
						sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", placements)
						sku = withSKUCapability(sku, "NvmeDiskSizeInMiB", strconv.FormatInt(2048*int64(units.GiB)/int64(units.MiB), 10))
						testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(128))

						profile := resolveOSDiskProfile(sku, testNodeClass)
						Expect(profile.Placement).ToNot(BeNil())
						Expect(*profile.Placement).To(Equal(expected))
					},
					Entry("cache only", "CacheDisk", armcompute.DiffDiskPlacementCacheDisk),
					Entry("resource only", "ResourceDisk", armcompute.DiffDiskPlacementResourceDisk),
					Entry("NVMe only", "NvmeDisk", armcompute.DiffDiskPlacementNvmeDisk),
					Entry("all placements prefer cache", "CacheDisk,ResourceDisk,NvmeDisk", armcompute.DiffDiskPlacementCacheDisk),
				)
				It("should reject present placement metadata with no recognized tokens", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "NvmeDiskV2")
					testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(128))

					Expect(resolveOSDiskProfile(sku, testNodeClass).Placement).To(BeNil())
				})
				It("should retain legacy placement inference when placement metadata is absent", func() {
					sku := withoutEphemeralOSDiskPlacementCapability(fake.MakeSKU("Standard_D64s_v3"))
					testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(128))

					profile := resolveOSDiskProfile(sku, testNodeClass)
					Expect(profile.Placement).ToNot(BeNil())
					Expect(*profile.Placement).To(Equal(armcompute.DiffDiskPlacementCacheDisk))
				})
				It("should continue to inferred resource disk when absent metadata cache is too small", func() {
					sku := withoutEphemeralOSDiskPlacementCapability(fake.MakeSKU("Standard_D64s_v3"))
					sku = withSKUCapability(sku, "CachedDiskBytes", strconv.FormatInt(50*int64(units.GiB), 10))
					sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(75*int64(units.GiB)/int64(units.MiB), 10))
					testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(60))

					profile := resolveOSDiskProfile(sku, testNodeClass)
					Expect(profile.Placement).ToNot(BeNil())
					Expect(*profile.Placement).To(Equal(armcompute.DiffDiskPlacementResourceDisk))
				})
				It("should prefer resource disk over NVMe when cache does not fit", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_B20ms"), "SupportedEphemeralOSDiskPlacements", "CacheDisk,ResourceDisk,NvmeDisk")
					sku = withSKUCapability(sku, "NvmeDiskSizeInMiB", strconv.FormatInt(2048*int64(units.GiB)/int64(units.MiB), 10))
					testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(128))

					profile := resolveOSDiskProfile(sku, testNodeClass)
					Expect(profile.Placement).ToNot(BeNil())
					Expect(*profile.Placement).To(Equal(armcompute.DiffDiskPlacementResourceDisk))
				})
				It("should ignore a malformed eligible placement capacity", func() {
					sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "CacheDisk")
					sku = withSKUCapability(sku, "CachedDiskBytes", "invalid")
					testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(1))
					Expect(resolveOSDiskProfile(sku, testNodeClass).Placement).To(BeNil())
				})
			})
			DescribeTable("should reserve exactly one GiB of local storage for Trusted Launch",
				func(sku *skewer.SKU, sizeGiB int32, trustedLaunch *v1beta1.TrustedLaunch, expected bool) {
					testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(sizeGiB))
					testNodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: trustedLaunch}

					Expect(resolveOSDiskProfile(sku, testNodeClass).Type).To(Equal(lo.Ternary(expected, armcontainerservice.OSDiskTypeEphemeral, armcontainerservice.OSDiskTypeManaged)))
				},
				Entry("cache exact fit without Trusted Launch", fake.MakeSKU("Standard_D64s_v3"), int32(1600), nil, true),
				Entry("cache exact fit with vTPM", fake.MakeSKU("Standard_D64s_v3"), int32(1600), &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)}, false),
				Entry("cache one-GiB headroom with Secure Boot", fake.MakeSKU("Standard_D64s_v3"), int32(1599), &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(true)}, true),
				Entry("cache one-GiB headroom with both features", fake.MakeSKU("Standard_D64s_v3"), int32(1599), &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}, true),
				Entry("cache exact fit with both features disabled", fake.MakeSKU("Standard_D64s_v3"), int32(1600), &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(false), SecureBoot: lo.ToPtr(false)}, true),
				Entry("resource exact fit with vTPM", withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "CachedDiskBytes", "0"), int32(512), &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)}, false),
				Entry("resource one-GiB headroom with vTPM", withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "CachedDiskBytes", "0"), int32(511), &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)}, true),
				Entry("NVMe exact fit with Secure Boot", withSKUCapability(fake.MakeSKU("Standard_D128ds_v6"), "NvmeDiskSizeInMiB", "131072"), int32(128), &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(true)}, false),
				Entry("NVMe one-GiB headroom with Secure Boot", withSKUCapability(fake.MakeSKU("Standard_D128ds_v6"), "NvmeDiskSizeInMiB", "131072"), int32(127), &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(true)}, true),
			)
			It("should allow a 2040-GiB disk when the placement has one GiB of Trusted Launch headroom", func() {
				sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), "SupportedEphemeralOSDiskPlacements", "ResourceDisk")
				sku = withSKUCapability(sku, "MaxResourceVolumeMB", strconv.FormatInt(2041*int64(units.GiB)/int64(units.MiB), 10))
				testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(2040))
				testNodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)},
				}

				profile := resolveOSDiskProfile(sku, testNodeClass)
				Expect(profile.Placement).ToNot(BeNil())
				Expect(*profile.Placement).To(Equal(armcompute.DiffDiskPlacementResourceDisk))
			})
			It("should continue to resource disk when Trusted Launch consumes an exact-fit cache boundary", func() {
				testNodeClass := test.AKSNodeClass(test.WithEphemeralOSDiskGB(30))
				testNodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)},
				}

				profile := resolveOSDiskProfile(fake.MakeSKU("Standard_B20ms"), testNodeClass)
				Expect(profile.Placement).ToNot(BeNil())
				Expect(*profile.Placement).To(Equal(armcompute.DiffDiskPlacementResourceDisk))
			})
			Context("ResolveOSDiskProfileFromSKU(sku *skewer.SKU, requestedOSDiskSizeGB *int32) -> OSDiskProfile", func() {
				DescribeTable("should resolve OS disk size and type",
					func(sku *skewer.SKU, requestedOSDiskSizeGB *int32, expected instancetype.OSDiskProfile) {
						profile := instancetype.ResolveOSDiskProfileFromSKU(sku, requestedOSDiskSizeGB, "", false)
						Expect(profile).To(Equal(expected))
					},
					// explicit size: used as-is; ephemeral if it fits within the SKU-supported size
					Entry("explicit size fitting ephemeral", fake.MakeSKU("Standard_D64s_v3"), lo.ToPtr[int32](128),
						instancetype.OSDiskProfile{SizeGB: 128, Type: armcontainerservice.OSDiskTypeEphemeral, Placement: lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)}),
					Entry("explicit size too large for ephemeral", fake.MakeSKU("Standard_D2s_v3"), lo.ToPtr[int32](128),
						instancetype.OSDiskProfile{SizeGB: 128, Type: armcontainerservice.OSDiskTypeManaged}),
					Entry("explicit size on SKU without ephemeral support", fake.MakeSKU("Standard_D2as_v6"), lo.ToPtr[int32](256),
						instancetype.OSDiskProfile{SizeGB: 256, Type: armcontainerservice.OSDiskTypeManaged}),
					Entry("explicit 0 is not treated as auto", fake.MakeSKU("Standard_D2as_v6"), lo.ToPtr[int32](0),
						instancetype.OSDiskProfile{SizeGB: 0, Type: armcontainerservice.OSDiskTypeManaged}),
					Entry("explicit size at the ephemeral limit fits ephemeral", fake.MakeSKU("Standard_D128ds_v6"), lo.ToPtr[int32](2040),
						instancetype.OSDiskProfile{SizeGB: 2040, Type: armcontainerservice.OSDiskTypeEphemeral, Placement: lo.ToPtr(armcompute.DiffDiskPlacementNvmeDisk)}),
					Entry("explicit size above the ephemeral limit falls back to managed", fake.MakeSKU("Standard_D128ds_v6"), lo.ToPtr[int32](2048),
						instancetype.OSDiskProfile{SizeGB: 2048, Type: armcontainerservice.OSDiskTypeManaged}),
					// auto (nil): ephemeral at SKU-supported size (capped 2040GB) above 128GiB, else managed by vCPU
					Entry("auto-sizes ephemeral to SKU-supported size", fake.MakeSKU("Standard_D64s_v3"), nil,
						instancetype.OSDiskProfile{SizeGB: 1600, Type: armcontainerservice.OSDiskTypeEphemeral, Placement: lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk)}),
					Entry("auto uses the larger eligible resource disk when cache is below the threshold", fake.MakeSKU("Standard_B20ms"), nil,
						instancetype.OSDiskProfile{SizeGB: 160, Type: armcontainerservice.OSDiskTypeEphemeral, Placement: lo.ToPtr(armcompute.DiffDiskPlacementResourceDisk)}),
					Entry("caps auto-sized ephemeral at 2040GB", fake.MakeSKU("Standard_D128ds_v6"), nil,
						instancetype.OSDiskProfile{SizeGB: 2040, Type: armcontainerservice.OSDiskTypeEphemeral, Placement: lo.ToPtr(armcompute.DiffDiskPlacementNvmeDisk)}),
					Entry("auto falls back to managed default when ephemeral is not supported", fake.MakeSKU("Standard_D2as_v6"), nil,
						instancetype.OSDiskProfile{SizeGB: 128, Type: armcontainerservice.OSDiskTypeManaged}),
					Entry("auto falls back to managed default for nil SKU", nil, nil,
						instancetype.OSDiskProfile{SizeGB: 128, Type: armcontainerservice.OSDiskTypeManaged}),
				)
				It("should reserve Trusted Launch storage when auto-sizing", func() {
					profile := instancetype.ResolveOSDiskProfileFromSKU(
						fake.MakeSKU("Standard_D64s_v3"), nil, "", true,
					)
					Expect(profile).To(Equal(instancetype.OSDiskProfile{
						SizeGB:    1599,
						Type:      armcontainerservice.OSDiskTypeEphemeral,
						Placement: lo.ToPtr(armcompute.DiffDiskPlacementCacheDisk),
					}))
				})
				It("should honor an explicit Managed type when size is unset", func() {
					profile := instancetype.ResolveOSDiskProfileFromSKU(
						fake.MakeSKU("Standard_D64s_v3"), nil, v1beta1.OSDiskTypeManaged, false,
					)
					Expect(profile).To(Equal(instancetype.OSDiskProfile{SizeGB: 1024, Type: armcontainerservice.OSDiskTypeManaged}))
				})
				DescribeTable("should default managed OS disk size by vCPU count when the SKU cannot use ephemeral",
					func(vcpus int, expectedSizeGB int32) {
						sku := &skewer.SKU{
							Name: lo.ToPtr("Standard_Test"),
							Capabilities: &[]compute.ResourceSkuCapabilities{
								{Name: lo.ToPtr(skewer.VCPUs), Value: lo.ToPtr(strconv.Itoa(vcpus))},
							},
						}
						profile := instancetype.ResolveOSDiskProfileFromSKU(sku, nil, "", false)
						Expect(profile).To(Equal(instancetype.OSDiskProfile{SizeGB: expectedSizeGB, Type: armcontainerservice.OSDiskTypeManaged}))
					},
					Entry("2 vCPUs -> 128GB", 2, int32(128)),
					Entry("7 vCPUs -> 128GB", 7, int32(128)),
					Entry("8 vCPUs -> 256GB", 8, int32(256)),
					Entry("15 vCPUs -> 256GB", 15, int32(256)),
					Entry("16 vCPUs -> 512GB", 16, int32(512)),
					Entry("63 vCPUs -> 512GB", 63, int32(512)),
					Entry("64 vCPUs -> 1024GB", 64, int32(1024)),
					Entry("128 vCPUs -> 1024GB", 128, int32(1024)),
				)
			})
			Context("Capacity", func() {
				It("should report ephemeral-storage capacity matching the auto-resolved OS disk size", func() {
					instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass) // OSDiskSizeGB not set
					Expect(err).ToNot(HaveOccurred())
					capacityByName := map[string]string{}
					for _, it := range instanceTypes {
						capacityByName[it.Name] = it.Capacity.StorageEphemeral().String()
					}
					Expect(capacityByName).To(HaveKeyWithValue("Standard_D64s_v3", "1600G"))   // ephemeral, SKU-supported size
					Expect(capacityByName).To(HaveKeyWithValue("Standard_D128ds_v6", "2040G")) // ephemeral, capped
					Expect(capacityByName).To(HaveKeyWithValue("Standard_D2s_v3", "128G"))     // managed, ephemeral below 128GiB
					Expect(capacityByName).To(HaveKeyWithValue("Standard_D2as_v6", "128G"))    // managed default, <8 vCPUs
				})
				It("should report ephemeral-storage capacity matching the explicit OS disk size", func() {
					nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](256)
					instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					for _, it := range instanceTypes {
						Expect(it.Capacity.StorageEphemeral().String()).To(Equal("256G"))
					}
				})
			})
			Context("Placement", func() {
				It("should prefer NVMe disk if supported for ephemeral", func() {
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_D128ds_v6"},
					})

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm).NotTo(BeNil())
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).NotTo(BeNil())
					Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement)).To(Equal(armcompute.DiffDiskPlacementNvmeDisk))
				})
				It("should not select NVMe ephemeral disk placement if the sku has an nvme disk, supports ephemeral os disk, but doesnt support NVMe placement", func() {
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_NC24ads_A100_v4"},
					})

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm).NotTo(BeNil())
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).NotTo(BeNil())
					Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement)).ToNot(Equal(armcompute.DiffDiskPlacementNvmeDisk))
				})
				It("should prefer cache disk placement when both cache and temp disk support ephemeral and fit the default 128GB threshold", func() {
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_D64s_v3"},
					})
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm).NotTo(BeNil())
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).NotTo(BeNil())
					Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement)).To(Equal(armcompute.DiffDiskPlacementCacheDisk))
				})
				It("should use managed disk when Trusted Launch consumes an exact-fit cache boundary", func() {
					nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](1600)
					nodeClass.Spec.Security = &v1beta1.Security{
						TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)},
					}
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_D64s_v3"},
					})

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					statusController := status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, options.FromContext(ctx).NetworkPolicy, options.FromContext(ctx).NetworkPlugin,
						azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
					ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).ToNot(BeNil())
					Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(1600)))
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).To(BeNil())
					Expect(vm.Properties.SecurityProfile.SecurityType).ToNot(BeNil())
					Expect(*vm.Properties.SecurityProfile.SecurityType).To(Equal(armcompute.SecurityTypesTrustedLaunch))
				})
				It("should use ephemeral cache disk when Trusted Launch has one GiB of headroom", func() {
					nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](1599)
					nodeClass.Spec.Security = &v1beta1.Security{
						TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)},
					}
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_D64s_v3"},
					})

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					statusController := status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, options.FromContext(ctx).NetworkPolicy, options.FromContext(ctx).NetworkPlugin,
						azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
					ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).ToNot(BeNil())
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement).ToNot(BeNil())
					Expect(*vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement).To(Equal(armcompute.DiffDiskPlacementCacheDisk))
					Expect(vm.Properties.SecurityProfile.SecurityType).ToNot(BeNil())
					Expect(*vm.Properties.SecurityProfile.SecurityType).To(Equal(armcompute.SecurityTypesTrustedLaunch))
				})
				It("should select resource disk if cache disk is too small but resource disk fits osDiskSizeGB", func() {
					nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](128) // Standard_B20ms cache is 30 GiB and resource disk is 160 GiB.
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_B20ms"},
					})
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm).NotTo(BeNil())
					Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).ToNot(BeNil())
					Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement)).To(Equal(armcompute.DiffDiskPlacementResourceDisk))
				})
			})
			It("should auto-size ephemeral disk to the SKU-supported size if osDiskSizeGB is not set", func() {
				// Create a NodePool that selects a sku that supports ephemeral
				// SKU Standard_D64s_v3 has 1600GiB of CacheDisk space; with osDiskSizeGB unset, the
				// ephemeral disk is auto-sized to the SKU-supported maximum
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).NotTo(BeNil())
				Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(1600)))
				// should have local disk attached
				Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).NotTo(BeNil())
				Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Option)).To(Equal(armcompute.DiffDiskOptionsLocal))
			})
			It("should cap auto-sized ephemeral disk at 2040GB if osDiskSizeGB is not set", func() {
				// Standard_D128ds_v6 supports NVMe ephemeral placement with 7040GiB available,
				// which exceeds Azure's 2040GiB ephemeral OS disk limit
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D128ds_v6"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).NotTo(BeNil())
				Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(2040)))
				Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).NotTo(BeNil())
				Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement)).To(Equal(armcompute.DiffDiskPlacementNvmeDisk))

				// The published SKU capability label is also capped at 2040GiB, matching the
				// actual OS disk provisioned above, despite 7040GiB of raw NVMe capacity.
				ExpectKubeletNodeLabelsInCustomData(&vm, v1beta1.LabelSKUStorageEphemeralOSMaxSize, "2190")
			})
			It("should auto-size managed disk by vCPU count if osDiskSizeGB is not set and the SKU cannot use ephemeral", func() {
				// Standard_D2as_v6 (2 vCPUs) does not support ephemeral OS disk
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2as_v6"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).NotTo(BeNil())
				Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(128)))
				Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).To(BeNil())
			})
			It("should fail to provision if ephemeral disk ask for is too large", func() {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1beta1.LabelSKUStorageEphemeralOSMaxSize,
					Operator: v1.NodeSelectorOpGt,
					Values:   []string{"100000"},
				}) // No InstanceType will match this requirement
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

			})
			It("should select an ephemeral disk if LabelSKUStorageEphemeralOSMaxSize is set and os disk size fits", func() {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1beta1.LabelSKUStorageEphemeralOSMaxSize,
					Operator: v1.NodeSelectorOpGt,
					Values:   []string{"0"},
				})
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](30)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).NotTo(BeNil())
				Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(30)))
				Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Option)).To(Equal(armcompute.DiffDiskOptionsLocal))
			})
			It("should use ephemeral disk if supported, and set disk size to OSDiskSizeGB from node class", func() {
				// Create a Nodepool that selects a sku that supports ephemeral
				// SKU Standard_D64s_v3 has 1600GiB of CacheDisk space, so we expect we can create an ephemeral disk with size 256GB
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](256)
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).NotTo(BeNil())
				Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(256)))
				Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Option)).To(Equal(armcompute.DiffDiskOptionsLocal))
			})
			It("should not use ephemeral disk if ephemeral is supported, but we don't have enough space", func() {
				// Create a Nodepool that selects a sku that supports ephemeral Standard_D2s_v3
				// Standard_D2s_V3 has 50GiB Of CacheDisk space,
				// and has 16GiB of Temp Disk Space.
				// The requested 128GB does not fit, so this VM should be created without local disk
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](128)
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2s_v3"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Properties.StorageProfile.OSDisk.DiskSizeGB).NotTo(BeNil())
				Expect(*vm.Properties.StorageProfile.OSDisk.DiskSizeGB).To(Equal(int32(128)))
				Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).To(BeNil())
			})

			It("should select NvmeDisk for v6 skus with maxNvmeDiskSize > 0", func() {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D128ds_v6"}})
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](100)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())

				Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).NotTo(BeNil())
				Expect(lo.FromPtr(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings.Placement)).To(Equal(armcompute.DiffDiskPlacementNvmeDisk))
			})
		})

		Context("Custom DNS", func() {
			It("should support provisioning with custom DNS server from options", func() {
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						ClusterDNSServiceIP: lo.ToPtr("10.244.0.1"),
					}),
				)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)

				expectedFlags := map[string]string{
					"cluster-dns": "10.244.0.1",
				}

				ExpectKubeletFlags(azureEnv, customData, expectedFlags)
			})
		})

		Context("Node hardening", func() {
			It("should configure hardened reservations and eviction thresholds when enabled", func() {
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						EnableNodeHardening: lo.ToPtr(true),
					}),
				)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)

				expectedFlags := map[string]string{
					"enforce-node-allocatable":      "pods,kube-reserved,system-reserved",
					"eviction-max-pod-grace-period": "60",
				}

				ExpectKubeletFlags(azureEnv, customData, expectedFlags)
				kubeletFlags := ExpectKubeletFlagsPassed(customData)
				ExpectSoftEvictionThresholds(customData, "500Mi")
				Expect(kubeletFlags).To(ContainSubstring("memory.available<250Mi"))
				Expect(kubeletFlags).To(ContainSubstring("nodefs.available<10%"))
				Expect(kubeletFlags).To(ContainSubstring("nodefs.inodesFree<5%"))
				Expect(kubeletFlags).To(ContainSubstring("--eviction-soft-grace-period="))
				Expect(kubeletFlags).To(ContainSubstring("memory.available=30s"))
				Expect(kubeletFlags).To(ContainSubstring("nodefs.available=2m0s"))
				Expect(kubeletFlags).To(ContainSubstring("nodefs.inodesFree=2m0s"))
				Expect(kubeletFlags).ToNot(ContainSubstring("pid="))
				Expect(kubeletFlags).ToNot(ContainSubstring("pid.available<"))
			})

			It("should let AKSNodeClass.spec.kubelet override evictionHard and kubeReserved", func() {
				// Overrides must apply even when node hardening is disabled — this is
				// the RP-parity path where a customer sets kubelet knobs via the
				// AKSNodeClass without opting in to hardening.
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					EvictionHard: &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("333Mi")},
					KubeReserved: &v1beta1.KubeReserved{CPUMillicores: lo.ToPtr(int32(250)), MemoryMB: lo.ToPtr(int32(1024))},
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)
				kubeletFlags := ExpectKubeletFlagsPassed(customData)
				// Customer eviction-hard override wins for memory.available; the
				// unset filesystem/pid signals fall back to Karpenter's baseline.
				Expect(kubeletFlags).To(ContainSubstring("memory.available<333Mi"))
				Expect(kubeletFlags).To(ContainSubstring("nodefs.available<10%"))
				Expect(kubeletFlags).To(ContainSubstring("nodefs.inodesFree<5%"))
				Expect(kubeletFlags).To(ContainSubstring("pid.available<2000"))
				// Customer kube-reserved values win per key; pid inherits from
				// Karpenter's baseline (KubeReservedPIDs).
				ExpectKubeReservedResources(customData, "cpu=250m", "memory=1024Mi", "pid=1000")
			})

			It("should let AKSNodeClass.spec.kubelet overrides win over node hardening defaults", func() {
				// The overlay is applied after the hardening defaults, so customer
				// keys must win even with hardening enabled while unset keys keep
				// the hardened baseline.
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						EnableNodeHardening: lo.ToPtr(true),
					}),
				)
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					EvictionHard:              &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("333Mi")},
					EvictionSoft:              &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("444Mi")},
					EvictionSoftGracePeriod:   &v1beta1.EvictionSoftGracePeriod{MemoryAvailable: lo.ToPtr(karpv1.MustParseNillableDuration("30s"))},
					EvictionMaxPodGracePeriod: lo.ToPtr(int32(120)),
					KubeReserved:              &v1beta1.KubeReserved{CPUMillicores: lo.ToPtr(int32(250)), MemoryMB: lo.ToPtr(int32(1024))},
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)
				kubeletFlags := ExpectKubeletFlagsPassed(customData)
				// Customer eviction-hard override wins for memory.available.
				Expect(kubeletFlags).To(ContainSubstring("memory.available<333Mi"))
				// Customer soft-eviction and max-pod-grace overrides win over the hardened baseline.
				ExpectSoftEvictionThresholds(customData, "444Mi")
				Expect(kubeletFlags).To(ContainSubstring("eviction-max-pod-grace-period=120"))
				Expect(kubeletFlags).To(ContainSubstring("enforce-node-allocatable=pods,kube-reserved,system-reserved"))
				// Customer kube-reserved values win per key; hardening omits the
				// legacy PID reservation.
				ExpectKubeReservedResources(customData, "cpu=250m", "memory=1024Mi")
			})
		})

		Context("Nodepool with KubeletConfig", func() {
			It("should support provisioning with kubeletConfig, computeResources and maxPods not specified", func() {
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					CPUManagerPolicy:            lo.ToPtr("static"),
					CPUCFSQuota:                 lo.ToPtr(true),
					CPUCFSQuotaPeriod:           metav1.Duration{},
					ImageGCHighThresholdPercent: lo.ToPtr(int32(30)),
					ImageGCLowThresholdPercent:  lo.ToPtr(int32(20)),
					TopologyManagerPolicy:       lo.ToPtr("best-effort"),
					AllowedUnsafeSysctls:        []string{"Allowed", "Unsafe", "Sysctls"},
					ContainerLogMaxSize:         lo.ToPtr("42Mi"),
					ContainerLogMaxFiles:        lo.ToPtr[int32](13),
					PodPidsLimit:                lo.ToPtr[int64](99),
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)

				expectedFlags := map[string]string{
					"image-gc-high-threshold": "30",
					"image-gc-low-threshold":  "20",
					"cpu-cfs-quota":           "true",
					"max-pods":                "250",
					"topology-manager-policy": "best-effort",
					"container-log-max-size":  "42Mi",
					"allowed-unsafe-sysctls":  "Allowed,Unsafe,Sysctls",
					"cpu-manager-policy":      "static",
					"container-log-max-files": "13",
					"pod-max-pids":            "99",
				}

				ExpectKubeletFlags(azureEnv, customData, expectedFlags)
				ExpectHardEvictionThresholds(customData, "100Mi")
				Expect(customData).To(SatisfyAny( // AKS default
					ContainSubstring("--system-reserved=cpu=0,memory=0"),
					ContainSubstring("--system-reserved=memory=0,cpu=0"),
				))
				ExpectKubeReservedResources(customData, "cpu=100m", "memory=2Gi", "pid=1000")
			})
		})

		Context("Nodepool with KubeletConfig on a kubenet Cluster", func() {
			var originalOptions *options.Options

			BeforeEach(func() {
				originalOptions = options.FromContext(ctx)
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						NetworkPlugin: lo.ToPtr("kubenet"),
					}))
			})

			AfterEach(func() {
				ctx = options.ToContext(ctx, originalOptions)
			})
			It("should not include cilium or azure cni vnet labels", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)
				// Since the network plugin is not "azure" it should not include the following kubeletLabels
				Expect(customData).To(Not(SatisfyAny(
					ContainSubstring("kubernetes.azure.com/network-subnet=aks-subnet"),
					ContainSubstring("kubernetes.azure.com/nodenetwork-vnetguid=a519e60a-cac0-40b2-b883-084477fe6f5c"),
					ContainSubstring("kubernetes.azure.com/podnetwork-type=overlay"),
				)))
			})
			It("should support provisioning with kubeletConfig, computeResources and maxPods not specified", func() {
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					CPUManagerPolicy:            lo.ToPtr("static"),
					CPUCFSQuota:                 lo.ToPtr(true),
					CPUCFSQuotaPeriod:           metav1.Duration{},
					ImageGCHighThresholdPercent: lo.ToPtr(int32(30)),
					ImageGCLowThresholdPercent:  lo.ToPtr(int32(20)),
					TopologyManagerPolicy:       lo.ToPtr("best-effort"),
					AllowedUnsafeSysctls:        []string{"Allowed", "Unsafe", "Sysctls"},
					ContainerLogMaxSize:         lo.ToPtr("42Mi"),
					ContainerLogMaxFiles:        lo.ToPtr[int32](13),
					PodPidsLimit:                lo.ToPtr[int64](99),
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)
				expectedFlags := map[string]string{
					"max-pods":                "110",
					"image-gc-low-threshold":  "20",
					"image-gc-high-threshold": "30",
					"cpu-cfs-quota":           "true",
					"topology-manager-policy": "best-effort",
					"container-log-max-size":  "42Mi",
					"allowed-unsafe-sysctls":  "Allowed,Unsafe,Sysctls",
					"cpu-manager-policy":      "static",
					"container-log-max-files": "13",
					"pod-max-pids":            "99",
				}
				ExpectKubeletFlags(azureEnv, customData, expectedFlags)
				ExpectHardEvictionThresholds(customData, "100Mi")
				Expect(customData).To(SatisfyAny( // AKS default
					ContainSubstring("--system-reserved=cpu=0,memory=0"),
					ContainSubstring("--system-reserved=memory=0,cpu=0"),
				))
				ExpectKubeReservedResources(customData, "cpu=100m", "memory=2Gi", "pid=1000")
			})
			It("should support provisioning with kubeletConfig, computeResources and maxPods specified", func() {
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					CPUManagerPolicy:            lo.ToPtr("static"),
					CPUCFSQuota:                 lo.ToPtr(true),
					CPUCFSQuotaPeriod:           metav1.Duration{},
					ImageGCHighThresholdPercent: lo.ToPtr(int32(30)),
					ImageGCLowThresholdPercent:  lo.ToPtr(int32(20)),
					TopologyManagerPolicy:       lo.ToPtr("best-effort"),
					AllowedUnsafeSysctls:        []string{"Allowed", "Unsafe", "Sysctls"},
					ContainerLogMaxSize:         lo.ToPtr("42Mi"),
					ContainerLogMaxFiles:        lo.ToPtr[int32](13),
					PodPidsLimit:                lo.ToPtr[int64](99),
				}
				nodeClass.Spec.MaxPods = lo.ToPtr(int32(15))

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				customData := ExpectDecodedCustomData(azureEnv)
				expectedFlags := map[string]string{
					"max-pods":                "15",
					"image-gc-low-threshold":  "20",
					"image-gc-high-threshold": "30",
					"cpu-cfs-quota":           "true",
					"topology-manager-policy": "best-effort",
					"container-log-max-size":  "42Mi",
					"allowed-unsafe-sysctls":  "Allowed,Unsafe,Sysctls",
					"cpu-manager-policy":      "static",
					"container-log-max-files": "13",
					"pod-max-pids":            "99",
				}

				ExpectKubeletFlags(azureEnv, customData, expectedFlags)
				ExpectHardEvictionThresholds(customData, "100Mi")
				Expect(customData).To(SatisfyAny( // AKS default
					ContainSubstring("--system-reserved=cpu=0,memory=0"),
					ContainSubstring("--system-reserved=memory=0,cpu=0"),
				))
				ExpectKubeReservedResources(customData, "cpu=100m", "memory=350Mi", "pid=1000")
			})
		})

		Context("ImageReference", func() {
			It("should use shared image gallery images when options are set to UseSIG", func() {
				options := test.Options(test.OptionsFields{
					UseSIG: lo.ToPtr(true),
				})
				ctx = options.ToContext(ctx)
				statusController := status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, options.ParsedDiskEncryptionSetID, options.NetworkPolicy, options.NetworkPlugin,
					azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, options.SystemNamespace)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Expect virtual machine to have a shared image gallery id set on it
				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
				Expect(vm.Properties.StorageProfile.ImageReference.ID).ShouldNot(BeNil())
				Expect(vm.Properties.StorageProfile.ImageReference.CommunityGalleryImageID).Should(BeNil())

				Expect(*vm.Properties.StorageProfile.ImageReference.ID).To(ContainSubstring(options.SIGSubscriptionID))
				Expect(*vm.Properties.StorageProfile.ImageReference.ID).To(ContainSubstring("AKSUbuntu"))
			})
			It("should use Community Images when options are set to UseSIG=false", func() {
				options := test.Options(test.OptionsFields{
					UseSIG: lo.ToPtr(false),
				})
				ctx = options.ToContext(ctx)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Properties.StorageProfile.ImageReference.CommunityGalleryImageID).Should(Not(BeNil()))

			})

		})

		Context("ImageProvider + Image Family", func() {

			kubernetesVersion := lo.Must(env.KubernetesInterface.Discovery().ServerVersion()).String()
			expectUseAzureLinux3 := imagefamily.UseAzureLinux3(kubernetesVersion)
			azureLinuxGen2ImageDefinition := lo.Ternary(expectUseAzureLinux3, imagefamily.AzureLinux3Gen2ImageDefinition, imagefamily.AzureLinuxGen2ImageDefinition)
			azureLinuxGen1ImageDefinition := lo.Ternary(expectUseAzureLinux3, imagefamily.AzureLinux3Gen1ImageDefinition, imagefamily.AzureLinuxGen1ImageDefinition)
			azureLinuxGen2ArmImageDefinition := lo.Ternary(expectUseAzureLinux3, imagefamily.AzureLinux3Gen2ArmImageDefinition, imagefamily.AzureLinuxGen2ArmImageDefinition)

			v132 := new(semver.MustParse("1.32.0"))
			v137 := new(semver.MustParse("1.37.0"))

			DescribeTable("should select the right Shared Image Gallery image for a given instance type", func(
				instanceType string,
				imageFamily string,
				expectedImageDefinition string,
				expectedGalleryRG string,
				expectedGalleryURL string,
				minK8sVersion *semver.Version, // Minimum bound (inclusive) for which this test case applies
				maxK8sVersion *semver.Version, // Maximum bound (exclusive) for which this test case applies
			) {
				kubernetesVersion, err := semver.Parse(lo.FromPtr(nodeClass.Status.KubernetesVersion))
				Expect(err).ToNot(HaveOccurred())
				if minK8sVersion != nil && kubernetesVersion.LT(*minK8sVersion) {
					Skip(fmt.Sprintf("requires Kubernetes >= %s; found %s", *minK8sVersion, kubernetesVersion))
				}
				if maxK8sVersion != nil && !kubernetesVersion.LT(*maxK8sVersion) {
					Skip(fmt.Sprintf("requires Kubernetes < %s; found %s", *maxK8sVersion, kubernetesVersion))
				}

				options := test.Options(test.OptionsFields{
					UseSIG: lo.ToPtr(true),
				})
				ctx = options.ToContext(ctx)
				statusController := status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, options.ParsedDiskEncryptionSetID, options.NetworkPolicy, options.NetworkPlugin,
					azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, options.SystemNamespace)

				nodeClass.Spec.ImageFamily = lo.ToPtr(imageFamily)
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{instanceType}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())

				expectedPrefix := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Compute/galleries/%s/images/%s", options.SIGSubscriptionID, expectedGalleryRG, expectedGalleryURL, expectedImageDefinition)
				Expect(*vm.Properties.StorageProfile.ImageReference.ID).To(ContainSubstring(expectedPrefix))

			},

				Entry("Gen2, Gen1 instance type with Ubuntu2204 image family", "Standard_D2_v5", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen2ImageDefinition, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, nil, v137),
				Entry("Gen1 instance type with Ubuntu2204 image family", "Standard_D2_v3", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen1ImageDefinition, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, nil, v137),
				Entry("ARM instance type with Ubuntu2204 image family", "Standard_D16plds_v5", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen2ArmImageDefinition, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, nil, v137),
				Entry("Gen2 instance type with Ubuntu2404 image family", "Standard_D2_v5", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen2ImageDefinition, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, v132, nil),
				Entry("Gen1 instance type with Ubuntu2404 image family", "Standard_D2_v3", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen1ImageDefinition, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, v132, nil),
				Entry("ARM instance type with Ubuntu2404 image family", "Standard_D16plds_v5", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen2ArmImageDefinition, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, v132, nil),
				Entry("Gen2 instance type with AzureLinux image family", "Standard_D2_v5", v1beta1.AzureLinuxImageFamily, azureLinuxGen2ImageDefinition, imagefamily.AKSAzureLinuxResourceGroup, imagefamily.AKSAzureLinuxGalleryName, nil, nil),
				Entry("Gen1 instance type with AzureLinux image family", "Standard_D2_v3", v1beta1.AzureLinuxImageFamily, azureLinuxGen1ImageDefinition, imagefamily.AKSAzureLinuxResourceGroup, imagefamily.AKSAzureLinuxGalleryName, nil, nil),
				Entry("ARM instance type with AzureLinux image family", "Standard_D16plds_v5", v1beta1.AzureLinuxImageFamily, azureLinuxGen2ArmImageDefinition, imagefamily.AKSAzureLinuxResourceGroup, imagefamily.AKSAzureLinuxGalleryName, nil, nil),
			)
			DescribeTable("should select the right image for a given instance type",
				func(
					instanceType string,
					imageFamily string,
					expectedImageDefinition string,
					expectedGalleryURL string,
					minK8sVersion *semver.Version, // Minimum bound (inclusive) for which this test case applies
					maxK8sVersion *semver.Version, // Maximum bound (exclusive) for which this test case applies
				) {
					kubernetesVersion, err := semver.Parse(lo.FromPtr(nodeClass.Status.KubernetesVersion))
					Expect(err).ToNot(HaveOccurred())
					if minK8sVersion != nil && kubernetesVersion.LT(*minK8sVersion) {
						Skip(fmt.Sprintf("requires Kubernetes >= %s; found %s", *minK8sVersion, kubernetesVersion))
					}
					if maxK8sVersion != nil && !kubernetesVersion.LT(*maxK8sVersion) {
						Skip(fmt.Sprintf("requires Kubernetes < %s; found %s", *maxK8sVersion, kubernetesVersion))
					}

					statusController := status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, options.FromContext(ctx).NetworkPolicy, options.FromContext(ctx).NetworkPlugin,
						azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
					nodeClass.Spec.ImageFamily = lo.ToPtr(imageFamily)
					coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{instanceType}})
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
					pod := coretest.UnschedulablePod(coretest.PodOptions{})
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
					Expect(vm.Properties.StorageProfile.ImageReference.CommunityGalleryImageID).ToNot(BeNil())
					parts := strings.Split(*vm.Properties.StorageProfile.ImageReference.CommunityGalleryImageID, "/")
					Expect(parts[2]).To(Equal(expectedGalleryURL))
					Expect(parts[4]).To(Equal(expectedImageDefinition))

					// Need to reset env since we are doing these nested tests
					cluster.Reset()
					azureEnv.Reset(ctx)
				},
				Entry("Gen2, Gen1 instance type with Ubuntu2204 image family",
					"Standard_D2_v5", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen2ImageDefinition, imagefamily.AKSUbuntuPublicGalleryURL, nil, v137),
				Entry("Gen1 instance type with Ubuntu2204 image family",
					"Standard_D2_v3", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen1ImageDefinition, imagefamily.AKSUbuntuPublicGalleryURL, nil, v137),
				Entry("ARM instance type with Ubuntu2204 image family",
					"Standard_D16plds_v5", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen2ArmImageDefinition, imagefamily.AKSUbuntuPublicGalleryURL, nil, v137),
				Entry("Gen2 instance type with Ubuntu2404 image family",
					"Standard_D2_v5", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen2ImageDefinition, imagefamily.AKSUbuntuPublicGalleryURL, v132, nil),
				Entry("Gen1 instance type with Ubuntu2404 image family",
					"Standard_D2_v3", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen1ImageDefinition, imagefamily.AKSUbuntuPublicGalleryURL, v132, nil),
				Entry("ARM instance type with Ubuntu2404 image family",
					"Standard_D16plds_v5", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen2ArmImageDefinition, imagefamily.AKSUbuntuPublicGalleryURL, v132, nil),
				Entry("Gen2 instance type with AzureLinux image family",
					"Standard_D2_v5", v1beta1.AzureLinuxImageFamily, azureLinuxGen2ImageDefinition, imagefamily.AKSAzureLinuxPublicGalleryURL, nil, nil),
				Entry("Gen1 instance type with AzureLinux image family",
					"Standard_D2_v3", v1beta1.AzureLinuxImageFamily, azureLinuxGen1ImageDefinition, imagefamily.AKSAzureLinuxPublicGalleryURL, nil, nil),
				Entry("ARM instance type with AzureLinux image family",
					"Standard_D16plds_v5", v1beta1.AzureLinuxImageFamily, azureLinuxGen2ArmImageDefinition, imagefamily.AKSAzureLinuxPublicGalleryURL, nil, nil),
			)
		})

		Context("Instance Types", func() {
			It("should support provisioning with no labels", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should have VM identity set", func() {
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						NodeIdentities: []string{
							"/subscriptions/1234/resourceGroups/mcrg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/myid1",
							"/subscriptions/1234/resourceGroups/mcrg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/myid2",
						},
					}))

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Identity).ToNot(BeNil())

				Expect(lo.FromPtr(vm.Identity.Type)).To(Equal(armcompute.ResourceIdentityTypeUserAssigned))
				Expect(vm.Identity.UserAssignedIdentities).ToNot(BeNil())
				Expect(vm.Identity.UserAssignedIdentities).To(HaveLen(2))
				Expect(vm.Identity.UserAssignedIdentities).To(HaveKey("/subscriptions/1234/resourceGroups/mcrg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/myid1"))
				Expect(vm.Identity.UserAssignedIdentities).To(HaveKey("/subscriptions/1234/resourceGroups/mcrg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/myid2"))
			})
			Context("VM Profile", func() {
				It("should have OS disk and network interface set to auto-delete", func() {
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm.Properties).ToNot(BeNil())

					Expect(vm.Properties.StorageProfile).ToNot(BeNil())
					Expect(vm.Properties.StorageProfile.OSDisk).ToNot(BeNil())
					osDiskDeleteOption := vm.Properties.StorageProfile.OSDisk.DeleteOption
					Expect(osDiskDeleteOption).ToNot(BeNil())
					Expect(lo.FromPtr(osDiskDeleteOption)).To(Equal(armcompute.DiskDeleteOptionTypesDelete))

					Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())

					for _, nic := range vm.Properties.NetworkProfile.NetworkInterfaces {
						nicDeleteOption := nic.Properties.DeleteOption
						Expect(nicDeleteOption).To(Not(BeNil()))
						Expect(lo.FromPtr(nicDeleteOption)).To(Equal(armcompute.DeleteOptionsDelete))
					}
				})
				It("should not create unneeded secondary ips for azure cni with overlay", func() {
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm.Properties).ToNot(BeNil())

					Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
					Expect(len(vm.Properties.NetworkProfile.NetworkInterfaces)).To(Equal(1))
					Expect(lo.FromPtr(vm.Properties.NetworkProfile.NetworkInterfaces[0].Properties.Primary)).To(BeTrue())

					Expect(azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					nic := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop().Interface
					Expect(nic.Properties).ToNot(BeNil())

					Expect(len(nic.Properties.IPConfigurations)).To(Equal(1))
				})
			})
		})

		Context("GPU Workloads + Nodes", func() {
			It("should schedule non-GPU pod onto the cheapest non-GPU capable node", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Properties).ToNot(BeNil())
				Expect(vm.Properties.HardwareProfile).ToNot(BeNil())
				Expect(utils.IsNvidiaEnabledSKU(string(*vm.Properties.HardwareProfile.VMSize))).To(BeFalse())

				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-count", "0"))
			})

			It("should schedule GPU pod on GPU capable node", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name: "samples-tf-mnist-demo",
						Labels: map[string]string{
							"app": "samples-tf-mnist-demo",
						},
					},
					Image: "mcr.microsoft.com/azuredocs/samples-tf-mnist-demo:gpu",
					ResourceRequirements: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
					RestartPolicy: v1.RestartPolicy("OnFailure"),
					Tolerations: []v1.Toleration{
						{
							Key:      "sku",
							Operator: v1.TolerationOpEqual,
							Value:    "gpu",
							Effect:   v1.TaintEffectNoSchedule,
						},
					},
				})

				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				// the following checks assume Standard_NC16as_T4_v3 (surprisingly the cheapest GPU in the test set), so test the assumption
				Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceTypeStable, "Standard_NC16as_T4_v3"))

				// Verify GPU related settings in bootstrap (assuming one Standard_NC16as_T4_v3)
				customData := ExpectDecodedCustomData(azureEnv)
				Expect(customData).To(SatisfyAll(
					ContainSubstring("GPU_NODE=true"),
					ContainSubstring("SGX_NODE=false"),
					ContainSubstring("MIG_NODE=false"),
					ContainSubstring("CONFIG_GPU_DRIVER_IF_NEEDED=true"),
					ContainSubstring("ENABLE_GPU_DEVICE_PLUGIN_IF_NEEDED=false"),
					ContainSubstring("GPU_DRIVER_TYPE=\"cuda-lts\""),
					ContainSubstring(fmt.Sprintf("GPU_DRIVER_VERSION=\"%s\"", utils.NvidiaCudaLTSDriverVersion)),
					ContainSubstring(fmt.Sprintf("GPU_IMAGE_SHA=\"%s\"", utils.AKSGPUCudaLTSVersionSuffix)),
					ContainSubstring("GPU_NEEDS_FABRIC_MANAGER=\"false\""),
					ContainSubstring("GPU_INSTANCE_PROFILE=\"\""),
				))

				// Verify that the node the pod was scheduled on has GPU resource and labels set
				Expect(node.Status.Allocatable).To(HaveKeyWithValue(v1.ResourceName("nvidia.com/gpu"), resource.MustParse("1")))
				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-name", "T4"))
				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-manufacturer", v1beta1.ManufacturerNvidia))
				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-count", "1"))
			})
		})

		Context("Bootstrap", func() {
			var (
				kubeletFlags          string
				customData            string
				minorVersion          uint64
				credentialProviderURL string
			)
			BeforeEach(func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
				customData = ExpectDecodedCustomData(azureEnv)
				kubeletFlags = ExpectKubeletFlagsPassed(customData)

				k8sVersion, err := azureEnv.KubernetesVersionProvider.KubeServerVersion(ctx)
				Expect(err).To(BeNil())
				minorVersion = semver.MustParse(k8sVersion).Minor
				credentialProviderURL = bootstrap.CredentialProviderURL(k8sVersion, "amd64")
			})

			It("should include or exclude --keep-terminated-pod-volumes based on kubelet version", func() {
				if minorVersion < 31 {
					Expect(kubeletFlags).To(ContainSubstring("--keep-terminated-pod-volumes"))
				} else {
					Expect(kubeletFlags).ToNot(ContainSubstring("--keep-terminated-pod-volumes"))
				}
			})

			It("should include correct flags and credential provider URL when CredentialProviderURL is not empty", func() {
				if credentialProviderURL != "" {
					Expect(kubeletFlags).ToNot(ContainSubstring("--azure-container-registry-config"))
					Expect(kubeletFlags).To(ContainSubstring("--image-credential-provider-config=/var/lib/kubelet/credential-provider-config.yaml"))
					Expect(kubeletFlags).To(ContainSubstring("--image-credential-provider-bin-dir=/var/lib/kubelet/credential-provider"))
					Expect(customData).To(ContainSubstring(credentialProviderURL))
				}
			})

			It("should include correct flags when CredentialProviderURL is empty", func() {
				if credentialProviderURL == "" {
					Expect(kubeletFlags).To(ContainSubstring("--azure-container-registry-config"))
					Expect(kubeletFlags).ToNot(ContainSubstring("--image-credential-provider-config"))
					Expect(kubeletFlags).ToNot(ContainSubstring("--image-credential-provider-bin-dir"))
				}
			})

			It("should include karpenter.sh/unregistered taint", func() {
				Expect(kubeletFlags).To(ContainSubstring("--register-with-taints=" + karpv1.UnregisteredNoExecuteTaint.ToString()))
			})
		})

		DescribeTable("Azure CNI node labels and agentbaker network plugin", func(
			networkPlugin, networkPluginMode, networkDataplane, expectedAgentBakerNetPlugin string,
			expectedNodeLabels sets.Set[string]) {
			options := test.Options(test.OptionsFields{
				NetworkPlugin:     lo.ToPtr(networkPlugin),
				NetworkPluginMode: lo.ToPtr(networkPluginMode),
				NetworkDataplane:  lo.ToPtr(networkDataplane),
			})
			ctx = options.ToContext(ctx)

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
			ExpectScheduled(ctx, env.Client, pod)
			customData := ExpectDecodedCustomData(azureEnv)

			Expect(customData).To(ContainSubstring(fmt.Sprintf("NETWORK_PLUGIN=%s", expectedAgentBakerNetPlugin)))

			for label := range expectedNodeLabels {
				Expect(customData).To(ContainSubstring(label))
			}
		},
			Entry("Azure CNI V1",
				"azure", "", "",
				"azure", sets.New[string]()),
			Entry("Azure CNI w Overlay",
				"azure", "overlay", "",
				"none",
				sets.New(
					"kubernetes.azure.com/azure-cni-overlay=true",
					"kubernetes.azure.com/network-subnet=aks-subnet",
					"kubernetes.azure.com/nodenetwork-vnetguid=a519e60a-cac0-40b2-b883-084477fe6f5c",
					"kubernetes.azure.com/podnetwork-type=overlay",
				)),
			Entry("Network Plugin none",
				"none", "", "", "none",
				sets.New[string]()),
			Entry("Azure CNI w Overlay w Cilium",
				"azure", "overlay", "cilium",
				"none",
				sets.New(
					"kubernetes.azure.com/azure-cni-overlay=true",
					"kubernetes.azure.com/network-subnet=aks-subnet",
					"kubernetes.azure.com/nodenetwork-vnetguid=a519e60a-cac0-40b2-b883-084477fe6f5c",
					"kubernetes.azure.com/podnetwork-type=overlay",
					"kubernetes.azure.com/ebpf-dataplane=cilium",
				)),
			Entry("Cilium w feature flag Microsoft.ContainerService/EnableCiliumNodeSubnet",
				"azure", "", "cilium",
				"none",
				sets.New("kubernetes.azure.com/ebpf-dataplane=cilium")),
		)

		Context("LoadBalancer", func() {
			resourceGroup := "test-resourceGroup"

			It("should include loadbalancer backend pools on the allocated VMs", func() {
				standardLB := test.MakeStandardLoadBalancer(resourceGroup, loadbalancer.SLBName, true)
				internalLB := test.MakeStandardLoadBalancer(resourceGroup, loadbalancer.InternalSLBName, false)

				azureEnv.LoadBalancersAPI.LoadBalancers.Store(lo.FromPtr(standardLB.ID), standardLB)
				azureEnv.LoadBalancersAPI.LoadBalancers.Store(lo.FromPtr(internalLB.ID), internalLB)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				iface := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop().Interface

				Expect(iface.Properties.IPConfigurations).ToNot(BeEmpty())
				Expect(lo.FromPtr(iface.Properties.IPConfigurations[0].Properties.Primary)).To(Equal(true))

				backendPools := iface.Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools
				Expect(backendPools).To(HaveLen(3))
				Expect(lo.FromPtr(backendPools[0].ID)).To(Equal("/subscriptions/subscriptionID/resourceGroups/test-resourceGroup/providers/Microsoft.Network/loadBalancers/kubernetes/backendAddressPools/kubernetes"))
				Expect(lo.FromPtr(backendPools[1].ID)).To(Equal("/subscriptions/subscriptionID/resourceGroups/test-resourceGroup/providers/Microsoft.Network/loadBalancers/kubernetes/backendAddressPools/aksOutboundBackendPool"))
				Expect(lo.FromPtr(backendPools[2].ID)).To(Equal("/subscriptions/subscriptionID/resourceGroups/test-resourceGroup/providers/Microsoft.Network/loadBalancers/kubernetes-internal/backendAddressPools/kubernetes"))
			})

			outboundBackendPoolIDs := []string{
				"/subscriptions/subscriptionID/resourceGroups/test-resourceGroup/providers/Microsoft.Network/loadBalancers/kubernetes/backendAddressPools/aksOutboundBackendPool",
			}

			DescribeTable("should filter inbound loadbalancer backend pools when the exclusion label is present", func(labelValue string) {
				standardLB := test.MakeStandardLoadBalancer(resourceGroup, loadbalancer.SLBName, true)
				internalLB := test.MakeStandardLoadBalancer(resourceGroup, loadbalancer.InternalSLBName, false)

				azureEnv.LoadBalancersAPI.LoadBalancers.Store(lo.FromPtr(standardLB.ID), standardLB)
				azureEnv.LoadBalancersAPI.LoadBalancers.Store(lo.FromPtr(internalLB.ID), internalLB)
				nodePool.Spec.Template.Labels = map[string]string{
					v1.LabelNodeExcludeBalancers: labelValue,
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				iface := azureEnv.NetworkInterfacesAPI.NetworkInterfacesCreateOrUpdateBehavior.CalledWithInput.Pop().Interface

				Expect(iface.Properties.IPConfigurations).ToNot(BeEmpty())
				Expect(lo.FromPtr(iface.Properties.IPConfigurations[0].Properties.Primary)).To(Equal(true))

				backendPools := iface.Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools
				backendPoolIDs := lo.Map(backendPools, func(pool *armnetwork.BackendAddressPool, _ int) string {
					return lo.FromPtr(pool.ID)
				})
				Expect(backendPoolIDs).To(Equal(outboundBackendPoolIDs))
			},
				Entry("when true", "true"),
				Entry("when using a true alias", "TRUE"),
				Entry("when empty", ""),
				Entry("when invalid", "invalid"),
				Entry("when false", "false"),
				Entry("when using a false alias", "0"),
			)
		})

		Context("Zone-aware provisioning", func() {
			It("should prefer zonal placement for zone-capable instance types by default", func() {
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_NC24ads_A100_v4"}},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      karpv1.CapacityTypeLabelKey,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{karpv1.CapacityTypeOnDemand}},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)

				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelPlacementScope, v1beta1.PlacementScopeZonal))
				Expect(node.Labels[v1.LabelTopologyZone]).ToNot(Equal(zones.Regional))

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Zones).ToNot(BeEmpty())
			})

			It("should launch zone-capable instance types regionally when placement scope requires it", func() {
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_NC24ads_A100_v4"}},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      karpv1.CapacityTypeLabelKey,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{karpv1.CapacityTypeOnDemand}},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1beta1.LabelPlacementScope,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{v1beta1.PlacementScopeRegional}},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)

				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(v1.LabelTopologyZone, zones.Regional))
				Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelPlacementScope, v1beta1.PlacementScopeRegional))

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Zones).To(BeEmpty())
			})

			It("should launch in the NodePool-requested zone", func() {
				zone, vmZone := fmt.Sprintf("%s-3", fake.Region), "3"
				nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
					{Key: karpv1.CapacityTypeLabelKey, Operator: v1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeSpot, karpv1.CapacityTypeOnDemand}},
					{Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{zone}},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(v1.LabelTopologyZone, zone))

				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm).NotTo(BeNil())
				Expect(vm.Zones).To(ConsistOf(&vmZone))
			})
			// csi-provisioner writes the CSI driver's own topology key onto every dynamically provisioned PV as
			// required nodeAffinity. Karpenter only knows the values of labels it can enumerate, so unless the
			// driver's key is normalized onto topology.kubernetes.io/zone the pod is rejected with
			// `label "..." does not have known values` and no node is ever provisioned.
			DescribeTable("should launch in the zone required by a bound PV constrained on a CSI zone label",
				func(csiZoneLabel string) {
					zone, vmZone := fmt.Sprintf("%s-3", fake.Region), "3"
					pv := coretest.PersistentVolume(coretest.PersistentVolumeOptions{
						NodeSelectorTerms: []v1.NodeSelectorTerm{{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{Key: csiZoneLabel, Operator: v1.NodeSelectorOpIn, Values: []string{zone}},
							},
						}},
					})
					pvc := coretest.PersistentVolumeClaim(coretest.PersistentVolumeClaimOptions{VolumeName: pv.Name})
					ExpectApplied(ctx, env.Client, nodePool, nodeClass, pv, pvc)

					pod := coretest.UnschedulablePod(coretest.PodOptions{PersistentVolumeClaims: []string{pvc.Name}})
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue(v1.LabelTopologyZone, zone))

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm).NotTo(BeNil())
					Expect(vm.Zones).To(ConsistOf(&vmZone))
				},
				Entry("Azure Disk CSI", zones.LabelAzureDiskCSIZone),
				Entry("Azure Elastic SAN CSI", zones.LabelAzureElasticSANCSIZone),
			)
			DescribeTable("should launch a regional node for a bound PV whose CSI zone is empty",
				func(csiZoneLabel string) {
					// Non-zonal SKU, so the only offering carries the regional zone "0".
					coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_NC6s_v3"}})
					pv := coretest.PersistentVolume(coretest.PersistentVolumeOptions{
						NodeSelectorTerms: []v1.NodeSelectorTerm{{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{Key: csiZoneLabel, Operator: v1.NodeSelectorOpIn, Values: []string{""}},
							},
						}},
					})
					pvc := coretest.PersistentVolumeClaim(coretest.PersistentVolumeClaimOptions{VolumeName: pv.Name})
					ExpectApplied(ctx, env.Client, nodePool, nodeClass, pv, pvc)

					pod := coretest.UnschedulablePod(coretest.PodOptions{PersistentVolumeClaims: []string{pvc.Name}})
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue(v1.LabelTopologyZone, zones.Regional))

					vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
					Expect(vm).NotTo(BeNil())
					Expect(vm.Zones).To(BeEmpty())
				},
				Entry("Azure Disk CSI", zones.LabelAzureDiskCSIZone),
				Entry("Azure Elastic SAN CSI", zones.LabelAzureElasticSANCSIZone),
			)
			It("should support provisioning in non-zonal regions", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, clusterNonZonal, cloudProviderNonZonal, coreProvisionerNonZonal, azureEnvNonZonal, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnvNonZonal.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnvNonZonal.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Zones).To(BeEmpty())
			})
			It("should provision non-zonal instance types in zonal regions with zone label 0", func() {
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_NC6s_v3"}})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)

				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(v1.LabelTopologyZone, zones.Regional))

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vm := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
				Expect(vm.Zones).To(BeEmpty())
			})
			It("should not include empty zone domain in instance type offerings", func() {
				// Verify that no instance type has an offering with zone=""
				// which would introduce a phantom domain in topology spread constraint calculations.
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
				Expect(err).ToNot(HaveOccurred())
				Expect(instanceTypes).ToNot(BeEmpty())

				for _, it := range instanceTypes {
					for _, offering := range it.Offerings {
						zone := offering.Requirements.Get(v1.LabelTopologyZone).Any()
						Expect(zone).ToNot(BeEmpty(),
							fmt.Sprintf("instance type %s has an offering with empty zone, which breaks topology spread constraints", it.Name))
					}
				}
			})
			It("should exclude non-zonal instance types via zone NodePool requirements", func() {
				// Users can filter out non-zonal SKUs by constraining zones to specific AZs.
				// Non-zonal SKUs have zone "0", so requiring a specific zone prevents them
				// from being scheduled.
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_NC6s_v3"}}, // non-zonal SKU
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelTopologyZone,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{fakeZone1},
					},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				// Non-zonal SKU (zone="0") is incompatible with the zone requirement (zone-1),
				// so the pod should not be scheduled.
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should exclude non-zonal instance types when all real zones are specified", func() {
				// Specifying all availability zones still excludes non-zonal SKUs,
				// since their zone "0" is not in the allowed list.
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelInstanceTypeStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"Standard_NC6s_v3"}}, // non-zonal SKU
					karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelTopologyZone,
						Operator: v1.NodeSelectorOpIn,
						Values:   azureEnv.Zones(),
					},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods with zonal topology spread when non-zonal SKUs exist", func() {
				// Reproduces https://github.com/Azure/karpenter-provider-azure/issues/1384
				// Previously, non-zonal SKUs had zone="" which collided with Karpenter core's
				// sentinel value for "no domain found", making topology spread always unsatisfiable.
				// With zone="0", the non-zonal domain is valid and doesn't poison the spread calculation.
				podLabels := map[string]string{"app": "tsc-repro"}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pods := []*v1.Pod{}
				for i := 0; i < 3; i++ {
					pods = append(pods, coretest.UnschedulablePod(coretest.PodOptions{
						ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
						TopologySpreadConstraints: []v1.TopologySpreadConstraint{
							{
								MaxSkew:           1,
								TopologyKey:       v1.LabelTopologyZone,
								WhenUnsatisfiable: v1.DoNotSchedule,
								LabelSelector:     &metav1.LabelSelector{MatchLabels: podLabels},
							},
						},
					}))
				}
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pods...)
				for _, pod := range pods {
					ExpectScheduled(ctx, env.Client, pod)
				}
			})
		})

		Context("CloudProvider Create Error Cases", func() {
			It("should return error when NodeClass readiness is Unknown", func() {
				nodeClass.StatusConditions().SetUnknown(corestatus.ConditionReady)
				nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							karpv1.NodePoolLabelKey: nodePool.Name,
						},
					},
					Spec: karpv1.NodeClaimSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Name:  nodeClass.Name,
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
						},
					},
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
				claim, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
				Expect(err).To(HaveOccurred())
				Expect(err).To(BeAssignableToTypeOf(&corecloudprovider.CreateError{}))
				Expect(claim).To(BeNil())
				Expect(err.Error()).To(ContainSubstring("resolving NodeClass readiness, NodeClass is in Ready=Unknown"))
			})

			It("should return error when instance type resolution fails", func() {
				// Create and set up the status controller
				statusController := status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, options.FromContext(ctx).NetworkPolicy, options.FromContext(ctx).NetworkPlugin,
					azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)

				// Set NodeClass to Ready
				nodeClass.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				// Reconcile the NodeClass to ensure status is updated
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				// Flush the cache to simulate the controller not having run yet.
				// With the instance type controller, SKU API errors happen during
				// UpdateInstanceTypes (controller reconcile), not during List.
				// When the cache is empty, List returns an error.
				azureEnv.InstanceTypesProvider.Reset()

				nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							karpv1.NodePoolLabelKey: nodePool.Name,
						},
					},
					Spec: karpv1.NodeClaimSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Name:  nodeClass.Name,
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
						},
					},
				})

				claim, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
				Expect(err).To(HaveOccurred())
				Expect(err).To(BeAssignableToTypeOf(&corecloudprovider.CreateError{}))
				Expect(claim).To(BeNil())
				Expect(err.Error()).To(ContainSubstring("resolving instance types"))

				// Reset instance types
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			})

			It("should return error when instance creation fails", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				// Create a NodeClaim with valid requirements
				nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							karpv1.NodePoolLabelKey: nodePool.Name,
						},
					},
					Spec: karpv1.NodeClaimSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Name:  nodeClass.Name,
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
						},
					},
				})

				// Set up the instance provider to fail
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
					&azcore.ResponseError{
						ErrorCode: sdkerrors.OperationNotAllowed,
						RawResponse: &http.Response{
							Body: createSDKErrorBody(sdkerrors.OperationNotAllowed, "Failed to create VM"),
						},
					},
				)

				claim, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
				Expect(err).To(HaveOccurred())
				Expect(err).To(BeAssignableToTypeOf(&corecloudprovider.CreateError{}))
				Expect(claim).To(BeNil())
				Expect(err.Error()).To(ContainSubstring("creating instance failed"))
			})
		})

		// Note: this is the most sharable to AKS machine tests. No ties to VM at all.
		// Suggestion: share it? Although might need to rework test location/structure for that.
		Context("Unavailable Offerings", func() {
			It("should not allocate a vm in a zone marked as unavailable", func() {
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "ZonalAllocationFailure", fake.MakeSKU("Standard_D2_v2"), fakeZone1, karpv1.CapacityTypeSpot)
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "ZonalAllocationFailure", fake.MakeSKU("Standard_D2_v2"), fakeZone1, karpv1.CapacityTypeOnDemand)
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2_v2"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelTopologyZone]).ToNot(Equal(fakeZone1))
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal("Standard_D2_v2"))
			})
			It("should handle ZonalAllocationFailed on creating the VM", func() {
				azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.Error.Set(
					&azcore.ResponseError{ErrorCode: sdkerrors.ZoneAllocationFailed},
				)
				// when ZonalAllocationFailed error is encountered, we block all VM sizes that have >= vCPUs as the VM size for which we encountered the error
				expectedUnavailableSKUs := []*skewer.SKU{
					{
						Name:   lo.ToPtr("Standard_D2_v2"),
						Size:   lo.ToPtr("D2_v2"),
						Family: lo.ToPtr("StandardDv2Family"),
						Capabilities: &[]compute.ResourceSkuCapabilities{
							{
								Name:  lo.ToPtr("vCPUs"),
								Value: lo.ToPtr("2"),
							},
						},
					},
					{
						Name:   lo.ToPtr("Standard_D16_v2"),
						Size:   lo.ToPtr("D16_v2"),
						Family: lo.ToPtr("StandardDv2Family"),
						Capabilities: &[]compute.ResourceSkuCapabilities{
							{
								Name:  lo.ToPtr("vCPUs"),
								Value: lo.ToPtr("16"),
							},
						},
					},
					{
						Name:   lo.ToPtr("Standard_D32_v2"),
						Size:   lo.ToPtr("D32_v2"),
						Family: lo.ToPtr("StandardDv2Family"),
						Capabilities: &[]compute.ResourceSkuCapabilities{
							{
								Name:  lo.ToPtr("vCPUs"),
								Value: lo.ToPtr("32"),
							},
						},
					},
				}
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2_v2"}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectLaunched(ctx, env.Client, cloudProvider, coreProvisioner, pod)
				ExpectNotScheduled(ctx, env.Client, pod)

				Eventually(func() []*karpv1.NodeClaim { return ExpectNodeClaims(ctx, env.Client) }).To(HaveLen(0))

				By("marking whatever zone was picked as unavailable - for both spot and on-demand")
				zone, err := zones.MakeAKSLabelZoneFromVM(&azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM)
				Expect(err).ToNot(HaveOccurred())
				for _, skuToCheck := range expectedUnavailableSKUs {
					Expect(azureEnv.UnavailableOfferingsCache.IsUnavailable(skuToCheck, zone, karpv1.CapacityTypeSpot)).To(BeTrue())
					Expect(azureEnv.UnavailableOfferingsCache.IsUnavailable(skuToCheck, zone, karpv1.CapacityTypeOnDemand)).To(BeTrue())
				}

				By("successfully scheduling in a different zone on retry")
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelTopologyZone]).ToNot(Equal(zone))
			})

			DescribeTable("Should not return unavailable offerings", func(azEnv *test.Environment) {
				for _, zone := range azEnv.Zones() {
					azEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_D2_v2"), zone, karpv1.CapacityTypeSpot)
					azEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_D2_v2"), zone, karpv1.CapacityTypeOnDemand)
				}
				instanceTypes, err := azEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				seeUnavailable := false
				for _, instanceType := range instanceTypes {
					if instanceType.Name == "Standard_D2_v2" {
						seeUnavailable = true
						if azEnv == azureEnv {
							Expect(lo.Map(instanceType.Offerings.Available(), func(offering *corecloudprovider.Offering, _ int) string {
								return offering.Requirements.Get(v1.LabelTopologyZone).Any()
							})).To(ConsistOf(zones.Regional, zones.Regional))
						} else {
							Expect(len(instanceType.Offerings.Available())).To(Equal(0))
						}
					} else {
						Expect(len(instanceType.Offerings.Available())).To(Not(Equal(0)))
					}
				}
				// we should see the unavailable offering in the list
				Expect(seeUnavailable).To(BeTrue())
			},
				Entry("zonal", azureEnv),
				Entry("non-zonal", azureEnvNonZonal),
			)

			It("should launch instances in a different zone than preferred", func() {
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "ZonalAllocationFailure", fake.MakeSKU("Standard_D2_v2"), fakeZone1, karpv1.CapacityTypeOnDemand)
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "ZonalAllocationFailure", fake.MakeSKU("Standard_D2_v2"), fakeZone1, karpv1.CapacityTypeSpot)

				ExpectApplied(ctx, env.Client, nodeClass, nodePool)
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					NodeSelector: map[string]string{v1.LabelInstanceTypeStable: "Standard_D2_v2"},
				})
				pod.Spec.Affinity = &v1.Affinity{
					NodeAffinity: &v1.NodeAffinity{
						PreferredDuringSchedulingIgnoredDuringExecution: []v1.PreferredSchedulingTerm{
							{
								Weight: 1,
								Preference: v1.NodeSelectorTerm{
									MatchExpressions: []v1.NodeSelectorRequirement{
										{
											Key: v1.LabelTopologyZone, Operator: v1.NodeSelectorOpIn, Values: []string{fakeZone1},
										},
									},
								},
							},
						},
					},
				}
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelTopologyZone]).ToNot(Equal(fakeZone1))
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal("Standard_D2_v2"))
			})
			It("should launch smaller instances than optimal if larger instance launch results in Insufficient Capacity Error", func() {
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_F16s_v2"), fakeZone1, karpv1.CapacityTypeOnDemand)
				azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_F16s_v2"), fakeZone1, karpv1.CapacityTypeSpot)
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_DS2_v2", "Standard_F16s_v2"}})
				pods := []*v1.Pod{}
				for i := 0; i < 2; i++ {
					pods = append(pods, coretest.UnschedulablePod(coretest.PodOptions{
						ResourceRequirements: v1.ResourceRequirements{
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
						},
						NodeSelector: map[string]string{
							v1.LabelTopologyZone: fakeZone1,
						},
					}))
				}
				// Provisions 2 smaller instances since larger was ICE'd
				ExpectApplied(ctx, env.Client, nodeClass, nodePool)
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pods...)

				nodeNames := sets.New[string]()
				for _, pod := range pods {
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal("Standard_DS2_v2"))
					nodeNames.Insert(node.Name)
				}
				Expect(nodeNames.Len()).To(Equal(2))
			})
			DescribeTable("should launch instances on later reconciliation attempt with Insufficient Capacity Error Cache expiry",
				func(azureEnv *test.Environment, cluster *state.Cluster, cloudProvider *cloudprovider.CloudProvider, coreProvisioner *provisioning.Provisioner) {
					for _, zone := range azureEnv.Zones() {
						azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_D2_v2"), zone, karpv1.CapacityTypeSpot)
						azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_D2_v2"), zone, karpv1.CapacityTypeOnDemand)
					}
					if azureEnv == azureEnvNonZonal {
						// Non-zonal environments already use zone="0" as their only zone.
					} else {
						azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_D2_v2"), zones.Regional, karpv1.CapacityTypeSpot)
						azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "SubscriptionQuotaReached", fake.MakeSKU("Standard_D2_v2"), zones.Regional, karpv1.CapacityTypeOnDemand)
					}

					ExpectApplied(ctx, env.Client, nodeClass, nodePool)
					pod := coretest.UnschedulablePod(coretest.PodOptions{
						NodeSelector: map[string]string{v1.LabelInstanceTypeStable: "Standard_D2_v2"},
					})
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectNotScheduled(ctx, env.Client, pod)
					cacheEntries := azureEnv.InstanceTypeCache.ItemCount()
					Expect(cacheEntries).To(BeNumerically(">", 0))
					// capacity shortage is over - expire the items from the cache and try again
					azureEnv.UnavailableOfferingsCache.Flush()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(cacheEntries))
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceTypeStable, "Standard_D2_v2"))
				},
				Entry("zonal", azureEnv, cluster, cloudProvider, coreProvisioner),
				Entry("non-zonal", azureEnvNonZonal, clusterNonZonal, cloudProviderNonZonal, coreProvisionerNonZonal),
			)

			Context("SkuNotAvailable", func() {
				AssertUnavailable := func(sku *skewer.SKU, capacityType string) {
					// fake a SKU not available error
					azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.BeginError.Set(
						&azcore.ResponseError{ErrorCode: sdkerrors.SKUNotAvailableErrorCode},
					)
					coretest.ReplaceRequirements(nodePool,
						karpv1.NodeSelectorRequirementWithMinValues{
							Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{sku.GetName()}},
						karpv1.NodeSelectorRequirementWithMinValues{
							Key: karpv1.CapacityTypeLabelKey, Operator: v1.NodeSelectorOpIn, Values: []string{capacityType}},
					)
					ExpectApplied(ctx, env.Client, nodeClass, nodePool)
					pod := coretest.UnschedulablePod()
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectNotScheduled(ctx, env.Client, pod)
					for _, zoneID := range []string{"1", "2", "3"} {
						ExpectUnavailable(azureEnv, sku, zones.MakeAKSLabelZoneFromARMZone(fake.Region, zoneID), capacityType)
					}
				}

				It("should mark SKU as unavailable in all zones for Spot", func() {
					AssertUnavailable(defaultTestSKU, karpv1.CapacityTypeSpot)
				})

				It("should mark SKU as unavailable in all zones for OnDemand", func() {
					AssertUnavailable(defaultTestSKU, karpv1.CapacityTypeOnDemand)
				})
			})
		})
	})

	Context("Provider List", func() {
		Context("Confidential computing selection", func() {
			getName := func(it *corecloudprovider.InstanceType) string { return it.Name }
			BeforeEach(func() {
				for _, fixture := range []struct {
					name, size, confidentialType, architecture, generation, tlDisabled, virtualization string
				}{
					{"Standard_ACLOrdinary", "B2s", "", "x64", "V2", "False", skewer.NestedVirtualization},
					{"Standard_ACLSNP", "DC4as_v5", "sNp", "X64", "v2", "False", skewer.NestedVirtualization},
					{"Standard_ACLSNPDisabled", "DC4as_v5", "SNP", "x64", "V2", "True", skewer.NestedVirtualization},
					{"Standard_ACLTDX", "D2s_v3", "TDX", "x64", "V2", "False", skewer.NestedVirtualization},
					{"Standard_ACLSNPArm", "D2s_v3", "SNP", "Arm64", "V2", "False", skewer.NestedVirtualization},
					{"Standard_ACLArm", "D2s_v3", "None", "Arm64", "V2", "False", skewer.NestedVirtualization},
					{"Standard_ACLSNPGen1", "D2s_v3", "SNP", "x64", "V1", "False", skewer.NestedVirtualization},
					{"Standard_ACLLegacy", "DC4as_v5", "", "x64", "V2", "False", skewer.NestedVirtualization},
					{"standard_dc4legacy", "D2s_v3", "", "x64", "V2", "False", skewer.NestedVirtualization},
					{"Standard_ACLNestedSNP", "DC4as_cc_v5", "", "x64", "V2", "False", ""},
					{"Standard_NCC40ads_H100_v5", "NCC40ads_H100_v5", "SNP", "x64", "V2", "False", skewer.NestedVirtualization},
				} {
					capabilities := []compute.ResourceSkuCapabilities{
						{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("4")},
						{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("16")},
						{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr(fixture.architecture)},
						{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr(fixture.generation)},
						{Name: lo.ToPtr("TrustedLaunchDisabled"), Value: lo.ToPtr(fixture.tlDisabled)},
						{Name: lo.ToPtr("SupportedVirtualizationTypes"), Value: lo.ToPtr(fixture.virtualization)},
					}
					if fixture.confidentialType != "" {
						capabilities = append(capabilities, compute.ResourceSkuCapabilities{
							Name: lo.ToPtr("confidentialcomputingtype"), Value: lo.ToPtr(fixture.confidentialType),
						})
					}
					if fixture.name == "Standard_NCC40ads_H100_v5" {
						capabilities[0].Value = lo.ToPtr("40")
						capabilities[1].Value = lo.ToPtr("320")
						capabilities = append(capabilities, compute.ResourceSkuCapabilities{Name: lo.ToPtr("GPUs"), Value: lo.ToPtr("1")})
					}
					azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
						Name: lo.ToPtr(fixture.name), Size: lo.ToPtr(fixture.size),
						Family: lo.ToPtr("standardACLTestFamily"), ResourceType: lo.ToPtr("virtualMachines"),
						Locations: &[]string{fake.Region}, Capabilities: &capabilities,
					})
				}
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
				nodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{
					SecureBoot: lo.ToPtr(true), VTPM: lo.ToPtr(true),
				}}
				nodeClass.Status.Images = []v1beta1.NodeImage{{
					ID: "acl-snp-image",
					Requirements: []v1.NodeSelectorRequirement{
						{Key: v1beta1.LabelSKUConfidentialComputingType, Operator: v1.NodeSelectorOpIn, Values: []string{"SNP"}},
						{Key: v1.LabelArchStable, Operator: v1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
						{Key: v1beta1.LabelSKUHyperVGeneration, Operator: v1.NodeSelectorOpIn, Values: []string{v1beta1.HyperVGenerationV2}},
					},
				}}
				nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
			})

			DescribeTable("should reevaluate SNP image availability on cache hits without removing instance types or mutating prior results", func(family string) {
				nodeClass.Spec.ImageFamily = lo.ToPtr(family)
				if family != v1beta1.AzureContainerLinuxImageFamily {
					nodeClass.Spec.Security = &v1beta1.Security{}
				}
				nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
				nodeClass.Spec.GPU = &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}
				opts := *testOptions
				opts.ProvisionMode, opts.UseSIG = consts.ProvisionModeAKSMachineAPI, true
				cvmImage := nodeClass.Status.Images[0]
				legacyImage := *cvmImage.DeepCopy()
				legacyImage.ID = "legacy-acl-tl-image"
				legacyImage.Requirements = legacyImage.Requirements[1:]
				tlImage := *cvmImage.DeepCopy()
				tlImage.ID = "acl-tl-image"
				tlImage.Requirements[0].Values = []string{"None"}
				armImage := *cvmImage.DeepCopy()
				armImage.Requirements[1].Values = []string{karpv1.ArchitectureArm64}
				gen1Image := *cvmImage.DeepCopy()
				gen1Image.Requirements[2].Values = []string{v1beta1.HyperVGenerationV1}
				wrongSKUImage := *cvmImage.DeepCopy()
				wrongSKUImage.Requirements = append(wrongSKUImage.Requirements, v1.NodeSelectorRequirement{
					Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{"Standard_ACLOrdinary"},
				})
				ambiguousImage := *cvmImage.DeepCopy()
				ambiguousImage.Requirements[0].Values = []string{"None", "SNP"}
				emptyIDImage := *cvmImage.DeepCopy()
				emptyIDImage.ID = ""
				its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
				Expect(err).ToNot(HaveOccurred())
				base, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_ACLSNP" })
				Expect(found).To(BeTrue())
				Expect(base.Offerings.Available()).ToNot(BeEmpty())
				priorResults := make([]*corecloudprovider.InstanceType, 1, 12)
				priorSnapshots := make([]*corecloudprovider.InstanceType, 1, 12)
				priorResults[0], priorSnapshots[0] = base, base.DeepCopy()
				for _, test := range []struct {
					name      string
					images    []v1beta1.NodeImage
					available bool
				}{
					{name: "initial empty status"},
					{name: "partial TL-only feed", images: []v1beta1.NodeImage{tlImage}},
					{name: "legacy TL status", images: []v1beta1.NodeImage{legacyImage}},
					{name: "wrong architecture", images: []v1beta1.NodeImage{tlImage, armImage}},
					{name: "wrong generation", images: []v1beta1.NodeImage{tlImage, gen1Image}},
					{name: "other incompatible requirement", images: []v1beta1.NodeImage{tlImage, wrongSKUImage}},
					{name: "ambiguous discriminator", images: []v1beta1.NodeImage{ambiguousImage}},
					{name: "unresolved image ID", images: []v1beta1.NodeImage{emptyIDImage}},
					{name: "CVM becomes available", images: []v1beta1.NodeImage{tlImage, cvmImage}, available: true},
					{name: "CVM disappears", images: []v1beta1.NodeImage{tlImage}},
					{name: "CVM returns", images: []v1beta1.NodeImage{cvmImage}, available: true},
				} {
					nodeClass.Status.Images = test.images
					its, err = azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
					Expect(err).ToNot(HaveOccurred())
					snp, snpFound := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_ACLSNP" })
					Expect(snpFound).To(BeTrue(), test.name)
					Expect(snp.Offerings).ToNot(BeEmpty())
					for i, offering := range snp.Offerings {
						Expect(offering.Available).To(Equal(test.available && base.Offerings[i].Available), test.name)
					}
					gpu, gpuFound := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_NCC40ads_H100_v5" })
					Expect(gpuFound).To(Equal(family != v1beta1.AzureContainerLinuxImageFamily), test.name)
					if gpuFound {
						Expect(len(gpu.Offerings.Available()) > 0).To(Equal(test.available), test.name)
						priorResults = append(priorResults, gpu)
						priorSnapshots = append(priorSnapshots, gpu.DeepCopy())
					}
					ordinary, ordinaryFound := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_ACLOrdinary" })
					Expect(ordinaryFound).To(BeTrue(), test.name)
					Expect(ordinary.Offerings.Available()).To(BeEmpty(), test.name)
					priorResults = append(priorResults, snp)
					priorSnapshots = append(priorSnapshots, snp.DeepCopy())
					Expect(priorResults).To(Equal(priorSnapshots), test.name)
					Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1), test.name)
				}
				nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "ImagesNotFound", "images unavailable")
				its, err = azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
				Expect(err).ToNot(HaveOccurred())
				snp, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_ACLSNP" })
				Expect(found).To(BeTrue())
				Expect(snp.Offerings.Available()).To(BeEmpty())
				if family != v1beta1.AzureContainerLinuxImageFamily {
					gpu, gpuFound := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_NCC40ads_H100_v5" })
					Expect(gpuFound).To(BeTrue())
					Expect(gpu.Offerings.Available()).To(BeEmpty())
				}
				Expect(its).To(ContainElement(WithTransform(getName, Equal("Standard_ACLOrdinary"))))
				Expect(priorResults).To(Equal(priorSnapshots))
				nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
				nodeClass.Status.Images = []v1beta1.NodeImage{tlImage, cvmImage}
				for _, enabled := range []*bool{nil, lo.ToPtr(false), lo.ToPtr(true), nil} {
					nodeClass.Spec.Security.ConfidentialVM = enabled
					its, err = azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
					Expect(err).ToNot(HaveOccurred())
					names := []string{"Standard_ACLSNP", "Standard_ACLOrdinary"}
					if family != v1beta1.AzureContainerLinuxImageFamily {
						names = append(names, "Standard_NCC40ads_H100_v5")
					}
					for _, name := range names {
						it, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })
						Expect(found).To(BeTrue())
						Expect(len(it.Offerings.Available()) > 0).To(Equal((name != "Standard_ACLOrdinary") == lo.FromPtr(enabled)))
					}
					Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))
					Expect(priorResults).To(Equal(priorSnapshots))
				}
			}, Entry("ACL", v1beta1.AzureContainerLinuxImageFamily), Entry("Ubuntu", v1beta1.UbuntuImageFamily), Entry("Ubuntu2404", v1beta1.Ubuntu2404ImageFamily))

			DescribeTable("should distinguish TL and SNP images without sharing incompatible cached selections", func(fips bool) {
				if fips {
					nodeClass.Spec.FIPSMode = lo.ToPtr(v1beta1.FIPSModeFIPS)
				}
				for _, mode := range []string{consts.ProvisionModeAKSScriptless, consts.ProvisionModeAKSMachineAPI,
					consts.ProvisionModeBootstrappingClient, consts.ProvisionModeAKSMachineAPIHeaderBatch, consts.ProvisionModeAKSScriptless} {
					for _, useSIG := range []bool{false, true, false} {
						opts := *testOptions
						opts.ProvisionMode, opts.UseSIG = mode, useSIG
						its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
						Expect(err).ToNot(HaveOccurred())
						managedSIG := opts.IsAKSMachineAPIMode() && useSIG
						for name, expected := range map[string]bool{
							"Standard_ACLOrdinary":    true,
							"Standard_ACLSNP":         managedSIG,
							"Standard_ACLNestedSNP":   false,
							"Standard_ACLArm":         true,
							"Standard_ACLSNPDisabled": false, "Standard_ACLTDX": false,
							"Standard_ACLSNPArm": false, "Standard_ACLSNPGen1": false,
							"Standard_ACLLegacy": false, "standard_dc4legacy": false,
						} {
							Expect(lo.ContainsBy(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })).To(Equal(expected),
								"sku=%s mode=%s SIG=%t", name, mode, useSIG)
						}
						for _, it := range its {
							if !strings.HasPrefix(it.Name, "Standard_ACL") {
								continue
							}
							expectedType := "None"
							if it.Name == "Standard_ACLSNP" {
								expectedType = "SNP"
							}
							Expect(it.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Values()).To(ConsistOf(expectedType))
							for _, imageType := range []string{"None", "SNP"} {
								imageRequirements := scheduling.NewRequirements(scheduling.NewRequirement(
									v1beta1.LabelSKUConfidentialComputingType, v1.NodeSelectorOpIn, imageType))
								Expect(it.Requirements.Compatible(imageRequirements, v1beta1.AllowUndefinedWellKnownAndRestrictedLabels) == nil).To(Equal(expectedType == imageType))
							}
							matches := 0
							imageNodeClass := nodeClass.DeepCopy()
							imageNodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(expectedType == skewer.ConfidentialComputingTypeSNP)
							for _, image := range (imagefamily.AzureContainerLinux{}).DefaultImages(true, nodeClass.Spec.FIPSMode, true, false) {
								imageNodeClass.Status.Images = []v1beta1.NodeImage{{ID: image.ImageDefinition, Requirements: lo.Map(image.Requirements.NodeSelectorRequirements(), func(req karpv1.NodeSelectorRequirementWithMinValues, _ int) v1.NodeSelectorRequirement {
									return v1.NodeSelectorRequirement{Key: req.Key, Operator: req.Operator, Values: req.Values}
								})}}
								if _, err := imagefamily.NewDefaultResolver(nil, nil, nil, nil).ResolveNodeImageFromNodeClass(imageNodeClass, it); err == nil {
									matches++
									Expect(image.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Has(skewer.ConfidentialComputingTypeSNP) &&
										image.Requirements.Has(v1beta1.LabelSKUConfidentialComputingType)).To(Equal(expectedType == skewer.ConfidentialComputingTypeSNP))
								}
							}
							Expect(matches).To(Equal(1), "sku=%s", it.Name)
						}
					}
				}
			}, Entry("OCI", false), Entry("FIPS OCI", true))

			It("should reject CVM and nested-SNP SKUs when Kata is requested", func() {
				nodeClass.Spec.WorkloadRuntime = lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation)
				for _, fipsMode := range []v1beta1.FIPSMode{v1beta1.FIPSModeDisabled, v1beta1.FIPSModeFIPS} {
					nodeClass.Spec.FIPSMode = lo.ToPtr(fipsMode)
					for _, mode := range []string{consts.ProvisionModeAKSScriptless, consts.ProvisionModeAKSMachineAPI,
						consts.ProvisionModeBootstrappingClient, consts.ProvisionModeAKSMachineAPIHeaderBatch} {
						for _, useSIG := range []bool{false, true} {
							opts := *testOptions
							opts.ProvisionMode, opts.UseSIG = mode, useSIG
							its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
							Expect(err).ToNot(HaveOccurred())
							for _, name := range []string{"Standard_ACLSNP", "Standard_ACLSNPDisabled", "Standard_ACLNestedSNP"} {
								Expect(its).ToNot(ContainElement(WithTransform(getName, Equal(name))),
									"mode=%s SIG=%t FIPS=%s", mode, useSIG, fipsMode)
							}
						}
					}
				}
			})

			It("should preserve secure boot disk headroom and isolate cached disk capacities for SNP", func() {
				sku := withSKUCapability(fake.MakeSKU("Standard_D64s_v3"), skewer.CapabilityConfidentialComputingType, "SNP")
				sku.Name = lo.ToPtr("Standard_ACLEphemeralSNP")
				azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku(*sku))
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				opts := *testOptions
				opts.ProvisionMode, opts.UseSIG = consts.ProvisionModeAKSMachineAPI, true
				for _, diskType := range []v1beta1.OSDiskType{"", v1beta1.OSDiskTypeManaged, ""} {
					nodeClass.Spec.OSDiskType = lo.ToPtr(diskType)
					nodeClass.Spec.OSDiskSizeGB = nil
					its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
					Expect(err).ToNot(HaveOccurred())
					it, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == sku.GetName() })
					Expect(found).To(BeTrue())
					capacity := it.Capacity[v1.ResourceEphemeralStorage]
					Expect(capacity.Cmp(resource.MustParse(lo.Ternary(diskType == v1beta1.OSDiskTypeManaged, "1024G", "1599G")))).To(BeZero())
					Expect(it.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Values()).To(ConsistOf("SNP"))
				}
			})

			DescribeTable("should offer Ubuntu SNP CPUs and confidential H100 only in supported configurations", func(family string) {
				nodeClass.Spec.ImageFamily = lo.ToPtr(family)
				for _, mode := range []string{consts.ProvisionModeAKSMachineAPI, consts.ProvisionModeAKSMachineAPIHeaderBatch,
					consts.ProvisionModeAKSScriptless, consts.ProvisionModeBootstrappingClient} {
					for _, useSIG := range []bool{true, false} {
						opts := *testOptions
						opts.ProvisionMode, opts.UseSIG = mode, useSIG
						for _, config := range []struct {
							name     string
							gpu      *v1beta1.GPU
							fips     bool
							security *v1beta1.Security
							kata     bool
						}{
							{name: "default driver"},
							{name: "explicit driver", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeDriver)}},
							{name: "user-managed driver", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}},
							{name: "FIPS", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}, fips: true},
							{name: "secure boot", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}, security: &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(true)}}},
							{name: "vTPM", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}, security: &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)}}},
							{name: "TL disabled", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}, security: &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(false), VTPM: lo.ToPtr(false)}}},
							{name: "Kata", gpu: &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}, kata: true},
						} {
							nodeClass.Spec.GPU, nodeClass.Spec.Security = config.gpu, config.security
							if nodeClass.Spec.Security == nil {
								nodeClass.Spec.Security = &v1beta1.Security{}
							}
							nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
							nodeClass.Spec.FIPSMode = lo.ToPtr(lo.Ternary(config.fips, v1beta1.FIPSModeFIPS, v1beta1.FIPSModeDisabled))
							nodeClass.Spec.WorkloadRuntime = lo.ToPtr(lo.Ternary(config.kata, v1beta1.WorkloadRuntimeKataVMIsolation, v1beta1.WorkloadRuntimeOCIContainer))
							its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
							Expect(err).ToNot(HaveOccurred())
							wantCPU := opts.IsAKSMachineAPIMode() && useSIG && family != v1beta1.Ubuntu2204ImageFamily &&
								!config.fips && !nodeClass.IsTrustedLaunchEnabled() && !config.kata
							for _, name := range []string{"Standard_ACLSNP", "Standard_ACLSNPDisabled", "Standard_NCC40ads_H100_v5"} {
								want := wantCPU && (name != "Standard_NCC40ads_H100_v5" || nodeClass.GetGPUMode() == v1beta1.GPUModeNone)
								it, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })
								Expect(found).To(Equal(want), "family=%s mode=%s SIG=%t config=%s sku=%s", family, mode, useSIG, config.name, name)
								if found {
									Expect(it.Offerings.Available()).ToNot(BeEmpty())
									Expect(it.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Values()).To(ConsistOf(skewer.ConfidentialComputingTypeSNP))
									if name == "Standard_NCC40ads_H100_v5" {
										Expect(it.Capacity.Cpu().Value()).To(Equal(int64(40)))
										Expect(it.Capacity[v1.ResourceName("nvidia.com/gpu")]).To(Equal(resource.MustParse("1")))
										Expect(it.Requirements.Get(v1beta1.LabelSKUGPUCount).Values()).To(ConsistOf("1"))
										Expect(it.Requirements.Get(v1beta1.LabelSKUGPUManufacturer).Values()).To(ConsistOf(v1beta1.ManufacturerNvidia))
									}
								}
							}
							for _, name := range []string{"Standard_ACLSNPArm", "Standard_ACLSNPGen1", "Standard_ACLTDX", "Standard_ACLLegacy", "standard_dc4legacy", "Standard_ACLNestedSNP"} {
								Expect(its).ToNot(ContainElement(WithTransform(getName, Equal(name))))
							}
						}
					}
				}
			}, Entry("Ubuntu", v1beta1.UbuntuImageFamily), Entry("Ubuntu2404", v1beta1.Ubuntu2404ImageFamily), Entry("Ubuntu2204", v1beta1.Ubuntu2204ImageFamily))

			DescribeTable("should reject confidential H100 without verified amd64 Gen2 SNP support", func(capability, value string) {
				for i := range azureEnv.SKUsAPI.AdditionalSKUs {
					if lo.FromPtr(azureEnv.SKUsAPI.AdditionalSKUs[i].Name) == "Standard_NCC40ads_H100_v5" {
						sku := skewer.SKU(azureEnv.SKUsAPI.AdditionalSKUs[i])
						azureEnv.SKUsAPI.AdditionalSKUs[i] = compute.ResourceSku(*withSKUCapabilityValue(&sku, capability, lo.EmptyableToPtr(value)))
					}
				}
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				nodeClass.Spec.Security = &v1beta1.Security{ConfidentialVM: lo.ToPtr(true)}
				nodeClass.Spec.GPU = &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}
				for _, family := range []string{v1beta1.UbuntuImageFamily, v1beta1.Ubuntu2404ImageFamily} {
					nodeClass.Spec.ImageFamily = lo.ToPtr(family)
					for _, mode := range []string{consts.ProvisionModeAKSMachineAPI, consts.ProvisionModeAKSMachineAPIHeaderBatch} {
						opts := *testOptions
						opts.ProvisionMode, opts.UseSIG = mode, true
						its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
						Expect(err).ToNot(HaveOccurred())
						Expect(its).ToNot(ContainElement(WithTransform(getName, Equal("Standard_NCC40ads_H100_v5"))))
						cpu, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_ACLSNP" })
						Expect(found).To(BeTrue())
						Expect(cpu.Offerings.Available()).ToNot(BeEmpty())
					}
				}
			}, Entry("missing capability", "confidentialcomputingtype", ""),
				Entry("None capability", "confidentialcomputingtype", "None"),
				Entry("TDX", "confidentialcomputingtype", "TDX"),
				Entry("ARM", "CpuArchitectureType", "Arm64"), Entry("Gen1", "HyperVGenerations", "V1"))

			It("should allow only approved confidential image families and reject unverified nested-SNP SKUs", func() {
				opts := *testOptions
				opts.ProvisionMode, opts.UseSIG = consts.ProvisionModeAKSMachineAPI, true
				for _, family := range []string{v1beta1.UbuntuImageFamily, v1beta1.Ubuntu2204ImageFamily, v1beta1.Ubuntu2404ImageFamily,
					v1beta1.AzureLinuxImageFamily, v1beta1.Windows2022ImageFamily, v1beta1.Windows2025ImageFamily} {
					nodeClass.Spec.ImageFamily = lo.ToPtr(family)
					nodeClass.Spec.Security = nil
					for _, kata := range []bool{false, true} {
						nodeClass.Spec.WorkloadRuntime = lo.ToPtr(lo.Ternary(kata, v1beta1.WorkloadRuntimeKataVMIsolation, v1beta1.WorkloadRuntimeOCIContainer))
						its, err := azureEnv.InstanceTypesProvider.List(options.ToContext(ctx, &opts), nodeClass)
						Expect(err).ToNot(HaveOccurred())
						Expect(its).To(ContainElement(WithTransform(getName, Equal("Standard_ACLOrdinary"))))
						for _, name := range []string{"Standard_ACLSNP", "Standard_ACLSNPDisabled"} {
							it, found := lo.Find(its, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })
							Expect(found).To(Equal(!kata && (family == v1beta1.UbuntuImageFamily || family == v1beta1.Ubuntu2404ImageFamily)),
								"family=%s kata=%t sku=%s", family, kata, name)
							if found {
								Expect(it.Offerings.Available()).To(BeEmpty(), "default false retains inventory but blocks confidential launches")
							}
						}
						for _, name := range []string{"Standard_ACLTDX", "Standard_ACLLegacy", "Standard_ACLNestedSNP"} {
							Expect(its).ToNot(ContainElement(WithTransform(getName, Equal(name))))
						}
					}
				}
			})
		})

		Context("Filtering in InstanceType", func() {
			var instanceTypes corecloudprovider.InstanceTypes
			var err error
			getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

			BeforeEach(func() {
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should not include SKUs marked as restricted", func() {
				isRestricted := func(instanceType *corecloudprovider.InstanceType) bool {
					return instancetype.AKSRestrictedVMSizes.Has(instanceType.Name)
				}
				Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(isRestricted, Equal(true))))
				Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(isRestricted, Equal(true))))
			})
			It("should not include SKUs with constrained CPUs, but include unconstrained ones", func() {
				Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_M8-2ms"))))
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2_v2"))))
			})
			It("should not include confidential SKUs", func() {
				Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_DC8s_v3"))))
			})

			// Simulate these tests at a fixed time to avoid errors across day boundaries (when the test runs cross midnight UTC)
			now := time.Date(2026, time.January, 15, 23, 59, 59, 0, time.UTC)
			DescribeTable("filtering SKUs by retirement date",
				func(now time.Time, retirementDate *string, expectedToBeAvailable bool) {
					retirementClock := clock.NewFakeClock(now)
					provider := instancetype.NewDefaultProvider(
						fake.Region,
						azureEnv.InstanceTypeCache,
						azureEnv.SKUsAPI,
						azureEnv.PricingProvider,
						azureEnv.UnavailableOfferingsCache,
						azureEnv.QuotaProvider,
						retirementClock,
					)
					capabilities := []compute.ResourceSkuCapabilities{
						{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("2")},
						{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("8")},
						{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr("x64")},
					}
					if retirementDate != nil {
						capabilities = append(
							capabilities,
							compute.ResourceSkuCapabilities{
								Name:  lo.ToPtr(skewer.RetirementDateUTC),
								Value: retirementDate,
							})
					}
					azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
						Name:         lo.ToPtr("Standard_TestRetirement_v1"),
						Size:         lo.ToPtr("D2s_v3"),
						Family:       lo.ToPtr("standardTestRetirementFamily"),
						ResourceType: lo.ToPtr("virtualMachines"),
						Locations:    &[]string{fake.Region},
						Capabilities: &capabilities,
					})

					Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
					_, err := provider.Get(ctx, "Standard_TestRetirement_v1")
					if expectedToBeAvailable {
						Expect(err).NotTo(HaveOccurred())
					} else {
						Expect(err).To(HaveOccurred())
					}
				},
				Entry("retains a SKU without a retirement date", now, nil, true),
				Entry("retains a SKU retiring in more than six months", now, lo.ToPtr("08/15/2026"), true),
				Entry("retains a SKU retiring in exactly six months", now, lo.ToPtr("07/15/2026"), true),
				Entry("filters a SKU retiring one day before the cutoff", now, lo.ToPtr("07/14/2026"), false),
				Entry("retains a SKU retiring one day after the cutoff", now, lo.ToPtr("07/16/2026"), true),
				Entry("filters a SKU retiring with less than six months", now, lo.ToPtr("06/15/2026"), false),
				Entry("filters an already retired SKU", now, lo.ToPtr("12/15/2025"), false),
				Entry("retains a SKU with an invalid retirement date", now, lo.ToPtr("not-a-date"), true),
				Entry("filters a SKU exactly at UTC midnight", now.Add(time.Second), lo.ToPtr("07/15/2026"), false),
				Entry("retains a SKU retiring on the cutoff across a leap year",
					time.Date(2023, time.August, 31, 12, 0, 0, 0, time.UTC), lo.ToPtr("03/02/2024"), true),
				Entry("filters a SKU retiring one day before the cutoff when adding six months rolls past a leap year",
					time.Date(2023, time.August, 31, 12, 0, 0, 0, time.UTC), lo.ToPtr("03/01/2024"), false),
			)
		})
		Context("Filtering GPU SKUs AzureContainerLinux", func() {
			It("should combine ACL GPU support with Trusted Launch capability", func() {
				// Control all other capabilities so negative assertions exercise the intended filters.
				for _, sku := range []struct {
					name       string
					tlDisabled string
				}{
					{"Standard_NC24ads_A100_v4", "False"},
					{"Standard_NC48ads_A100_v4", "True"},
					{"Standard_ND112asr_A100_v4", "False"},
					{"Standard_NC144ds_xl_RTXPRO6000BSE_v6", "False"},
					{"Standard_NV4ads_V710_v5", "False"},
				} {
					azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
						Name: lo.ToPtr(sku.name), Size: lo.ToPtr(strings.TrimPrefix(sku.name, "Standard_")),
						Family: lo.ToPtr("standardTestACLFamily"), ResourceType: lo.ToPtr("virtualMachines"),
						Locations: &[]string{fake.Region},
						Capabilities: &[]compute.ResourceSkuCapabilities{
							{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("24")},
							{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("96")},
							{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr("x64")},
							{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr("V2")},
							{Name: lo.ToPtr("TrustedLaunchDisabled"), Value: lo.ToPtr(sku.tlDisabled)},
							{Name: lo.ToPtr("GPUs"), Value: lo.ToPtr("1")},
						},
					})
				}
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				nc := test.AKSNodeClass(test.WithImageFamily(v1beta1.Ubuntu2204ImageFamily))
				// GPU driver installation is independent of OS compatibility; don't let it mask filtering.
				nc.Spec.GPU = &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}
				nc.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
				getName := func(it *corecloudprovider.InstanceType) string { return it.Name }
				baseline, err := azureEnv.InstanceTypesProvider.List(ctx, nc)
				Expect(err).ToNot(HaveOccurred())
				for _, name := range []string{"Standard_NC24ads_A100_v4", "Standard_NC144ds_xl_RTXPRO6000BSE_v6", "Standard_NV4ads_V710_v5"} {
					Expect(baseline).To(ContainElement(WithTransform(getName, Equal(name))))
				}
				nc.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
				nc.Spec.Security = nil
				baseline, err = azureEnv.InstanceTypesProvider.List(ctx, nc)
				Expect(err).ToNot(HaveOccurred())
				Expect(baseline).To(ContainElement(WithTransform(getName, Equal("Standard_NC48ads_A100_v4"))))
				Expect(baseline).To(ContainElement(WithTransform(getName, Equal("Standard_ND112asr_A100_v4"))))
				nc.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
				nc.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
				ExpectApplied(ctx, env.Client, nc)
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nc)
				Expect(err).ToNot(HaveOccurred())
				Expect(instanceTypes).To(ContainElement(WithTransform(getName, Equal("Standard_NC24ads_A100_v4"))))
				for _, name := range []string{"Standard_NC48ads_A100_v4", "Standard_ND112asr_A100_v4", "Standard_NC144ds_xl_RTXPRO6000BSE_v6", "Standard_NV4ads_V710_v5"} {
					Expect(instanceTypes).ToNot(ContainElement(WithTransform(getName, Equal(name))))
				}
			})
		})

		Context("Filtering GPU SKUs AzureLinux", func() {
			var instanceTypes corecloudprovider.InstanceTypes
			var err error
			getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

			BeforeEach(func() {
				nodeClassAZLinux := test.AKSNodeClass()
				nodeClassAZLinux.Spec.ImageFamily = lo.ToPtr("AzureLinux")
				ExpectApplied(ctx, env.Client, nodeClassAZLinux)
				instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClassAZLinux)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should not include Ubuntu-only GPU SKUs in list results", func() {
				Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_NC6"))))
			})
			It("should include AzureLinux GPU SKUs in list results", func() {
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_NC16as_T4_v3"))))
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_NC24ads_A100_v4"))))
			})
		})

		Context("Filtering by GPU Driver Mode", func() {
			var instanceTypes corecloudprovider.InstanceTypes
			var err error
			getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

			Context("when driverInstallation is Install (default)", func() {
				BeforeEach(func() {
					// Default nodeClass has no GPU config -> defaults to Install mode
					nodeClassDefault := test.AKSNodeClass()
					ExpectApplied(ctx, env.Client, nodeClassDefault)
					instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClassDefault)
					Expect(err).ToNot(HaveOccurred())
				})

				It("should include NVIDIA GPU SKUs", func() {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_NC16as_T4_v3"))))
				})
				// Standard_NV4ads_V710_v5 is not in the fake SKU data for southcentralus
				PIt("should not include AMD GPU SKUs", func() {
					Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_NV4ads_V710_v5"))))
				})
				It("should include non-GPU SKUs", func() {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
				})
			})

			Context("when mode is explicitly set to Driver", func() {
				BeforeEach(func() {
					driverMode := v1beta1.GPUModeDriver
					nodeClassInstall := test.AKSNodeClass()
					nodeClassInstall.Spec.GPU = &v1beta1.GPU{Mode: &driverMode}
					ExpectApplied(ctx, env.Client, nodeClassInstall)
					instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClassInstall)
					Expect(err).ToNot(HaveOccurred())
				})

				It("should include NVIDIA GPU SKUs", func() {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_NC16as_T4_v3"))))
				})
				It("should include non-GPU SKUs", func() {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
				})
			})

			Context("when mode is None", func() {
				BeforeEach(func() {
					noneMode := v1beta1.GPUModeNone
					nodeClassNone := test.AKSNodeClass()
					nodeClassNone.Spec.GPU = &v1beta1.GPU{Mode: &noneMode}
					ExpectApplied(ctx, env.Client, nodeClassNone)
					instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClassNone)
					Expect(err).ToNot(HaveOccurred())
				})

				It("should include NVIDIA GPU SKUs", func() {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_NC16as_T4_v3"))))
				})
				It("should include non-GPU SKUs", func() {
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
				})
			})
		})

		Context("Filtering by Encryption at Host", func() {
			var instanceTypes corecloudprovider.InstanceTypes
			var err error
			getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

			Context("when encryption at host is enabled", func() {
				BeforeEach(func() {
					nodeClassWithEncryption := test.AKSNodeClass()
					if nodeClassWithEncryption.Spec.Security == nil {
						nodeClassWithEncryption.Spec.Security = &v1beta1.Security{}
					}
					nodeClassWithEncryption.Spec.Security.EncryptionAtHost = lo.ToPtr(true)
					ExpectApplied(ctx, env.Client, nodeClassWithEncryption)
					instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClassWithEncryption)
					Expect(err).ToNot(HaveOccurred())
				})

				It("should only include SKUs that support encryption at host", func() {
					// Standard_D2_v2 does not support encryption at host, so it should be filtered out
					Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_D2_v2"))))
					// Standard_D2s_v3 supports encryption at host, so it should be included
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
					// Standard_D2_v5 supports encryption at host, so it should be included
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2_v5"))))
				})
			})

			Context("when encryption at host is disabled or not set", func() {
				It("should include SKUs regardless of encryption at host support", func() {
					nodeClassWithoutEncryption := test.AKSNodeClass()
					// default is disabled when Security is nil or EncryptionAtHost is nil
					ExpectApplied(ctx, env.Client, nodeClassWithoutEncryption)
					instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClassWithoutEncryption)
					Expect(err).ToNot(HaveOccurred())

					// Standard_D2_v2 does not support encryption at host, but should still be included when encryption is not required
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2_v2"))))
					// Standard_D2s_v3 supports encryption at host and should be included
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
					// Standard_D2_v5 supports encryption at host and should be included
					Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2_v5"))))
				})
			})
		})

		Context("Filtering by WorkloadRuntime (Kata)", func() {
			getName := func(instanceType *corecloudprovider.InstanceType) string { return instanceType.Name }

			listFor := func(runtime *v1beta1.WorkloadRuntime) corecloudprovider.InstanceTypes {
				nc := test.AKSNodeClass(test.WithImageFamily(v1beta1.AzureLinuxImageFamily))
				nc.Spec.WorkloadRuntime = runtime
				ExpectApplied(ctx, env.Client, nc)
				its, err := azureEnv.InstanceTypesProvider.List(ctx, nc)
				Expect(err).ToNot(HaveOccurred())
				return its
			}

			It("should exclude SKUs that cannot run Pod Sandboxing when Kata is requested", func() {
				instanceTypes := listFor(lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation))

				// Gen-1-only SKUs cannot run Kata.
				Expect(instanceTypes).ShouldNot(ContainElement(WithTransform(getName, Equal("Standard_D2_v2"))))
				// Include supported families whose version alone does not determine nested virtualization.
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_F16s_v2"))))
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2_v5"))))
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_D2s_v3"))))
				// Standard_NC16as_T4_v3 supports Direct Virtualization instead of Nested Virtualization.
				Expect(instanceTypes).Should(ContainElement(WithTransform(getName, Equal("Standard_NC16as_T4_v3"))))
			})

			// Karpenter advertises the Kata node label AKS will stamp so it can scale up for pending
			// pods that select it.
			Context("Advertising the Kata node label", func() {
				find := func(its corecloudprovider.InstanceTypes, name string) *corecloudprovider.InstanceType {
					for _, it := range its {
						if it.Name == name {
							return it
						}
					}
					return nil
				}

				It("should advertise the Kata label for KataVmIsolation", func() {
					it := find(listFor(lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation)), "Standard_D2_v5")
					Expect(it).ToNot(BeNil())
					Expect(it.Requirements.Get(v1beta1.AKSLabelKataVMIsolation).Has("true")).To(BeTrue())
				})

				It("should not advertise the Kata label for OCIContainer", func() {
					it := find(listFor(lo.ToPtr(v1beta1.WorkloadRuntimeOCIContainer)), "Standard_D2_v5")
					Expect(it).ToNot(BeNil())
					Expect(it.Requirements.Get(v1beta1.AKSLabelKataVMIsolation).Has("true")).To(BeFalse())
				})
			})
		})

		Context("Offering Availability", func() {
			var instanceTypes corecloudprovider.InstanceTypes

			BeforeEach(func() {
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				var err error
				instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should not have spot offerings available for SKUs with LowPriorityCapable=False", func() {
				// Standard_B20ms has LowPriorityCapable=False in the fake SKU data
				var b20ms *corecloudprovider.InstanceType
				for _, it := range instanceTypes {
					if it.Name == "Standard_B20ms" {
						b20ms = it
						break
					}
				}
				Expect(b20ms).ToNot(BeNil(), "Standard_B20ms should be in the instance type list")

				// On-demand offerings should be available
				onDemandAvailable := lo.Filter(b20ms.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) bool {
					return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand)
				})
				Expect(onDemandAvailable).ToNot(BeEmpty(), "on-demand offerings should be available for Standard_B20ms")

				// Spot offerings should NOT be available (LowPriorityCapable=False)
				spotAvailable := lo.Filter(b20ms.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) bool {
					return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeSpot)
				})
				Expect(spotAvailable).To(BeEmpty(), "spot offerings should not be available for Standard_B20ms (LowPriorityCapable=False)")
			})

			It("should have available offerings for a SKU present in the SKU API but missing from pricing data", func() {
				Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))

				// Add a SKU to the fake SKU API that does NOT have pricing in the static pricing data.
				// This simulates a new SKU appearing in the SKU API before pricing data is available.
				// Standard_D2_v2_Promo is in known_skus.yaml but has no southcentralus pricing.
				azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
					Name:         lo.ToPtr("Standard_D2_v2_Promo"),
					Tier:         lo.ToPtr("Standard"),
					Kind:         lo.ToPtr(""),
					Size:         lo.ToPtr("D2_v2_Promo"),
					Family:       lo.ToPtr("standardDv2Family"),
					ResourceType: lo.ToPtr("virtualMachines"),
					APIVersions:  &[]string{},
					Costs:        &[]compute.ResourceSkuCosts{},
					Restrictions: &[]compute.ResourceSkuRestrictions{},
					Capabilities: &[]compute.ResourceSkuCapabilities{
						{Name: lo.ToPtr("MaxResourceVolumeMB"), Value: lo.ToPtr("102400")},
						{Name: lo.ToPtr("OSVhdSizeMB"), Value: lo.ToPtr("1047552")},
						{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("2")},
						{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr("V1")},
						{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("7")},
						{Name: lo.ToPtr("MaxDataDiskCount"), Value: lo.ToPtr("8")},
						{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr("x64")},
						{Name: lo.ToPtr("LowPriorityCapable"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("PremiumIO"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("VMDeploymentTypes"), Value: lo.ToPtr("IaaS")},
						{Name: lo.ToPtr("vCPUsAvailable"), Value: lo.ToPtr("2")},
						{Name: lo.ToPtr("vCPUsPerCore"), Value: lo.ToPtr("1")},
						{Name: lo.ToPtr("EphemeralOSDiskSupported"), Value: lo.ToPtr("False")},
						{Name: lo.ToPtr("EncryptionAtHostSupported"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("AcceleratedNetworkingEnabled"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("RdmaEnabled"), Value: lo.ToPtr("False")},
						{Name: lo.ToPtr("MaxNetworkInterfaces"), Value: lo.ToPtr("4")},
					},
					Locations:    &[]string{fake.Region},
					LocationInfo: &[]compute.ResourceSkuLocationInfo{{Location: lo.ToPtr(fake.Region), Zones: &[]string{"1", "2", "3"}}},
				})

				// Verify this SKU has no known pricing
				price, known := azureEnv.PricingProvider.OnDemandPrice("Standard_D2_v2_Promo")
				Expect(known).To(BeFalse(), "Standard_D2_v2_Promo should not have known pricing")
				Expect(price).To(BeNumerically("==", pricing.MissingPrice))

				// Re-fetch instance types with the new SKU
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				Expect(azureEnv.InstanceTypeCache.ItemCount()).To(BeZero())
				updatedInstanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))

				// Find the new SKU in the list
				var promoSKU *corecloudprovider.InstanceType
				for _, it := range updatedInstanceTypes {
					if it.Name == "Standard_D2_v2_Promo" {
						promoSKU = it
						break
					}
				}
				Expect(promoSKU).ToNot(BeNil(), "Standard_D2_v2_Promo should appear in instance types even without pricing data")

				// On-demand offerings should be available
				onDemandAvailable := lo.Filter(promoSKU.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) bool {
					return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand)
				})
				Expect(onDemandAvailable).ToNot(BeEmpty(), "on-demand offerings should be available even without pricing data")

				// Spot offerings should also be available
				spotAvailable := lo.Filter(promoSKU.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) bool {
					return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeSpot)
				})
				Expect(spotAvailable).ToNot(BeEmpty(), "spot offerings should be available for LowPriorityCapable=True SKU even without pricing data")

				// Price should be MissingPrice
				Expect(onDemandAvailable[0].Price).To(BeNumerically("==", pricing.MissingPrice))
				Expect(spotAvailable[0].Price).To(BeNumerically("==", pricing.MissingPrice))
			})

			It("should have available offerings with MissingPrice for a SKU not in known_skus.yaml", func() {
				// Add a SKU to the SKU API that is NOT in known_skus.yaml (this SKU is made up/fake).
				// This simulates a newly added or private VM size that hasn't been added to the known list yet.
				unknownSKUName := "Standard_FakeSKU_v6"
				Expect(instancetype.IsKnownSKU(unknownSKUName)).To(BeFalse(), unknownSKUName+" should not be in known_skus.yaml")

				azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
					Name:         lo.ToPtr(unknownSKUName),
					Tier:         lo.ToPtr("Standard"),
					Kind:         lo.ToPtr(""),
					Size:         lo.ToPtr("D2ts_v6"),
					Family:       lo.ToPtr("standardDtsv6Family"),
					ResourceType: lo.ToPtr("virtualMachines"),
					APIVersions:  &[]string{},
					Costs:        &[]compute.ResourceSkuCosts{},
					Restrictions: &[]compute.ResourceSkuRestrictions{},
					Capabilities: &[]compute.ResourceSkuCapabilities{
						{Name: lo.ToPtr("MaxResourceVolumeMB"), Value: lo.ToPtr("102400")},
						{Name: lo.ToPtr("OSVhdSizeMB"), Value: lo.ToPtr("1047552")},
						{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("2")},
						{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr("V1,V2")},
						{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("8")},
						{Name: lo.ToPtr("MaxDataDiskCount"), Value: lo.ToPtr("8")},
						{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr("x64")},
						{Name: lo.ToPtr("LowPriorityCapable"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("PremiumIO"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("VMDeploymentTypes"), Value: lo.ToPtr("IaaS")},
						{Name: lo.ToPtr("vCPUsAvailable"), Value: lo.ToPtr("2")},
						{Name: lo.ToPtr("vCPUsPerCore"), Value: lo.ToPtr("1")},
						{Name: lo.ToPtr("EphemeralOSDiskSupported"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("EncryptionAtHostSupported"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("AcceleratedNetworkingEnabled"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("RdmaEnabled"), Value: lo.ToPtr("False")},
						{Name: lo.ToPtr("MaxNetworkInterfaces"), Value: lo.ToPtr("4")},
					},
					Locations:    &[]string{fake.Region},
					LocationInfo: &[]compute.ResourceSkuLocationInfo{{Location: lo.ToPtr(fake.Region), Zones: &[]string{"1", "2", "3"}}},
				})

				// Re-fetch instance types with the new SKU
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				updatedInstanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Find the unknown SKU in the list — it should be present (not blocked)
				var unknownSKU *corecloudprovider.InstanceType
				for _, it := range updatedInstanceTypes {
					if it.Name == unknownSKUName {
						unknownSKU = it
						break
					}
				}
				Expect(unknownSKU).ToNot(BeNil(), unknownSKUName+" should appear in instance types even though it's not in known_skus.yaml")

				// On-demand offerings should be available
				onDemandAvailable := lo.Filter(unknownSKU.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) bool {
					return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand)
				})
				Expect(onDemandAvailable).ToNot(BeEmpty())

				// Spot offerings should also be available
				spotAvailable := lo.Filter(unknownSKU.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) bool {
					return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeSpot)
				})
				Expect(spotAvailable).ToNot(BeEmpty())

				// Prices should be MissingPrice (deprioritized)
				Expect(onDemandAvailable[0].Price).To(Equal(pricing.MissingPrice))
				Expect(spotAvailable[0].Price).To(Equal(pricing.MissingPrice))
			})
		})

		Context("Caching", func() {
			It("should isolate resolved disk profiles and kubelet overrides in cached instance types", func() {
				cases := []struct {
					name             string
					diskSizeGB       *int32
					diskType         *v1beta1.OSDiskType
					security         *v1beta1.Security
					cpuMillicores    int32
					memoryMB         int32
					nodeFsPercentage float32
					capacity         string
				}{
					{name: "auto-sized", cpuMillicores: 250, memoryMB: 1024, nodeFsPercentage: 12, capacity: "1600G"},
					{name: "explicit size", diskSizeGB: lo.ToPtr[int32](128), cpuMillicores: 250, memoryMB: 1024, nodeFsPercentage: 12, capacity: "128G"},
					{name: "managed default", diskType: lo.ToPtr(v1beta1.OSDiskTypeManaged), cpuMillicores: 250, memoryMB: 1024, nodeFsPercentage: 12, capacity: "1024G"},
					{name: "Trusted Launch auto-sized", security: &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}, cpuMillicores: 250, memoryMB: 1024, nodeFsPercentage: 12, capacity: "1599G"},
					{name: "reservation overrides changed", cpuMillicores: 500, memoryMB: 1024, nodeFsPercentage: 12, capacity: "1600G"},
					{name: "eviction override changed", cpuMillicores: 250, memoryMB: 1024, nodeFsPercentage: 15, capacity: "1600G"},
					{name: "original cache entry reused", cpuMillicores: 250, memoryMB: 1024, nodeFsPercentage: 12, capacity: "1600G"},
				}
				for _, entry := range cases {
					By(entry.name)
					nodeClass.Spec.OSDiskSizeGB = entry.diskSizeGB
					nodeClass.Spec.OSDiskType = entry.diskType
					nodeClass.Spec.Security = entry.security
					nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
						KubeReserved: &v1beta1.KubeReserved{CPUMillicores: lo.ToPtr(entry.cpuMillicores), MemoryMB: lo.ToPtr(entry.memoryMB)},
						EvictionHard: &v1beta1.EvictionThreshold{NodeFsAvailable: lo.ToPtr(fmt.Sprintf("%g%%", entry.nodeFsPercentage))},
					}

					instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					instanceType, ok := lo.Find(instanceTypes, func(instanceType *corecloudprovider.InstanceType) bool {
						return instanceType.Name == "Standard_D64s_v3"
					})
					Expect(ok).To(BeTrue())
					capacity := instanceType.Capacity[v1.ResourceEphemeralStorage]
					Expect(capacity.String()).To(Equal(entry.capacity))
					cpu := instanceType.Overhead.KubeReserved[v1.ResourceCPU]
					memory := instanceType.Overhead.KubeReserved[v1.ResourceMemory]
					Expect(cpu.MilliValue()).To(Equal(int64(entry.cpuMillicores)))
					Expect(memory.Value()).To(Equal(int64(entry.memoryMB) * 1024 * 1024))
					eviction := instanceType.Overhead.EvictionThreshold[v1.ResourceEphemeralStorage]
					Expect(eviction.Value()).To(Equal(int64(float64(capacity.Value()) * float64(entry.nodeFsPercentage/100))))
				}
			})

			It("should isolate cached instance type ordering from caller mutations", func() {
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(instanceTypes)).To(BeNumerically(">", 1))
				original := append([]*corecloudprovider.InstanceType{}, instanceTypes...)

				// A caller is free to reorder its own returned slice; this must not reorder the cached entry.
				instanceTypes[0], instanceTypes[1] = instanceTypes[1], instanceTypes[0]

				cached, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(lo.Map(cached, func(it *corecloudprovider.InstanceType, _ int) string { return it.Name })).To(
					Equal(lo.Map(original, func(it *corecloudprovider.InstanceType, _ int) string { return it.Name })))
			})
		})

		Context("MaxPods", func() {
			BeforeEach(func() {
				ctx = options.ToContext(ctx, test.Options())
			})
			It("should set pods equal to MaxPods in the AKSNodeClass when specified", func() {
				maxPods := int32(150)
				nodeClass.Spec.MaxPods = lo.ToPtr(maxPods)

				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).NotTo(HaveOccurred())
				ExpectCapacityPodsToMatchMaxPods(instanceTypes, maxPods)

				nodeClass.Spec.MaxPods = lo.ToPtr(int32(100))
				// Expect that an updated nodeclass is reflected
				instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).NotTo(HaveOccurred())
				ExpectCapacityPodsToMatchMaxPods(instanceTypes, int32(100))
			})
			It("should set pods equal to the expected default MaxPods for NodeSubnet", func() {
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						NetworkPlugin:     lo.ToPtr("azure"),
						NetworkPluginMode: lo.ToPtr(""),
					}),
				)
				Expect(options.FromContext(ctx).NetworkPlugin).To(Equal("azure"))
				Expect(options.FromContext(ctx).NetworkPluginMode).To(Equal(""))
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).NotTo(HaveOccurred())
				ExpectCapacityPodsToMatchMaxPods(instanceTypes, int32(30))
			})
			It("should set pods equal to the expected default MaxPods for AzureCNI Overlay", func() {
				// The default options should be using azure cni + overlay networking
				Expect(options.FromContext(ctx).NetworkPlugin).To(Equal("azure"))
				Expect(options.FromContext(ctx).NetworkPluginMode).To(Equal("overlay"))
				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).NotTo(HaveOccurred())
				ExpectCapacityPodsToMatchMaxPods(instanceTypes, int32(250))
			})
			It("should set pods equal to expected default MaxPods for network plugin none", func() {
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						NetworkPlugin: lo.ToPtr("none"),
					}),
				)
				Expect(options.FromContext(ctx).NetworkPlugin).To(Equal("none"))

				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).NotTo(HaveOccurred())
				ExpectCapacityPodsToMatchMaxPods(instanceTypes, int32(250))
			})
			It("should set pods equal to expected default MaxPods for unsupported cni", func() {
				ctx = options.ToContext(
					ctx,
					test.Options(test.OptionsFields{
						NetworkPlugin: lo.ToPtr("kubenet"),
					}),
				)
				Expect(options.FromContext(ctx).NetworkPlugin).To(Equal("kubenet"))

				instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).NotTo(HaveOccurred())
				ExpectCapacityPodsToMatchMaxPods(instanceTypes, int32(110))
			})
		})

		Context("Basic", func() {
			var instanceTypes corecloudprovider.InstanceTypes
			var err error
			BeforeEach(func() {
				// disable VM memory overhead for simpler capacity testing
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
					VMMemoryOverheadPercent: lo.ToPtr[float64](0),
				}))
				instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should have all the requirements on every sku", func() {
				for _, instanceType := range instanceTypes {
					reqs := instanceType.Requirements

					Expect(reqs.Has(v1.LabelArchStable)).To(BeTrue())
					Expect(reqs.Has(v1.LabelOSStable)).To(BeTrue())
					Expect(reqs.Has(v1.LabelInstanceTypeStable)).To(BeTrue())

					Expect(reqs.Has(v1beta1.LabelSKUName)).To(BeTrue())

					Expect(reqs.Has(v1beta1.LabelSKUStoragePremiumCapable)).To(BeTrue())
					Expect(reqs.Has(v1beta1.LabelSKUAcceleratedNetworking)).To(BeTrue())
					Expect(reqs.Has(v1beta1.LabelUltraSSD)).To(BeTrue())
					Expect(reqs.Has(v1beta1.LabelSKUHyperVGeneration)).To(BeTrue())
					Expect(reqs.Has(v1beta1.LabelSKUStorageEphemeralOSMaxSize)).To(BeTrue())
				}
			})
			It("boolean requirements should have a value, either 'true' or 'false'", func() {
				for _, instanceType := range instanceTypes {
					reqs := instanceType.Requirements
					Expect(reqs.Get(v1beta1.LabelSKUStoragePremiumCapable).Values()).To(HaveLen(1))
					Expect(reqs.Get(v1beta1.LabelSKUStoragePremiumCapable).Values()[0]).To(SatisfyAny(Equal("true"), Equal("false")))
					Expect(reqs.Get(v1beta1.LabelSKUAcceleratedNetworking).Values()).To(HaveLen(1))
					Expect(reqs.Get(v1beta1.LabelSKUAcceleratedNetworking).Values()[0]).To(SatisfyAny(Equal("true"), Equal("false")))
					Expect(reqs.Get(v1beta1.LabelUltraSSD).Values()).ToNot(BeEmpty())
					for _, value := range reqs.Get(v1beta1.LabelUltraSSD).Values() {
						Expect(value).To(SatisfyAny(Equal("true"), Equal("false")))
					}
				}
			})

			It("should propagate UltraSSD values from available offerings", func() {
				for _, instanceType := range instanceTypes {
					offeringValues := lo.FlatMap(instanceType.Offerings.Available(), func(o *corecloudprovider.Offering, _ int) []string {
						return o.Requirements.Get(v1beta1.LabelUltraSSD).Values()
					})
					Expect(sets.New(instanceType.Requirements.Get(v1beta1.LabelUltraSSD).Values()...)).To(Equal(sets.New(offeringValues...)))
				}
			})

			It("should have all compute capacity", func() {
				for _, instanceType := range instanceTypes {
					capList := instanceType.Capacity
					Expect(capList).To(HaveKey(v1.ResourceCPU))
					Expect(capList).To(HaveKey(v1.ResourceMemory))
					Expect(capList).To(HaveKey(v1.ResourcePods))
					Expect(capList).To(HaveKey(v1.ResourceEphemeralStorage))
				}
			})
			It("should reserve the hard nodefs threshold from ephemeral storage", func() {
				instanceType, ok := lo.Find(instanceTypes, func(instanceType *corecloudprovider.InstanceType) bool {
					return instanceType.Name == "Standard_D2s_v3"
				})
				Expect(ok).To(BeTrue())

				capacity := instanceType.Capacity[v1.ResourceEphemeralStorage]
				Expect(capacity.String()).To(Equal("128G"))
				Expect(capacity.Value()).To(Equal(int64(128_000_000_000)))

				eviction, ok := instanceType.Overhead.EvictionThreshold[v1.ResourceEphemeralStorage]
				Expect(ok).To(BeTrue())
				Expect(eviction.Value()).To(Equal(int64(12_800_000_190)))

				allocatable := instanceType.Allocatable()[v1.ResourceEphemeralStorage]
				Expect(allocatable.Value()).To(Equal(capacity.Value() - eviction.Value()))
			})

			// TODO: Is this stuff really about Provider List? Feels like no, should we put it elsewhere?
			type WellKnownLabelEntry struct {
				Name      string
				Label     string
				ValueFunc func() string
				SetupFunc func(context.Context) context.Context
				// ExpectedInKubeletLabels indicates if we expect to see this in the KUBELET_NODE_LABELS section of the custom script extension.
				// If this is false it means that Karpenter will not set it on the node via KUBELET_NODE_LABELS.
				// It does NOT mean that it will not be on the resulting Node object in a real cluster, as it may be written by another process.
				// We expect that if ExpectedOnNode is set, ExpectedInKubeletLabels is also set.
				ExpectedInKubeletLabels bool
				// ExpectedOnNode indicates if we expect to see this on the node.
				// If this is false it means is that Karpenter will not set it on the node directly via kube-apiserver.
				// It does NOT mean that it will not be on the resulting Node object in a real cluster, as it may be written as part of KUBELET_NODE_LABELS (see above)
				// or by another process. We're asserting on this distinction currently because it helps clarify who is doing what
				ExpectedOnNode bool
			}

			// requireFunc returns a SetupFunc that adds a label requirement to the NodePool
			requireFunc := func(key, value string) func(context.Context) context.Context {
				return func(ctx context.Context) context.Context {
					nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
						karpv1.NodeSelectorRequirementWithMinValues{Key: key, Operator: v1.NodeSelectorOpIn, Values: []string{value}},
					)
					return ctx
				}
			}

			// TODO: Is this stuff really about Provider List? Feels like no, should we put it elsewhere?
			entries := []WellKnownLabelEntry{
				// Well known
				{Name: v1.LabelTopologyRegion, Label: v1.LabelTopologyRegion, ValueFunc: func() string { return fake.Region }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: karpv1.NodePoolLabelKey, Label: karpv1.NodePoolLabelKey, ValueFunc: func() string { return nodePool.Name }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1.LabelTopologyZone, Label: v1.LabelTopologyZone, ValueFunc: func() string { return fakeZone1 }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1.LabelInstanceTypeStable, Label: v1.LabelInstanceTypeStable, ValueFunc: func() string { return "Standard_NC24ads_A100_v4" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1.LabelOSStable, Label: v1.LabelOSStable, ValueFunc: func() string { return "linux" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1.LabelArchStable, Label: v1.LabelArchStable, ValueFunc: func() string { return "amd64" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: karpv1.CapacityTypeLabelKey, Label: karpv1.CapacityTypeLabelKey, ValueFunc: func() string { return "on-demand" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelPlacementScope, Label: v1beta1.LabelPlacementScope, ValueFunc: func() string { return v1beta1.PlacementScopeZonal }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				// Well Known to AKS
				{Name: v1beta1.LabelSKUName, Label: v1beta1.LabelSKUName, ValueFunc: func() string { return "Standard_NC24ads_A100_v4" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUFamily, Label: v1beta1.LabelSKUFamily, ValueFunc: func() string { return "N" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUSeries, Label: v1beta1.LabelSKUSeries, ValueFunc: func() string { return "NCads_v4" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUVersion, Label: v1beta1.LabelSKUVersion, ValueFunc: func() string { return "4" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUStorageEphemeralOSMaxSize, Label: v1beta1.LabelSKUStorageEphemeralOSMaxSize, ValueFunc: func() string { return "274" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUAcceleratedNetworking, Label: v1beta1.LabelSKUAcceleratedNetworking, ValueFunc: func() string { return "true" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUStoragePremiumCapable, Label: v1beta1.LabelSKUStoragePremiumCapable, ValueFunc: func() string { return "true" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelUltraSSD, Label: v1beta1.LabelUltraSSD, ValueFunc: func() string { return "true" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUGPUName, Label: v1beta1.LabelSKUGPUName, ValueFunc: func() string { return "A100" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUGPUManufacturer, Label: v1beta1.LabelSKUGPUManufacturer, ValueFunc: func() string { return "nvidia" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUGPUCount, Label: v1beta1.LabelSKUGPUCount, ValueFunc: func() string { return "1" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUCPU, Label: v1beta1.LabelSKUCPU, ValueFunc: func() string { return "24" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.LabelSKUMemory, Label: v1beta1.LabelSKUMemory, ValueFunc: func() string { return "8192" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				// AKS domain
				{Name: v1beta1.AKSLabelCPU, Label: v1beta1.AKSLabelCPU, ValueFunc: func() string { return "24" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelMemory, Label: v1beta1.AKSLabelMemory, ValueFunc: func() string { return "8192" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelMode + "=user", Label: v1beta1.AKSLabelMode, ValueFunc: func() string { return "user" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelMode + "=system", Label: v1beta1.AKSLabelMode, ValueFunc: func() string { return "system" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelScaleSetPriority + "=regular", Label: v1beta1.AKSLabelScaleSetPriority, ValueFunc: func() string { return "regular" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelScaleSetPriority + "=spot", Label: v1beta1.AKSLabelScaleSetPriority, ValueFunc: func() string { return "spot" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelPriority + "=regular", Label: v1beta1.AKSLabelPriority, ValueFunc: func() string { return "regular" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelPriority + "=spot", Label: v1beta1.AKSLabelPriority, ValueFunc: func() string { return "spot" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{Name: v1beta1.AKSLabelOSSKU, Label: v1beta1.AKSLabelOSSKU, ValueFunc: func() string { return "Ubuntu" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				{
					Name:  v1beta1.AKSLabelFIPSEnabled,
					Label: v1beta1.AKSLabelFIPSEnabled,
					// Needs special setup because it only works on FIPS
					SetupFunc: func(ctx context.Context) context.Context {
						testOptions.UseSIG = true
						ctx = options.ToContext(ctx, testOptions)

						nodeClass.Spec.FIPSMode = &v1beta1.FIPSModeFIPS
						nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
						test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)
						return ctx
					},
					ValueFunc:               func() string { return "true" },
					ExpectedInKubeletLabels: true,
					ExpectedOnNode:          true,
				},
				{
					Name:  v1beta1.AKSLabelKataVMIsolation,
					Label: v1beta1.AKSLabelKataVMIsolation,
					// Needs special setup because it only works with Bootstrap or Machine API
					SetupFunc: func(ctx context.Context) context.Context {
						if !options.FromContext(ctx).SupportsWorkloadRuntime() {
							Skip("Kata requires the bootstrapping client or AKS machine API")
						}
						kubernetesVersion := lo.Must(azureEnvBootstrap.KubernetesVersionProvider.KubeServerVersion(ctx))
						if !imagefamily.UseAzureLinux3(kubernetesVersion) {
							Skip("Kata requires Azure Linux 3")
						}

						nodeClass.Spec.WorkloadRuntime = lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation)
						nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
						nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "Test", "force image refresh")
						imageReconciler := status.NewNodeImageReconciler(azureEnvBootstrap.ImageProvider, env.KubernetesInterface, options.FromContext(ctx).SystemNamespace)
						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
						return ctx
					},
					ValueFunc:               func() string { return "true" },
					ExpectedInKubeletLabels: true,
					ExpectedOnNode:          true,
				},
				// Deprecated Labels -- note that these are not expected in kubelet labels or on the node.
				// They are written by CloudProvider so don't need to be sent to kubelet, and they aren't required on the node object because Karpenter does a mapping from
				// the new labels to the old labels for compatibility.
				{Name: v1.LabelFailureDomainBetaRegion, Label: v1.LabelFailureDomainBetaRegion, ValueFunc: func() string { return fake.Region }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				{Name: v1.LabelFailureDomainBetaZone, Label: v1.LabelFailureDomainBetaZone, ValueFunc: func() string { return fakeZone1 }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				{Name: "beta.kubernetes.io/arch", Label: "beta.kubernetes.io/arch", ValueFunc: func() string { return "amd64" }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				{Name: "beta.kubernetes.io/os", Label: "beta.kubernetes.io/os", ValueFunc: func() string { return "linux" }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				{Name: v1.LabelInstanceType, Label: v1.LabelInstanceType, ValueFunc: func() string { return "Standard_NC24ads_A100_v4" }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				{Name: zones.LabelAzureDiskCSIZone, Label: zones.LabelAzureDiskCSIZone, ValueFunc: func() string { return fakeZone1 }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				{Name: zones.LabelAzureElasticSANCSIZone, Label: zones.LabelAzureElasticSANCSIZone, ValueFunc: func() string { return fakeZone1 }, ExpectedInKubeletLabels: false, ExpectedOnNode: false},
				// Unsupported labels
				{Name: v1.LabelWindowsBuild, Label: v1.LabelWindowsBuild, ValueFunc: func() string { return "window" }, ExpectedInKubeletLabels: true, ExpectedOnNode: false},
				// Cluster Label
				{Name: v1beta1.AKSLabelCluster, Label: v1beta1.AKSLabelCluster, ValueFunc: func() string { return "test-resourceGroup" }, ExpectedInKubeletLabels: true, ExpectedOnNode: true},
				// Previously reserved labels (kubernetes.io/k8s.io domains) that were restricted by Karpenter core before 1.9.x.
				// These are now allowed on NodeClaims and synced to the Node by Karpenter, but kubelet cannot set them.
				{
					Name:                    "kubernetes.io (previously reserved)",
					Label:                   "kubernetes.io/custom-label",
					SetupFunc:               requireFunc("kubernetes.io/custom-label", "custom-value"),
					ValueFunc:               func() string { return "custom-value" },
					ExpectedInKubeletLabels: false,
					ExpectedOnNode:          true,
				},
				{
					Name:                    "k8s.io (previously reserved)",
					Label:                   "k8s.io/custom-label",
					SetupFunc:               requireFunc("k8s.io/custom-label", "custom-value"),
					ValueFunc:               func() string { return "custom-value" },
					ExpectedInKubeletLabels: false,
					ExpectedOnNode:          true,
				},
				// kubelet.kubernetes.io is in the kubelet-allowed namespace, so kubelet CAN set these
				{
					Name:                    "kubelet.kubernetes.io (kubelet-allowed)",
					Label:                   "kubelet.kubernetes.io/custom-label",
					SetupFunc:               requireFunc("kubelet.kubernetes.io/custom-label", "custom-value"),
					ValueFunc:               func() string { return "custom-value" },
					ExpectedInKubeletLabels: true,
					ExpectedOnNode:          true,
				},
			}

			It("should support individual instance type labels (when all pods scheduled at once)", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				var podDetails []struct {
					pod   *v1.Pod
					entry WellKnownLabelEntry
				}
				for _, item := range entries {
					if item.SetupFunc != nil {
						continue // can't support nonstandard setup here as we're putting all labels on one pod
					}
					podDetails = append(podDetails, struct {
						pod   *v1.Pod
						entry WellKnownLabelEntry
					}{
						pod:   coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{item.Label: item.ValueFunc()}}),
						entry: item,
					})
				}
				pods := lo.Map(
					podDetails,
					func(detail struct {
						pod   *v1.Pod
						entry WellKnownLabelEntry
					}, _ int) *v1.Pod {
						return detail.pod
					})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pods...)

				// Collect all the VMs we provisioned
				vmInputs := map[string]*fake.VirtualMachineCreateOrUpdateInput{}

				for vmInput := range azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.All() {
					vmInputs[*vmInput.VM.Name] = vmInput
				}

				for _, detail := range podDetails {
					key := lo.Keys(detail.pod.Spec.NodeSelector)[0]
					node := ExpectScheduled(ctx, env.Client, detail.pod)
					if detail.entry.ExpectedOnNode {
						Expect(node.Labels[key]).To(Equal(detail.pod.Spec.NodeSelector[key]))
					} else {
						Expect(node.Labels).ToNot(HaveKey(key))
					}

					// Get the VM creation input and decode custom data
					// Extract the vm name from the provider ID
					vmName, err := nodeclaimutils.GetVMName(node.Spec.ProviderID)
					Expect(err).ToNot(HaveOccurred())

					vm := vmInputs[vmName].VM
					if detail.entry.ExpectedInKubeletLabels {
						ExpectKubeletNodeLabelsInCustomData(&vm, detail.entry.Label, detail.entry.ValueFunc())
					} else {
						ExpectKubeletNodeLabelsNotInCustomData(&vm, detail.entry.Label, detail.entry.ValueFunc())
					}
				}
			})

			DescribeTable(
				"should support individual instance type labels (when all pods scheduled individually)",
				func(item WellKnownLabelEntry) {
					ctx := ctx
					if item.SetupFunc != nil {
						ctx = item.SetupFunc(ctx)
					}

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					value := item.ValueFunc()

					pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{item.Label: value}})
					// Simulate multiple scheduling passes before final binding, this ensures that when real scheduling happens we won't
					// end up with a new node for each scheduling attempt
					if item.Label != v1.LabelWindowsBuild { // TODO: special case right now as we don't support it
						results := make([]ProvisioningResult, 0, 3)
						for range 3 {
							results = append(results, ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, coreProvisioner, pod))
						}
						for i := range len(results) {
							Expect(lo.Values(results[i].Bindings)).ToNot(BeEmpty())
							Expect(lo.Values(results[i].Bindings)[0].Node.Name).To(Equal(lo.Values(results[0].Bindings)[0].Node.Name), "expected all bindings to have the same node name")
						}
					}
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					node := ExpectScheduled(ctx, env.Client, pod)

					if item.ExpectedOnNode {
						Expect(node.Labels[item.Label]).To(Equal(value))
					} else {
						Expect(node.Labels).ToNot(HaveKey(item.Label))
					}

					// Get the VM creation input and decode custom data
					Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					vmInput := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
					vm := vmInput.VM
					if item.ExpectedInKubeletLabels {
						ExpectKubeletNodeLabelsInCustomData(&vm, item.Label, value)
					} else {
						ExpectKubeletNodeLabelsNotInCustomData(&vm, item.Label, value)
					}
				},
				lo.Map(entries, func(item WellKnownLabelEntry, _ int) TableEntry {
					return Entry(item.Name, item)
				}),
			)

			DescribeTable(
				"should support individual instance type labels (when all pods scheduled individually) on bootstrap API",
				func(item WellKnownLabelEntry) {
					ctx := ctxBootstrap
					if item.SetupFunc != nil {
						ctx = item.SetupFunc(ctx)
					}

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					value := item.ValueFunc()

					pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{item.Label: value}})
					// Simulate multiple scheduling passes before final binding, this ensures that when real scheduling happens we won't
					// end up with a new node for each scheduling attempt
					if item.Label != v1.LabelWindowsBuild { // TODO: special case right now as we don't support it
						results := make([]ProvisioningResult, 0, 3)
						for range 3 {
							results = append(results, ExpectProvisionedNoBinding(ctx, env.Client, clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap, pod))
						}
						for i := range len(results) {
							Expect(lo.Values(results[i].Bindings)).ToNot(BeEmpty())
							Expect(lo.Values(results[i].Bindings)[0].Node.Name).To(Equal(lo.Values(results[0].Bindings)[0].Node.Name), "expected all bindings to have the same node name")
						}
					}
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap, azureEnvBootstrap, pod)

					node := ExpectScheduled(ctx, env.Client, pod)

					if item.ExpectedOnNode {
						Expect(node.Labels[item.Label]).To(Equal(value))
					} else {
						Expect(node.Labels).ToNot(HaveKey(item.Label))
					}

					// Get the bootstrap API input
					Expect(azureEnvBootstrap.NodeBootstrappingAPI.NodeBootstrappingGetBehavior.CalledWithInput.Len()).To(Equal(1))
					bootstrapInput := azureEnvBootstrap.NodeBootstrappingAPI.NodeBootstrappingGetBehavior.CalledWithInput.Pop()
					if item.ExpectedInKubeletLabels {
						Expect(bootstrapInput.Params.ProvisionProfile.CustomNodeLabels).To(HaveKeyWithValue(item.Label, value))
					} else {
						Expect(bootstrapInput.Params.ProvisionProfile.CustomNodeLabels).ToNot(HaveKeyWithValue(item.Label, value))
					}
				},
				lo.Map(entries, func(item WellKnownLabelEntry, _ int) TableEntry {
					return Entry(item.Name, item)
				}),
			)

			It("entries should cover every WellKnownLabel", func() {
				expectedLabels := append(karpv1.WellKnownLabels.UnsortedList(), lo.Keys(karpv1.NormalizedLabels)...)
				Expect(lo.Map(entries, func(item WellKnownLabelEntry, _ int) string { return item.Label })).To(ContainElements(expectedLabels))
			})

			nonSchedulableLabels := map[string]string{
				labels.AKSLabelRole:                     "agent",
				v1beta1.AKSLabelKubeletIdentityClientID: test.Options().KubeletIdentityClientID,
				"kubernetes.azure.com/mode":             "user", // TODO: Will become a WellKnownLabel soon
				//We expect the vnetInfoLabels because we're simulating network plugin Azure by default and they are included there
				labels.AKSLabelSubnetName:          "aks-subnet",
				labels.AKSLabelVNetGUID:            test.Options().VnetGUID,
				labels.AKSLabelAzureCNIOverlay:     strconv.FormatBool(true),
				labels.AKSLabelPodNetworkType:      consts.NetworkPluginModeOverlay,
				karpv1.NodeDoNotSyncTaintsLabelKey: "true",
			}

			It("should write other (non-schedulable) labels to kubelet", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Not checking on the node as not all these labels are expected there (via Karpenter setting them, they'll get there via kubelet)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vmInput := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				vm := vmInput.VM
				for key, value := range nonSchedulableLabels {
					ExpectKubeletNodeLabelsInCustomData(&vm, key, value)
				}
			})

			DescribeTable("should not write restricted labels to kubelet, but should write allowed labels", func(domain string, allowed bool) {
				nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
					{Key: domain + "/team", Operator: v1.NodeSelectorOpExists},
					{Key: domain + "/custom-label", Operator: v1.NodeSelectorOpExists},
					{Key: "subdomain." + domain + "/custom-label", Operator: v1.NodeSelectorOpExists},
				}

				nodeSelector := map[string]string{
					domain + "/team":                        "team-1",
					domain + "/custom-label":                "custom-value",
					"subdomain." + domain + "/custom-label": "custom-value",
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: nodeSelector})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				// Not checking on the node as not all these labels are expected there (via Karpenter setting them, they'll get there via kubelet)

				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				vmInput := azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				vm := vmInput.VM

				// Ensure that the requirements/labels specified above are propagated onto the node and that it didn't do so via kubelet labels
				for k, v := range nodeSelector {
					Expect(node.Labels).To(HaveKeyWithValue(k, v))
					if allowed {
						ExpectKubeletNodeLabelsInCustomData(&vm, k, v)
					} else {
						ExpectKubeletNodeLabelsNotInCustomData(&vm, k, v)
					}
				}
			},
				Entry("node-restriction.kubernetes.io", "node-restriction.kubernetes.io", false),
				Entry("node.kubernetes.io", "node.kubernetes.io", true),
			)

			It("should write other (non-schedulable) labels to kubelet on bootstrap API", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap, azureEnvBootstrap, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Not checking on the node as not all these labels are expected there (via Karpenter setting them, they'll get there via kubelet)

				Expect(azureEnvBootstrap.NodeBootstrappingAPI.NodeBootstrappingGetBehavior.CalledWithInput.Len()).To(Equal(1))
				bootstrapInput := azureEnvBootstrap.NodeBootstrappingAPI.NodeBootstrappingGetBehavior.CalledWithInput.Pop()
				for key, value := range nonSchedulableLabels {
					Expect(bootstrapInput.Params.ProvisionProfile.CustomNodeLabels).To(HaveKeyWithValue(key, value))
				}
			})

			It("should propagate all values to requirements from skewer", func() {
				var gpuNode *corecloudprovider.InstanceType
				var normalNode *corecloudprovider.InstanceType
				for _, instanceType := range instanceTypes {
					if instanceType.Name == "Standard_D2_v2" {
						normalNode = instanceType
					}
					// #nosec G101
					if instanceType.Name == "Standard_NC24ads_A100_v4" {
						gpuNode = instanceType
					}
				}

				Expect(normalNode.Name).To(Equal("Standard_D2_v2"))
				Expect(gpuNode.Name).To(Equal("Standard_NC24ads_A100_v4"))

				Expect(normalNode.Requirements.Get(v1beta1.LabelSKUName).Values()).To(ConsistOf("Standard_D2_v2"))
				Expect(gpuNode.Requirements.Get(v1beta1.LabelSKUName).Values()).To(ConsistOf("Standard_NC24ads_A100_v4"))

				Expect(normalNode.Requirements.Get(v1beta1.LabelSKUHyperVGeneration).Values()).To(ConsistOf(v1beta1.HyperVGenerationV1))
				Expect(gpuNode.Requirements.Get(v1beta1.LabelSKUHyperVGeneration).Values()).To(ConsistOf(v1beta1.HyperVGenerationV2))

				Expect(normalNode.Requirements.Get(v1beta1.LabelSKUVersion).Values()).To(ConsistOf("2"))
				Expect(gpuNode.Requirements.Get(v1beta1.LabelSKUVersion).Values()).To(ConsistOf("4"))

				// CPU (requirements and capacity)
				Expect(normalNode.Requirements.Get(v1beta1.LabelSKUCPU).Values()).To(ConsistOf("2"))
				Expect(normalNode.Capacity.Cpu().Value()).To(Equal(int64(2)))
				Expect(gpuNode.Requirements.Get(v1beta1.LabelSKUCPU).Values()).To(ConsistOf("24"))
				Expect(gpuNode.Capacity.Cpu().Value()).To(Equal(int64(24)))

				// Memory (requirements and capacity)
				Expect(normalNode.Requirements.Get(v1beta1.LabelSKUMemory).Values()).To(ConsistOf(fmt.Sprint(7 * 1024))) // 7GiB in MiB
				Expect(normalNode.Capacity.Memory().Value()).To(Equal(int64(7 * 1024 * 1024 * 1024)))                    // 7GiB in bytes
				Expect(gpuNode.Requirements.Get(v1beta1.LabelSKUMemory).Values()).To(ConsistOf(fmt.Sprint(220 * 1024)))  // 220GiB in MiB
				Expect(gpuNode.Capacity.Memory().Value()).To(Equal(int64(220 * 1024 * 1024 * 1024)))                     // 220GiB in bytes

				// Round-trip the LocalDNS floor against the values just asserted.
				// pkg/providers/localdns reads these two requirements as a vCPU count
				// and a MiB count, so if the producer ever switched sku-memory to GiB
				// the 220GiB SKU would read as 220 -- below the 244 MiB floor -- and
				// this assertion fails instead of the floor silently moving.
				Expect(localdns.InstanceTypeMeetsFloor(normalNode.Requirements)).To(BeFalse())
				Expect(localdns.InstanceTypeMeetsFloor(gpuNode.Requirements)).To(BeTrue())

				// GPU -- Number of GPUs
				gpuQuantity, ok := gpuNode.Capacity["nvidia.com/gpu"]
				Expect(ok).To(BeTrue(), "Expected nvidia.com/gpu to be present in capacity")
				Expect(gpuQuantity.Value()).To(Equal(int64(1)))

				gpuQuantityNonGPU, ok := normalNode.Capacity["nvidia.com/gpu"]
				Expect(ok).To(BeTrue(), "Expected nvidia.com/gpu to be present in capacity, and be zero")
				Expect(gpuQuantityNonGPU.Value()).To(Equal(int64(0)))
			})
		})
	})

	Context("Quota Filtering", func() {
		It("should exclude on-demand offering when family quota is exhausted", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())

			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](100),
					Limit:        lo.ToPtr[int64](100),
				},
			)
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			foundFamily := false
			for _, it := range instanceTypes {
				sku := fake.MakeSKU(it.Name)
				if sku.GetFamilyName() == targetFamily {
					foundFamily = true
					// All on-demand offerings for this family should be unavailable
					for _, offering := range it.Offerings {
						if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
							Expect(offering.Available).To(BeFalse(), fmt.Sprintf("on-demand offering for %s should be unavailable due to quota", it.Name))
						}
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the target family")
		})

		It("should exclude on-demand offering when family (in quota category) quota is exhausted", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())

			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](0),
					Limit:        lo.ToPtr[int64](1000),
				},
				// generalPurpose category triggers usage of quota categories
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(quota.GeneralPurposeCategory)},
					CurrentValue: lo.ToPtr[int32](100),
					Limit:        lo.ToPtr[int64](100),
				},
			)
			azureEnv.QuotaCategoryVMFamilyMappingAPI.VMFamilies.Append(&armcomputelimit.VMFamily{
				Name: lo.ToPtr(targetFamily),
				Properties: &armcomputelimit.VMFamilyProperties{
					Category:          lo.ToPtr(quota.GeneralPurposeCategory),
					ProvisioningState: lo.ToPtr(armcomputelimit.ResourceProvisioningStateSucceeded),
				},
			})
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			foundFamily := false
			for _, instanceType := range instanceTypes {
				sku := fake.MakeSKU(instanceType.Name)
				if sku.GetFamilyName() != targetFamily {
					continue
				}
				foundFamily = true
				for _, offering := range instanceType.Offerings {
					if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
						Expect(offering.Available).To(BeFalse(), fmt.Sprintf("on-demand offering for %s should be unavailable due to category quota", instanceType.Name))
					}
					if sku.IsLowPriorityCapable() && offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeSpot) {
						Expect(offering.Available).To(BeTrue(), fmt.Sprintf("Spot offering for %s should not use category quota", instanceType.Name))
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the mapped family")
		})

		It("should allow on-demand offering when family has enough quota", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())

			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](0),
					Limit:        lo.ToPtr[int64](1000),
				},
			)
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			foundFamily := false
			for _, it := range instanceTypes {
				sku := fake.MakeSKU(it.Name)
				if sku.GetFamilyName() == targetFamily {
					foundFamily = true
					for _, offering := range it.Offerings {
						if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
							Expect(offering.Available).To(BeTrue(), fmt.Sprintf("on-demand offering for %s should be available with sufficient quota", it.Name))
						}
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the target family")
		})

		It("should allow on-demand offering when family (in quota category) has enough quota", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())

			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](100),
					Limit:        lo.ToPtr[int64](100),
				},
				// generalPurpose category triggers usage of quota categories
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(quota.GeneralPurposeCategory)},
					CurrentValue: lo.ToPtr[int32](0),
					Limit:        lo.ToPtr[int64](1000),
				},
			)
			azureEnv.QuotaCategoryVMFamilyMappingAPI.VMFamilies.Append(&armcomputelimit.VMFamily{
				Name: lo.ToPtr(targetFamily),
				Properties: &armcomputelimit.VMFamilyProperties{
					Category:          lo.ToPtr(quota.GeneralPurposeCategory),
					ProvisioningState: lo.ToPtr(armcomputelimit.ResourceProvisioningStateSucceeded),
				},
			})
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			foundFamily := false
			for _, instanceType := range instanceTypes {
				sku := fake.MakeSKU(instanceType.Name)
				if sku.GetFamilyName() != targetFamily {
					continue
				}
				foundFamily = true
				for _, offering := range instanceType.Offerings {
					if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
						Expect(offering.Available).To(BeTrue(), fmt.Sprintf("on-demand offering for %s should be available with sufficient category quota", instanceType.Name))
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the mapped family")
		})

		It("should block large sizes but allow small sizes in the same family", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())

			// Leave only 4 cores of quota remaining
			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](96),
					Limit:        lo.ToPtr[int64](100),
				},
			)
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			foundFamily := false
			for _, it := range instanceTypes {
				sku := fake.MakeSKU(it.Name)
				if sku.GetFamilyName() == targetFamily {
					foundFamily = true
					vcpus := lo.Must(sku.VCPU())
					for _, offering := range it.Offerings {
						if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
							if vcpus <= 4 {
								Expect(offering.Available).To(BeTrue(), fmt.Sprintf("on-demand offering for %s (%d vCPUs) should be available with 4 remaining cores", it.Name, vcpus))
							} else {
								Expect(offering.Available).To(BeFalse(), fmt.Sprintf("on-demand offering for %s (%d vCPUs) should be unavailable with only 4 remaining cores", it.Name, vcpus))
							}
						}
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the target family")
		})

		It("should not affect spot offerings when on-demand quota is exhausted", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())

			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](100),
					Limit:        lo.ToPtr[int64](100),
				},
			)
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			foundSpot := false
			for _, it := range instanceTypes {
				sku := fake.MakeSKU(it.Name)
				if sku.GetFamilyName() == targetFamily {
					for _, offering := range it.Offerings {
						if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeSpot) && offering.Available {
							foundSpot = true
						}
					}
				}
			}
			Expect(foundSpot).To(BeTrue(), "spot offerings should still be available when on-demand quota is exhausted")
		})

		It("should fail open when quota data is unavailable", func() {
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			Expect(instanceTypes).ToNot(BeEmpty())

			for _, it := range instanceTypes {
				for _, offering := range it.Offerings {
					if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
						Expect(offering.Available).To(BeTrue(), fmt.Sprintf("on-demand offering for %s should be available when quota data is empty (fail-open)", it.Name))
					}
				}
			}
		})

		It("should reapply quota without invalidating the instance type cache", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			Expect(targetFamily).ToNot(BeEmpty())
			Expect(azureEnv.InstanceTypeCache.ItemCount()).To(BeZero())

			// First call with plenty of quota
			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](0),
					Limit:        lo.ToPtr[int64](1000),
				},
			)
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))
			foundFamily := false
			for _, it := range instanceTypes {
				sku := fake.MakeSKU(it.Name)
				if sku.GetFamilyName() == targetFamily {
					foundFamily = true
					for _, offering := range it.Offerings {
						if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
							Expect(offering.Available).To(BeTrue())
						}
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the target family")

			// Now exhaust the quota and update
			azureEnv.UsageAPI.Usages.Reset()
			azureEnv.UsageAPI.Usages.Append(
				&armcompute.Usage{
					Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
					CurrentValue: lo.ToPtr[int32](100),
					Limit:        lo.ToPtr[int64](100),
				},
			)
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			// Second call should reflect the new quota without rebuilding the base cache.
			instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))
			foundFamily = false
			for _, it := range instanceTypes {
				sku := fake.MakeSKU(it.Name)
				if sku.GetFamilyName() == targetFamily {
					foundFamily = true
					for _, offering := range it.Offerings {
						if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeOnDemand) {
							Expect(offering.Available).To(BeFalse(), fmt.Sprintf("on-demand offering for %s should be unavailable after quota exhaustion", it.Name))
						}
					}
				}
			}
			Expect(foundFamily).To(BeTrue(), "expected to find instance types in the target family")
		})

		It("should apply local quota adjustments over a warm instance type cache", func() {
			targetFamily := defaultTestSKU.GetFamilyName()
			vCPUs := lo.Must(defaultTestSKU.VCPU())
			azureEnv.UsageAPI.Usages.Append(&armcompute.Usage{
				Name:         &armcompute.UsageName{Value: lo.ToPtr(targetFamily)},
				CurrentValue: lo.ToPtr(int32(100 - vCPUs)),
				Limit:        lo.ToPtr[int64](100),
			})
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			// Warm the cache and retain the quota-independent base instance type.
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			base, found := lo.Find(instanceTypes, func(instanceType *corecloudprovider.InstanceType) bool {
				return instanceType.Name == defaultTestSKU.GetName()
			})
			Expect(found).To(BeTrue())
			Expect(lo.Filter(base.Offerings, func(offering *corecloudprovider.Offering, _ int) bool {
				return offering.CapacityType() == karpv1.CapacityTypeOnDemand && offering.Available
			})).ToNot(BeEmpty())
			Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))

			generation := azureEnv.QuotaProvider.SnapshotGeneration()
			quotaNodeClaim := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", UID: "uid"}}
			Expect(azureEnv.QuotaProvider.RecordCreate(generation, quotaNodeClaim, targetFamily, vCPUs)).To(BeTrue())

			// Exhausting quota must return a modified copy without flushing or mutating the cached base.
			instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			exhausted, found := lo.Find(instanceTypes, func(instanceType *corecloudprovider.InstanceType) bool {
				return instanceType.Name == defaultTestSKU.GetName()
			})
			Expect(found).To(BeTrue())
			Expect(exhausted).ToNot(BeIdenticalTo(base))
			Expect(lo.Filter(exhausted.Offerings, func(offering *corecloudprovider.Offering, _ int) bool {
				return offering.CapacityType() == karpv1.CapacityTypeOnDemand && offering.Available
			})).To(BeEmpty())
			Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))

			// Repeated reads at the same quota sequence number reuse the cached adjusted instance type.
			instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			cachedExhausted, found := lo.Find(instanceTypes, func(instanceType *corecloudprovider.InstanceType) bool {
				return instanceType.Name == defaultTestSKU.GetName()
			})
			Expect(found).To(BeTrue())
			Expect(cachedExhausted).To(BeIdenticalTo(exhausted))

			Expect(azureEnv.QuotaProvider.RecordDelete(quotaNodeClaim, targetFamily, vCPUs)).To(BeTrue())

			// Releasing quota should reuse the original cached pointer since no projection change is needed.
			instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			released, found := lo.Find(instanceTypes, func(instanceType *corecloudprovider.InstanceType) bool {
				return instanceType.Name == defaultTestSKU.GetName()
			})
			Expect(found).To(BeTrue())
			Expect(released).To(BeIdenticalTo(base))
			Expect(azureEnv.InstanceTypeCache.ItemCount()).To(Equal(1))
		})
	})

	Context("Capacity Reservation Group", func() {
		const reservedSKU = "Standard_D2s_v3"
		var reservedZone string

		// reserve points the NodeClass at a group whose member reservations cover the
		// given {VM size, ARM zones} pairs. Empty zones mean a regional reservation.
		reserve := func(placements ...lo.Tuple2[string, []string]) {
			nodeClass.Spec.CapacityReservation = &v1beta1.CapacityReservationConfiguration{
				GroupID: lo.ToPtr("/subscriptions/12345678-1234-1234-1234-123456789012/resourceGroups/crg-rg/providers/Microsoft.Compute/capacityReservationGroups/crg"),
			}
			nodeClass.Status.CapacityReservationGroup = &v1beta1.CapacityReservationGroup{
				ID:       nodeClass.GetCapacityReservationGroupID(),
				Location: fake.Region,
				CapacityReservations: lo.Map(placements, func(p lo.Tuple2[string, []string], i int) v1beta1.CapacityReservation {
					return v1beta1.CapacityReservation{
						ID:                fmt.Sprintf("%s/capacityReservations/r%d", nodeClass.GetCapacityReservationGroupID(), i),
						Name:              fmt.Sprintf("r%d", i),
						VMSize:            p.A,
						Zones:             p.B,
						ProvisioningState: lo.ToPtr(v1beta1.CapacityReservationProvisioningStateSucceeded),
					}
				}),
			}
			nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeCapacityReservationGroupReady)
		}

		offeringZones := func(instanceTypes corecloudprovider.InstanceTypes) []string {
			instanceType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == reservedSKU })
			Expect(found).To(BeTrue(), "expected %s to be offered", reservedSKU)
			return lo.Map(instanceType.Offerings, func(o *corecloudprovider.Offering, _ int) string {
				return o.Requirements.Get(v1.LabelTopologyZone).Any()
			})
		}

		BeforeEach(func() {
			reservedZone = fake.Region + "-1"
		})

		It("should offer only the reserved SKUs", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(lo.Map(instanceTypes, func(it *corecloudprovider.InstanceType, _ int) string { return it.Name })).
				To(ConsistOf(reservedSKU))
		})

		It("should offer only the reserved zone of a reserved SKU", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(reservedZone))
		})

		It("should offer only the regional placement for a regional reservation", func() {
			reserve(lo.T2(reservedSKU, []string(nil)))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(zones.Regional))
		})

		It("should offer every reserved zone of a reserved SKU", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}), lo.T2(reservedSKU, []string{"3"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(fake.Region+"-1", fake.Region+"-3"))
		})

		It("should not offer spot, because spot cannot consume a reservation", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			for _, instanceType := range instanceTypes {
				for _, offering := range instanceType.Offerings {
					Expect(offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Any()).To(Equal(karpv1.CapacityTypeOnDemand))
				}
			}
		})

		It("should not offer UltraSSD, which is incompatible with a reservation", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			for _, instanceType := range instanceTypes {
				for _, offering := range instanceType.Offerings {
					Expect(offering.Requirements.Get(v1beta1.LabelUltraSSD).Values()).To(ConsistOf("false"))
				}
			}
		})

		It("should tolerate ARM returning a differently cased VM size", func() {
			reserve(lo.T2(strings.ToUpper(reservedSKU), []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(reservedZone))
		})

		It("should tolerate ARM returning a differently cased group ID", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			nodeClass.Status.CapacityReservationGroup.ID = strings.ToUpper(nodeClass.Status.CapacityReservationGroup.ID)
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(reservedZone))
		})

		It("should offer nothing while the group is unresolved, rather than falling back to unreserved capacity", func() {
			reserve()
			nodeClass.Status.CapacityReservationGroup = nil
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).To(BeEmpty())
		})

		It("should offer nothing while resolved status belongs to the previously configured group", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			nodeClass.Spec.CapacityReservation.GroupID = lo.ToPtr(nodeClass.GetCapacityReservationGroupID() + "-replacement")
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).To(BeEmpty())
		})

		It("should key the instance type cache on the resolved group shape", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(reservedZone))

			reserve(lo.T2(reservedSKU, []string{"3"}))
			instanceTypes, err = azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(offeringZones(instanceTypes)).To(ConsistOf(fake.Region + "-3"))
		})

		It("should leave offerings unrestricted when no group is configured", func() {
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(instanceTypes)).To(BeNumerically(">", 1))
			Expect(offeringZones(instanceTypes)).To(ContainElements(zones.Regional, reservedZone))
		})

		It("should keep a reserved offering available when the family quota is exhausted", func() {
			// Creating the reservation already spent the quota, so a user who sizes quota to
			// their reservation would otherwise never get to use what they are paying for.
			azureEnv.UsageAPI.Usages.Append(&armcompute.Usage{
				Name:         &armcompute.UsageName{Value: lo.ToPtr(fake.MakeSKU(reservedSKU).GetFamilyName())},
				CurrentValue: lo.ToPtr[int32](100),
				Limit:        lo.ToPtr[int64](100),
			})
			lo.Must0(azureEnv.QuotaProvider.Update(ctx))

			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			instanceType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == reservedSKU })
			Expect(found).To(BeTrue(), "expected %s to still be offered", reservedSKU)
			for _, offering := range instanceType.Offerings {
				Expect(offering.Available).To(BeTrue(), "reserved offering should not be gated on remaining family quota")
			}
		})

		It("should keep a reserved offering available when unreserved capacity is exhausted", func() {
			// The reason to pay for a reservation is to survive exactly this.
			azureEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "ZonalAllocationFailure",
				fake.MakeSKU(reservedSKU), reservedZone, karpv1.CapacityTypeOnDemand)

			reserve(lo.T2(reservedSKU, []string{"1"}))
			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			instanceType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == reservedSKU })
			Expect(found).To(BeTrue(), "expected %s to still be offered", reservedSKU)
			for _, offering := range instanceType.Offerings {
				Expect(offering.Available).To(BeTrue(), "a general capacity shortage should not suppress the reserved offering")
			}
		})

		It("should not offer a member that is not provisioned", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}))
			nodeClass.Status.CapacityReservationGroup.CapacityReservations[0].ProvisioningState = lo.ToPtr("Creating")

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).To(BeEmpty(), "an unprovisioned member must back no offerings")
		})

		It("should offer only the provisioned members of a group", func() {
			reserve(lo.T2(reservedSKU, []string{"1"}), lo.T2("Standard_D4s_v3", []string{"3"}))
			members := nodeClass.Status.CapacityReservationGroup.CapacityReservations
			Expect(members).To(HaveLen(2))
			members[1].ProvisioningState = lo.ToPtr("Creating")

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(lo.Map(instanceTypes, func(it *corecloudprovider.InstanceType, _ int) string { return it.Name })).
				To(ConsistOf(reservedSKU))
		})

		Context("Launch", func() {
			provisionVM := func() armcompute.VirtualMachine {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
				return azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
			}

			It("should associate a zonal VM with the group", func() {
				reserve(lo.T2(reservedSKU, []string{"1"}))
				vm := provisionVM()
				Expect(lo.FromPtr(vm.Properties.CapacityReservation.CapacityReservationGroup.ID)).
					To(Equal(nodeClass.GetCapacityReservationGroupID()))
				Expect(lo.Map(vm.Zones, func(z *string, _ int) string { return lo.FromPtr(z) })).To(ConsistOf("1"))
			})

			It("should associate a regional VM with the group and send no zones", func() {
				reserve(lo.T2(reservedSKU, []string(nil)))
				vm := provisionVM()
				Expect(lo.FromPtr(vm.Properties.CapacityReservation.CapacityReservationGroup.ID)).
					To(Equal(nodeClass.GetCapacityReservationGroupID()))
				Expect(vm.Zones).To(BeEmpty())
			})

			It("should not associate a VM when no group is configured", func() {
				vm := provisionVM()
				Expect(vm.Properties.CapacityReservation).To(BeNil())
			})
		})
	})

	Context("Flex", func() {
		DescribeTable("should provision a pod on a Flex node", func(provisionMode, skuName, skuSize string) {
			provisionCtx, provisionEnv := ctx, azureEnv
			provisionCluster, provisionCloudProvider, provisioner := cluster, cloudProvider, coreProvisioner
			if provisionMode == consts.ProvisionModeBootstrappingClient {
				provisionCtx, provisionEnv = ctxBootstrap, azureEnvBootstrap
				provisionCluster, provisionCloudProvider, provisioner = clusterBootstrap, cloudProviderBootstrap, coreProvisionerBootstrap
			}
			// D16 is an alternative candidate, but this small pod is expected to use D8.
			for _, vcpus := range []int{8, 16} {
				provisionEnv.SKUsAPI.AdditionalSKUs = append(provisionEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
					Name:         lo.ToPtr(fmt.Sprintf("D%d_%s", vcpus, skuSize)),
					Size:         lo.ToPtr(skuSize),
					Tier:         lo.ToPtr("Standard"),
					Family:       lo.ToPtr("DFlexFamily"),
					ResourceType: lo.ToPtr("virtualMachines"),
					Locations:    &[]string{fake.Region},
					LocationInfo: &[]compute.ResourceSkuLocationInfo{{Location: lo.ToPtr(fake.Region), Zones: &[]string{"1", "2", "3"}}},
					Capabilities: &[]compute.ResourceSkuCapabilities{
						{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr(fmt.Sprint(vcpus))},
						{Name: lo.ToPtr("vCPUsAvailable"), Value: lo.ToPtr(fmt.Sprint(vcpus))},
						{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr(fmt.Sprint(vcpus * 4))},
						{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr("x64")},
						{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr("V1,V2")},
						{Name: lo.ToPtr("AcceleratedNetworkingEnabled"), Value: lo.ToPtr("True")},
						{Name: lo.ToPtr("MaxNetworkInterfaces"), Value: lo.ToPtr("4")},
					},
				})
			}
			Expect(provisionEnv.InstanceTypesProvider.UpdateInstanceTypes(provisionCtx)).To(Succeed())

			nodeClass.Spec.OSDiskType = lo.ToPtr(v1beta1.OSDiskTypeManaged)
			coretest.ReplaceRequirements(nodePool,
				karpv1.NodeSelectorRequirementWithMinValues{
					Key: v1beta1.LabelSKUSeries, Operator: v1.NodeSelectorOpIn, Values: []string{"D_" + skuSize},
				},
				karpv1.NodeSelectorRequirementWithMinValues{
					Key: karpv1.CapacityTypeLabelKey, Operator: v1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand},
				},
			)
			ExpectApplied(provisionCtx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod(coretest.PodOptions{ResourceRequirements: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("1"),
					v1.ResourceMemory: resource.MustParse("1Gi"),
				},
			}})
			ExpectProvisionedAndWaitForPromises(provisionCtx, env.Client, provisionCluster, provisionCloudProvider, provisioner, provisionEnv, pod)
			node := ExpectScheduled(provisionCtx, env.Client, pod)
			Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(skuName))

			Expect(provisionEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
			vm := provisionEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Pop().VM
			Expect(lo.FromPtr(vm.Properties.HardwareProfile.VMSize)).To(Equal(armcompute.VirtualMachineSizeTypes(skuName)))
		},
			Entry("Flex with scriptless", consts.ProvisionModeAKSScriptless, "D8_Flex", "Flex"),
			Entry("Flex with bootstrap client", consts.ProvisionModeBootstrappingClient, "D8_Flex", "Flex"),
			Entry("Flex Prime with scriptless", consts.ProvisionModeAKSScriptless, "D8_Flex_Prime", "Flex_Prime"),
			Entry("Flex Prime with bootstrap client", consts.ProvisionModeBootstrappingClient, "D8_Flex_Prime", "Flex_Prime"),
		)
	})
})

var _ = Describe("Tax Calculator", func() {
	Context("KubeReservedResources", func() {
		It("should reserve resources for 4 cores, 7GiB and 30 pods", func() {
			cpus := int64(4) // 4 cores
			memory := int64(7 * 1024)
			expectedCPU := "140m"
			expectedMemory := "650Mi"

			resources := instancetype.KubeReservedResources(cpus, memory, 30, false, nil)
			gotCPU := resources[v1.ResourceCPU]
			gotMemory := resources[v1.ResourceMemory]

			Expect(gotCPU.String()).To(Equal(expectedCPU))
			Expect(gotMemory.String()).To(Equal(expectedMemory))
		})

		It("should cap memory reserved for 2 cores, 8GiB and 110 pods", func() {
			cpus := int64(2) // 2 cores
			memory := int64(8 * 1024)
			expectedCPU := "100m"
			expectedMemory := "2Gi"

			resources := instancetype.KubeReservedResources(cpus, memory, 110, false, nil)
			gotCPU := resources[v1.ResourceCPU]
			gotMemory := resources[v1.ResourceMemory]

			Expect(gotCPU.String()).To(Equal(expectedCPU))
			Expect(gotMemory.String()).To(Equal(expectedMemory))
		})

		It("should reserve resources for 3 cores, 64GiB and 250 pods", func() {
			cpus := int64(3) // 3 cores
			memory := int64(64 * 1024)
			expectedCPU := "120m"
			expectedMemory := "5050Mi"

			resources := instancetype.KubeReservedResources(cpus, memory, 250, false, nil)
			gotCPU := resources[v1.ResourceCPU]
			gotMemory := resources[v1.ResourceMemory]

			Expect(gotCPU.String()).To(Equal(expectedCPU))
			Expect(gotMemory.String()).To(Equal(expectedMemory))
		})
	})

})

func resolveOSDiskProfile(sku *skewer.SKU, nodeClass *v1beta1.AKSNodeClass) instancetype.OSDiskProfile {
	return instancetype.ResolveOSDiskProfileFromSKU(
		sku,
		nodeClass.Spec.OSDiskSizeGB,
		lo.FromPtr(nodeClass.Spec.OSDiskType),
		nodeClass.IsTrustedLaunchEnabled(),
	)
}

func withSKUCapability(sku *skewer.SKU, name, value string) *skewer.SKU {
	return withSKUCapabilityValue(sku, name, lo.ToPtr(value))
}

func withSKUCapabilityValue(sku *skewer.SKU, name string, value *string) *skewer.SKU {
	clone := *sku
	capabilities := append([]compute.ResourceSkuCapabilities(nil), (*sku.Capabilities)...)
	for i := range capabilities {
		if lo.FromPtr(capabilities[i].Name) == name {
			capability := capabilities[i]
			capability.Value = value
			capabilities[i] = capability
			clone.Capabilities = &capabilities
			return &clone
		}
	}
	capabilities = append(capabilities, compute.ResourceSkuCapabilities{
		Name:  lo.ToPtr(name),
		Value: value,
	})
	clone.Capabilities = &capabilities
	return &clone
}

func withoutEphemeralOSDiskPlacementCapability(sku *skewer.SKU) *skewer.SKU {
	clone := *sku
	capabilities := lo.Filter(append([]compute.ResourceSkuCapabilities(nil), (*sku.Capabilities)...), func(capability compute.ResourceSkuCapabilities, _ int) bool {
		return !strings.EqualFold(lo.FromPtr(capability.Name), "SupportedEphemeralOSDiskPlacements")
	})
	clone.Capabilities = &capabilities
	return &clone
}

func createSDKErrorBody(code, message string) io.ReadCloser {
	return io.NopCloser(bytes.NewReader([]byte(fmt.Sprintf(`{"error":{"code": "%s", "message": "%s"}}`, code, message))))
}

func ExpectKubeletFlagsPassed(customData string) string {
	GinkgoHelper()
	return customData[strings.Index(customData, "KUBELET_FLAGS=")+len("KUBELET_FLAGS=") : strings.Index(customData, "KUBELET_NODE_LABELS")]
}

func ExpectHardEvictionThresholds(customData, memory string) {
	GinkgoHelper()
	kubeletFlags := ExpectKubeletFlagsPassed(customData)
	Expect(kubeletFlags).To(ContainSubstring("memory.available<" + memory))
	Expect(kubeletFlags).To(ContainSubstring("nodefs.available<10%"))
	Expect(kubeletFlags).To(ContainSubstring("nodefs.inodesFree<5%"))
	Expect(kubeletFlags).To(ContainSubstring("pid.available<2000"))
}

func ExpectSoftEvictionThresholds(customData, memory string) {
	GinkgoHelper()
	kubeletFlags := ExpectKubeletFlagsPassed(customData)
	Expect(kubeletFlags).To(ContainSubstring("memory.available<" + memory))
	Expect(kubeletFlags).To(ContainSubstring("nodefs.available<12%"))
	Expect(kubeletFlags).To(ContainSubstring("nodefs.inodesFree<7%"))
}

func ExpectKubeReservedResources(customData string, expected ...string) {
	GinkgoHelper()
	const prefix = "--kube-reserved="
	kubeletFlags := ExpectKubeletFlagsPassed(customData)
	start := strings.Index(kubeletFlags, prefix)
	Expect(start).ToNot(Equal(-1))
	value := strings.Fields(kubeletFlags[start+len(prefix):])[0]
	Expect(strings.Split(value, ",")).To(ConsistOf(expected))
}

func ExpectKubeletNodeLabelsPassed(customData string) string {
	GinkgoHelper()
	startIdx := strings.Index(customData, "KUBELET_NODE_LABELS=") + len("KUBELET_NODE_LABELS=")
	endIdx := strings.Index(customData[startIdx:], "\n")
	if endIdx == -1 {
		// If no newline found, take to the end
		return customData[startIdx:]
	}
	return customData[startIdx : startIdx+endIdx]
}

func ExpectCapacityPodsToMatchMaxPods(instanceTypes []*corecloudprovider.InstanceType, expectedMaxPods int32) {
	GinkgoHelper()
	expected := int64(expectedMaxPods)
	for _, inst := range instanceTypes {
		pods, found := inst.Capacity[v1.ResourcePods]
		Expect(found).To(BeTrue(), "resource pods not found for instance")
		podsCount, ok := pods.AsInt64()
		Expect(ok).To(BeTrue(), "failed to convert pods capacity to int64")
		Expect(podsCount).To(Equal(expected), "pods capacity does not match expected value")
	}
}

func ExpectKubeletNodeLabelsInCustomData(vm *armcompute.VirtualMachine, key string, value string) {
	GinkgoHelper()

	Expect(vm.Properties).ToNot(BeNil())
	Expect(vm.Properties.OSProfile).ToNot(BeNil())
	Expect(vm.Properties.OSProfile.CustomData).ToNot(BeNil())

	customData := *vm.Properties.OSProfile.CustomData
	Expect(customData).ToNot(BeNil())

	decodedBytes, err := base64.StdEncoding.DecodeString(customData)
	Expect(err).To(Succeed())
	decodedString := string(decodedBytes[:])

	// Extract and check KUBELET_NODE_LABELS contains the expected label
	kubeletNodeLabels := ExpectKubeletNodeLabelsPassed(decodedString)
	Expect(kubeletNodeLabels).To(ContainSubstring(fmt.Sprintf("%s=%s", key, value)))
}

func ExpectKubeletNodeLabelsNotInCustomData(vm *armcompute.VirtualMachine, key string, value string) {
	GinkgoHelper()

	Expect(vm.Properties).ToNot(BeNil())
	Expect(vm.Properties.OSProfile).ToNot(BeNil())
	Expect(vm.Properties.OSProfile.CustomData).ToNot(BeNil())

	customData := *vm.Properties.OSProfile.CustomData
	Expect(customData).ToNot(BeNil())

	decodedBytes, err := base64.StdEncoding.DecodeString(customData)
	Expect(err).To(Succeed())
	decodedString := string(decodedBytes[:])

	// Extract and check KUBELET_NODE_LABELS contains the expected label
	kubeletNodeLabels := ExpectKubeletNodeLabelsPassed(decodedString)
	Expect(kubeletNodeLabels).ToNot(ContainSubstring(fmt.Sprintf("%s=%s", key, value)))
}
