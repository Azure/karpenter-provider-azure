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

package instancetype

import (
	"context"
	"fmt"
	"testing"

	//nolint:staticcheck // deprecated package used by skewer
	"github.com/Azure/azure-sdk-for-go/services/compute/mgmt/2022-08-01/compute"
	"github.com/Azure/skewer"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/karpenter/pkg/utils/resources"

	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
)

func TestKubeReservedResources(t *testing.T) {
	tests := []struct {
		name      string
		maxPods   int32
		memoryMiB int64
		wantMiB   int64
	}{
		{name: "30 pods", maxPods: 30, memoryMiB: 64 * 1024, wantMiB: 650},
		{name: "110 pods", maxPods: 110, memoryMiB: 64 * 1024, wantMiB: 2250},
		{name: "250 pods", maxPods: 250, memoryMiB: 192 * 1024, wantMiB: 5050},
		{name: "4 GiB cap", maxPods: 250, memoryMiB: 4 * 1024, wantMiB: 1024},
		{name: "8 GiB cap", maxPods: 110, memoryMiB: 8 * 1024, wantMiB: 2048},
		{name: "below cap boundary", maxPods: 30, memoryMiB: 2599, wantMiB: 649},
		{name: "at cap boundary", maxPods: 30, memoryMiB: 2600, wantMiB: 650},
		{name: "above cap boundary", maxPods: 30, memoryMiB: 2601, wantMiB: 650},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			reserved := KubeReservedResources(2, test.memoryMiB, test.maxPods, false, nil)
			g.Expect(reserved.Memory().Value()).To(Equal(test.wantMiB * bytesPerMiB))
			g.Expect(reserved.Cpu().MilliValue()).To(Equal(int64(100)))
		})
	}
}

