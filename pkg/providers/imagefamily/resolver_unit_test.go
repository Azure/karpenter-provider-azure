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

package imagefamily

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/bootstrap"
	template "github.com/Azure/karpenter-provider-azure/pkg/providers/launchtemplate/parameters"
)

func TestCompatibleConfidentialMachineImage(t *testing.T) {
	for _, tc := range []struct {
		name, family, kubernetesVersion, image string
		fips, trustedLaunch, want              bool
	}{
		{"Ubuntu 20.04 old version", v1beta1.UbuntuImageFamily, "1.33.0", "AKSUbuntu-2004gen2CVMcontainerd-202410.09.0", false, false, true},
		{"Ubuntu 24.04", v1beta1.UbuntuImageFamily, "1.34.0", "AKSUbuntu-2404gen2CVMcontainerd-202410.09.0", false, false, true},
		{"explicit Ubuntu 24.04", v1beta1.Ubuntu2404ImageFamily, "1.33.0", "AKSUbuntu-2404gen2CVMcontainerd-202410.09.0", false, false, true},
		{"wrong Ubuntu definition", v1beta1.UbuntuImageFamily, "1.34.0", "AKSUbuntu-2004gen2CVMcontainerd-202410.09.0", false, false, false},
		{"ACL", v1beta1.AzureContainerLinuxImageFamily, "1.36.0", "AKSAzureLinux-aclgen2CVM-202410.09.0", false, true, true},
		{"ACL FIPS", v1beta1.AzureContainerLinuxImageFamily, "1.36.0", "AKSAzureLinux-aclgen2fipsCVM-202410.09.0", true, true, true},
		{"ACL wrong FIPS definition", v1beta1.AzureContainerLinuxImageFamily, "1.36.0", "AKSAzureLinux-aclgen2CVM-202410.09.0", true, true, false},
		{"ordinary image", v1beta1.AzureContainerLinuxImageFamily, "1.36.0", "AKSAzureLinux-aclgen2TL-202410.09.0", false, true, false},
		{"wrong gallery", v1beta1.AzureContainerLinuxImageFamily, "1.36.0", "AKSUbuntu-aclgen2CVM-202410.09.0", false, true, false},
		{"missing version", v1beta1.AzureContainerLinuxImageFamily, "1.36.0", "AKSAzureLinux-aclgen2CVM-", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			nodeClass := &v1beta1.AKSNodeClass{Spec: v1beta1.AKSNodeClassSpec{
				ImageFamily: lo.ToPtr(tc.family), FIPSMode: lo.ToPtr(v1beta1.FIPSModeDisabled),
				Security: &v1beta1.Security{ConfidentialVM: lo.ToPtr(true), TrustedLaunch: &v1beta1.TrustedLaunch{SecureBoot: lo.ToPtr(tc.trustedLaunch), VTPM: lo.ToPtr(tc.trustedLaunch)}},
			}}
			if tc.fips {
				nodeClass.Spec.FIPSMode = lo.ToPtr(v1beta1.FIPSModeFIPS)
			}
			instanceType := &cloudprovider.InstanceType{Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, "SNP"),
			)}
			g.Expect(IsCompatibleConfidentialMachineImage(nodeClass, instanceType, tc.kubernetesVersion, tc.image)).To(Equal(tc.want))
		})
	}
}

