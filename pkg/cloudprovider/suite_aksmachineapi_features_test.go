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

package cloudprovider

import (
	"fmt"
	"strings"

	. "github.com/Azure/karpenter-provider-azure/pkg/test/expectations"
	"github.com/blang/semver/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	provisioningscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"

	"github.com/Azure/azure-sdk-for-go/profiles/latest/compute/mgmt/compute"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclass/status"
	"github.com/Azure/karpenter-provider-azure/pkg/fake"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/test"
	"github.com/Azure/karpenter-provider-azure/pkg/utils"
)

var _ = Describe("CloudProvider", func() {
	Context("ProvisionMode = AKSMachineAPIHeaderBatch", func() {
		BeforeEach(func() {
			testOptions = test.Options(test.OptionsFields{
				ProvisionMode:    lo.ToPtr(consts.ProvisionModeAKSMachineAPIHeaderBatch),
				UseSIG:           lo.ToPtr(true),
				NetworkDataplane: lo.ToPtr(consts.NetworkDataplaneAzure),
			})

			ctx = coreoptions.ToContext(ctx, coretest.Options())
			ctx = options.ToContext(ctx, testOptions)

			azureEnv = test.NewEnvironment(ctx, env)
			azureEnvNonZonal = test.NewEnvironmentNonZonal(ctx, env)
			statusController = status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, options.FromContext(ctx).NetworkPolicy, options.FromContext(ctx).NetworkPlugin,
				azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
			test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)
			cloudProvider = New(azureEnv.InstanceTypesProvider, azureEnv.VMInstanceProvider, azureEnv.AKSMachineProvider, recorder, env.Client, azureEnv.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)
			cloudProviderNonZonal = New(azureEnvNonZonal.InstanceTypesProvider, azureEnvNonZonal.VMInstanceProvider, azureEnvNonZonal.AKSMachineProvider, events.NewRecorder(&record.FakeRecorder{}), env.Client, azureEnvNonZonal.ImageProvider, azureEnvNonZonal.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)

			cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
			clusterNonZonal = state.NewCluster(fakeClock, env.Client, cloudProviderNonZonal)
			coreProvisioner = provisioning.NewProvisioner(env.Client, recorder, cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))
			coreProvisionerNonZonal = provisioning.NewProvisioner(env.Client, recorder, cloudProviderNonZonal, clusterNonZonal, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))

			ExpectApplied(ctx, env.Client, nodeClass, nodePool)
			ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
		})

		AfterEach(func() {
			// Wait for any async polling goroutines to complete before resetting
			cloudProvider.WaitForInstancePromises()
			cluster.Reset()
			azureEnv.Reset(ctx)
			azureEnvNonZonal.Reset(ctx)
		})

		runCapacityBufferTests(func(expectedCalls int) {
			Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(expectedCalls))
			Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(0))
		})

		It("should pass the capacity reservation group through the Machine template", func() {
			groupID := "/subscriptions/subscriptionID/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/reserved"
			nodeClass.Spec.CapacityReservation = &v1beta1.CapacityReservationConfiguration{
				GroupID: lo.ToPtr(groupID),
			}
			nodeClass.Status.CapacityReservationGroup = &v1beta1.CapacityReservationGroup{
				ID:       groupID,
				Location: fake.Region,
				Zones:    []string{"1"},
				CapacityReservations: []v1beta1.CapacityReservation{{
					ID:                groupID + "/capacityReservations/standard-d2-v3",
					Name:              "standard-d2-v3",
					VMSize:            "Standard_D2_v3",
					Zones:             []string{"1"},
					ProvisioningState: lo.ToPtr(v1beta1.CapacityReservationProvisioningStateSucceeded),
				}},
			}

			instanceTypes, err := azureEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).To(HaveLen(1))

			promise, err := azureEnv.AKSMachineProvider.BeginCreate(ctx, nodeClass, nodeClaim, instanceTypes)
			Expect(err).ToNot(HaveOccurred())
			Expect(promise.Wait()).To(Succeed())

			Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
			createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
			profile := createInput.AKSMachine.Properties.CapacityReservation
			Expect(profile).ToNot(BeNil())
			Expect(profile.CapacityReservationGroup).ToNot(BeNil())
			Expect(lo.FromPtr(profile.CapacityReservationGroup.ID)).To(Equal(groupID))
		})

		// Mostly ported from VM test: "ImageReference" and "ImageProvider + Image Family"
		// Note: AKS Machine API does not support Community Image Gallery (CIG)
		Context("Create - ImageReference and ImageProvider + Image Family", func() {
			for _, provisionMode := range []string{consts.ProvisionModeAKSMachineAPI, consts.ProvisionModeAKSMachineAPIHeaderBatch} {
				Context("Ubuntu CVM - "+provisionMode, func() {
					BeforeEach(func() {
						testOptions.ProvisionMode = provisionMode
						azureEnv.Reset(ctx)
						azureEnv = test.NewEnvironment(ctx, env)
						cloudProvider = New(azureEnv.InstanceTypesProvider, azureEnv.VMInstanceProvider, azureEnv.AKSMachineProvider, recorder, env.Client, azureEnv.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)
						cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
						coreProvisioner = provisioning.NewProvisioner(env.Client, recorder, cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))
						statusController = status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, testOptions.NetworkPolicy, testOptions.NetworkPlugin,
							azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
						// Pin the feed to exercise both sides of the 1.34 boundary independently of envtest.
						versions, err := azureEnv.NodeImageVersionsAPI.List(ctx, fake.Region)
						Expect(err).ToNot(HaveOccurred())
						azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = append([]*armcontainerservice.NodeImageVersion{
							{OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr("2004gen2CVMcontainerd"), Version: lo.ToPtr("202608.26.0")},
							{OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr("2404gen2CVMcontainerd"), Version: lo.ToPtr("202608.26.0")},
							{OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr("2204gen2containerd"), Version: lo.ToPtr("202608.26.0")},
							{OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr("2404gen2containerd"), Version: lo.ToPtr("202608.26.0")},
						}, versions...)
						for _, fixture := range []struct{ name, size, gpus string }{
							{"Standard_UbuntuSNP", "DC4as_v5", "0"},
							{"Standard_NCC40ads_H100_v5", "NCC40ads_H100_v5", "1"},
						} {
							azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
								Name: lo.ToPtr(fixture.name), Size: lo.ToPtr(fixture.size),
								Family: lo.ToPtr("standardUbuntuCVMTestFamily"), ResourceType: lo.ToPtr("virtualMachines"),
								Locations: &[]string{fake.Region},
								Capabilities: &[]compute.ResourceSkuCapabilities{
									{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("4")},
									{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("16")},
									{Name: lo.ToPtr("GPUs"), Value: lo.ToPtr(fixture.gpus)},
									{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr("x64")},
									{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr("V2")},
									{Name: lo.ToPtr("TrustedLaunchDisabled"), Value: lo.ToPtr("False")},
									{Name: lo.ToPtr("ConfidentialComputingType"), Value: lo.ToPtr("SNP")},
								},
							})
						}
						Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
						nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
						nodeClass.Spec.Security = &v1beta1.Security{ConfidentialVM: lo.ToPtr(true)}
					})

					prepareNodeClass := func(kubernetesVersion string) {
						ExpectApplied(ctx, env.Client, nodeClass, nodePool)
						ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						nodeClass.Status.KubernetesVersion = lo.ToPtr(kubernetesVersion)
						nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
						nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "ImagesReconciling", "refreshing images for the test node version")
						_, err := status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, testOptions.SystemNamespace).Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
						Expect(env.Client.Status().Update(ctx, nodeClass)).To(Succeed())
					}

					DescribeTable("should provision the exact Ubuntu image and wire OS SKU from pending pod pressure",
						func(family, kubernetesVersion, instanceType, definition string, osSKU armcontainerservice.OSSKU) {
							envKubernetesVersion := lo.Must(semver.ParseTolerant(lo.Must(env.KubernetesInterface.Discovery().ServerVersion()).String()))
							if family == v1beta1.Ubuntu2404ImageFamily && envKubernetesVersion.LT(semver.MustParse("1.32.0")) {
								Skip(fmt.Sprintf("Ubuntu2404 requires Kubernetes >= 1.32; envtest is %s", envKubernetesVersion))
							}
							if family == v1beta1.Ubuntu2204ImageFamily && !envKubernetesVersion.LT(semver.MustParse("1.37.0")) {
								Skip(fmt.Sprintf("Ubuntu2204 requires Kubernetes < 1.37; envtest is %s", envKubernetesVersion))
							}
							nodeClass.Spec.ImageFamily = lo.ToPtr(family)
							gpu := instanceType == "Standard_NCC40ads_H100_v5"
							confidential := instanceType != "Standard_D2_v5"
							nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(confidential)
							if gpu {
								nodeClass.Spec.GPU = &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}
							}
							prepareNodeClass(kubernetesVersion)
							// Driver None installs no device plugin, so target the SKU without requesting a GPU resource.
							pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{v1.LabelInstanceTypeStable: instanceType}})
							ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
							ExpectScheduled(ctx, env.Client, pod)
							Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
							Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
							machine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
							Expect(machine.Properties.NodeImageVersion).To(Equal(lo.ToPtr("AKSUbuntu-" + definition + "-202608.26.0")))
							Expect(machine.Properties.Hardware.VMSize).To(Equal(lo.ToPtr(instanceType)))
							Expect(machine.Properties.OperatingSystem.OSSKU).To(Equal(lo.ToPtr(osSKU)))
							Expect(machine.Properties.OperatingSystem.EnableFIPS).To(Equal(lo.ToPtr(false)))
							// The RP configures actual CVM UEFI; the Ubuntu request must not enable Trusted Launch.
							Expect(lo.FromPtr(machine.Properties.Security.EnableSecureBoot)).To(BeFalse())
							Expect(lo.FromPtr(machine.Properties.Security.EnableVTPM)).To(BeFalse())
							Expect(machine.Properties.Kubernetes.OrchestratorVersion).To(Equal(lo.ToPtr(kubernetesVersion)))
							Expect(machine.Properties.Kubernetes.WorkloadRuntime).To(BeNil())
							if gpu {
								Expect(machine.Properties.Hardware.GpuProfile).ToNot(BeNil())
								Expect(machine.Properties.Hardware.GpuProfile.Driver).To(Equal(lo.ToPtr(armcontainerservice.GPUDriverNone)))
								Expect(machine.Properties.Hardware.GpuProfile.Nvidia).To(BeNil())
							} else {
								Expect(machine.Properties.Hardware.GpuProfile).To(BeNil())
							}
							if !confidential {
								return
							}

							runningClaims, err := cloudProvider.List(ctx)
							Expect(err).ToNot(HaveOccurred())
							Expect(runningClaims).To(HaveLen(1))
							runningClaim := runningClaims[0]
							instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
							Expect(err).ToNot(HaveOccurred())
							retryClaim := coretest.NodeClaim(karpv1.NodeClaim{
								ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
								Spec: karpv1.NodeClaimSpec{
									NodeClassRef: nodeClaim.Spec.NodeClassRef,
									Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{instanceType, "Standard_D2_v5"}}},
								},
							})
							ExpectApplied(ctx, env.Client, retryClaim)
							promise, err := azureEnv.AKSMachineProvider.BeginCreate(ctx, nodeClass, retryClaim, lo.Filter(instanceTypes, func(it *corecloudprovider.InstanceType, _ int) bool { return it.Name == instanceType }))
							Expect(err).ToNot(HaveOccurred())
							Expect(promise.Wait()).To(Succeed())
							Expect(ExpectExists(ctx, env.Client, retryClaim).StatusConditions().Get(karpv1.ConditionTypeLaunched).IsUnknown()).To(BeTrue())
							createCalls := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()
							for _, unavailable := range []string{"opted out", "images false", "images stale", "CVM images missing"} {
								By("retaining existing Ubuntu CVMs with " + unavailable)
								nodeClass = ExpectExists(ctx, env.Client, nodeClass)
								versions := azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions
								switch unavailable {
								case "opted out":
									nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
									prepareNodeClass(kubernetesVersion)
								case "images false":
									nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "ImagesReconciling", "refreshing CVM images")
								case "images stale":
									for i := range nodeClass.Status.Conditions {
										if nodeClass.Status.Conditions[i].Type == v1beta1.ConditionTypeImagesReady {
											nodeClass.Status.Conditions[i].ObservedGeneration--
										}
									}
								case "CVM images missing":
									azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = lo.Filter(versions, func(image *armcontainerservice.NodeImageVersion, _ int) bool {
										return !strings.Contains(lo.FromPtr(image.SKU), "CVM")
									})
									azureEnv.NodeImagesCache.Flush()
									_, err := status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, testOptions.SystemNamespace).Reconcile(ctx, nodeClass)
									Expect(err).ToNot(HaveOccurred())
									Expect(nodeClass.Status.Images).ToNot(BeEmpty())
									Expect(lo.ContainsBy(nodeClass.Status.Images, func(image v1beta1.NodeImage) bool { return image.IsConfidentialVMImage() })).To(BeFalse())
									Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).IsFalse()).To(BeTrue())
									Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason).To(Equal("ConfidentialVMImageNotFound"))
								}
								Expect(env.Client.Status().Update(ctx, nodeClass)).To(Succeed())
								instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
								Expect(err).ToNot(HaveOccurred())
								snpType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == instanceType })
								Expect(found).To(BeTrue())
								Expect(snpType.Offerings.Available()).To(BeEmpty())
								Expect(snpType.Offerings.HasCompatible(scheduling.NewLabelRequirements(runningClaim.Labels))).To(BeTrue())
								listed, err := cloudProvider.List(ctx)
								Expect(err).ToNot(HaveOccurred())
								Expect(listed).To(HaveLen(2))
								got, err := cloudProvider.Get(ctx, runningClaim.Status.ProviderID)
								Expect(err).ToNot(HaveOccurred())
								actualClaims := append(listed, got)
								if unavailable == "opted out" || unavailable == "CVM images missing" {
									adopted, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, retryClaim)
									Expect(err).ToNot(HaveOccurred())
									Expect(adopted.Status.ProviderID).To(Equal(utils.VMResourceIDToProviderID(ctx, promise.VMResourceID)))
									actualClaims = append(actualClaims, adopted)
								}
								for _, actual := range actualClaims {
									Expect(actual.Labels).To(Equal(runningClaim.Labels))
									Expect(actual.Status.Capacity).To(Equal(runningClaim.Status.Capacity))
									Expect(actual.Status.Allocatable).To(Equal(runningClaim.Status.Allocatable))
									Expect(actual.Status.ImageID).To(Equal(runningClaim.Status.ImageID))
								}
								newClaim := coretest.NodeClaim(karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: retryClaim.Labels}, Spec: *retryClaim.Spec.DeepCopy()})
								newClaim.Spec.Requirements[0].Values = []string{instanceType}
								_, err = cloudProvider.Create(ctx, newClaim)
								Expect(err).To(HaveOccurred())
								switch unavailable {
								case "opted out":
									Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
								case "CVM images missing":
									Expect(corecloudprovider.IsNodeClassNotReadyError(err)).To(BeTrue())
								}
								Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(createCalls))
								azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = versions
								azureEnv.NodeImagesCache.Flush()
								nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
								prepareNodeClass(kubernetesVersion)
								instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
								Expect(err).ToNot(HaveOccurred())
								snpType, found = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == instanceType })
								Expect(found).To(BeTrue())
								Expect(snpType.Offerings.Available()).ToNot(BeEmpty())
							}
						},
						Entry("generic Ubuntu CPU CVM 20.04", v1beta1.UbuntuImageFamily, "1.33.0", "Standard_UbuntuSNP", "2004gen2CVMcontainerd", armcontainerservice.OSSKUUbuntu),
						Entry("generic Ubuntu CPU CVM 24.04 at 1.34", v1beta1.UbuntuImageFamily, "1.34.0", "Standard_UbuntuSNP", "2404gen2CVMcontainerd", armcontainerservice.OSSKUUbuntu2404),
						Entry("explicit Ubuntu2404 CPU CVM before 1.34", v1beta1.Ubuntu2404ImageFamily, "1.33.0", "Standard_UbuntuSNP", "2404gen2CVMcontainerd", armcontainerservice.OSSKUUbuntu2404),
						Entry("generic Ubuntu GPU CVM 20.04 driver None", v1beta1.UbuntuImageFamily, "1.33.0", "Standard_NCC40ads_H100_v5", "2004gen2CVMcontainerd", armcontainerservice.OSSKUUbuntu),
						Entry("generic Ubuntu GPU CVM 24.04 driver None", v1beta1.UbuntuImageFamily, "1.34.0", "Standard_NCC40ads_H100_v5", "2404gen2CVMcontainerd", armcontainerservice.OSSKUUbuntu2404),
						Entry("explicit Ubuntu2404 GPU CVM driver None", v1beta1.Ubuntu2404ImageFamily, "1.33.0", "Standard_NCC40ads_H100_v5", "2404gen2CVMcontainerd", armcontainerservice.OSSKUUbuntu2404),
						Entry("ordinary generic Ubuntu remains 22.04 before 1.34", v1beta1.UbuntuImageFamily, "1.33.0", "Standard_D2_v5", "2204gen2containerd", armcontainerservice.OSSKUUbuntu2204),
						Entry("ordinary generic Ubuntu becomes 24.04 at 1.34", v1beta1.UbuntuImageFamily, "1.34.0", "Standard_D2_v5", "2404gen2containerd", armcontainerservice.OSSKUUbuntu2404),
						Entry("ordinary explicit Ubuntu2204 remains 22.04", v1beta1.Ubuntu2204ImageFamily, "1.34.0", "Standard_D2_v5", "2204gen2containerd", armcontainerservice.OSSKUUbuntu2204),
					)

					DescribeTable("should reject invalid Ubuntu CVM specifications at admission", func(configuration string) {
						message := "Ubuntu confidentialVM does not support FIPS or TrustedLaunch"
						switch configuration {
						case "Ubuntu2204":
							nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2204ImageFamily)
							message = "security.confidentialVM is only supported for AzureContainerLinux, Ubuntu, and Ubuntu2404"
						case "FIPS":
							nodeClass.Spec.FIPSMode = lo.ToPtr(v1beta1.FIPSModeFIPS)
						case "TrustedLaunch":
							nodeClass.Spec.Security.TrustedLaunch = &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(true), VTPM: lo.ToPtr(true)}
						case "Kata":
							nodeClass.Spec.WorkloadRuntime = lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation)
							message = "workloadRuntime KataVmIsolation requires imageFamily AzureLinux"
						}
						invalid := nodeClass.DeepCopy()
						invalid.ResourceVersion = ""
						invalid.Name += "-invalid"
						err := env.Client.Create(ctx, invalid)
						Expect(apierrors.IsInvalid(err)).To(BeTrue())
						Expect(err).To(MatchError(ContainSubstring(message)))
						current := ExpectExists(ctx, env.Client, nodeClass)
						current.Spec = nodeClass.Spec
						err = env.Client.Update(ctx, current)
						Expect(apierrors.IsInvalid(err)).To(BeTrue())
						Expect(err).To(MatchError(ContainSubstring(message)))
						Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
						Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
					},
						Entry("explicit Ubuntu2204", "Ubuntu2204"),
						Entry("FIPS", "FIPS"),
						Entry("Trusted Launch", "TrustedLaunch"),
						Entry("Kata", "Kata"),
					)

					DescribeTable("should not provision Ubuntu CVM without supported opt-in and GPU mode", func(enabled *bool, driver bool) {
						nodeClass.Spec.Security.ConfidentialVM = enabled
						if !driver {
							nodeClass.Spec.GPU = &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}
						}
						prepareNodeClass("1.34.0")
						instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
						Expect(err).ToNot(HaveOccurred())
						if driver {
							Expect(instanceTypes).ToNot(ContainElement(HaveField("Name", "Standard_NCC40ads_H100_v5")))
						} else {
							for _, name := range []string{"Standard_UbuntuSNP", "Standard_NCC40ads_H100_v5"} {
								instanceType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })
								Expect(found).To(BeTrue())
								Expect(instanceType.Offerings.Available()).To(BeEmpty())
							}
						}
						pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{v1.LabelInstanceTypeStable: "Standard_NCC40ads_H100_v5"}})
						ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
						ExpectNotScheduled(ctx, env.Client, pod)
						Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
						Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
					},
						Entry("confidentialVM omitted", nil, false),
						Entry("confidentialVM false", lo.ToPtr(false), false),
						Entry("GPU default Driver mode", lo.ToPtr(true), true),
					)
				})
			}

			DescribeTable("should provision AzureContainerLinux with explicit Trusted Launch",
				func(provisionMode string, fipsMode *v1beta1.FIPSMode, definition string, withOverrides bool, instanceType string, broadSelection ...bool) {
					testOptions.ProvisionMode = provisionMode
					// Dispatch mode is captured when the provider is constructed, not read on each create.
					azureEnv.Reset(ctx)
					azureEnv = test.NewEnvironment(ctx, env)
					cloudProvider = New(azureEnv.InstanceTypesProvider, azureEnv.VMInstanceProvider, azureEnv.AKSMachineProvider, recorder, env.Client, azureEnv.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)
					cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
					coreProvisioner = provisioning.NewProvisioner(env.Client, recorder, cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))
					statusController = status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, testOptions.NetworkPolicy, testOptions.NetworkPlugin,
						azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
					// Keep new image variants local until they appear in the generated feed snapshot.
					versions, err := azureEnv.NodeImageVersionsAPI.List(ctx, fake.Region)
					Expect(err).ToNot(HaveOccurred())
					azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = append([]*armcontainerservice.NodeImageVersion{}, versions...)
					for _, imageDefinition := range []string{
						imagefamily.AzureContainerLinuxGen2CVMImageDefinition,
						imagefamily.AzureContainerLinuxGen2FIPSCVMImageDefinition,
						imagefamily.AzureContainerLinuxGen2ArmImageDefinition,
						imagefamily.AzureContainerLinuxGen2ArmFIPSImageDefinition,
					} {
						if !lo.ContainsBy(versions, func(version *armcontainerservice.NodeImageVersion) bool {
							return lo.FromPtr(version.OS) == "AKSAzureLinux" && lo.FromPtr(version.SKU) == imageDefinition
						}) {
							azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = append(azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions, &armcontainerservice.NodeImageVersion{
								FullName: lo.ToPtr("AKSAzureLinux-" + imageDefinition + "-202608.26.0"),
								OS:       lo.ToPtr("AKSAzureLinux"),
								SKU:      lo.ToPtr(imageDefinition),
								Version:  lo.ToPtr("202608.26.0"),
							})
						}
					}
					for _, fixture := range []struct {
						name, size, confidentialType, architecture string
					}{
						{"Standard_ACLSNP", "DC4as_v5", "SNP", "x64"},
						{"Standard_ACLArm", "D2s_v3", "None", "Arm64"},
					} {
						azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
							Name: lo.ToPtr(fixture.name), Size: lo.ToPtr(fixture.size),
							Family: lo.ToPtr("standardACLTestFamily"), ResourceType: lo.ToPtr("virtualMachines"),
							Locations: &[]string{fake.Region},
							Capabilities: &[]compute.ResourceSkuCapabilities{
								{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr("4")},
								{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr("16")},
								{Name: lo.ToPtr("CpuArchitectureType"), Value: lo.ToPtr(fixture.architecture)},
								{Name: lo.ToPtr("HyperVGenerations"), Value: lo.ToPtr("V2")},
								{Name: lo.ToPtr("TrustedLaunchDisabled"), Value: lo.ToPtr("False")},
								{Name: lo.ToPtr("ConfidentialComputingType"), Value: lo.ToPtr(fixture.confidentialType)},
							},
						})
					}
					Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
					nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
					nodeClass.Spec.FIPSMode = fipsMode
					nodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
					if instanceType == "Standard_ACLSNP" {
						nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
					} else if len(broadSelection) > 0 {
						nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
					}
					if withOverrides {
						nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
							KubeReserved:              &v1beta1.KubeReserved{CPUMillicores: lo.ToPtr(int32(250)), MemoryMB: lo.ToPtr(int32(1024))},
							EvictionHard:              &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("333Mi")},
							EvictionSoft:              &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("500Mi")},
							EvictionSoftGracePeriod:   &v1beta1.EvictionSoftGracePeriod{MemoryAvailable: lo.ToPtr(karpv1.MustParseNillableDuration("90s"))},
							EvictionMaxPodGracePeriod: lo.ToPtr(int32(120)),
						}
					}
					if len(broadSelection) == 0 {
						coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
							Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{instanceType},
						})
					} else {
						coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
							Key: v1beta1.LabelSKUFamily, Operator: v1.NodeSelectorOpIn, Values: []string{"D", "E"},
						})
					}
					ExpectApplied(ctx, env.Client, nodeClass, nodePool)
					ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
					if len(broadSelection) > 0 {
						By("retaining inventory while enforcing only the NodeClass security policy")
						types, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
						Expect(err).ToNot(HaveOccurred())
						snp, found := lo.Find(types, func(it *corecloudprovider.InstanceType) bool { return it.Name == "Standard_ACLSNP" })
						Expect(found).To(BeTrue())
						blockedType := "Standard_D2_v5"
						if !nodeClass.IsConfidentialVMEnabled() {
							blockedType = snp.Name
							Expect(snp.Offerings.Available()).To(BeEmpty())
						} else {
							Expect(snp.Offerings.Available()).ToNot(BeEmpty())
						}
						nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{{Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{blockedType}}}
						_, err = cloudProvider.Create(ctx, nodeClaim)
						Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())

						By("rejecting pod-only selection across the security boundary")
						pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{v1.LabelInstanceTypeStable: blockedType}})
						ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
						ExpectNotScheduled(ctx, env.Client, pod)
						ExpectDeleted(ctx, env.Client, pod)
						Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())

						By("gating static claims which bypass GetInstanceTypes")
						staticPool := coretest.NodePool(karpv1.NodePool{Spec: nodePool.Spec})
						staticPool.Spec.Replicas = lo.ToPtr(int64(1))
						staticPool.Spec.Weight = nil
						staticPool.Spec.Limits = nil
						ExpectApplied(ctx, env.Client, staticPool)
						staticClaim := provisioningscheduling.NewNodeClaimTemplate(staticPool).ToNodeClaim()
						staticClaim.Name = "static-broad"
						staticClaim.GenerateName = ""
						// Match the static controller's unexpanded template, with no scheduler pass.
						created, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, staticClaim)
						Expect(err).ToNot(HaveOccurred())
						Expect(created.Labels[v1beta1.LabelSKUConfidentialComputingType]).To(Equal(lo.Ternary(nodeClass.IsConfidentialVMEnabled(), "SNP", "None")))
						staticClaim.Name = "static-security-blocked"
						staticClaim.Spec.Requirements = nodeClaim.Spec.Requirements
						_, err = cloudProvider.Create(ctx, staticClaim)
						Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
						Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
						azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
						Expect(cloudProvider.Delete(ctx, created)).To(Succeed())
						ExpectDeleted(ctx, env.Client, staticPool)
					}
					pod := coretest.UnschedulablePod(coretest.PodOptions{})
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					ExpectScheduled(ctx, env.Client, pod)

					Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(0))
					machine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
					Expect(machine.Properties.NodeImageVersion).To(Equal(lo.ToPtr("AKSAzureLinux-" + definition + "-202608.26.0")))
					if len(broadSelection) > 0 && !nodeClass.IsConfidentialVMEnabled() {
						Expect(machine.Properties.Hardware.VMSize).ToNot(Equal(lo.ToPtr("Standard_ACLSNP")))
					} else {
						Expect(machine.Properties.Hardware.VMSize).To(Equal(lo.ToPtr(instanceType)))
					}
					Expect(machine.Properties.OperatingSystem.OSSKU).To(Equal(lo.ToPtr(armcontainerservice.OSSKUAzureContainerLinux)))
					Expect(machine.Properties.OperatingSystem.EnableFIPS).To(Equal(lo.ToPtr(lo.FromPtr(fipsMode) == v1beta1.FIPSModeFIPS)))
					Expect(machine.Properties.Security.EnableVTPM).To(Equal(lo.ToPtr(true)))
					Expect(machine.Properties.Security.EnableSecureBoot).To(Equal(lo.ToPtr(true)))
					Expect(machine.Properties.Kubernetes.WorkloadRuntime).To(BeNil())
					if withOverrides {
						kubeletConfig := machine.Properties.Kubernetes.KubeletConfig
						Expect(kubeletConfig).ToNot(BeNil())
						Expect(kubeletConfig.KubeReserved).ToNot(BeNil())
						Expect(kubeletConfig.KubeReserved.CPUMillicores).To(Equal(lo.ToPtr(int32(250))))
						Expect(kubeletConfig.KubeReserved.MemoryMB).To(Equal(lo.ToPtr(int32(1024))))
						Expect(kubeletConfig.HardEvictionThreshold).ToNot(BeNil())
						Expect(kubeletConfig.HardEvictionThreshold.MemoryAvailable).To(Equal(lo.ToPtr("333Mi")))
						Expect(kubeletConfig.SoftEvictionThreshold).ToNot(BeNil())
						Expect(kubeletConfig.SoftEvictionThreshold.MemoryAvailable).To(Equal(lo.ToPtr("500Mi")))
						Expect(kubeletConfig.SoftEvictionGracePeriod).ToNot(BeNil())
						Expect(kubeletConfig.SoftEvictionGracePeriod.MemoryAvailable).To(Equal(lo.ToPtr("90s")))
						Expect(kubeletConfig.EvictionMaxPodGracePeriodInSeconds).To(Equal(lo.ToPtr(int32(120))))
					}
					if instanceType == "Standard_ACLSNP" {
						By("including the running SNP instance type while CVM images are ready")
						instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
						Expect(err).ToNot(HaveOccurred())
						Expect(instanceTypes).To(ContainElement(HaveField("Name", instanceType)))
						runningClaims, err := cloudProvider.List(ctx)
						Expect(err).ToNot(HaveOccurred())
						Expect(runningClaims).To(HaveLen(1))
						runningClaim := runningClaims[0]

						By("also creating an unrelated Trusted Launch machine")
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
						ExpectApplied(ctx, env.Client, nodeClass)
						ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
						nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{{
							Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: []string{"Standard_D2_v5"},
						}}
						ExpectApplied(ctx, env.Client, nodeClaim)
						trustedLaunchClaim, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
						Expect(err).ToNot(HaveOccurred())
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
						ExpectApplied(ctx, env.Client, nodeClass)
						ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
						for _, staleGeneration := range []bool{false, true} {
							By(fmt.Sprintf("retaining unavailable SNP inventory during image reconciliation (stale generation=%t)", staleGeneration))
							nodeClass = ExpectExists(ctx, env.Client, nodeClass)
							if staleGeneration {
								for i := range nodeClass.Status.Conditions {
									if nodeClass.Status.Conditions[i].Type == v1beta1.ConditionTypeImagesReady {
										nodeClass.Status.Conditions[i].ObservedGeneration--
									}
								}
							} else {
								nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "ImagesReconciling", "refreshing CVM images")
							}
							Expect(env.Client.Status().Update(ctx, nodeClass)).To(Succeed())
							instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
							Expect(err).ToNot(HaveOccurred())
							snpType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == instanceType })
							Expect(found).To(BeTrue())
							Expect(snpType.Offerings.Available()).To(BeEmpty())
							// Core's InstanceTypeNotFound drift check uses compatibility, not availability.
							Expect(snpType.Offerings.HasCompatible(scheduling.NewLabelRequirements(runningClaim.Labels))).To(BeTrue())

							By("converting existing machines through List and Get despite unready images")
							listedClaims, err := cloudProvider.List(ctx)
							Expect(err).ToNot(HaveOccurred())
							Expect(listedClaims).To(HaveLen(2))
							for _, expected := range []*karpv1.NodeClaim{runningClaim, trustedLaunchClaim} {
								listed, listedFound := lo.Find(listedClaims, func(claim *karpv1.NodeClaim) bool { return claim.Status.ProviderID == expected.Status.ProviderID })
								Expect(listedFound).To(BeTrue())
								got, err := cloudProvider.Get(ctx, expected.Status.ProviderID)
								Expect(err).ToNot(HaveOccurred())
								for _, actual := range []*karpv1.NodeClaim{listed, got} {
									Expect(actual.Labels[v1.LabelInstanceTypeStable]).To(Equal(expected.Labels[v1.LabelInstanceTypeStable]))
									Expect(actual.Status.Capacity).To(Equal(expected.Status.Capacity))
									Expect(actual.Status.Allocatable).To(Equal(expected.Status.Allocatable))
									Expect(actual.Status.ImageID).To(Equal(expected.Status.ImageID))
								}
							}

							By("restoring the SNP inventory after image status reconciliation")
							ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
							instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
							Expect(err).ToNot(HaveOccurred())
							snpType, found = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == instanceType })
							Expect(found).To(BeTrue())
							Expect(snpType.Offerings.Available()).ToNot(BeEmpty())
						}

						for _, mixedClaim := range []bool{false, true} {
							By(fmt.Sprintf("creating an SNP machine before Launched is persisted (mixed claim=%t)", mixedClaim))
							requestedTypes := []string{instanceType}
							if mixedClaim {
								requestedTypes = append(requestedTypes, "Standard_D2_v5")
							}
							retryClaim := coretest.NodeClaim(karpv1.NodeClaim{
								ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
								Spec: karpv1.NodeClaimSpec{
									NodeClassRef: nodeClaim.Spec.NodeClassRef,
									Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{
										Key: v1.LabelInstanceTypeStable, Operator: v1.NodeSelectorOpIn, Values: requestedTypes,
									}},
								},
							})
							ExpectApplied(ctx, env.Client, retryClaim)
							// Force the original selection to SNP while retaining the claim's mixed candidates for retry.
							nodeClass = ExpectExists(ctx, env.Client, nodeClass)
							promise, err := azureEnv.AKSMachineProvider.BeginCreate(ctx, nodeClass, retryClaim, lo.Filter(instanceTypes, func(it *corecloudprovider.InstanceType, _ int) bool { return it.Name == instanceType }))
							Expect(err).ToNot(HaveOccurred())
							Expect(promise.Wait()).To(Succeed())
							Expect(ExpectExists(ctx, env.Client, retryClaim).StatusConditions().Get(karpv1.ConditionTypeLaunched).IsUnknown()).To(BeTrue())
							createCalls := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()

							By("disabling confidentialVM before Launched is recorded without losing adoption or inventory")
							nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
							ExpectApplied(ctx, env.Client, nodeClass)
							ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
							optedOutTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
							Expect(err).ToNot(HaveOccurred())
							optedOutSNP, found := lo.Find(optedOutTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == instanceType })
							Expect(found).To(BeTrue())
							Expect(optedOutSNP.Offerings.Available()).To(BeEmpty())
							Expect(optedOutSNP.Offerings.HasCompatible(scheduling.NewLabelRequirements(runningClaim.Labels))).To(BeTrue())
							adoptedAfterOptOut, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, retryClaim)
							Expect(err).ToNot(HaveOccurred())
							Expect(adoptedAfterOptOut.Status.ProviderID).To(Equal(utils.VMResourceIDToProviderID(ctx, promise.VMResourceID)))
							got, err := cloudProvider.Get(ctx, adoptedAfterOptOut.Status.ProviderID)
							Expect(err).ToNot(HaveOccurred())
							listed, err := cloudProvider.List(ctx)
							Expect(err).ToNot(HaveOccurred())
							listedClaim, found := lo.Find(listed, func(claim *karpv1.NodeClaim) bool {
								return claim.Status.ProviderID == adoptedAfterOptOut.Status.ProviderID
							})
							Expect(found).To(BeTrue())
							for _, actual := range []*karpv1.NodeClaim{adoptedAfterOptOut, got, listedClaim} {
								Expect(actual.Labels).To(Equal(runningClaim.Labels))
								Expect(actual.Status.Capacity).To(Equal(runningClaim.Status.Capacity))
								Expect(actual.Status.Allocatable).To(Equal(runningClaim.Status.Allocatable))
								Expect(actual.Status.ImageID).To(Equal(runningClaim.Status.ImageID))
							}
							newSNPClaim := coretest.NodeClaim(karpv1.NodeClaim{
								ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
								Spec:       *retryClaim.Spec.DeepCopy(),
							})
							newSNPClaim.Spec.Requirements[0].Values = []string{instanceType}
							Expect(retryClaim.Spec.Requirements[0].Values).To(Equal(requestedTypes))
							_, err = cloudProvider.Create(ctx, newSNPClaim)
							Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
							Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(createCalls))
							By("also adopting when the source pool no longer exists")
							orphanedClaim := retryClaim.DeepCopy()
							orphanedClaim.Labels[karpv1.NodePoolLabelKey] = "missing-pool"
							adoptedOrphan, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, orphanedClaim)
							Expect(err).ToNot(HaveOccurred())
							Expect(adoptedOrphan.Status.ProviderID).To(Equal(adoptedAfterOptOut.Status.ProviderID))
							Expect(adoptedOrphan.Status.Capacity).To(Equal(runningClaim.Status.Capacity))
							Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(createCalls))
							nodeClass = ExpectExists(ctx, env.Client, nodeClass)
							nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
							ExpectApplied(ctx, env.Client, nodeClass)
							ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

							By("retaining ordinary images but marking the opted-in NodeClass unready without CVM images")
							nodeClass = ExpectExists(ctx, env.Client, nodeClass)
							versions := azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions
							azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = lo.Filter(versions, func(image *armcontainerservice.NodeImageVersion, _ int) bool {
								return !strings.Contains(lo.FromPtr(image.SKU), "CVM")
							})
							azureEnv.NodeImagesCache.Flush()
							ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
							nodeClass = ExpectExists(ctx, env.Client, nodeClass)
							Expect(nodeClass.Status.Images).ToNot(BeEmpty())
							Expect(lo.ContainsBy(nodeClass.Status.Images, func(image v1beta1.NodeImage) bool { return image.IsConfidentialVMImage() })).To(BeFalse())
							Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).IsFalse()).To(BeTrue())
							Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason).To(Equal("ConfidentialVMImageNotFound"))
							Expect(corecloudprovider.IsNodeClassNotReadyError(cloudProvider.validateNodeClass(ctx, nodeClass))).To(BeTrue())

							By("adopting the existing SNP machine without another PUT or a panic")
							adopted, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, retryClaim)
							Expect(err).ToNot(HaveOccurred())
							Expect(adopted.Labels[v1.LabelInstanceTypeStable]).To(Equal(instanceType))
							Expect(adopted.Status.ProviderID).To(Equal(utils.VMResourceIDToProviderID(ctx, promise.VMResourceID)))
							Expect(adopted.Status.Capacity).To(Equal(runningClaim.Status.Capacity))
							Expect(adopted.Status.ImageID).To(Equal(runningClaim.Status.ImageID))
							Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(createCalls))

							By("blocking a new SNP launch while CVM images are absent")
							newClaim := coretest.NodeClaim(karpv1.NodeClaim{
								ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
								Spec:       *retryClaim.Spec.DeepCopy(),
							})
							newClaim.Spec.Requirements[0].Values = []string{instanceType}
							_, err = cloudProvider.Create(ctx, newClaim)
							Expect(corecloudprovider.IsNodeClassNotReadyError(err)).To(BeTrue())
							Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(createCalls))

							azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = versions
							azureEnv.NodeImagesCache.Flush()
							ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
							instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
							Expect(err).ToNot(HaveOccurred())
						}
					}
				},
				Entry("Machine API default", consts.ProvisionModeAKSMachineAPI, nil, "aclgen2TL", false, "Standard_D2_v5"),
				Entry("Machine API FIPS", consts.ProvisionModeAKSMachineAPI, &v1beta1.FIPSModeFIPS, "aclgen2fipsTL", false, "Standard_D2_v5"),
				Entry("batched Machine API default", consts.ProvisionModeAKSMachineAPIHeaderBatch, nil, "aclgen2TL", false, "Standard_D2_v5"),
				Entry("batched Machine API FIPS", consts.ProvisionModeAKSMachineAPIHeaderBatch, &v1beta1.FIPSModeFIPS, "aclgen2fipsTL", false, "Standard_D2_v5"),
				Entry("Machine API default with kubelet overrides", consts.ProvisionModeAKSMachineAPI, nil, "aclgen2TL", true, "Standard_D2_v5"),
				Entry("Machine API FIPS with kubelet overrides", consts.ProvisionModeAKSMachineAPI, &v1beta1.FIPSModeFIPS, "aclgen2fipsTL", true, "Standard_D2_v5"),
				Entry("batched Machine API default with kubelet overrides", consts.ProvisionModeAKSMachineAPIHeaderBatch, nil, "aclgen2TL", true, "Standard_D2_v5"),
				Entry("batched Machine API FIPS with kubelet overrides", consts.ProvisionModeAKSMachineAPIHeaderBatch, &v1beta1.FIPSModeFIPS, "aclgen2fipsTL", true, "Standard_D2_v5"),
				Entry("Machine API CVM", consts.ProvisionModeAKSMachineAPI, nil, "aclgen2CVM", false, "Standard_ACLSNP"),
				Entry("Machine API FIPS CVM", consts.ProvisionModeAKSMachineAPI, &v1beta1.FIPSModeFIPS, "aclgen2fipsCVM", false, "Standard_ACLSNP"),
				Entry("batched Machine API CVM", consts.ProvisionModeAKSMachineAPIHeaderBatch, nil, "aclgen2CVM", false, "Standard_ACLSNP"),
				Entry("batched Machine API FIPS CVM", consts.ProvisionModeAKSMachineAPIHeaderBatch, &v1beta1.FIPSModeFIPS, "aclgen2fipsCVM", false, "Standard_ACLSNP"),
				Entry("Machine API broad pool selects CVM", consts.ProvisionModeAKSMachineAPI, nil, "aclgen2CVM", false, "Standard_ACLSNP", true),
				Entry("batched Machine API broad pool selects CVM", consts.ProvisionModeAKSMachineAPIHeaderBatch, nil, "aclgen2CVM", false, "Standard_ACLSNP", true),
				Entry("Machine API broad pool selects TL", consts.ProvisionModeAKSMachineAPI, nil, "aclgen2TL", false, "", true),
				Entry("batched Machine API broad pool selects TL", consts.ProvisionModeAKSMachineAPIHeaderBatch, nil, "aclgen2TL", false, "", true),
				Entry("Machine API ARM64", consts.ProvisionModeAKSMachineAPI, nil, "aclgen2arm64TL", false, "Standard_ACLArm"),
				Entry("Machine API ARM64 FIPS", consts.ProvisionModeAKSMachineAPI, &v1beta1.FIPSModeFIPS, "aclgen2arm64fipsTL", false, "Standard_ACLArm"),
				Entry("batched Machine API ARM64", consts.ProvisionModeAKSMachineAPIHeaderBatch, nil, "aclgen2arm64TL", false, "Standard_ACLArm"),
				Entry("batched Machine API ARM64 FIPS", consts.ProvisionModeAKSMachineAPIHeaderBatch, &v1beta1.FIPSModeFIPS, "aclgen2arm64fipsTL", false, "Standard_ACLArm"),
			)

			// Ported from VM test: "should use shared image gallery images when options are set to UseSIG"
			It("should use shared image gallery images", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Expect AKS machine to have a shared image gallery reference set via NodeImageVersion
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine
				Expect(aksMachine.Properties.NodeImageVersion).ToNot(BeNil())

				// NodeImageVersion should contain SIG identifier and subscription ID (converted from ImageReference.ID)
				nodeImageVersion := lo.FromPtr(aksMachine.Properties.NodeImageVersion)
				Expect(nodeImageVersion).To(ContainSubstring("AKSUbuntu"))
				Expect(nodeImageVersion).To(MatchRegexp(`^AKSUbuntu-.*-.*$`)) // Format: AKSUbuntu-<definition>-<version>

				// Clean up
				cluster.Reset()
				azureEnv.Reset(ctx)
			})

			// Note: Community Images tests are not ported since Community Images are not supported for AKS Machine API
			// This aligns with the warning in utils.GetAKSMachineNodeImageVersionFromImageID()

			v132 := new(semver.MustParse("1.32.0"))
			v134 := new(semver.MustParse("1.34.0"))
			v137 := new(semver.MustParse("1.37.0"))

			// Ported from VM test DescribeTable: "should select the right Shared Image Gallery image for a given instance type"
			DescribeTable("should select the right Shared Image Gallery NodeImageVersion for a given instance type",
				func(
					instanceType string,
					imageFamily string,
					expectedImageDefinition string,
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

					Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
					aksMachine := createInput.AKSMachine
					Expect(aksMachine.Properties.NodeImageVersion).ToNot(BeNil())

					// NodeImageVersion should contain the expected image definition
					nodeImageVersion := lo.FromPtr(aksMachine.Properties.NodeImageVersion)
					Expect(nodeImageVersion).To(ContainSubstring(expectedImageDefinition))
				},
				// Ubuntu2204 for K8s < 1.37
				Entry("Gen2, Gen1 instance type with Ubuntu2204 image family", "Standard_D2_v5", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen2ImageDefinition, nil, v137),
				Entry("Gen1 instance type with Ubuntu2204 image family", "Standard_D2_v3", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen1ImageDefinition, nil, v137),
				Entry("ARM instance type with Ubuntu2204 image family", "Standard_D16plds_v5", v1beta1.Ubuntu2204ImageFamily, imagefamily.Ubuntu2204Gen2ArmImageDefinition, nil, v137),
				// Ubuntu2404 for K8s >= 1.32
				Entry("Gen2 instance type with Ubuntu2404 image family", "Standard_D2_v5", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen2ImageDefinition, v132, nil),
				Entry("Gen1 instance type with Ubuntu2404 image family", "Standard_D2_v3", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen1ImageDefinition, v132, nil),
				Entry("ARM instance type with Ubuntu2404 image family", "Standard_D16plds_v5", v1beta1.Ubuntu2404ImageFamily, imagefamily.Ubuntu2404Gen2ArmImageDefinition, v132, nil),
				// Ubuntu < for K8s 1.34
				Entry("Gen2 instance type with Ubuntu image family before Kubernetes 1.34", "Standard_D2_v5", v1beta1.UbuntuImageFamily, imagefamily.Ubuntu2204Gen2ImageDefinition, nil, v134),
				Entry("Gen1 instance type with Ubuntu image family before Kubernetes 1.34", "Standard_D2_v3", v1beta1.UbuntuImageFamily, imagefamily.Ubuntu2204Gen1ImageDefinition, nil, v134),
				Entry("ARM instance type with Ubuntu image family before Kubernetes 1.34", "Standard_D16plds_v5", v1beta1.UbuntuImageFamily, imagefamily.Ubuntu2204Gen2ArmImageDefinition, nil, v134),
				// Ubuntu >= for K8s 1.34
				Entry("Gen2 instance type with Ubuntu image family from Kubernetes 1.34", "Standard_D2_v5", v1beta1.UbuntuImageFamily, imagefamily.Ubuntu2404Gen2ImageDefinition, v134, nil),
				Entry("Gen1 instance type with Ubuntu image family from Kubernetes 1.34", "Standard_D2_v3", v1beta1.UbuntuImageFamily, imagefamily.Ubuntu2404Gen1ImageDefinition, v134, nil),
				Entry("ARM instance type with Ubuntu image family from Kubernetes 1.34", "Standard_D16plds_v5", v1beta1.UbuntuImageFamily, imagefamily.Ubuntu2404Gen2ArmImageDefinition, v134, nil),
				// AzureLinux < for K8s 1.32
				Entry("Gen2 instance type with AzureLinux image family before Kubernetes 1.32", "Standard_D2_v5", v1beta1.AzureLinuxImageFamily, imagefamily.AzureLinuxGen2ImageDefinition, nil, v132),
				Entry("Gen1 instance type with AzureLinux image family before Kubernetes 1.32", "Standard_D2_v3", v1beta1.AzureLinuxImageFamily, imagefamily.AzureLinuxGen1ImageDefinition, nil, v132),
				Entry("ARM instance type with AzureLinux image family before Kubernetes 1.32", "Standard_D16plds_v5", v1beta1.AzureLinuxImageFamily, imagefamily.AzureLinuxGen2ArmImageDefinition, nil, v132),
				// AzureLinux >= 1.32
				Entry("Gen2 instance type with AzureLinux image family from Kubernetes 1.32", "Standard_D2_v5", v1beta1.AzureLinuxImageFamily, imagefamily.AzureLinux3Gen2ImageDefinition, v132, nil),
				Entry("Gen1 instance type with AzureLinux image family from Kubernetes 1.32", "Standard_D2_v3", v1beta1.AzureLinuxImageFamily, imagefamily.AzureLinux3Gen1ImageDefinition, v132, nil),
				Entry("ARM instance type with AzureLinux image family from Kubernetes 1.32", "Standard_D16plds_v5", v1beta1.AzureLinuxImageFamily, imagefamily.AzureLinux3Gen2ArmImageDefinition, v132, nil),
			)
		})

		Context("Create - Windows", func() {
			DescribeTable("should create a Windows AKS Machine with OS-specific configuration",
				func(imageFamily string, expectedOSSKU armcontainerservice.OSSKU, expectedFIPS bool, expectedImageDefinition string) {
					if imageFamily == v1beta1.Windows2025ImageFamily &&
						!imagefamily.SupportsWindows2025(lo.FromPtr(nodeClass.Status.KubernetesVersion)) {
						Skip("Windows2025 requires Kubernetes 1.32.0 or newer")
					}

					nodeClass.Spec.ImageFamily = lo.ToPtr(imageFamily)
					coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
						Key:      v1.LabelOSStable,
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{string(v1.Windows)},
					})

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
					pod := coretest.UnschedulablePod(coretest.PodOptions{
						NodeSelector: map[string]string{v1.LabelOSStable: string(v1.Windows)},
					})
					ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
					node := ExpectScheduled(ctx, env.Client, pod)

					Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
					createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
					aksMachine := createInput.AKSMachine
					Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
					Expect(lo.FromPtr(aksMachine.Properties.OperatingSystem.OSType)).To(Equal(armcontainerservice.OSTypeWindows))
					Expect(lo.FromPtr(aksMachine.Properties.OperatingSystem.OSSKU)).To(Equal(expectedOSSKU))
					Expect(lo.FromPtr(aksMachine.Properties.OperatingSystem.EnableFIPS)).To(Equal(expectedFIPS))
					Expect(aksMachine.Properties.OperatingSystem.LinuxProfile).To(BeNil())
					Expect(aksMachine.Properties.LocalDNSProfile).To(BeNil())
					Expect(aksMachine.Properties.Kubernetes.ArtifactStreamingProfile).To(BeNil())

					// Windows nodes pin their image at create time, exactly like Linux. The image
					// definition also carries the Hyper-V generation, which is what selects Gen2
					// now that no separate create header is sent.
					Expect(aksMachine.Properties.NodeImageVersion).ToNot(BeNil())
					Expect(lo.FromPtr(aksMachine.Properties.NodeImageVersion)).To(HavePrefix("AKSWindows-"))
					Expect(lo.FromPtr(aksMachine.Properties.NodeImageVersion)).To(ContainSubstring(expectedImageDefinition))

					Expect(node.Labels).To(HaveKeyWithValue(v1.LabelOSStable, string(v1.Windows)))
					Expect(node.Labels).To(HaveKeyWithValue(v1.LabelArchStable, karpv1.ArchitectureAmd64))
					Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelOSSKU, v1beta1.GetOSSKUFromImageFamily(imageFamily)))
					if expectedFIPS {
						Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelFIPSEnabled, "true"))
					}
				},
				Entry("Windows2022", v1beta1.Windows2022ImageFamily, armcontainerservice.OSSKUWindows2022, false, "2022-containerd"),
				Entry("Windows2025", v1beta1.Windows2025ImageFamily, armcontainerservice.OSSKUWindows2025, true, "2025"),
			)
		})

		// Ported from VM test: "GPU Workloads + Nodes"
		Context("Create - GPU Workloads + Nodes", func() {
			// Ported from VM test: "should schedule non-GPU pod onto the cheapest non-GPU capable node"
			It("should schedule non-GPU pod onto the cheapest non-GPU capable node", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine
				Expect(aksMachine.Properties).ToNot(BeNil())
				Expect(aksMachine.Properties.Hardware).ToNot(BeNil())
				Expect(aksMachine.Properties.Hardware.VMSize).ToNot(BeNil())
				Expect(utils.IsNvidiaEnabledSKU(lo.FromPtr(aksMachine.Properties.Hardware.VMSize))).To(BeFalse())

				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-count", "0"))
			})

			// Ported from VM test: "should schedule GPU pod on GPU capable node"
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
				Expect(node.Labels).To(HaveKeyWithValue("node.kubernetes.io/instance-type", "Standard_NC16as_T4_v3"))

				// Verify AKS machine GPU selection
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine
				Expect(aksMachine.Properties).ToNot(BeNil())
				Expect(aksMachine.Properties.Hardware).ToNot(BeNil())
				Expect(aksMachine.Properties.Hardware.VMSize).ToNot(BeNil())
				vmSize := lo.FromPtr(aksMachine.Properties.Hardware.VMSize)
				Expect(utils.IsNvidiaEnabledSKU(vmSize)).To(BeTrue())

				// Verify that the node the pod was scheduled on has GPU resource and labels set
				Expect(node.Status.Allocatable).To(HaveKeyWithValue(v1.ResourceName("nvidia.com/gpu"), resource.MustParse("1")))
				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-name", "T4"))
				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-manufacturer", v1beta1.ManufacturerNvidia))
				Expect(node.Labels).To(HaveKeyWithValue("karpenter.azure.com/sku-gpu-count", "1"))
			})
		})

		// Managed NVIDIA GPU experience (gpu.nvidia.managementMode) on the AKS machine API path.
		Context("Create - Managed NVIDIA GPU", func() {
			scheduleGPUPod := func() {
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "managed-gpu",
						Labels: map[string]string{"app": "managed-gpu"},
					},
					Image: "mcr.microsoft.com/azuredocs/samples-tf-mnist-demo:gpu",
					ResourceRequirements: v1.ResourceRequirements{
						Limits: v1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
					},
					RestartPolicy: v1.RestartPolicy("OnFailure"),
					Tolerations: []v1.Toleration{{
						Key:      "sku",
						Operator: v1.TolerationOpEqual,
						Value:    "gpu",
						Effect:   v1.TaintEffectNoSchedule,
					}},
				})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)
			}

			popCreatedMachine := func() armcontainerservice.Machine {
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine
				Expect(aksMachine.Properties).ToNot(BeNil())
				Expect(aksMachine.Properties.Hardware).ToNot(BeNil())
				return aksMachine
			}

			It("should set GpuProfile.Nvidia.ManagementMode=Managed for a Managed NVIDIA GPU NodeClass", func() {
				nodeClass.Spec.GPU = &v1beta1.GPU{
					Nvidia: &v1beta1.NvidiaGPU{ManagementMode: lo.ToPtr(v1beta1.ManagementModeManaged)},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				scheduleGPUPod()

				aksMachine := popCreatedMachine()
				Expect(utils.IsNvidiaEnabledSKU(lo.FromPtr(aksMachine.Properties.Hardware.VMSize))).To(BeTrue())
				gpuProfile := aksMachine.Properties.Hardware.GpuProfile
				Expect(gpuProfile).ToNot(BeNil())
				Expect(lo.FromPtr(gpuProfile.Driver)).To(Equal(armcontainerservice.GPUDriverInstall))
				Expect(gpuProfile.Nvidia).ToNot(BeNil())
				Expect(lo.FromPtr(gpuProfile.Nvidia.ManagementMode)).To(Equal(armcontainerservice.ManagementModeManaged))
			})

			It("should not set GpuProfile.Nvidia when management mode is unset (unmanaged default, non-breaking)", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				scheduleGPUPod()

				aksMachine := popCreatedMachine()
				Expect(utils.IsNvidiaEnabledSKU(lo.FromPtr(aksMachine.Properties.Hardware.VMSize))).To(BeTrue())
				gpuProfile := aksMachine.Properties.Hardware.GpuProfile
				Expect(gpuProfile).ToNot(BeNil())
				Expect(lo.FromPtr(gpuProfile.Driver)).To(Equal(armcontainerservice.GPUDriverInstall))
				Expect(gpuProfile.Nvidia).To(BeNil())
			})

			It("should not set GpuProfile.Nvidia when management mode is explicitly Unmanaged", func() {
				nodeClass.Spec.GPU = &v1beta1.GPU{
					Nvidia: &v1beta1.NvidiaGPU{ManagementMode: lo.ToPtr(v1beta1.ManagementModeUnmanaged)},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				scheduleGPUPod()

				aksMachine := popCreatedMachine()
				gpuProfile := aksMachine.Properties.Hardware.GpuProfile
				Expect(gpuProfile).ToNot(BeNil())
				Expect(gpuProfile.Nvidia).To(BeNil())
			})
		})

		Context("Create - Node Public IP", func() {
			const prefixID = "/subscriptions/subscriptionID/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/node-prefix"

			provisionAndPopNetwork := func() *armcontainerservice.MachineNetworkProperties {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())

				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties).ToNot(BeNil())
				Expect(aksMachine.Properties.Network).ToNot(BeNil())
				return aksMachine.Properties.Network
			}

			It("should request a node public IP when enabled", func() {
				nodeClass.Spec.NodePublicIP = &v1beta1.NodePublicIP{Enabled: lo.ToPtr(true)}

				network := provisionAndPopNetwork()
				Expect(network.EnableNodePublicIP).To(Equal(lo.ToPtr(true)))
				Expect(network.NodePublicIPPrefixID).To(BeNil())
				Expect(network.NodePublicIPTags).To(BeNil())
			})

			It("should request a node public IP from the configured prefix", func() {
				nodeClass.Spec.NodePublicIP = &v1beta1.NodePublicIP{Enabled: lo.ToPtr(true), PrefixIDs: []string{prefixID}}

				network := provisionAndPopNetwork()
				Expect(network.EnableNodePublicIP).To(Equal(lo.ToPtr(true)))
				Expect(lo.FromPtr(network.NodePublicIPPrefixID)).To(Equal(prefixID))
				Expect(network.NodePublicIPTags).To(BeNil())
			})

			It("should request a node public IP with the configured IP tags", func() {
				nodeClass.Spec.NodePublicIP = &v1beta1.NodePublicIP{Enabled: lo.ToPtr(true), IPTags: []v1beta1.IPTag{{IPTagType: "RoutingPreference", Tag: "Internet"}}}

				network := provisionAndPopNetwork()
				Expect(network.EnableNodePublicIP).To(Equal(lo.ToPtr(true)))
				Expect(network.NodePublicIPPrefixID).To(BeNil())
				Expect(network.NodePublicIPTags).To(Equal([]*armcontainerservice.IPTag{{IPTagType: lo.ToPtr("RoutingPreference"), Tag: lo.ToPtr("Internet")}}))
			})

			DescribeTable("should not send node public IP fields when node public IP is not enabled",
				func(nodePublicIP *v1beta1.NodePublicIP) {
					nodeClass.Spec.NodePublicIP = nodePublicIP

					network := provisionAndPopNetwork()
					Expect(network.EnableNodePublicIP).To(BeNil())
					Expect(network.NodePublicIPPrefixID).To(BeNil())
					Expect(network.NodePublicIPTags).To(BeNil())
				},
				Entry("when omitted", nil),
				Entry("when explicitly disabled", &v1beta1.NodePublicIP{Enabled: lo.ToPtr(false)}),
			)
		})

		// Ported from VM test: Context "additional-tags"
		Context("Create - Additional Tags", func() {
			It("should add additional tags to the AKS machine", func() {
				// Set up test context with additional tags
				aksTestOptions := test.Options(test.OptionsFields{
					ProvisionMode: lo.ToPtr(consts.ProvisionModeAKSMachineAPIHeaderBatch),
					UseSIG:        lo.ToPtr(true),
					AdditionalTags: map[string]string{
						"karpenter.azure.com/test-tag": "test-value",
					},
				})
				aksCtx := coreoptions.ToContext(ctx, coretest.Options())
				aksCtx = options.ToContext(aksCtx, aksTestOptions)

				aksAzureEnv := test.NewEnvironment(aksCtx, env)
				test.ApplyDefaultStatus(nodeClass, env, aksTestOptions.UseSIG)
				aksCloudProvider := New(aksAzureEnv.InstanceTypesProvider, aksAzureEnv.VMInstanceProvider, aksAzureEnv.AKSMachineProvider, recorder, env.Client, aksAzureEnv.ImageProvider, aksAzureEnv.InstanceTypeStore, coreoptions.FromContext(aksCtx).LegacyNodeRepair)
				aksCluster := state.NewCluster(fakeClock, env.Client, aksCloudProvider)
				aksProv := provisioning.NewProvisioner(env.Client, recorder, aksCloudProvider, aksCluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))

				ExpectApplied(aksCtx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(aksCtx, env.Client, aksCluster, aksCloudProvider, aksProv, aksAzureEnv, pod)
				ExpectScheduled(aksCtx, env.Client, pod)

				// Verify AKS machine was created with expected tags
				Expect(aksAzureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				input := aksAzureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := input.AKSMachine
				Expect(aksMachine).ToNot(BeNil())
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.azure.com_test-tag"))
				Expect(*aksMachine.Properties.Tags["karpenter.azure.com_test-tag"]).To(Equal("test-value"))
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.azure.com_cluster"))
				Expect(*aksMachine.Properties.Tags["karpenter.azure.com_cluster"]).To(Equal("test-cluster"))
				Expect(aksMachine.Properties.Tags).To(HaveKey("compute.aks.billing"))
				Expect(*aksMachine.Properties.Tags["compute.aks.billing"]).To(Equal("linux"))
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.sh_nodepool"))
				Expect(*aksMachine.Properties.Tags["karpenter.sh_nodepool"]).To(Equal(nodePool.Name))
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.azure.com_aksmachine_nodeclaim"))

				// Clean up
				aksCluster.Reset()
				aksAzureEnv.Reset(ctx)
			})
		})

		// Mostly ported from VM test: Context "Ephemeral Disk"
		// Note: AKS Machine API has simpler disk configuration compared to VM API
		// - VMs control detailed StorageProfile, DiffDiskSettings, Placement (NVMe/Cache)
		// - AKS machines use OSDiskType (Managed/Ephemeral) and OSDiskSizeGB
		// - AKS machines automatically handles placement decisions (NVMe vs Cache disk)
		Context("Create - Ephemeral Disk", func() {
			// Ported from VM test: "should use ephemeral disk if supported, and has space of at least 128GB by default"
			It("should use ephemeral disk if supported, and has space of at least 128GB by default", func() {
				// Select a SKU that supports ephemeral disks with sufficient space
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"}, // Has large cache disk space,
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Verify AKS machine uses ephemeral disk
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeEphemeral))
			})

			It("should use ephemeral disk when resource disk fits the default size", func() {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_B20ms"},
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				machine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(machine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*machine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(160)))
				Expect(machine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*machine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeEphemeral))
			})

			It("should use managed disk when Trusted Launch consumes an exact-fit cache boundary", func() {
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](1600)
				nodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(true)},
				}
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"},
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				machine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(machine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*machine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(1600)))
				Expect(machine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*machine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeManaged))
				Expect(machine.Properties.Security.EnableSecureBoot).ToNot(BeNil())
				Expect(*machine.Properties.Security.EnableSecureBoot).To(BeTrue())
			})

			It("should use ephemeral disk when Trusted Launch has one GiB of headroom", func() {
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
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				machine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(machine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*machine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(1599)))
				Expect(machine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*machine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeEphemeral))
				Expect(machine.Properties.Security.EnableVTPM).ToNot(BeNil())
				Expect(*machine.Properties.Security.EnableVTPM).To(BeTrue())
				Expect(machine.Properties.Security.EnableSecureBoot).ToNot(BeNil())
				Expect(*machine.Properties.Security.EnableSecureBoot).To(BeTrue())
			})

			// Ported from VM test: "should fail to provision if ephemeral disk ask for is too large"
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

			// Ported from VM test: should select an ephemeral disk if LabelSKUStorageEphemeralOSMaxSize is set and os disk size fits
			It("should select an ephemeral disk if LabelSKUStorageEphemeralOSMaxSize is set and os disk size fits", func() {
				// Select instances that support ephemeral disks
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1beta1.LabelSKUStorageEphemeralOSMaxSize,
					Operator: v1.NodeSelectorOpGt,
					Values:   []string{"0"},
				})
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](30)

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Should select a SKU with ephemeral capability
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				// Should use ephemeral since we required sufficient ephemeral storage
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeEphemeral))
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(30)))
			})

			// Ported from VM test: "should use ephemeral disk if supported, and set disk size to OSDiskSizeGB from node class"
			It("should use ephemeral disk if supported, and set disk size to OSDiskSizeGB from node class", func() {
				// Configure specific OS disk size in NodeClass
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr(int32(256))

				// Select an instance type that supports the disk size
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"},
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Verify AKS machine was created with correct OS disk size
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(256)))
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeEphemeral))
			})

			// Ported from VM test: "should not use ephemeral disk if ephemeral is supported, but we don't have enough space"
			It("should not use ephemeral disk if ephemeral is supported, but we don't have enough space", func() {
				// Select Standard_D2s_v3 which supports ephemeral but has limited space
				// Standard_D2s_V3 has 50GiB Of CacheDisk space and 16GiB of Temp Disk Space.
				// The requested 128GB does not fit, so this should fall back to managed disk
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr[int32](128)
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2s_v3"},
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Should fall back to managed disk due to insufficient ephemeral space
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeManaged))
				Expect(aksMachine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(128)))
			})
			It("should auto-size the OS disk and send the resolved size when osDiskSizeGB is not set", func() {
				// Standard_D64s_v3 has 1600GiB of CacheDisk space; with osDiskSizeGB unset, the
				// machine gets an ephemeral OS disk auto-sized to the SKU-supported maximum
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"},
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeEphemeral))
				Expect(aksMachine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(1600)))
			})

			It("should not use ephemeral disk if OSDiskType is Managed, even when there is enough space", func() {
				nodeClass.Spec.OSDiskType = lo.ToPtr(v1beta1.OSDiskTypeManaged)
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D64s_v3"}, // Has large cache disk space
				})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.OSDiskType).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskType).To(Equal(armcontainerservice.OSDiskTypeManaged))
			})
		})

		Context("Create - Additional Configurations", func() {
			It("should handle configured NodeClass", func() {
				// Configure comprehensive NodeClass settings
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					CPUManagerPolicy:            lo.ToPtr("static"),
					CPUCFSQuota:                 lo.ToPtr(true),
					ImageGCHighThresholdPercent: lo.ToPtr(int32(85)),
					ImageGCLowThresholdPercent:  lo.ToPtr(int32(80)),
					FailSwapOn:                  lo.ToPtr(false),
					KubeReserved:                &v1beta1.KubeReserved{CPUMillicores: lo.ToPtr(int32(250)), MemoryMB: lo.ToPtr(int32(1024))},
					EvictionHard: &v1beta1.EvictionThreshold{
						MemoryAvailable:  lo.ToPtr("333Mi"),
						NodeFsAvailable:  lo.ToPtr("12%"),
						NodeFsInodesFree: lo.ToPtr("7%"),
					},
					EvictionSoft: &v1beta1.EvictionThreshold{
						MemoryAvailable: lo.ToPtr("500Mi"),
					},
					EvictionSoftGracePeriod: &v1beta1.EvictionSoftGracePeriod{
						MemoryAvailable: lo.ToPtr(karpv1.MustParseNillableDuration("90s")),
					},
					EvictionMaxPodGracePeriod: lo.ToPtr(int32(120)),
				}
				// Override context to use a BYO VNet instead of managed VNet
				// This allows testing custom subnet configuration (managed VNet doesn't allow custom subnets)
				byoClusterSubnetID := "/subscriptions/12345678-1234-1234-1234-123456789012/resourceGroups/test-resourceGroup/providers/Microsoft.Network/virtualNetworks/byo-vnet-customname/subnets/cluster-subnet"
				byoOpts := test.Options(test.OptionsFields{
					ProvisionMode: lo.ToPtr(consts.ProvisionModeAKSMachineAPIHeaderBatch),
					UseSIG:        lo.ToPtr(true),
					SubnetID:      lo.ToPtr(byoClusterSubnetID),
				})
				byoCtx := options.ToContext(ctx, byoOpts)

				// Extract cluster subnet components and create a test subnet in the same VNet
				clusterSubnetComponents, err := utils.GetVnetSubnetIDComponents(byoClusterSubnetID)
				Expect(err).ToNot(HaveOccurred())
				testSubnetID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/virtualNetworks/%s/subnets/nodeclass-subnet",
					clusterSubnetComponents.SubscriptionID, clusterSubnetComponents.ResourceGroupName, clusterSubnetComponents.VNetName)
				nodeClass.Spec.VNETSubnetID = lo.ToPtr(testSubnetID)
				nodeClass.Spec.Tags = map[string]string{
					"custom-tag":  "custom-value",
					"environment": "test",
					"team":        "platform",
				}
				nodeClass.Spec.OSDiskSizeGB = lo.ToPtr(int32(100))

				// Configure GPU workload to test GPU node selection
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Requests: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
						Limits: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				})

				ExpectApplied(byoCtx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(byoCtx, env.Client, statusController, nodeClass)
				ExpectProvisionedAndWaitForPromises(byoCtx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(byoCtx, env.Client, pod)

				// Verify AKS machine was created
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				input := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := input.AKSMachine

				// Verify kubelet configuration
				Expect(aksMachine.Properties.Kubernetes.KubeletConfig).ToNot(BeNil())
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.CPUManagerPolicy).To(Equal("static"))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.CPUCfsQuota).To(Equal(true))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.ImageGcHighThreshold).To(Equal(int32(85)))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.ImageGcLowThreshold).To(Equal(int32(80)))
				Expect(lo.FromPtr(aksMachine.Properties.Kubernetes.KubeletConfig.FailSwapOn)).To(BeFalse())
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.KubeReserved.CPUMillicores).To(Equal(int32(250)))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.KubeReserved.MemoryMB).To(Equal(int32(1024)))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.HardEvictionThreshold.MemoryAvailable).To(Equal("333Mi"))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.HardEvictionThreshold.NodeFsAvailable).To(Equal("12%"))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.HardEvictionThreshold.NodeFsInodesFree).To(Equal("7%"))

				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.SoftEvictionThreshold.MemoryAvailable).To(Equal("500Mi"))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.SoftEvictionGracePeriod.MemoryAvailable).To(Equal("90s"))
				Expect(*aksMachine.Properties.Kubernetes.KubeletConfig.EvictionMaxPodGracePeriodInSeconds).To(Equal(int32(120)))

				// Verify image family configuration
				Expect(string(*aksMachine.Properties.OperatingSystem.OSSKU)).To(Equal(lo.FromPtr(nodeClass.Spec.ImageFamily)))

				// Verify subnet configuration (AKS machine should use the specified custom subnet)
				Expect(aksMachine.Properties.Network).ToNot(BeNil())
				Expect(aksMachine.Properties.Network.VnetSubnetID).ToNot(BeNil())
				Expect(*aksMachine.Properties.Network.VnetSubnetID).To(Equal(testSubnetID))

				// Verify custom tags from NodeClass
				Expect(aksMachine.Properties.Tags).To(HaveKey("custom-tag"))
				Expect(*aksMachine.Properties.Tags["custom-tag"]).To(Equal("custom-value"))
				Expect(aksMachine.Properties.Tags).To(HaveKey("environment"))
				Expect(*aksMachine.Properties.Tags["environment"]).To(Equal("test"))
				Expect(aksMachine.Properties.Tags).To(HaveKey("team"))
				Expect(*aksMachine.Properties.Tags["team"]).To(Equal("platform"))

				// Verify Karpenter-managed tags are still present and correct
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.sh_nodepool"))
				Expect(aksMachine.Properties.Tags["karpenter.sh_nodepool"]).To(Equal(&nodePool.Name))
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.azure.com_cluster"))
				Expect(aksMachine.Properties.Tags["karpenter.azure.com_cluster"]).To(Equal(&testOptions.ClusterName))
				Expect(aksMachine.Properties.Tags).To(HaveKey("compute.aks.billing"))
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.azure.com_aksmachine_nodeclaim"))

				// Verify OS disk size configuration
				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.OSDiskSizeGB).ToNot(BeNil())
				Expect(*aksMachine.Properties.OperatingSystem.OSDiskSizeGB).To(Equal(int32(100)))

				// Verify GPU node was selected (machine should be GPU-capable)
				Expect(aksMachine.Properties.Hardware).ToNot(BeNil())
				Expect(aksMachine.Properties.Hardware.VMSize).ToNot(BeNil())
				vmSize := *aksMachine.Properties.Hardware.VMSize
				Expect(utils.IsNvidiaEnabledSKU(vmSize)).To(BeTrue())

				// Verify image selection - NodeImageVersion should be set correctly
				Expect(aksMachine.Properties.NodeImageVersion).ToNot(BeNil())
				Expect(*aksMachine.Properties.NodeImageVersion).To(MatchRegexp(`^AKSUbuntu-.*-.*$`))
			})

			It("should handle configured NodeClaim", func() {
				nodeClaim.Spec.Taints = []v1.Taint{
					{Key: "test-taint", Value: "test-value", Effect: v1.TaintEffectNoSchedule},
				}
				nodeClaim.Spec.StartupTaints = []v1.Taint{
					{Key: "startup-taint", Value: "startup-value", Effect: v1.TaintEffectNoExecute},
				}

				ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
				_, err := CreateAndWaitForPromises(ctx, cloudProvider, azureEnv, nodeClaim)
				Expect(err).ToNot(HaveOccurred())

				// Verify machine was created with correct taints
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				input := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				machine := input.AKSMachine

				// Check that taints are configured
				// Currently, we will use "nodeInitializationTaints" field for all taints. More details in the relevant code (aksmachineinstancehelpers.go).
				Expect(machine.Properties.Kubernetes.NodeInitializationTaints).To(ContainElement(lo.ToPtr("test-taint=test-value:NoSchedule")))
				Expect(machine.Properties.Kubernetes.NodeInitializationTaints).To(ContainElement(lo.ToPtr("startup-taint=startup-value:NoExecute")))
			})

			It("should not allow the user to override Karpenter-managed tags", func() {
				nodeClass.Spec.Tags = map[string]string{
					"karpenter.azure.com/cluster": "my-override-cluster",
					"karpenter.sh/nodepool":       "my-override-nodepool",
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod()
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				// Verify AKS machine was created with correct Karpenter-managed tags (not user overrides)
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				input := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := input.AKSMachine

				// Check that AKS machine has correct Karpenter-managed tags
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.sh_nodepool"))
				Expect(aksMachine.Properties.Tags["karpenter.sh_nodepool"]).To(Equal(&nodePool.Name))
				Expect(aksMachine.Properties.Tags).To(HaveKey("karpenter.azure.com_cluster"))
				Expect(aksMachine.Properties.Tags["karpenter.azure.com_cluster"]).To(Equal(&testOptions.ClusterName))

				// Verify user-specified tags are ignored for Karpenter-managed keys
				Expect(*aksMachine.Properties.Tags["karpenter.sh_nodepool"]).ToNot(Equal("my-override-nodepool"))
				Expect(*aksMachine.Properties.Tags["karpenter.azure.com_cluster"]).ToNot(Equal("my-override-cluster"))
			})
		})

		// Fake-Azure coverage for the Kata (Pod Sandboxing) workloadRuntime on the AKS Machine API path.
		// This asserts the wire payload Karpenter sends and the labels it projects onto the Node; it does
		// not (and cannot, against a fake) verify what AKS does with the enum. The real end-to-end
		// coverage lives in test/suites/integration/kata_test.go.
		Context("Create - WorkloadRuntime (Kata Pod Sandboxing)", func() {
			BeforeEach(func() {
				kubernetesVersion := lo.Must(env.KubernetesInterface.Discovery().ServerVersion()).String()
				if !imagefamily.UseAzureLinux3(kubernetesVersion) {
					Skip("Kata requires Azure Linux 3")
				}
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
				nodeClass.Spec.WorkloadRuntime = lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation)
				// Re-reconcile so the Kata image variant lands in the NodeClass status.
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
			})

			It("should provision a Kata node with the label and the WorkloadRuntime enum set", func() {
				pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{v1beta1.AKSLabelKataVMIsolation: "true"}})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelKataVMIsolation, "true"))

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.Kubernetes.WorkloadRuntime).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Kubernetes.WorkloadRuntime)).To(Equal(armcontainerservice.WorkloadRuntimeKataVMIsolation))
				// The kubernetes.azure.com Kata label is not sent to AKS, like every other AKS-managed label.
				Expect(aksMachine.Properties.Kubernetes.NodeLabels).ToNot(HaveKey(v1beta1.AKSLabelKataVMIsolation))
			})

			// Mirrors what the RuntimeClass admission controller produces for a pod that sets
			// `runtimeClassName: kata-vm-isolation`: the node selector and the 600Mi pod overhead. The
			// RuntimeClass object is created so the apiserver's overhead validation passes.
			It("should scale up for a post-admission RuntimeClass pod", func() {
				ExpectApplied(ctx, env.Client, &nodev1.RuntimeClass{
					ObjectMeta: metav1.ObjectMeta{Name: "kata-vm-isolation"},
					Handler:    "kata",
					Overhead:   &nodev1.Overhead{PodFixed: v1.ResourceList{v1.ResourceMemory: resource.MustParse("600Mi")}},
					Scheduling: &nodev1.Scheduling{NodeSelector: map[string]string{v1beta1.AKSLabelKataVMIsolation: "true"}},
				})
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					NodeSelector: map[string]string{v1beta1.AKSLabelKataVMIsolation: "true"},
					Overhead:     v1.ResourceList{v1.ResourceMemory: resource.MustParse("600Mi")},
				})
				pod.Spec.RuntimeClassName = lo.ToPtr("kata-vm-isolation")
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelKataVMIsolation, "true"))

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				aksMachine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(aksMachine.Properties.Kubernetes.WorkloadRuntime).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Kubernetes.WorkloadRuntime)).To(Equal(armcontainerservice.WorkloadRuntimeKataVMIsolation))
			})
		})

		// Ported from VM test: "EncryptionAtHost"
		Context("Create - EncryptionAtHost", func() {
			It("should create AKS machine with EncryptionAtHost enabled when specified in AKSNodeClass", func() {
				if nodeClass.Spec.Security == nil {
					nodeClass.Spec.Security = &v1beta1.Security{}
				}
				nodeClass.Spec.Security.EncryptionAtHost = lo.ToPtr(true)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.Security).ToNot(BeNil())
				Expect(aksMachine.Properties.Security.EnableEncryptionAtHost).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Security.EnableEncryptionAtHost)).To(BeTrue())
			})

			It("should create AKS machine with EncryptionAtHost disabled when specified in AKSNodeClass", func() {
				if nodeClass.Spec.Security == nil {
					nodeClass.Spec.Security = &v1beta1.Security{}
				}
				nodeClass.Spec.Security.EncryptionAtHost = lo.ToPtr(false)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.Security).ToNot(BeNil())
				Expect(aksMachine.Properties.Security.EnableEncryptionAtHost).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Security.EnableEncryptionAtHost)).To(BeFalse())
			})

			It("should create AKS machine with EncryptionAtHost disabled when not specified in AKSNodeClass", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				// Security profile should still exist but EncryptionAtHost should be false (default)
				Expect(aksMachine.Properties.Security).ToNot(BeNil())
				Expect(aksMachine.Properties.Security.EnableEncryptionAtHost).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Security.EnableEncryptionAtHost)).To(BeFalse())
			})
		})

		// Labels in the kubernetes.io/k8s.io domains were previously restricted by Karpenter core (<1.9.x)
		// and are now allowed on NodeClaims. However, kubelet cannot set most of them, so they should be
		// filtered out of AKS Machine NodeLabels (same as the VM path). Karpenter syncs them to the Node
		// directly, so they still appear on the Node object.
		DescribeTable("should handle previously reserved labels on AKS Machine create",
			func(label string, expectedInNodeLabels bool) {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
					karpv1.NodeSelectorRequirementWithMinValues{Key: label, Operator: v1.NodeSelectorOpIn, Values: []string{"custom-value"}},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{label: "custom-value"}})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)

				// Label should always be on the Node (synced by Karpenter)
				Expect(node.Labels).To(HaveKeyWithValue(label, "custom-value"))

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine
				Expect(aksMachine.Properties.Kubernetes).ToNot(BeNil())

				if expectedInNodeLabels {
					Expect(aksMachine.Properties.Kubernetes.NodeLabels).To(HaveKeyWithValue(label, lo.ToPtr("custom-value")))
				} else {
					Expect(aksMachine.Properties.Kubernetes.NodeLabels).ToNot(HaveKey(label))
				}
			},
			Entry("kubernetes.io (previously reserved)", "kubernetes.io/custom-label", false),
			Entry("k8s.io (previously reserved)", "k8s.io/custom-label", false),
			Entry("kubelet.kubernetes.io (kubelet-allowed)", "kubelet.kubernetes.io/custom-label", true),
		)

		Context("Create - LinuxOSConfig", func() {
			It("should create AKS machine with full LinuxOSConfig when specified in AKSNodeClass", func() {
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					FailSwapOn: lo.ToPtr(false),
				}
				nodeClass.Spec.LinuxOSConfig = &v1beta1.LinuxOSConfiguration{
					SwapFileSize:               lo.ToPtr("1500Mi"),
					TransparentHugePageDefrag:  lo.ToPtr(v1beta1.TransparentHugePageDefragMadvise),
					TransparentHugePageEnabled: lo.ToPtr(v1beta1.TransparentHugePageEnabledAlways),
					Sysctls: &v1beta1.SysctlConfiguration{
						FsAioMaxNr:                     lo.ToPtr(int32(65536)),
						FsFileMax:                      lo.ToPtr(int32(12000)),
						FsInotifyMaxUserWatches:        lo.ToPtr(int32(781250)),
						FsNrOpen:                       lo.ToPtr(int32(8192)),
						KernelThreadsMax:               lo.ToPtr(int32(30000)),
						NetCoreNetdevMaxBacklog:        lo.ToPtr(int32(1000)),
						NetCoreOptmemMax:               lo.ToPtr(int32(20480)),
						NetCoreRmemDefault:             lo.ToPtr(int32(212992)),
						NetCoreRmemMax:                 lo.ToPtr(int32(212992)),
						NetCoreSomaxconn:               lo.ToPtr(int32(4096)),
						NetCoreWmemDefault:             lo.ToPtr(int32(212992)),
						NetCoreWmemMax:                 lo.ToPtr(int32(212992)),
						NetIPv4IPLocalPortRange:        lo.ToPtr("32768 60999"),
						NetIPv4NeighDefaultGcThresh1:   lo.ToPtr(int32(128)),
						NetIPv4NeighDefaultGcThresh2:   lo.ToPtr(int32(512)),
						NetIPv4NeighDefaultGcThresh3:   lo.ToPtr(int32(1024)),
						NetIPv4TCPFinTimeout:           lo.ToPtr(int32(60)),
						NetIPv4TCPKeepaliveProbes:      lo.ToPtr(int32(9)),
						NetIPv4TCPKeepaliveTime:        lo.ToPtr(int32(7200)),
						NetIPv4TCPMaxSynBacklog:        lo.ToPtr(int32(128)),
						NetIPv4TCPMaxTwBuckets:         lo.ToPtr(int32(8000)),
						NetIPv4TCPTwReuse:              lo.ToPtr(true),
						NetIPv4TCPKeepaliveIntvl:       lo.ToPtr(int32(75)),
						NetNetfilterNfConntrackBuckets: lo.ToPtr(int32(65536)),
						NetNetfilterNfConntrackMax:     lo.ToPtr(int32(131072)),
						VMMaxMapCount:                  lo.ToPtr(int32(65530)),
						VMSwappiness:                   lo.ToPtr(int32(60)),
						VMVfsCachePressure:             lo.ToPtr(int32(100)),
					},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.LinuxProfile).ToNot(BeNil())
				linuxOSConfig := aksMachine.Properties.OperatingSystem.LinuxProfile.LinuxOSConfig
				Expect(linuxOSConfig).ToNot(BeNil())

				// Verify top-level fields
				Expect(lo.FromPtr(linuxOSConfig.SwapFileSizeMB)).To(Equal(int32(1500)))
				Expect(lo.FromPtr(linuxOSConfig.TransparentHugePageDefrag)).To(Equal("madvise"))
				Expect(lo.FromPtr(linuxOSConfig.TransparentHugePageEnabled)).To(Equal("always"))

				// Verify failSwapOn was wired through to kubelet config
				Expect(aksMachine.Properties.Kubernetes.KubeletConfig).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Kubernetes.KubeletConfig.FailSwapOn)).To(BeFalse())

				// Verify sysctl fields
				Expect(linuxOSConfig.Sysctls).ToNot(BeNil())
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.FsAioMaxNr)).To(Equal(int32(65536)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.FsFileMax)).To(Equal(int32(12000)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.FsInotifyMaxUserWatches)).To(Equal(int32(781250)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.FsNrOpen)).To(Equal(int32(8192)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.KernelThreadsMax)).To(Equal(int32(30000)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreNetdevMaxBacklog)).To(Equal(int32(1000)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreOptmemMax)).To(Equal(int32(20480)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreRmemDefault)).To(Equal(int32(212992)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreRmemMax)).To(Equal(int32(212992)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreSomaxconn)).To(Equal(int32(4096)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreWmemDefault)).To(Equal(int32(212992)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetCoreWmemMax)).To(Equal(int32(212992)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4IPLocalPortRange)).To(Equal("32768 60999"))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4NeighDefaultGcThresh1)).To(Equal(int32(128)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4NeighDefaultGcThresh2)).To(Equal(int32(512)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4NeighDefaultGcThresh3)).To(Equal(int32(1024)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TCPFinTimeout)).To(Equal(int32(60)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TCPKeepaliveProbes)).To(Equal(int32(9)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TCPKeepaliveTime)).To(Equal(int32(7200)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TCPMaxSynBacklog)).To(Equal(int32(128)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TCPMaxTwBuckets)).To(Equal(int32(8000)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TCPTwReuse)).To(BeTrue())
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetIPv4TcpkeepaliveIntvl)).To(Equal(int32(75)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetNetfilterNfConntrackBuckets)).To(Equal(int32(65536)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.NetNetfilterNfConntrackMax)).To(Equal(int32(131072)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.VMMaxMapCount)).To(Equal(int32(65530)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.VMSwappiness)).To(Equal(int32(60)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.VMVfsCachePressure)).To(Equal(int32(100)))
			})

			It("should create AKS machine with only sysctls when only sysctls are specified", func() {
				nodeClass.Spec.LinuxOSConfig = &v1beta1.LinuxOSConfiguration{
					Sysctls: &v1beta1.SysctlConfiguration{
						VMMaxMapCount: lo.ToPtr(int32(262144)),
						VMSwappiness:  lo.ToPtr(int32(10)),
					},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.OperatingSystem.LinuxProfile).ToNot(BeNil())
				linuxOSConfig := aksMachine.Properties.OperatingSystem.LinuxProfile.LinuxOSConfig
				Expect(linuxOSConfig).ToNot(BeNil())

				// Top-level fields should be nil
				Expect(linuxOSConfig.SwapFileSizeMB).To(BeNil())
				Expect(linuxOSConfig.TransparentHugePageDefrag).To(BeNil())
				Expect(linuxOSConfig.TransparentHugePageEnabled).To(BeNil())

				// Sysctls should be set
				Expect(linuxOSConfig.Sysctls).ToNot(BeNil())
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.VMMaxMapCount)).To(Equal(int32(262144)))
				Expect(lo.FromPtr(linuxOSConfig.Sysctls.VMSwappiness)).To(Equal(int32(10)))

				// Other sysctls should be nil
				Expect(linuxOSConfig.Sysctls.FsAioMaxNr).To(BeNil())
			})

			It("should create AKS machine with only TransparentHugePage settings when only TransparentHugePage is specified", func() {
				nodeClass.Spec.LinuxOSConfig = &v1beta1.LinuxOSConfiguration{
					TransparentHugePageEnabled: lo.ToPtr(v1beta1.TransparentHugePageEnabledNever),
					TransparentHugePageDefrag:  lo.ToPtr(v1beta1.TransparentHugePageDefragDefer),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.OperatingSystem.LinuxProfile).ToNot(BeNil())
				linuxOSConfig := aksMachine.Properties.OperatingSystem.LinuxProfile.LinuxOSConfig
				Expect(linuxOSConfig).ToNot(BeNil())

				Expect(lo.FromPtr(linuxOSConfig.TransparentHugePageEnabled)).To(Equal("never"))
				Expect(lo.FromPtr(linuxOSConfig.TransparentHugePageDefrag)).To(Equal("defer"))
				Expect(linuxOSConfig.SwapFileSizeMB).To(BeNil())
				Expect(linuxOSConfig.Sysctls).To(BeNil())
			})

			It("should create AKS machine with only SwapFileSize when only swap is specified", func() {
				nodeClass.Spec.Kubelet = &v1beta1.KubeletConfiguration{
					FailSwapOn: lo.ToPtr(false),
				}
				nodeClass.Spec.LinuxOSConfig = &v1beta1.LinuxOSConfiguration{
					SwapFileSize: lo.ToPtr("2Gi"),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.OperatingSystem.LinuxProfile).ToNot(BeNil())
				linuxOSConfig := aksMachine.Properties.OperatingSystem.LinuxProfile.LinuxOSConfig
				Expect(linuxOSConfig).ToNot(BeNil())
				Expect(lo.FromPtr(linuxOSConfig.SwapFileSizeMB)).To(Equal(int32(2048)))
				Expect(linuxOSConfig.TransparentHugePageDefrag).To(BeNil())
				Expect(linuxOSConfig.TransparentHugePageEnabled).To(BeNil())
				Expect(linuxOSConfig.Sysctls).To(BeNil())
			})

			It("should create AKS machine without LinuxProfile when LinuxOSConfig is not specified", func() {
				// Explicitly ensure LinuxOSConfig is not set
				nodeClass.Spec.LinuxOSConfig = nil
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.OperatingSystem).ToNot(BeNil())
				Expect(aksMachine.Properties.OperatingSystem.LinuxProfile).To(BeNil())
			})
		})

		Context("Create - ArtifactStreaming", func() {
			It("should set ArtifactStreamingProfile when explicitly enabled", func() {
				nodeClass.Spec.ArtifactStreaming = &v1beta1.ArtifactStreaming{
					Enabled: lo.ToPtr(true),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.Kubernetes).ToNot(BeNil())
				Expect(aksMachine.Properties.Kubernetes.ArtifactStreamingProfile).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.Kubernetes.ArtifactStreamingProfile.Enabled)).To(BeTrue())
			})

			It("should not set ArtifactStreamingProfile when not specified (defaults to disabled)", func() {
				nodeClass.Spec.ArtifactStreaming = nil
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.Kubernetes).ToNot(BeNil())
				Expect(aksMachine.Properties.Kubernetes.ArtifactStreamingProfile).To(BeNil())
			})

			It("should not set ArtifactStreamingProfile when explicitly disabled", func() {
				nodeClass.Spec.ArtifactStreaming = &v1beta1.ArtifactStreaming{
					Enabled: lo.ToPtr(false),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.Kubernetes).ToNot(BeNil())
				Expect(aksMachine.Properties.Kubernetes.ArtifactStreamingProfile).To(BeNil())
			})

			It("should not set ArtifactStreamingProfile for ARM64 instance types even when enabled", func() {
				nodeClass.Spec.ArtifactStreaming = &v1beta1.ArtifactStreaming{
					Enabled: lo.ToPtr(true),
				}
				// ARM64 does not support artifact streaming; IsArtifactStreamingEnabled returns false for arm64.
				// Verify through the NodeClass API directly since the test environment may not have ARM64 instance types.
				Expect(nodeClass.IsArtifactStreamingEnabled("arm64")).To(BeFalse())
				Expect(nodeClass.IsArtifactStreamingEnabled("amd64")).To(BeTrue())
			})
		})

		Context("Create - LocalDNS", func() {

			It("should set LocalDNSProfile with mode Required", func() {
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode:             v1beta1.LocalDNSModeRequired,
					VnetDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationVnetDNS),
					KubeDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.LocalDNSProfile.Mode)).To(Equal(armcontainerservice.LocalDNSModeRequired))
				Expect(aksMachine.Properties.LocalDNSProfile.VnetDNSOverrides).To(HaveLen(2))
				Expect(aksMachine.Properties.LocalDNSProfile.KubeDNSOverrides).To(HaveLen(2))
			})

			It("should not set LocalDNSProfile when LocalDNS is nil", func() {
				nodeClass.Spec.LocalDNS = nil
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).To(BeNil())
			})

			It("should correctly convert override fields including durations", func() {
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode: v1beta1.LocalDNSModeRequired,
					VnetDNSOverrides: []v1beta1.LocalDNSZoneOverride{
						{
							Zone:               ".",
							ForwardDestination: v1beta1.LocalDNSForwardDestinationVnetDNS,
							QueryLogging:       v1beta1.LocalDNSQueryLoggingLog,
							Protocol:           v1beta1.LocalDNSProtocolForceTCP,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicyRoundRobin,
							MaxConcurrent:      lo.ToPtr(int32(50)),
							CacheDuration:      karpv1.MustParseNillableDuration("30s"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("60s"),
							ServeStale:         v1beta1.LocalDNSServeStaleImmediate,
						},
						{
							Zone:               "cluster.local",
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							QueryLogging:       v1beta1.LocalDNSQueryLoggingLog,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(10)),
							CacheDuration:      karpv1.MustParseNillableDuration("10s"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("5s"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
					},
					KubeDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())

				vnetOverride := aksMachine.Properties.LocalDNSProfile.VnetDNSOverrides["."]
				Expect(vnetOverride).ToNot(BeNil())
				Expect(lo.FromPtr(vnetOverride.ForwardDestination)).To(Equal(armcontainerservice.LocalDNSForwardDestinationVnetDNS))
				Expect(lo.FromPtr(vnetOverride.QueryLogging)).To(Equal(armcontainerservice.LocalDNSQueryLoggingLog))
				Expect(lo.FromPtr(vnetOverride.Protocol)).To(Equal(armcontainerservice.LocalDNSProtocolForceTCP))
				Expect(lo.FromPtr(vnetOverride.ForwardPolicy)).To(Equal(armcontainerservice.LocalDNSForwardPolicyRoundRobin))
				Expect(lo.FromPtr(vnetOverride.MaxConcurrent)).To(Equal(int32(50)))
				Expect(lo.FromPtr(vnetOverride.CacheDurationInSeconds)).To(Equal(int32(30)))
				Expect(lo.FromPtr(vnetOverride.ServeStaleDurationInSeconds)).To(Equal(int32(60)))
				Expect(lo.FromPtr(vnetOverride.ServeStale)).To(Equal(armcontainerservice.LocalDNSServeStaleImmediate))
			})

			It("should set LocalDNSProfile with mode Disabled", func() {
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode:             v1beta1.LocalDNSModeDisabled,
					VnetDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationVnetDNS),
					KubeDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.LocalDNSProfile.Mode)).To(Equal(armcontainerservice.LocalDNSModeDisabled))
			})

			It("should rewrite Preferred to Required on the wire when Status.LocalDNSState=Enabled and the VM size clears the LocalDNS floor", func() {
				// Preferred is never sent downstream — Karpenter is the only kube-aware
				// resolver, so localdns.ResolveForWire rewrites Mode to the terminal
				// value implied by Status.LocalDNSState and the node's own VM size.
				// Enabled + a SKU above the floor => Required.
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D4s_v3"}})
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode:             v1beta1.LocalDNSModePreferred,
					VnetDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationVnetDNS),
					KubeDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
				}
				nodeClass.Status.LocalDNSState = lo.ToPtr(v1beta1.LocalDNSStateEnabled)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.LocalDNSProfile.Mode)).To(Equal(armcontainerservice.LocalDNSModeRequired))
			})

			It("should rewrite Preferred to Disabled on the wire when the VM size is below the LocalDNS floor", func() {
				// The other half of Preferred: a NodePool pinned to a sub-floor SKU
				// still provisions — the SKU is not filtered out — and the Machine goes
				// out with LocalDNS off. This is what "Preferred" means in AKS: the VM
				// SKU capacity check leaves LocalDNS disabled rather than blocking the
				// pool.
				coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      v1.LabelInstanceTypeStable,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{"Standard_D2s_v3"}})
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode:             v1beta1.LocalDNSModePreferred,
					VnetDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationVnetDNS),
					KubeDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
				}
				nodeClass.Status.LocalDNSState = lo.ToPtr(v1beta1.LocalDNSStateEnabled)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(lo.FromPtr(aksMachine.Properties.Hardware.VMSize)).To(Equal("Standard_D2s_v3"))
				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.LocalDNSProfile.Mode)).To(Equal(armcontainerservice.LocalDNSModeDisabled))
			})

			It("should rewrite Preferred to Disabled on the wire when Status.LocalDNSState is unset", func() {
				// Defense-in-depth: if Status hasn't been resolved yet, never pass
				// Preferred downstream — the downstream resolver cannot see cluster
				// gates and would re-decide incorrectly. Fall back to Disabled.
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode:             v1beta1.LocalDNSModePreferred,
					VnetDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationVnetDNS),
					KubeDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				// The status sub-reconciler resolves Preferred to Enabled in this
				// test env (no cluster conflicts). Wipe LocalDNSState back to nil
				// via a status Patch to drive the "Status not yet resolved"
				// branch of localdns.ResolveForWire. Re-fetch first because the
				// reconcile bumped the resource version.
				Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(nodeClass), nodeClass)).To(Succeed())
				stored := nodeClass.DeepCopy()
				nodeClass.Status.LocalDNSState = nil
				Expect(env.Client.Status().Patch(ctx, nodeClass, client.MergeFrom(stored))).To(Succeed())

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())
				Expect(lo.FromPtr(aksMachine.Properties.LocalDNSProfile.Mode)).To(Equal(armcontainerservice.LocalDNSModeDisabled))
			})

			It("should correctly convert KubeDNSOverrides field values", func() {
				nodeClass.Spec.LocalDNS = &v1beta1.LocalDNS{
					Mode:             v1beta1.LocalDNSModeRequired,
					VnetDNSOverrides: validLocalDNSOverridePair(v1beta1.LocalDNSForwardDestinationVnetDNS),
					KubeDNSOverrides: []v1beta1.LocalDNSZoneOverride{
						{
							Zone:               ".",
							ForwardDestination: v1beta1.LocalDNSForwardDestinationClusterCoreDNS,
							QueryLogging:       v1beta1.LocalDNSQueryLoggingLog,
							Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
							ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
							MaxConcurrent:      lo.ToPtr(int32(25)),
							CacheDuration:      karpv1.MustParseNillableDuration("15s"),
							ServeStaleDuration: karpv1.MustParseNillableDuration("45s"),
							ServeStale:         v1beta1.LocalDNSServeStaleVerify,
						},
						validLocalDNSZoneOverride("cluster.local", v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
					},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)

				pod := coretest.UnschedulablePod(coretest.PodOptions{})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				ExpectScheduled(ctx, env.Client, pod)

				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				createInput := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop()
				aksMachine := createInput.AKSMachine

				Expect(aksMachine.Properties.LocalDNSProfile).ToNot(BeNil())
				Expect(aksMachine.Properties.LocalDNSProfile.KubeDNSOverrides).To(HaveLen(2))

				kubeOverride := aksMachine.Properties.LocalDNSProfile.KubeDNSOverrides["."]
				Expect(kubeOverride).ToNot(BeNil())
				Expect(lo.FromPtr(kubeOverride.ForwardDestination)).To(Equal(armcontainerservice.LocalDNSForwardDestinationClusterCoreDNS))
				Expect(lo.FromPtr(kubeOverride.QueryLogging)).To(Equal(armcontainerservice.LocalDNSQueryLoggingLog))
				Expect(lo.FromPtr(kubeOverride.Protocol)).To(Equal(armcontainerservice.LocalDNSProtocolPreferUDP))
				Expect(lo.FromPtr(kubeOverride.ForwardPolicy)).To(Equal(armcontainerservice.LocalDNSForwardPolicySequential))
				Expect(lo.FromPtr(kubeOverride.MaxConcurrent)).To(Equal(int32(25)))
				Expect(lo.FromPtr(kubeOverride.CacheDurationInSeconds)).To(Equal(int32(15)))
				Expect(lo.FromPtr(kubeOverride.ServeStaleDurationInSeconds)).To(Equal(int32(45)))
				Expect(lo.FromPtr(kubeOverride.ServeStale)).To(Equal(armcontainerservice.LocalDNSServeStaleVerify))
			})
		})

		Context("Flex", func() {
			BeforeEach(func() {
				testOptions.ProvisionMode = consts.ProvisionModeAKSMachineAPI
				azureEnv.Reset(ctx)
				azureEnv = test.NewEnvironment(ctx, env)
				cloudProvider = New(azureEnv.InstanceTypesProvider, azureEnv.VMInstanceProvider, azureEnv.AKSMachineProvider, recorder, env.Client, azureEnv.ImageProvider, azureEnv.InstanceTypeStore, coreoptions.FromContext(ctx).LegacyNodeRepair)
				cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
				coreProvisioner = provisioning.NewProvisioner(env.Client, recorder, cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client))
				statusController = status.NewController(env.Client, azureEnv.SubscriptionID, fake.Region, azureEnv.KubernetesVersionProvider, azureEnv.ImageProvider, env.KubernetesInterface, env.KubernetesInterface, azureEnv.DynamicInterface, azureEnv.SubnetsAPI, azureEnv.DiskEncryptionSetsAPI, testOptions.ParsedDiskEncryptionSetID, testOptions.NetworkPolicy, testOptions.NetworkPlugin,
					azureEnv.CapacityReservationGroupsAPI, azureEnv.CapacityReservationsAPI, azureEnv.InstanceTypesProvider, azureEnv.UnavailableOfferingsCache, testOptions.SystemNamespace)
			})

			DescribeTable("should provision a pod on a Flex machine", func(skuName, skuSize string) {
				// D16 is an alternative candidate, but this small pod is expected to use D8.
				for _, vcpus := range []int{8, 16} {
					azureEnv.SKUsAPI.AdditionalSKUs = append(azureEnv.SKUsAPI.AdditionalSKUs, compute.ResourceSku{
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
				Expect(azureEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())

				nodeClass.Spec.OSDiskType = lo.ToPtr(v1beta1.OSDiskTypeManaged)
				coretest.ReplaceRequirements(nodePool,
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: v1beta1.LabelSKUSeries, Operator: v1.NodeSelectorOpIn, Values: []string{"D_" + skuSize},
					},
					karpv1.NodeSelectorRequirementWithMinValues{
						Key: karpv1.CapacityTypeLabelKey, Operator: v1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand},
					},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, statusController, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{ResourceRequirements: v1.ResourceRequirements{
					Requests: v1.ResourceList{
						v1.ResourceCPU:    resource.MustParse("1"),
						v1.ResourceMemory: resource.MustParse("1Gi"),
					},
				}})
				ExpectProvisionedAndWaitForPromises(ctx, env.Client, cluster, cloudProvider, coreProvisioner, azureEnv, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[v1.LabelInstanceTypeStable]).To(Equal(skuName))

				nodeClaims := ExpectNodeClaims(ctx, env.Client)
				Expect(nodeClaims).To(HaveLen(1))
				Expect(nodeClaims[0].Labels[v1.LabelInstanceTypeStable]).To(Equal(skuName))
				Expect(azureEnv.VirtualMachinesAPI.VirtualMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(BeZero())
				Expect(azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Len()).To(Equal(1))
				machine := azureEnv.AKSMachinesAPI.AKSMachineCreateOrUpdateBehavior.CalledWithInput.Pop().AKSMachine
				Expect(lo.FromPtr(machine.Properties.Hardware.VMSize)).To(Equal(skuName))
			},
				Entry("Flex", "D8_Flex", "Flex"),
				Entry("Flex Prime", "D8_Flex_Prime", "Flex_Prime"),
			)
		})
	})
})