func TestInstanceTypeMemoryReservations(t *testing.T) {
	// Synthetic 10-CPU/42-GiB pods plus 1 CPU/3 GiB of per-node overhead.
	requestsFor := func(pods int64) corev1.ResourceList {
		return corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewQuantity(10*pods+1, resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity((42*pods+3)*1024*bytesPerMiB, resource.BinarySI),
		}
	}
	tests := []struct {
		name                string
		provisionMode       string
		vcpus               int64
		memoryGiB           int64
		enableNodeHardening bool
		wantCapacityBytes   int64
		wantCPUMilli        int64
		wantKubeMiB         int64
		wantSystemMiB       int64
		wantEvictionMiB     int64
		wantMaxPods         int64
	}{
		{name: "D16 scriptless", provisionMode: consts.ProvisionModeAKSScriptless, vcpus: 16, memoryGiB: 64, wantCapacityBytes: 63_565_515_980, wantCPUMilli: 260, wantKubeMiB: 5050, wantEvictionMiB: 100, wantMaxPods: 1},
		{name: "D32 bootstrap client", provisionMode: consts.ProvisionModeBootstrappingClient, vcpus: 32, memoryGiB: 128, wantCapacityBytes: 127_131_031_961, wantCPUMilli: 420, wantKubeMiB: 5050, wantEvictionMiB: 100, wantMaxPods: 2},
		{name: "D48 AKS machines", provisionMode: consts.ProvisionModeAKSMachineAPI, vcpus: 48, memoryGiB: 192, wantCapacityBytes: 190_696_547_942, wantCPUMilli: 580, wantKubeMiB: 5050, wantEvictionMiB: 100, wantMaxPods: 4},
		{name: "D64 batched AKS machines", provisionMode: consts.ProvisionModeAKSMachineAPIHeaderBatch, vcpus: 64, memoryGiB: 256, wantCapacityBytes: 254_262_063_923, wantCPUMilli: 740, wantKubeMiB: 5050, wantEvictionMiB: 100, wantMaxPods: 5},
		{name: "D96 scriptless", provisionMode: consts.ProvisionModeAKSScriptless, vcpus: 96, memoryGiB: 384, wantCapacityBytes: 381_393_095_884, wantCPUMilli: 1060, wantKubeMiB: 5050, wantEvictionMiB: 100, wantMaxPods: 8},
		{name: "hardened scriptless", provisionMode: consts.ProvisionModeAKSScriptless, vcpus: 48, memoryGiB: 192, enableNodeHardening: true, wantCapacityBytes: 190_696_547_942, wantCPUMilli: 580, wantKubeMiB: 3600, wantSystemMiB: 400, wantEvictionMiB: 512, wantMaxPods: 4},
		{name: "hardened AKS machines", provisionMode: consts.ProvisionModeAKSMachineAPI, vcpus: 48, memoryGiB: 192, enableNodeHardening: true, wantCapacityBytes: 190_696_547_942, wantCPUMilli: 580, wantKubeMiB: 3600, wantSystemMiB: 400, wantEvictionMiB: 512, wantMaxPods: 4},
		{name: "hardened batched AKS machines", provisionMode: consts.ProvisionModeAKSMachineAPIHeaderBatch, vcpus: 48, memoryGiB: 192, enableNodeHardening: true, wantCapacityBytes: 190_696_547_942, wantCPUMilli: 580, wantKubeMiB: 3600, wantSystemMiB: 400, wantEvictionMiB: 512, wantMaxPods: 4},
		{name: "bootstrap client does not apply hardening", provisionMode: consts.ProvisionModeBootstrappingClient, vcpus: 48, memoryGiB: 192, enableNodeHardening: true, wantCapacityBytes: 190_696_547_942, wantCPUMilli: 580, wantKubeMiB: 5050, wantEvictionMiB: 100, wantMaxPods: 4},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			sku := skewer.SKU(compute.ResourceSku{
				Name: lo.ToPtr(fmt.Sprintf("Standard_D%das_v6", test.vcpus)),
				Size: lo.ToPtr(fmt.Sprintf("D%das_v6", test.vcpus)),
				Capabilities: &[]compute.ResourceSkuCapabilities{
					{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr(fmt.Sprint(test.vcpus))},
					{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr(fmt.Sprint(test.memoryGiB))},
				},
			})
			vmsize := lo.Must(sku.GetVMSize())
			ctx := options.ToContext(context.Background(), &options.Options{
				ProvisionMode:           test.provisionMode,
				EnableNodeHardening:     test.enableNodeHardening,
				NetworkPlugin:           consts.NetworkPluginAzure,
				VMMemoryOverheadPercent: 0.075,
			})
			instanceType := newInstanceType(ctx, &sku, vmsize, "westus3", nil, &instanceTypeParameters{
				ImageFamily:  v1beta1.Ubuntu2204ImageFamily,
				OSDiskSizeGB: lo.ToPtr[int32](128),
				MaxPods:      250,
			}, "x64")
			g.Expect(instanceType.Capacity.Memory().Value()).To(Equal(test.wantCapacityBytes))
			g.Expect(instanceType.Overhead.KubeReserved.Cpu().MilliValue()).To(Equal(test.wantCPUMilli))
			g.Expect(instanceType.Overhead.KubeReserved.Memory().Value()).To(Equal(test.wantKubeMiB * bytesPerMiB))
			g.Expect(instanceType.Overhead.SystemReserved.Memory().Value()).To(Equal(test.wantSystemMiB * bytesPerMiB))
			g.Expect(instanceType.Overhead.EvictionThreshold.Memory().Value()).To(Equal(test.wantEvictionMiB * bytesPerMiB))
			g.Expect(instanceType.Overhead.EvictionThreshold.StorageEphemeral().Value()).To(Equal(int64(12_800_000_190)))
			g.Expect(resources.Fits(requestsFor(4), instanceType.Allocatable())).To(Equal(test.wantMaxPods >= 4))
			g.Expect(resources.Fits(requestsFor(test.wantMaxPods), instanceType.Allocatable())).To(BeTrue())
			g.Expect(resources.Fits(requestsFor(test.wantMaxPods+1), instanceType.Allocatable())).To(BeFalse())
		})
	}
}