func TestDefaultUbuntuTrustedLaunch(t *testing.T) {
	families := map[string]struct {
		value *string
	}{
		"generic Ubuntu": {
			value: lo.ToPtr(v1beta1.UbuntuImageFamily),
		},
		"unset image family": {},
	}

	cases := map[string]struct {
		version         string
		fipsMode        *v1beta1.FIPSMode
		expectedFamily  string
		imageDefinition string
	}{
		"before Ubuntu2404 default": {
			version:         "1.33.9",
			expectedFamily:  v1beta1.Ubuntu2204ImageFamily,
			imageDefinition: Ubuntu2204Gen2TrustedLaunchImageDefinition,
		},
		"at Ubuntu2404 default": {
			version:         "1.34.0",
			expectedFamily:  v1beta1.Ubuntu2404ImageFamily,
			imageDefinition: Ubuntu2404Gen2TrustedLaunchImageDefinition,
		},
		"at Ubuntu2204 upper bound": {
			version:         "1.37.0",
			expectedFamily:  v1beta1.Ubuntu2404ImageFamily,
			imageDefinition: Ubuntu2404Gen2TrustedLaunchImageDefinition,
		},
		"explicitly disabled FIPS": {
			version:         "1.34.0",
			fipsMode:        lo.ToPtr(v1beta1.FIPSModeDisabled),
			expectedFamily:  v1beta1.Ubuntu2404ImageFamily,
			imageDefinition: Ubuntu2404Gen2TrustedLaunchImageDefinition,
		},
		"FIPS before Ubuntu2404 default": {
			version:         "1.33.9",
			fipsMode:        lo.ToPtr(v1beta1.FIPSModeFIPS),
			expectedFamily:  v1beta1.Ubuntu2204ImageFamily,
			imageDefinition: Ubuntu2204Gen2FIPSTLImageDefinition,
		},
		"FIPS at Ubuntu2404 default": {
			version:         "1.34.0",
			fipsMode:        lo.ToPtr(v1beta1.FIPSModeFIPS),
			expectedFamily:  v1beta1.Ubuntu2204ImageFamily,
			imageDefinition: Ubuntu2204Gen2FIPSTLImageDefinition,
		},
		"FIPS at Ubuntu2204 non-FIPS upper bound": {
			version:         "1.37.0",
			fipsMode:        lo.ToPtr(v1beta1.FIPSModeFIPS),
			expectedFamily:  v1beta1.Ubuntu2204ImageFamily,
			imageDefinition: Ubuntu2204Gen2FIPSTLImageDefinition,
		},
	}

	for name, family := range families {
		t.Run(name, func(t *testing.T) {
			for name, tc := range cases {
				t.Run(name, func(t *testing.T) {
					g := NewWithT(t)
					resolved := GetImageFamily(family.value, tc.fipsMode, true, tc.version, nil)
					g.Expect(resolved.Name()).To(Equal(tc.expectedFamily))
					images := resolved.DefaultImages(true, tc.fipsMode, true, false)
					g.Expect(images).To(HaveLen(1))
					g.Expect(images[0].ImageDefinition).To(Equal(tc.imageDefinition))
				})
			}
		})
	}
}

func TestRequiresFIPS1403Encryption(t *testing.T) {
	for distro, want := range map[string]bool{
		"aks-ubuntu-fips-containerd-22.04":         true,
		"aks-ubuntu-fips-containerd-22.04-gen2":    true,
		"aks-ubuntu-fips-containerd-22.04-tl-gen2": true,
		"aks-ubuntu-containerd-22.04-gen2":         false,
		"aks-ubuntu-fips-containerd-20.04-gen2":    false,
		"aks-azurelinux-v3-fips-gen2":              false,
		"":                                         false,
	} {
		t.Run(distro, func(t *testing.T) {
			NewWithT(t).Expect(requiresFIPS1403Encryption(distro)).To(Equal(want))
		})
	}
}