// validLocalDNSOverridePair returns a minimal valid pair of LocalDNSZoneOverrides
// for "." and "cluster.local" zones (both required by CRD validation).
func validLocalDNSOverridePair(rootForwardDest v1beta1.LocalDNSForwardDestination) []v1beta1.LocalDNSZoneOverride {
	return []v1beta1.LocalDNSZoneOverride{
		validLocalDNSZoneOverride(".", rootForwardDest),
		validLocalDNSZoneOverride("cluster.local", v1beta1.LocalDNSForwardDestinationClusterCoreDNS),
	}
}

func validLocalDNSZoneOverride(zone string, forwardDest v1beta1.LocalDNSForwardDestination) v1beta1.LocalDNSZoneOverride {
	return v1beta1.LocalDNSZoneOverride{
		Zone:               zone,
		ForwardDestination: forwardDest,
		QueryLogging:       v1beta1.LocalDNSQueryLoggingLog,
		Protocol:           v1beta1.LocalDNSProtocolPreferUDP,
		ForwardPolicy:      v1beta1.LocalDNSForwardPolicySequential,
		MaxConcurrent:      lo.ToPtr(int32(10)),
		CacheDuration:      karpv1.MustParseNillableDuration("30s"),
		ServeStaleDuration: karpv1.MustParseNillableDuration("30s"),
		ServeStale:         v1beta1.LocalDNSServeStaleDisable,
	}
}