func TestNodeHardeningMemoryValidation(t *testing.T) {
	for _, test := range []struct {
		name        string
		memoryGiB   string
		imageFamily string
		enabled     bool
		wantReason  string
	}{
		{name: "2 GiB", memoryGiB: "2", enabled: true, wantReason: `instance type "Standard_Test" has 2 GiB`},
		{name: "4 GiB", memoryGiB: "4", enabled: true, wantReason: `instance type "Standard_Test" has 4 GiB`},
		{name: "7 GiB", memoryGiB: "7", enabled: true, wantReason: `instance type "Standard_Test" has 7 GiB`},
		{name: "just below 8 GiB", memoryGiB: "7.999", enabled: true, wantReason: `instance type "Standard_Test" has 7.999 GiB`},
		{name: "exactly 8 GiB", memoryGiB: "8", enabled: true},
		{name: "16 GiB", memoryGiB: "16", enabled: true},
		{name: "missing memory", enabled: true, wantReason: "reading memory for node hardening"},
		{name: "invalid memory", memoryGiB: "invalid", enabled: true, wantReason: "reading memory for node hardening"},
		{name: "hardening disabled", memoryGiB: "4"},
		{name: "Windows is unchanged", memoryGiB: "4", imageFamily: v1beta1.Windows2022ImageFamily, enabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			sku := skewer.SKU(compute.ResourceSku{
				Name: lo.ToPtr("Standard_Test"),
				Capabilities: &[]compute.ResourceSkuCapabilities{
					{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr(test.memoryGiB)},
				},
			})
			imageFamily := test.imageFamily
			if imageFamily == "" {
				imageFamily = v1beta1.Ubuntu2204ImageFamily
			}
			err := validateNodeHardeningMemory(&sku, &instanceTypeParameters{
				ImageFamily:          imageFamily,
				NodeHardeningEnabled: test.enabled,
			})
			if test.wantReason == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(test.wantReason)))
				if test.memoryGiB != "" && test.memoryGiB != "invalid" {
					g.Expect(err).To(MatchError(ContainSubstring("node hardening requires at least 8 GiB of memory")))
				}
			}
		})
	}
}

func TestInstanceTypeLocalDNSReservations(t *testing.T) {
	tests := []struct {
		name            string
		vcpus           int64
		memoryMiB       int64
		localDNSEnabled bool
		wantMemoryMiB   int64
	}{
		{name: "LocalDNS disabled", vcpus: 4, memoryMiB: 16 * 1024, wantMemoryMiB: 400},
		{name: "LocalDNS enabled at SKU floor", vcpus: 4, memoryMiB: 244, localDNSEnabled: true, wantMemoryMiB: 500},
		{name: "LocalDNS enabled below CPU floor", vcpus: 2, memoryMiB: 16 * 1024, localDNSEnabled: true, wantMemoryMiB: 400},
		{name: "LocalDNS enabled below memory floor", vcpus: 4, memoryMiB: 243, localDNSEnabled: true, wantMemoryMiB: 400},
	}
	for _, provisionMode := range []string{consts.ProvisionModeAKSScriptless, consts.ProvisionModeAKSMachineAPI, consts.ProvisionModeAKSMachineAPIHeaderBatch} {
		for _, test := range tests {
			t.Run(provisionMode+"/"+test.name, func(t *testing.T) {
				g := NewWithT(t)
				sku := skewer.SKU(compute.ResourceSku{
					Name: lo.ToPtr(fmt.Sprintf("Standard_D%ds_v3", test.vcpus)),
					Size: lo.ToPtr(fmt.Sprintf("D%ds_v3", test.vcpus)),
					Capabilities: &[]compute.ResourceSkuCapabilities{
						{Name: lo.ToPtr("vCPUs"), Value: lo.ToPtr(fmt.Sprint(test.vcpus))},
						{Name: lo.ToPtr("MemoryGB"), Value: lo.ToPtr(fmt.Sprint(float64(test.memoryMiB) / 1024))},
					},
				})
				ctx := options.ToContext(context.Background(), &options.Options{
					ProvisionMode:       provisionMode,
					EnableNodeHardening: true,
				})
				instanceType := newInstanceType(ctx, &sku, lo.Must(sku.GetVMSize()), "westus3", nil, &instanceTypeParameters{
					ImageFamily:     v1beta1.Ubuntu2204ImageFamily,
					OSDiskSizeGB:    lo.ToPtr[int32](128),
					MaxPods:         30,
					LocalDNSEnabled: test.localDNSEnabled,
				}, "x64")
				g.Expect(instanceType.Overhead.SystemReserved.Memory().Value()).To(Equal(test.wantMemoryMiB * bytesPerMiB))
			})
		}
	}
}