// Exercise Resolve itself so dropping the resolved-distro capability assignment
// fails even if the standalone helper and VM payload tests still pass.
func TestResolveFIPS1403Encryption(t *testing.T) {
	for _, tc := range []struct {
		name            string
		family          string
		fipsMode        v1beta1.FIPSMode
		version         string
		imageDefinition string
		want            bool
	}{
		{"explicit Ubuntu2204 FIPS", v1beta1.Ubuntu2204ImageFamily, v1beta1.FIPSModeFIPS, "1.35.0", Ubuntu2204Gen2FIPSImageDefinition, true},
		{"explicit Ubuntu2204 non-FIPS", v1beta1.Ubuntu2204ImageFamily, v1beta1.FIPSModeDisabled, "1.35.0", Ubuntu2204Gen2ImageDefinition, false},
		{"generic Ubuntu FIPS resolves to 2204", v1beta1.UbuntuImageFamily, v1beta1.FIPSModeFIPS, "1.35.0", Ubuntu2204Gen2FIPSImageDefinition, true},
		{"generic Ubuntu FIPS resolves to 2004", v1beta1.UbuntuImageFamily, v1beta1.FIPSModeFIPS, "1.34.0", Ubuntu2004Gen2FIPSImageDefinition, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			imageID := "/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/images/providers/Microsoft.Compute/galleries/AKSUbuntu/images/" + tc.imageDefinition + "/versions/202501.02.0"
			nodeClass := &v1beta1.AKSNodeClass{
				Spec: v1beta1.AKSNodeClassSpec{
					ImageFamily:  lo.ToPtr(tc.family),
					FIPSMode:     lo.ToPtr(tc.fipsMode),
					OSDiskSizeGB: lo.ToPtr[int32](128),
				},
				Status: v1beta1.AKSNodeClassStatus{
					KubernetesVersion: lo.ToPtr(tc.version),
					Images: []v1beta1.NodeImage{{
						ID: imageID,
						Requirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
							{Key: v1beta1.LabelSKUHyperVGeneration, Operator: corev1.NodeSelectorOpIn, Values: []string{v1beta1.HyperVGenerationV2}},
						},
					}},
				},
			}
			nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
			nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
			ctx := options.ToContext(context.Background(), &options.Options{
				ProvisionMode: consts.ProvisionModeBootstrappingClient,
				UseSIG:        true,
			})
			resolver := NewDefaultResolver(nil, nil, stubInstanceTypeProvider{}, nil)
			parameters, err := resolver.Resolve(ctx, nodeClass, &karpv1.NodeClaim{},
				localDNSTestInstanceType("Standard_D4s_v3", 4, 16384), &template.StaticParameters{
					ClusterName:       "test-cluster",
					KubernetesVersion: tc.version,
					Arch:              karpv1.ArchitectureAmd64,
				})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(parameters.ImageID).To(Equal(imageID))
			g.Expect(parameters.EnableFIPS1403Encryption).To(Equal(tc.want))
		})
	}
}

func TestResolvePersistedImages(t *testing.T) {
	for _, family := range []string{v1beta1.AzureContainerLinuxImageFamily, v1beta1.UbuntuImageFamily, v1beta1.Ubuntu2204ImageFamily, v1beta1.Ubuntu2404ImageFamily, ""} {
		t.Run(family, func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				instanceType string
				imageType    *corev1.NodeSelectorRequirement
				addCVM       bool
				emptyID      bool
				duplicate    bool
				want         string
			}{
				{name: "legacy TL rejects SNP", instanceType: "SNP"},
				{name: "legacy TL still supports ordinary instances", instanceType: "None", want: "legacy-tl"},
				{name: "legacy TL still supports instances without discriminator", want: "legacy-tl"},
				{name: "SNP skips legacy TL for explicit CVM", instanceType: "SNP", addCVM: true, want: "cvm"},
				{name: "explicit TL rejects SNP", instanceType: "SNP", imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpIn, Values: []string{"None"}}},
				{name: "Exists does not explicitly require SNP", instanceType: "SNP", imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpExists}},
				{name: "NotIn does not explicitly require SNP", instanceType: "SNP", imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpNotIn, Values: []string{"None"}}},
				{name: "mixed types reject SNP", instanceType: "SNP", imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpIn, Values: []string{"None", "SNP"}}},
				{name: "empty values reject SNP", instanceType: "SNP", imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpIn}},
				{name: "empty CVM ID rejects SNP", instanceType: "SNP", emptyID: true, imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpIn, Values: []string{"SNP"}}},
				{name: "duplicate discriminator rejects SNP", instanceType: "SNP", duplicate: true, imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpIn, Values: []string{"SNP"}}},
				{name: "CVM rejects ordinary instances", instanceType: "None", imageType: &corev1.NodeSelectorRequirement{Operator: corev1.NodeSelectorOpIn, Values: []string{"SNP"}}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					g := NewWithT(t)
					legacyRequirements := []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
						{Key: v1beta1.LabelSKUHyperVGeneration, Operator: corev1.NodeSelectorOpIn, Values: []string{v1beta1.HyperVGenerationV2}},
					}
					instanceType := &cloudprovider.InstanceType{
						Name:         "test-instance",
						Requirements: scheduling.NewNodeSelectorRequirements(legacyRequirements...),
					}
					if tc.instanceType != "" {
						instanceType.Requirements.Add(scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, tc.instanceType))
					}
					nodeClass := &v1beta1.AKSNodeClass{
						Spec: v1beta1.AKSNodeClassSpec{ImageFamily: lo.ToPtr(family)},
						Status: v1beta1.AKSNodeClassStatus{Images: []v1beta1.NodeImage{{
							ID: "legacy-tl", Requirements: legacyRequirements,
						}}},
					}
					if tc.imageType != nil {
						tc.imageType.Key = v1beta1.LabelSKUConfidentialComputingType
						nodeClass.Status.Images[0].Requirements = append(nodeClass.Status.Images[0].Requirements, *tc.imageType)
					}
					if tc.emptyID {
						nodeClass.Status.Images[0].ID = ""
					}
					if tc.duplicate {
						nodeClass.Status.Images[0].Requirements = append(nodeClass.Status.Images[0].Requirements, *tc.imageType)
					}
					nodeClass.Spec.Security = &v1beta1.Security{ConfidentialVM: lo.ToPtr(tc.instanceType == "SNP")}
					if tc.addCVM {
						nodeClass.Status.Images = append(nodeClass.Status.Images, v1beta1.NodeImage{
							ID: "cvm",
							Requirements: append(legacyRequirements, corev1.NodeSelectorRequirement{
								Key: v1beta1.LabelSKUConfidentialComputingType, Operator: corev1.NodeSelectorOpIn, Values: []string{"SNP"},
							}),
						})
					}
					nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
					imageID, err := NewDefaultResolver(nil, nil, nil, nil).ResolveNodeImageFromNodeClass(nodeClass, instanceType)
					if tc.want == "" {
						g.Expect(err).To(MatchError(ContainSubstring("no compatible images found")))
					} else {
						g.Expect(err).ToNot(HaveOccurred())
					}
					g.Expect(imageID).To(Equal(tc.want))
					// Even a full or persisted image inventory must not override current policy.
					for _, enabled := range []*bool{nil, lo.ToPtr(false), lo.ToPtr(true)} {
						if lo.FromPtr(enabled) == (tc.instanceType == "SNP") {
							continue
						}
						nodeClass.Spec.Security.ConfidentialVM = enabled
						_, err = NewDefaultResolver(nil, nil, nil, nil).ResolveNodeImageFromNodeClass(nodeClass, instanceType)
						g.Expect(err).To(MatchError(ContainSubstring("does not match security.confidentialVM")))
					}
				})
			}
		})
	}
}

