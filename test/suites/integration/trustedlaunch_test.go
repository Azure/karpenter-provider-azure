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

package integration_test

import (
	"os"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	armcontainerservice "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
	"github.com/Azure/karpenter-provider-azure/pkg/utils"
	"github.com/blang/semver/v4"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Trusted Launch", func() {
	It("should provision AzureContainerLinux with explicit vTPM and Secure Boot", Label("CVM-Control"), func() {
		if !env.IsAKSMachineAPIMode() || env.InClusterController {
			Skip("AzureContainerLinux requires Machine API provisioning with managed SIG access")
		}
		nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
		nodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
		// Keep the default ordinary D-family pool and leave confidentialVM unset.

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)
		env.EventuallyExpectHealthyDeployment(deployment)
		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelOSSKU, v1beta1.OSSKUAzureContainerLinux))

		vm := env.GetVM(node.Name)
		Expect(vm.Properties).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
		Expect(strings.ToLower(lo.FromPtr(vm.Properties.StorageProfile.ImageReference.ID))).To(ContainSubstring("/images/aclgen2tl/versions/"))
		Expect(vm.Properties.SecurityProfile).ToNot(BeNil())
		Expect(vm.Properties.SecurityProfile.SecurityType).To(Equal(lo.ToPtr(armcompute.SecurityTypesTrustedLaunch)))
		Expect(vm.Properties.SecurityProfile.UefiSettings).ToNot(BeNil())
		Expect(vm.Properties.SecurityProfile.UefiSettings.VTpmEnabled).To(Equal(lo.ToPtr(true)))
		Expect(vm.Properties.SecurityProfile.UefiSettings.SecureBootEnabled).To(Equal(lo.ToPtr(true)))
	})

	DescribeTable("should provision AzureContainerLinux ConfidentialVM", Label("ACL-CVM"), func(fipsMode v1beta1.FIPSMode, imageDefinition, diskMode, skuEnv string) {
		if os.Getenv("RUN_ACL_CVM") != "true" {
			Skip("set RUN_ACL_CVM=true to opt in to ACL SNP provisioning (label ACL-CVM)")
		}
		if !env.IsAKSMachineAPIMode() || env.InClusterController {
			Skip("AzureContainerLinux requires Machine API provisioning with managed SIG access")
		}
		sku := strings.TrimSpace(os.Getenv(skuEnv))
		Expect(sku).ToNot(BeEmpty(), "set %s to a regionally available SNP SKU; see test/README.md", skuEnv)
		nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
		nodeClass.Spec.FIPSMode = lo.ToPtr(fipsMode)
		nodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
		nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
		nodeClass.Spec.OSDiskType = nil
		nodeClass.Spec.OSDiskSizeGB = nil
		if diskMode == "Managed" {
			nodeClass.Spec.OSDiskType = lo.ToPtr(v1beta1.OSDiskTypeManaged)
		}
		coretest.ReplaceRequirements(nodePool,
			karpv1.NodeSelectorRequirementWithMinValues{Key: v1beta1.LabelSKUFamily, Operator: corev1.NodeSelectorOpExists},
			karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{sku}},
			karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
		)

		deployment := coretest.Deployment(coretest.DeploymentOptions{
			Replicas: 1, PodOptions: coretest.PodOptions{NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
		})
		env.ExpectCreated(nodeClass, nodePool, deployment)
		pods := env.EventuallyExpectHealthyDeployment(deployment)
		env.EventuallyExpectInitializedNodeCount("==", 1)
		node := env.GetNode(pods[0].Spec.NodeName)
		Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelOSSKU, v1beta1.OSSKUAzureContainerLinux))
		Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelArchStable, karpv1.ArchitectureAmd64))
		Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, sku))

		vm := env.GetVM(node.Name)
		Expect(vm.Properties).ToNot(BeNil())
		Expect(vm.Properties.HardwareProfile).ToNot(BeNil())
		Expect(string(lo.FromPtr(vm.Properties.HardwareProfile.VMSize))).To(Equal(sku))
		Expect(vm.Properties.SecurityProfile).ToNot(BeNil())
		Expect(vm.Properties.SecurityProfile.SecurityType).To(Equal(lo.ToPtr(armcompute.SecurityTypesConfidentialVM)))
		Expect(vm.Properties.SecurityProfile.UefiSettings).ToNot(BeNil())
		Expect(vm.Properties.SecurityProfile.UefiSettings.VTpmEnabled).To(Equal(lo.ToPtr(true)))
		Expect(vm.Properties.SecurityProfile.UefiSettings.SecureBootEnabled).To(Equal(lo.ToPtr(true)))
		Expect(vm.Properties.StorageProfile).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
		// Require a SIG ID and the exact definition, not just a matching CVM/FIPS substring.
		imageID := strings.ToLower(lo.FromPtr(vm.Properties.StorageProfile.ImageReference.ID))
		Expect(imageID).To(HavePrefix("/subscriptions/"))
		Expect(imageID).To(ContainSubstring("/providers/microsoft.compute/galleries/"))
		Expect(imageID).To(ContainSubstring("/images/" + strings.ToLower(imageDefinition) + "/versions/"))
		Expect(vm.Properties.StorageProfile.OSDisk).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.ManagedDisk).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.ManagedDisk.SecurityProfile).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.ManagedDisk.SecurityProfile.SecurityEncryptionType).To(Equal(lo.ToPtr(armcompute.SecurityEncryptionTypesVMGuestStateOnly)))
		diffDisk := vm.Properties.StorageProfile.OSDisk.DiffDiskSettings
		switch diskMode {
		case "Managed":
			Expect(diffDisk).To(BeNil(), "explicit Managed must not use an ephemeral OS disk")
		case "Ephemeral":
			// The API only exposes Managed or auto; this case must not silently fall back.
			Expect(diffDisk).ToNot(BeNil(), "selected SKU must support an ACL ephemeral OS disk")
			Expect(diffDisk.Option).To(Equal(lo.ToPtr(armcompute.DiffDiskOptionsLocal)))
		case "Auto":
			if diffDisk != nil {
				Expect(diffDisk.Option).To(Equal(lo.ToPtr(armcompute.DiffDiskOptionsLocal)))
			}
			AddReportEntry("Auto OS disk", lo.Ternary(diffDisk != nil, "Ephemeral", "Managed"))
		}

		if fipsMode == v1beta1.FIPSModeFIPS {
			// A regular container shares the CVM guest kernel; inspect its runtime FIPS state.
			probe := env.Pod(coretest.PodOptions{
				Image:        "mcr.microsoft.com/azurelinux/busybox:1.36",
				Command:      []string{"sh", "-c", "cat /proc/sys/crypto/fips_enabled && sleep 300"},
				NodeSelector: map[string]string{corev1.LabelHostname: node.Name},
			})
			env.ExpectCreated(probe)
			env.EventuallyExpectHealthy(probe)
			Expect(strings.TrimSpace(env.EventuallyGetPodLogs(probe))).To(Equal("1"), "CVM guest kernel must have FIPS enabled")
		}
	},
		Entry("managed SNP amd64", Label("ACL-CVM-Managed"), v1beta1.FIPSModeDisabled, "aclgen2CVM", "Managed", "ACL_CVM_SKU"),
		Entry("managed FIPS SNP amd64", Label("ACL-CVM-Managed", "ACL-FIPS-CVM"), v1beta1.FIPSModeFIPS, "aclgen2fipsCVM", "Managed", "ACL_CVM_SKU"),
		Entry("auto SNP amd64", Label("ACL-CVM-Auto"), v1beta1.FIPSModeDisabled, "aclgen2CVM", "Auto", "ACL_CVM_SKU"),
		Entry("auto FIPS SNP amd64", Label("ACL-CVM-Auto", "ACL-FIPS-CVM"), v1beta1.FIPSModeFIPS, "aclgen2fipsCVM", "Auto", "ACL_CVM_SKU"),
		Entry("ephemeral SNP amd64 without managed fallback", Label("ACL-CVM-Ephemeral"), v1beta1.FIPSModeDisabled, "aclgen2CVM", "Ephemeral", "ACL_CVM_EPHEMERAL_SKU"),
		Entry("ephemeral FIPS SNP amd64 without managed fallback", Label("ACL-CVM-Ephemeral", "ACL-FIPS-CVM"), v1beta1.FIPSModeFIPS, "aclgen2fipsCVM", "Ephemeral", "ACL_CVM_EPHEMERAL_SKU"),
	)

	DescribeTable("should provision Ubuntu ConfidentialVM", Label("Ubuntu-CVM"), func(imageFamily, imageDefinition, skuEnv, optIn string, gpu, gpuWorkload, explicitFalse bool) {
		if os.Getenv(optIn) != "true" {
			Skip("set " + optIn + "=true to opt in; see test/README.md for prerequisites")
		}
		if !env.IsAKSMachineAPIMode() || env.InClusterController {
			Skip("Ubuntu CVM tests require NAP Machine API provisioning with managed SIG access")
		}
		if imageDefinition == "2004gen2CVMcontainerd" {
			serverVersion := lo.Must(env.KubeClient.Discovery().ServerVersion())
			if lo.Must(semver.ParseTolerant(serverVersion.GitVersion)).GTE(semver.MustParse("1.34.0")) {
				Skip("Ubuntu 20.04 CVM requires generic Ubuntu on Kubernetes < 1.34; there is no Ubuntu2004 NodeClass API")
			}
		}
		sku := strings.TrimSpace(os.Getenv(skuEnv))
		Expect(sku).ToNot(BeEmpty(), "set %s to an available compatible SNP SKU", skuEnv)
		nodeClass.Spec.ImageFamily = lo.ToPtr(imageFamily)
		nodeClass.Spec.FIPSMode = lo.ToPtr(v1beta1.FIPSModeDisabled)
		nodeClass.Spec.OSDiskType = lo.ToPtr(v1beta1.OSDiskTypeManaged)
		nodeClass.Spec.Security = &v1beta1.Security{ConfidentialVM: lo.ToPtr(true)}
		if explicitFalse {
			nodeClass.Spec.Security.TrustedLaunch = &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(false), SecureBoot: lo.ToPtr(false)}
		}
		if gpu {
			// Default/Driver installation is blocked for NCC; only test the None path.
			nodeClass.Spec.GPU = &v1beta1.GPU{Mode: lo.ToPtr(v1beta1.GPUModeNone)}
		}
		coretest.ReplaceRequirements(nodePool,
			karpv1.NodeSelectorRequirementWithMinValues{Key: v1beta1.LabelSKUFamily, Operator: corev1.NodeSelectorOpExists},
			karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{sku}},
			karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
		)
		deployment := coretest.Deployment(coretest.DeploymentOptions{
			Replicas: 1, PodOptions: coretest.PodOptions{NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
		})
		var probe *corev1.Pod
		if gpuWorkload {
			// GPU pressure must create the claim. A preinstalled external DaemonSet
			// supplies the CVM-compatible signed driver, runtime, and device plugin.
			probe = env.Pod(coretest.PodOptions{
				Image:         "nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda12.5.0",
				RestartPolicy: corev1.RestartPolicyNever,
				NodeSelector:  map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
					Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				},
			})
			env.ExpectCreated(probe, nodeClass, nodePool)
		} else {
			// CPU pressure proves provisioning only, not GPU execution or initialization.
			env.ExpectCreated(nodeClass, nodePool, deployment)
		}
		claim := env.EventuallyExpectRegisteredNodeClaimsForNodePoolWithTimeout(15*time.Minute, nodePool, 1)[0]
		if gpuWorkload {
			Expect(claim.Spec.Resources.Requests).To(HaveKey(corev1.ResourceName("nvidia.com/gpu")))
			gpuRequest := claim.Spec.Resources.Requests["nvidia.com/gpu"]
			Expect(gpuRequest.Cmp(resource.MustParse("1"))).To(BeZero())
		}
		node := &corev1.Node{}
		Eventually(func(g Gomega) {
			g.Expect(env.Client.Get(env, client.ObjectKey{Name: claim.Status.NodeName}, node)).To(Succeed())
			g.Expect(node.Status.Conditions).To(ContainElement(And(
				HaveField("Type", corev1.NodeReady), HaveField("Status", corev1.ConditionTrue),
			)))
		}).WithTimeout(15 * time.Minute).Should(Succeed())
		Expect(node.Labels).To(HaveKeyWithValue(v1beta1.AKSLabelOSSKU, v1beta1.OSSKUUbuntu))
		Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelArchStable, karpv1.ArchitectureAmd64))
		Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, sku))

		vm := env.GetVM(node.Name)
		Expect(vm.Properties).ToNot(BeNil())
		Expect(vm.Properties.HardwareProfile).ToNot(BeNil())
		Expect(string(lo.FromPtr(vm.Properties.HardwareProfile.VMSize))).To(Equal(sku))
		Expect(vm.Properties.SecurityProfile).ToNot(BeNil())
		Expect(vm.Properties.SecurityProfile.SecurityType).To(Equal(lo.ToPtr(armcompute.SecurityTypesConfidentialVM)))
		// CVM enforces UEFI even when the NodeClass Trusted Launch settings are false/unset.
		Expect(vm.Properties.SecurityProfile.UefiSettings).ToNot(BeNil())
		Expect(vm.Properties.SecurityProfile.UefiSettings.VTpmEnabled).To(Equal(lo.ToPtr(true)))
		Expect(vm.Properties.SecurityProfile.UefiSettings.SecureBootEnabled).To(Equal(lo.ToPtr(true)))
		Expect(vm.Properties.StorageProfile).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
		imageID := strings.ToLower(lo.FromPtr(vm.Properties.StorageProfile.ImageReference.ID))
		Expect(imageID).To(HavePrefix("/subscriptions/"))
		Expect(imageID).To(ContainSubstring("/providers/microsoft.compute/galleries/"))
		Expect(imageID).To(ContainSubstring("/images/" + strings.ToLower(imageDefinition) + "/versions/"))
		Expect(vm.Properties.StorageProfile.OSDisk).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.DiffDiskSettings).To(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.ManagedDisk).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.ManagedDisk.SecurityProfile).ToNot(BeNil())
		Expect(vm.Properties.StorageProfile.OSDisk.ManagedDisk.SecurityProfile.SecurityEncryptionType).To(Equal(lo.ToPtr(armcompute.SecurityEncryptionTypesVMGuestStateOnly)))
		if gpu {
			Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelSKUGPUCount, "1"))
			Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelSKUGPUManufacturer, "nvidia"))
			Expect(node.Labels).To(HaveKeyWithValue(v1beta1.LabelSKUGPUName, "H100"))
			Expect(claim.Annotations).To(HaveKey(v1beta1.AnnotationAKSMachineResourceID))
			machine := env.ExpectMachineByID(claim.Annotations[v1beta1.AnnotationAKSMachineResourceID])
			Expect(machine.Properties).ToNot(BeNil())
			Expect(machine.Properties.Hardware).ToNot(BeNil())
			Expect(machine.Properties.Hardware.GpuProfile).ToNot(BeNil())
			Expect(machine.Properties.Hardware.GpuProfile.Driver).To(Equal(lo.ToPtr(armcontainerservice.GPUDriverNone)))
			if nvidia := machine.Properties.Hardware.GpuProfile.Nvidia; nvidia != nil {
				Expect(nvidia.ManagementMode).ToNot(Equal(lo.ToPtr(armcontainerservice.ManagementModeManaged)))
			}
		}
		// Never patch GPU requests, bypass initialization, or install a driver here.
		if !gpuWorkload {
			pods := env.EventuallyExpectHealthyDeployment(deployment)
			Expect(pods[0].Spec.NodeName).To(Equal(node.Name))
			if !gpu {
				env.EventuallyExpectNodeClaimsReady(claim)
			}
		} else {
			Eventually(func(g Gomega) {
				g.Expect(env.Client.Get(env, client.ObjectKeyFromObject(node), node)).To(Succeed())
				g.Expect(node.Status.Allocatable).To(HaveKey(corev1.ResourceName("nvidia.com/gpu")))
				allocatable := node.Status.Allocatable["nvidia.com/gpu"]
				g.Expect(allocatable.Cmp(resource.MustParse("1"))).To(BeZero())
				g.Expect(env.Client.Get(env, client.ObjectKeyFromObject(probe), probe)).To(Succeed())
				g.Expect(probe.Status.Phase).To(Equal(corev1.PodSucceeded))
			}).WithTimeout(15 * time.Minute).Should(Succeed())
			Expect(probe.Spec.NodeName).To(Equal(node.Name))
			Expect(env.EventuallyGetPodLogs(probe)).To(ContainSubstring("Test PASSED"))
			env.EventuallyExpectNodeClaimsReady(claim)
		}
	},
		Entry("CPU Ubuntu 20.04 UEFI unset", Label("Ubuntu-CVM-CPU"), v1beta1.UbuntuImageFamily, "2004gen2CVMcontainerd", "UBUNTU_CVM_SKU", "RUN_UBUNTU_CVM", false, false, false),
		Entry("CPU Ubuntu 20.04 UEFI false", Label("Ubuntu-CVM-CPU"), v1beta1.UbuntuImageFamily, "2004gen2CVMcontainerd", "UBUNTU_CVM_SKU", "RUN_UBUNTU_CVM", false, false, true),
		Entry("CPU Ubuntu 24.04 UEFI unset", Label("Ubuntu-CVM-CPU"), v1beta1.Ubuntu2404ImageFamily, "2404gen2CVMcontainerd", "UBUNTU_CVM_SKU", "RUN_UBUNTU_CVM", false, false, false),
		Entry("CPU Ubuntu 24.04 UEFI false", Label("Ubuntu-CVM-CPU"), v1beta1.Ubuntu2404ImageFamily, "2404gen2CVMcontainerd", "UBUNTU_CVM_SKU", "RUN_UBUNTU_CVM", false, false, true),
		Entry("NCC H100 None provisioning only UEFI unset", Label("Ubuntu-CVM-GPU"), v1beta1.Ubuntu2404ImageFamily, "2404gen2CVMcontainerd", "UBUNTU_CVM_GPU_SKU", "RUN_UBUNTU_CVM_GPU", true, false, false),
		Entry("NCC H100 None provisioning only UEFI false", Label("Ubuntu-CVM-GPU"), v1beta1.Ubuntu2404ImageFamily, "2404gen2CVMcontainerd", "UBUNTU_CVM_GPU_SKU", "RUN_UBUNTU_CVM_GPU", true, false, true),
		Entry("NCC H100 None CUDA workload with BYO driver UEFI unset", Label("Ubuntu-CVM-GPU-BYO"), v1beta1.Ubuntu2404ImageFamily, "2404gen2CVMcontainerd", "UBUNTU_CVM_GPU_SKU", "RUN_UBUNTU_CVM_GPU_BYO", true, true, false),
		Entry("NCC H100 None CUDA workload with BYO driver UEFI false", Label("Ubuntu-CVM-GPU-BYO"), v1beta1.Ubuntu2404ImageFamily, "2404gen2CVMcontainerd", "UBUNTU_CVM_GPU_SKU", "RUN_UBUNTU_CVM_GPU_BYO", true, true, true),
	)

	It("should enable vTPM and Secure Boot when explicitly enabled for Ubuntu", func() {
		enabled := true
		imageFamily := v1beta1.UbuntuImageFamily
		nodeClass.Spec.ImageFamily = &imageFamily
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &enabled,
				SecureBoot: &enabled,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should enable vTPM and Secure Boot when explicitly enabled for Linux", func() {
		enabled := true
		imageFamily := v1beta1.AzureLinuxImageFamily
		nodeClass.Spec.ImageFamily = &imageFamily
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &enabled,
				SecureBoot: &enabled,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should enable vTPM and Secure Boot when explicitly enabled for Ubuntu 2204", func() {
		enabled := true
		imageFamily := v1beta1.Ubuntu2204ImageFamily
		nodeClass.Spec.ImageFamily = &imageFamily
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &enabled,
				SecureBoot: &enabled,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should enable vTPM and Secure Boot when explicitly enabled for Ubuntu 2404", func() {
		enabled := true
		imageFamily := v1beta1.Ubuntu2404ImageFamily
		nodeClass.Spec.ImageFamily = &imageFamily
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &enabled,
				SecureBoot: &enabled,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should enable vTPM when enabled but not Secure Boot", func() {
		vtpm := true
		secureBoot := false
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &vtpm,
				SecureBoot: &secureBoot,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should enable Secure Boot when enabled but not vTPM", func() {
		vtpm := false
		secureBoot := true
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &vtpm,
				SecureBoot: &secureBoot,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should not enable vTPM or Secure Boot when not enabled", func() {
		disabled := false
		nodeClass.Spec.Security = &v1beta1.Security{
			TrustedLaunch: &v1beta1.TrustedLaunch{
				VTPM:       &disabled,
				SecureBoot: &disabled,
			},
		}

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)
		env.EventuallyExpectHealthyDeployment(deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})

	It("should not enable vTPM or Secure Boot when security is not specified", Label("CVM-Control"), func() {
		nodeClass.Spec.Security = nil

		deployment := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1})
		env.ExpectCreated(nodeClass, nodePool, deployment)

		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		verifyTrustedLaunchSettings(nodeClass, node)
	})
})