// These cases mirror the hardened kube-reserved memory calculation in the AKS RP.
func TestKubeReservedResourcesHardeningParity(t *testing.T) {
	tests := []struct {
		name          string
		vcpus         int64
		memoryMiB     int64
		maxPods       int32
		wantCPUMilli  int64
		wantMemoryMiB int64
	}{
		{name: "7 GiB with 30 pods", vcpus: 4, memoryMiB: 7 * 1024, maxPods: 30, wantCPUMilli: 140, wantMemoryMiB: 700},
		{name: "8 GiB with 110 pods", vcpus: 2, memoryMiB: 8 * 1024, maxPods: 110, wantCPUMilli: 100, wantMemoryMiB: 1800},
		{name: "32 GiB with 110 pods", vcpus: 8, memoryMiB: 32 * 1024, maxPods: 110, wantCPUMilli: 180, wantMemoryMiB: 1800},
		{name: "64 GiB with 110 pods", vcpus: 8, memoryMiB: 64 * 1024, maxPods: 110, wantCPUMilli: 180, wantMemoryMiB: 1800},
		{name: "128 GiB with 250 pods", vcpus: 16, memoryMiB: 128 * 1024, maxPods: 250, wantCPUMilli: 260, wantMemoryMiB: 3600},
		{name: "4 GiB with 250 pods is not capped", vcpus: 2, memoryMiB: 4 * 1024, maxPods: 250, wantCPUMilli: 100, wantMemoryMiB: 3600},
		{name: "below rounding boundary", vcpus: 2, memoryMiB: 8 * 1024, maxPods: 99, wantCPUMilli: 100, wantMemoryMiB: 1600},
		{name: "at rounding boundary", vcpus: 2, memoryMiB: 8 * 1024, maxPods: 100, wantCPUMilli: 100, wantMemoryMiB: 1600},
		{name: "above rounding boundary", vcpus: 2, memoryMiB: 8 * 1024, maxPods: 101, wantCPUMilli: 100, wantMemoryMiB: 1700},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			resources := KubeReservedResources(test.vcpus, test.memoryMiB, test.maxPods, true, nil)
			cpu := resources[corev1.ResourceCPU]
			memory := resources[corev1.ResourceMemory]
			wantCPU := *resource.NewMilliQuantity(test.wantCPUMilli, resource.DecimalSI)
			wantMemory := *resource.NewQuantity(test.wantMemoryMiB*bytesPerMiB, resource.BinarySI)
			g.Expect(cpu.Cmp(wantCPU)).To(Equal(0))
			g.Expect(memory.Cmp(wantMemory)).To(Equal(0))
		})
	}
}

func TestKubeReservedResourcesOverrides(t *testing.T) {
	g := NewWithT(t)
	resources := KubeReservedResources(4, 8192, 110, true, map[string]string{
		"cpu":    "250m",
		"memory": "1024Mi",
		"pid":    "2000",
	})

	cpu := resources[corev1.ResourceCPU]
	memory := resources[corev1.ResourceMemory]
	g.Expect(cpu.String()).To(Equal("250m"))
	g.Expect(memory.String()).To(Equal("1Gi"))
	g.Expect(resources).ToNot(HaveKey(corev1.ResourceName("pid")))
}