func TestUbuntuCVMImageComposition(t *testing.T) {
	for _, tc := range []struct {
		family                      *string
		version, definition, distro string
	}{
		{nil, "1.33.9", Ubuntu2004Gen2CVMImageDefinition, "aks-ubuntu-containerd-20.04-cvm-gen2"},
		{nil, "1.34.0", Ubuntu2404Gen2CVMImageDefinition, "aks-ubuntu-containerd-24.04-cvm-gen2"},
		{lo.ToPtr(v1beta1.UbuntuImageFamily), "1.33.9", Ubuntu2004Gen2CVMImageDefinition, "aks-ubuntu-containerd-20.04-cvm-gen2"},
		{lo.ToPtr(v1beta1.UbuntuImageFamily), "1.34.0", Ubuntu2404Gen2CVMImageDefinition, "aks-ubuntu-containerd-24.04-cvm-gen2"},
		{lo.ToPtr(v1beta1.Ubuntu2404ImageFamily), "1.33.9", Ubuntu2404Gen2CVMImageDefinition, "aks-ubuntu-containerd-24.04-cvm-gen2"},
		{lo.ToPtr(v1beta1.Ubuntu2404ImageFamily), "1.34.0", Ubuntu2404Gen2CVMImageDefinition, "aks-ubuntu-containerd-24.04-cvm-gen2"},
	} {
		t.Run(lo.FromPtr(tc.family)+"/"+tc.version, func(t *testing.T) {
			g := NewWithT(t)
			ordinary := GetImageFamily(tc.family, nil, false, tc.version, nil).DefaultImages(true, nil, false, false)
			images := getSupportedImages(tc.family, nil, tc.version, true, false, false)
			g.Expect(images).To(HaveLen(len(ordinary) + 1))
			g.Expect(images[:len(ordinary)]).To(Equal(ordinary))
			cvm := images[len(ordinary)]
			g.Expect(cvm.ImageDefinition).To(Equal(tc.definition))
			g.Expect(cvm.Distro).To(Equal(tc.distro))
			g.Expect(cvm.PublicGalleryURL).To(BeEmpty())
			g.Expect(cvm.Requirements.Get(corev1.LabelArchStable).Values()).To(ConsistOf(karpv1.ArchitectureAmd64))
			g.Expect(cvm.Requirements.Get(v1beta1.LabelSKUHyperVGeneration).Values()).To(ConsistOf(v1beta1.HyperVGenerationV2))
			g.Expect(cvm.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Values()).To(ConsistOf("SNP"))
			for _, image := range ordinary {
				g.Expect(image.Requirements.Has(v1beta1.LabelSKUConfidentialComputingType)).To(BeFalse())
			}
			for _, settings := range []struct {
				sig, tl, kata bool
				fips          *v1beta1.FIPSMode
			}{
				{false, false, false, nil}, {true, true, false, nil}, {true, false, true, nil}, {true, false, false, lo.ToPtr(v1beta1.FIPSModeFIPS)},
			} {
				images := getSupportedImages(tc.family, settings.fips, tc.version, settings.sig, settings.tl, settings.kata)
				g.Expect(images).To(Equal(GetImageFamily(tc.family, settings.fips, settings.tl, tc.version, nil).DefaultImages(settings.sig, settings.fips, settings.tl, settings.kata)))
			}
		})
	}
	for _, family := range []string{v1beta1.Ubuntu2204ImageFamily, v1beta1.AzureLinuxImageFamily, v1beta1.Windows2022ImageFamily, v1beta1.Windows2025ImageFamily} {
		g := NewWithT(t)
		g.Expect(getSupportedImages(&family, nil, "1.34.0", true, false, false)).To(Equal(GetImageFamily(&family, nil, false, "1.34.0", nil).DefaultImages(true, nil, false, false)))
	}
}