func verifyTrustedLaunchSettings(nodeClass *v1beta1.AKSNodeClass, node *corev1.Node) {
	vm := env.GetVM(node.Name)
	Expect(vm.Properties).ToNot(BeNil())

	var uefiSettings *armcompute.UefiSettings
	if vm.Properties.SecurityProfile != nil {
		uefiSettings = vm.Properties.SecurityProfile.UefiSettings
	}

	if !nodeClass.IsTrustedLaunchEnabled() {
		expectTrustedLaunchDisabled(vm, uefiSettings)
		return
	}

	Expect(vm.Properties.SecurityProfile).ToNot(BeNil())
	Expect(vm.Properties.SecurityProfile.SecurityType).ToNot(BeNil())
	Expect(*vm.Properties.SecurityProfile.SecurityType).To(Equal(armcompute.SecurityTypesTrustedLaunch))

	Expect(vm.Properties.StorageProfile).ToNot(BeNil())
	Expect(vm.Properties.StorageProfile.ImageReference).ToNot(BeNil())
	Expect(strings.ToLower(utils.ImageReferenceToString(vm.Properties.StorageProfile.ImageReference))).To(ContainSubstring("tl"))

	if nodeClass.IsVTPMEnabled() {
		Expect(uefiSettings).ToNot(BeNil())
		Expect(uefiSettings.VTpmEnabled).ToNot(BeNil())
		Expect(*uefiSettings.VTpmEnabled).To(BeTrue())
	} else if uefiSettings != nil && uefiSettings.VTpmEnabled != nil {
		Expect(*uefiSettings.VTpmEnabled).To(BeFalse())
	}

	if nodeClass.IsSecureBootEnabled() {
		Expect(uefiSettings).ToNot(BeNil())
		Expect(uefiSettings.SecureBootEnabled).ToNot(BeNil())
		Expect(*uefiSettings.SecureBootEnabled).To(BeTrue())
	} else if uefiSettings != nil && uefiSettings.SecureBootEnabled != nil {
		Expect(*uefiSettings.SecureBootEnabled).To(BeFalse())
	}
}

func expectTrustedLaunchDisabled(vm armcompute.VirtualMachine, uefiSettings *armcompute.UefiSettings) {
	if uefiSettings != nil && uefiSettings.VTpmEnabled != nil {
		Expect(*uefiSettings.VTpmEnabled).To(BeFalse())
	}
	if uefiSettings != nil && uefiSettings.SecureBootEnabled != nil {
		Expect(*uefiSettings.SecureBootEnabled).To(BeFalse())
	}
	if vm.Properties.SecurityProfile != nil && vm.Properties.SecurityProfile.SecurityType != nil {
		Expect(*vm.Properties.SecurityProfile.SecurityType).ToNot(Equal(armcompute.SecurityTypesTrustedLaunch))
		Expect(*vm.Properties.SecurityProfile.SecurityType).ToNot(Equal(armcompute.SecurityTypesConfidentialVM))
	}
	if vm.Properties.StorageProfile != nil && vm.Properties.StorageProfile.ImageReference != nil {
		Expect(strings.ToLower(utils.ImageReferenceToString(vm.Properties.StorageProfile.ImageReference))).ToNot(ContainSubstring("tl"))
	}
}