func TestTypedSchedulingOverrides(t *testing.T) {
	g := NewWithT(t)
	g.Expect(KubeReservedOverrides(&v1beta1.KubeReserved{
		CPUMillicores: lo.ToPtr(int32(250)),
		MemoryMB:      lo.ToPtr(int32(1024)),
	})).To(Equal(map[string]string{"cpu": "250m", "memory": "1024Mi"}))
	g.Expect(evictionHardOverrides(&v1beta1.EvictionThreshold{
		MemoryAvailable:  lo.ToPtr("333Mi"),
		NodeFsAvailable:  lo.ToPtr("12%"),
		NodeFsInodesFree: lo.ToPtr("7%"),
	})).To(Equal(map[string]string{"memory.available": "333Mi", "nodefs.available": "12%"}))
	g.Expect(KubeReservedOverrides(nil)).To(BeNil())
	g.Expect(KubeReservedOverrides(&v1beta1.KubeReserved{})).To(BeNil())
	g.Expect(evictionHardOverrides(nil)).To(BeNil())
	g.Expect(evictionHardOverrides(&v1beta1.EvictionThreshold{})).To(BeNil())
}

// These cases mirror the hardened system-reserved calculation in the AKS RP.
func TestSystemReservedResourcesHardeningParity(t *testing.T) {
	tests := []struct {
		name            string
		localDNSEnabled bool
		gpuCount        int64
		wantMemoryMiB   int64
	}{
		{name: "without LocalDNS", wantMemoryMiB: 400},
		{name: "with LocalDNS", localDNSEnabled: true, wantMemoryMiB: 500},
		{name: "one managed GPU", gpuCount: 1, wantMemoryMiB: 976},
		{name: "eight managed GPUs", gpuCount: 8, wantMemoryMiB: 1232},
		{name: "one managed GPU with LocalDNS", localDNSEnabled: true, gpuCount: 1, wantMemoryMiB: 1076},
		{name: "eight managed GPUs with LocalDNS", localDNSEnabled: true, gpuCount: 8, wantMemoryMiB: 1332},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			resources := SystemReservedResources(test.localDNSEnabled, true, test.gpuCount)
			cpu := resources[corev1.ResourceCPU]
			memory := resources[corev1.ResourceMemory]
			ephemeralStorage := resources[corev1.ResourceEphemeralStorage]
			wantCPU := *resource.NewMilliQuantity(systemReservedCPUMillicores, resource.DecimalSI)
			wantMemory := *resource.NewQuantity(test.wantMemoryMiB*bytesPerMiB, resource.BinarySI)

			g.Expect(cpu.Cmp(wantCPU)).To(Equal(0))
			g.Expect(memory.Cmp(wantMemory)).To(Equal(0))
			g.Expect(ephemeralStorage.String()).To(Equal(systemReservedEphemeralStorage))
		})
	}
}

func TestManagedGPUSystemReservedMemoryMiB(t *testing.T) {
	g := NewWithT(t)
	g.Expect(managedGPUSystemReservedMemoryMiB(1)).To(Equal(int64(576)))
	g.Expect(managedGPUSystemReservedMemoryMiB(8)).To(Equal(int64(832)))
}