func prepareTestKubeletConfiguration(enableNodeHardening bool, provisionMode string) *bootstrap.KubeletConfiguration {
	return prepareTestKubeletConfigurationWithOverrides(enableNodeHardening, provisionMode, nil)
}

func prepareTestKubeletConfigurationWithOverrides(enableNodeHardening bool, provisionMode string, overrides *v1beta1.KubeletConfiguration) *bootstrap.KubeletConfiguration {
	instanceType := &cloudprovider.InstanceType{
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(v1beta1.LabelSKUMemory, corev1.NodeSelectorOpIn, "32768"),
		),
		Overhead: &cloudprovider.InstanceTypeOverhead{
			KubeReserved:      corev1.ResourceList{},
			SystemReserved:    corev1.ResourceList{},
			EvictionThreshold: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
	}
	nodeClass := &v1beta1.AKSNodeClass{Spec: v1beta1.AKSNodeClassSpec{Kubelet: overrides}}
	ctx := options.ToContext(context.Background(), &options.Options{
		EnableNodeHardening: enableNodeHardening,
		ProvisionMode:       provisionMode,
	})
	return prepareKubeletConfiguration(ctx, instanceType, nodeClass)
}

func TestPrepareKubeletConfigurationSoftEvictionEnabled(t *testing.T) {
	g := NewWithT(t)
	configuration := prepareTestKubeletConfiguration(true, consts.ProvisionModeAKSScriptless)

	expectedHardThresholds := map[string]string{
		"memory.available":  "512Mi",
		"nodefs.available":  "10%",
		"nodefs.inodesFree": "5%",
	}
	g.Expect(configuration.EvictionHard).To(Equal(expectedHardThresholds))

	expectedThresholds := map[string]string{
		"memory.available":  "1Gi",
		"nodefs.available":  "12%",
		"nodefs.inodesFree": "7%",
	}
	g.Expect(configuration.EvictionSoft).To(Equal(expectedThresholds))

	expectedGracePeriods := map[string]metav1.Duration{
		"memory.available":  {Duration: 30 * time.Second},
		"nodefs.available":  {Duration: 2 * time.Minute},
		"nodefs.inodesFree": {Duration: 2 * time.Minute},
	}
	g.Expect(configuration.EvictionSoftGracePeriod).To(Equal(expectedGracePeriods))
	g.Expect(configuration.EvictionMaxPodGracePeriod).ToNot(BeNil())
	g.Expect(*configuration.EvictionMaxPodGracePeriod).To(Equal(int32(60)))

	expectedEnforcement := []string{"pods", "kube-reserved", "system-reserved"}
	g.Expect(configuration.EnforceNodeAllocatable).To(Equal(expectedEnforcement))
	g.Expect(configuration.SystemReserved).ToNot(HaveKey("pid"))
	g.Expect(configuration.KubeReserved).ToNot(HaveKey("pid"))
}