func TestManagedGPUCount(t *testing.T) {
	for _, test := range []struct {
		name      string
		skuName   string
		gpuCount  string
		gpuMode   v1beta1.GPUMode
		managed   bool
		wantCount int64
	}{
		{name: "unmanaged NVIDIA", skuName: "Standard_NC16as_T4_v3", gpuCount: "1", gpuMode: v1beta1.GPUModeDriver},
		{name: "managed NVIDIA", skuName: "Standard_NC16as_T4_v3", gpuCount: "1", gpuMode: v1beta1.GPUModeDriver, managed: true, wantCount: 1},
		{name: "eight managed NVIDIA GPUs", skuName: "Standard_ND96asr_v4", gpuCount: "8", gpuMode: v1beta1.GPUModeDriver, managed: true, wantCount: 8},
		{name: "driver disabled", skuName: "Standard_NC16as_T4_v3", gpuCount: "1", gpuMode: v1beta1.GPUModeNone, managed: true},
		{name: "non-GPU SKU", skuName: "Standard_D2s_v3", gpuMode: v1beta1.GPUModeDriver, managed: true},
		{name: "AMD GPU", skuName: "Standard_NV4ads_V710_v5", gpuCount: "1", gpuMode: v1beta1.GPUModeDriver, managed: true},
		{name: "missing GPU count", skuName: "Standard_NC16as_T4_v3", gpuMode: v1beta1.GPUModeDriver, managed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			sku := skewer.SKU(compute.ResourceSku{
				Name: lo.ToPtr(test.skuName),
				Capabilities: &[]compute.ResourceSkuCapabilities{
					{Name: lo.ToPtr("GPUs"), Value: lo.ToPtr(test.gpuCount)},
				},
			})
			g.Expect(managedGPUCount(&sku, test.gpuMode, test.managed)).To(Equal(test.wantCount))
		})
	}
}

func TestSystemReservedResourcesDisabledPreservesLegacyValues(t *testing.T) {
	g := NewWithT(t)
	resources := SystemReservedResources(true, false, 1)
	cpu, hasCPU := resources[corev1.ResourceCPU]
	memory, hasMemory := resources[corev1.ResourceMemory]
	g.Expect(resources).To(HaveLen(2))
	g.Expect(hasCPU).To(BeTrue())
	g.Expect(hasMemory).To(BeTrue())
	g.Expect(cpu.IsZero()).To(BeTrue())
	g.Expect(memory.IsZero()).To(BeTrue())
}

func TestEvictionMemoryLadder(t *testing.T) {
	tests := []struct {
		name        string
		memoryMiB   int64
		wantSoftMiB int64
		wantHardMiB int64
	}{
		{name: "zero memory", memoryMiB: 0, wantSoftMiB: 500, wantHardMiB: 250},
		{name: "exactly 8 GiB", memoryMiB: 8 * 1024, wantSoftMiB: 500, wantHardMiB: 250},
		{name: "just above 8 GiB", memoryMiB: 8*1024 + 1, wantSoftMiB: 750, wantHardMiB: 375},
		{name: "just below 32 GiB", memoryMiB: 32*1024 - 1, wantSoftMiB: 750, wantHardMiB: 375},
		{name: "exactly 32 GiB", memoryMiB: 32 * 1024, wantSoftMiB: 1024, wantHardMiB: 512},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			softMiB, hardMiB := evictionMemoryLadder(test.memoryMiB)
			g.Expect(softMiB).To(Equal(test.wantSoftMiB))
			g.Expect(hardMiB).To(Equal(test.wantHardMiB))
		})
	}
}

func TestEvictionThreshold(t *testing.T) {
	tests := []struct {
		name                string
		memoryMiB           int64
		enableNodeHardening bool
		want                string
	}{
		{name: "small hardened node", memoryMiB: 8 * 1024, enableNodeHardening: true, want: "250Mi"},
		{name: "medium hardened node", memoryMiB: 16 * 1024, enableNodeHardening: true, want: "375Mi"},
		{name: "large hardened node", memoryMiB: 32 * 1024, enableNodeHardening: true, want: "512Mi"},
		{name: "hardening disabled", memoryMiB: 32 * 1024, want: "100Mi"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			threshold := EvictionThreshold(test.memoryMiB, resource.MustParse("128G"), test.enableNodeHardening, nil)[corev1.ResourceMemory]
			g.Expect(threshold.String()).To(Equal(test.want))
		})
	}
}

func TestEvictionThresholdOverrides(t *testing.T) {
	g := NewWithT(t)

	absolute := EvictionThreshold(8192, resource.Quantity{}, true, map[string]string{MemoryAvailable: "333Mi"})[corev1.ResourceMemory]
	g.Expect(absolute.String()).To(Equal("333Mi"))

	percentage := EvictionThreshold(8192, resource.Quantity{}, true, map[string]string{MemoryAvailable: "5%"})[corev1.ResourceMemory]
	g.Expect(percentage.Value()).To(Equal(int64(429_496_736)))

	fractionalPercentage := EvictionThreshold(15*1024, resource.Quantity{}, true, map[string]string{MemoryAvailable: "1%"})[corev1.ResourceMemory]
	g.Expect(fractionalPercentage.Value()).To(Equal(int64(161_061_270)))

	for _, value := range []string{"-1%", "101%", "NaN%"} {
		threshold := EvictionThreshold(8192, resource.Quantity{}, true, map[string]string{MemoryAvailable: value})[corev1.ResourceMemory]
		g.Expect(threshold.String()).To(Equal("250Mi"))
	}

	// A nodefs.available override drives the modeled ephemeral-storage overhead
	// so it stays consistent with the kubelet eviction flag on the node.
	capacity := resource.MustParse("100Gi")
	nodefsPercent := EvictionThreshold(8192, capacity, true, map[string]string{NodeFSAvailable: "12%"})[corev1.ResourceEphemeralStorage]
	g.Expect(nodefsPercent.Value()).To(Equal(int64(float64(capacity.Value()) * float64(float32(12)/100))))
	fiveGi := resource.MustParse("5Gi")
	nodefsAbsolute := EvictionThreshold(8192, capacity, true, map[string]string{NodeFSAvailable: "5Gi"})[corev1.ResourceEphemeralStorage]
	g.Expect(nodefsAbsolute.Value()).To(Equal(fiveGi.Value()))
}

func TestEvictionThresholdEphemeralStorage(t *testing.T) {
	g := NewWithT(t)
	g.Expect(HardEvictionNodeFSAvailable).To(Equal(fmt.Sprintf("%d%%", hardEvictionNodeFSAvailablePercent)))

	tests := []struct {
		name          string
		capacity      string
		expectedBytes int64
	}{
		{name: "128 decimal gigabytes", capacity: "128G", expectedBytes: 12_800_000_190},
		{name: "128 binary gibibytes", capacity: "128Gi", expectedBytes: 13_743_895_552},
		{name: "odd bytes floor", capacity: "101", expectedBytes: 10},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			caseG := NewWithT(t)
			threshold := EvictionThreshold(32*1024, resource.MustParse(test.capacity), false, nil)
			storage := threshold[corev1.ResourceEphemeralStorage]
			caseG.Expect(storage.Value()).To(Equal(test.expectedBytes))
		})
	}

	capacity := resource.MustParse("128G")
	eviction := EvictionThreshold(32*1024, capacity, true, nil)[corev1.ResourceEphemeralStorage]
	system := SystemReservedResources(false, true, 0)[corev1.ResourceEphemeralStorage]
	g.Expect(eviction.Value()).To(Equal(int64(12_800_000_190)))
	g.Expect(system.String()).To(Equal("1Gi"))
}

func TestSoftEvictionThreshold(t *testing.T) {
	tests := []struct {
		name      string
		memoryMiB int64
		want      string
	}{
		{name: "small node", memoryMiB: 8 * 1024, want: "500Mi"},
		{name: "medium node", memoryMiB: 16 * 1024, want: "750Mi"},
		{name: "large node", memoryMiB: 32 * 1024, want: "1Gi"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			threshold := SoftEvictionThreshold(test.memoryMiB)[corev1.ResourceMemory]
			g.Expect(threshold.String()).To(Equal(test.want))
		})
	}
}