func TestPrepareKubeletConfigurationSoftEvictionDisabled(t *testing.T) {
	g := NewWithT(t)
	configuration := prepareTestKubeletConfiguration(false, consts.ProvisionModeAKSScriptless)

	expectedHardThresholds := map[string]string{
		"memory.available":  "512Mi",
		"nodefs.available":  "10%",
		"nodefs.inodesFree": "5%",
		"pid.available":     "2000",
	}
	g.Expect(configuration.EvictionHard).To(Equal(expectedHardThresholds))
	g.Expect(configuration.EvictionSoft).To(BeNil())
	g.Expect(configuration.EvictionSoftGracePeriod).To(BeNil())
	g.Expect(configuration.EvictionMaxPodGracePeriod).To(BeNil())
	g.Expect(configuration.EnforceNodeAllocatable).To(BeNil())
	g.Expect(configuration.SystemReserved).ToNot(HaveKey("pid"))
	g.Expect(configuration.KubeReserved).To(HaveKeyWithValue("pid", "1000"))
}

func TestPrepareKubeletConfigurationSoftEvictionDisabledForBootstrappingClient(t *testing.T) {
	g := NewWithT(t)
	configuration := prepareTestKubeletConfiguration(true, consts.ProvisionModeBootstrappingClient)

	g.Expect(configuration.EvictionHard).ToNot(BeNil())
	g.Expect(configuration.EvictionSoft).To(BeNil())
	g.Expect(configuration.EvictionSoftGracePeriod).To(BeNil())
	g.Expect(configuration.EvictionMaxPodGracePeriod).To(BeNil())
	g.Expect(configuration.EnforceNodeAllocatable).To(BeNil())
	g.Expect(configuration.SystemReserved).ToNot(HaveKey("pid"))
	g.Expect(configuration.KubeReserved).To(HaveKeyWithValue("pid", "1000"))
}

func TestPrepareKubeletConfigurationAppliesOverrides(t *testing.T) {
	g := NewWithT(t)
	overrides := &v1beta1.KubeletConfiguration{
		KubeReserved:              &v1beta1.KubeReserved{CPUMillicores: lo.ToPtr(int32(250))},
		EvictionHard:              &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("333Mi")},
		EvictionSoft:              &v1beta1.EvictionThreshold{MemoryAvailable: lo.ToPtr("444Mi")},
		EvictionSoftGracePeriod:   &v1beta1.EvictionSoftGracePeriod{MemoryAvailable: lo.ToPtr(karpv1.MustParseNillableDuration("90s"))},
		EvictionMaxPodGracePeriod: lo.ToPtr(int32(120)),
	}

	configuration := prepareTestKubeletConfigurationWithOverrides(true, consts.ProvisionModeAKSScriptless, overrides)

	// Customer keys win per key; unset hardened baseline keys are preserved.
	g.Expect(configuration.KubeReserved).To(HaveKeyWithValue("cpu", "250m"))
	g.Expect(configuration.EvictionHard).To(HaveKeyWithValue("memory.available", "333Mi"))
	g.Expect(configuration.EvictionHard).To(HaveKeyWithValue("nodefs.available", "10%"))
	g.Expect(configuration.EvictionSoft).To(Equal(map[string]string{"memory.available": "444Mi", "nodefs.available": "12%", "nodefs.inodesFree": "7%"}))
	g.Expect(configuration.EvictionSoftGracePeriod).To(Equal(map[string]metav1.Duration{"memory.available": {Duration: 90 * time.Second}, "nodefs.available": {Duration: 2 * time.Minute}, "nodefs.inodesFree": {Duration: 2 * time.Minute}}))
	g.Expect(*configuration.EvictionMaxPodGracePeriod).To(Equal(int32(120)))
}
