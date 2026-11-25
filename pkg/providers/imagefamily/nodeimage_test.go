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

package imagefamily_test

import (
	"fmt"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/fake"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/test"
	"github.com/blang/semver/v4"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	clocktesting "k8s.io/utils/clock/testing"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	customerSubscription = "12345678-1234-1234-1234-123456789012"
	sigSubscription      = "10945678-1234-1234-1234-123456789012"

	cigImageVersion      = "202505.27.0"
	laterCIGImageVersion = "202605.27.0"

	sigImageVersion      = "202608.26.0"
	laterSIGImageVersion = "202609.01.0"
	// Azure Linux V2 node images are frozen at their final release, 202512.06.0.
	azureLinuxV2SIGImageVersion = "202512.06.0"
	// Windows2025 node images in the fake node-image API.
	windows2025SIGImageVersion = "26100.33296.260812"
)

func renderExpectedCIGNodeImages(
	fam imagefamily.ImageFamily,
	fips *v1beta1.FIPSMode,
	version string,
	trustedLaunch bool,
) []imagefamily.NodeImage {
	defaultImages := fam.DefaultImages(false, fips, trustedLaunch, false)
	out := make([]imagefamily.NodeImage, 0, len(defaultImages))
	for _, img := range defaultImages {
		id := imagefamily.BuildImageIDCIG(img.PublicGalleryURL, img.ImageDefinition, version)
		out = append(out, imagefamily.NodeImage{ID: id, Version: version, Requirements: img.Requirements})
	}
	return out
}

func renderExpectedSIGNodeImages(
	fam imagefamily.ImageFamily,
	fips *v1beta1.FIPSMode,
	trustedLaunch bool,
	cvmDefinition ...string,
) []imagefamily.NodeImage {
	version := sigImageVersion
	if _, ok := fam.(*imagefamily.AzureLinux); ok {
		version = azureLinuxV2SIGImageVersion
	}
	return renderExpectedSIGNodeImagesWithVersion(fam, fips, version, trustedLaunch, cvmDefinition...)
}

func renderExpectedSIGNodeImagesWithVersion(
	fam imagefamily.ImageFamily,
	fips *v1beta1.FIPSMode,
	version string,
	trustedLaunch bool,
	cvmDefinition ...string,
) []imagefamily.NodeImage {
	defaultImages := fam.DefaultImages(true, fips, trustedLaunch, false)
	out := make([]imagefamily.NodeImage, 0, len(defaultImages))
	for _, img := range defaultImages {
		id := imagefamily.BuildImageIDSIG(sigSubscription, img.GalleryResourceGroup, img.GalleryName, img.ImageDefinition, version)
		out = append(out, imagefamily.NodeImage{ID: id, Version: version, Requirements: img.Requirements})
	}
	if _, ok := fam.(*imagefamily.Ubuntu2404); ok {
		cvmDefinition = []string{imagefamily.Ubuntu2404Gen2CVMImageDefinition}
	}
	if len(cvmDefinition) > 0 && lo.FromPtr(fips) != v1beta1.FIPSModeFIPS && !trustedLaunch {
		out = append(out, imagefamily.NodeImage{
			ID:      imagefamily.BuildImageIDSIG(sigSubscription, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, cvmDefinition[0], version),
			Version: version,
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, karpv1.ArchitectureAmd64),
				scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, corev1.NodeSelectorOpIn, v1beta1.HyperVGenerationV2),
				scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, "SNP"),
			),
		})
	}
	return out
}

var _ = Describe("NodeImageProvider tests", func() {
	var (
		testOptions               *options.Options
		communityImageVersionsAPI *fake.CommunityGalleryImageVersionsAPI
		nodeImageVersionsAPI      *fake.NodeImageVersionsAPI

		nodeImageProvider imagefamily.NodeImageProvider
		nodeClass         *v1beta1.AKSNodeClass
		kubernetesVersion string
		fakeClock         *clocktesting.FakeClock
	)

	BeforeEach(func() {
		ctx = coreoptions.ToContext(ctx, coretest.Options())
		testOptions = test.Options()
		ctx = options.ToContext(ctx, testOptions)

		communityImageVersionsAPI = &fake.CommunityGalleryImageVersionsAPI{}
		cigImageVersionTest := cigImageVersion
		communityImageVersionsAPI.ImageVersions.Append(&armcompute.CommunityGalleryImageVersion{Name: &cigImageVersionTest})
		nodeImageVersionsAPI = &fake.NodeImageVersionsAPI{}
		fakeClock = clocktesting.NewFakeClock(time.Now())
		nodeImageProvider = imagefamily.NewProvider(communityImageVersionsAPI, fake.Region, customerSubscription, nodeImageVersionsAPI, cache.New(imagefamily.ImageExpirationInterval, imagefamily.ImageCacheCleaningInterval), fakeClock)
		kubernetesVersion = lo.Must(env.KubernetesInterface.Discovery().ServerVersion()).String()

		nodeClass = test.AKSNodeClass(test.WithVersionBasedDefaults(env.Version))
		test.ApplyDefaultStatus(nodeClass, env, testOptions.UseSIG)
	})

	DescribeTable("should preserve CVM composition through List and latest-version caching", func(family *string, version, definition string) {
		nodeClass.Spec.ImageFamily = family
		nodeClass.Spec.FIPSMode = nil
		nodeClass.Spec.Security = &v1beta1.Security{ConfidentialVM: lo.ToPtr(true)}
		nodeClass.Status.KubernetesVersion = lo.ToPtr(version)
		testOptions.UseSIG = true
		testOptions.SIGSubscriptionID = sigSubscription
		images, err := nodeImageProvider.List(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(images).To(HaveLen(4))
		Expect(images[3].ID).To(Equal(imagefamily.BuildImageIDSIG(sigSubscription, imagefamily.AKSUbuntuResourceGroup, imagefamily.AKSUbuntuGalleryName, definition, sigImageVersion)))
		Expect(images[3].Version).To(Equal(sigImageVersion))
		nodeClass.Status.Images = nil
		for _, image := range images {
			statusImage := v1beta1.NodeImage{ID: image.ID}
			for _, requirement := range image.Requirements.NodeSelectorRequirements() {
				statusImage.Requirements = append(statusImage.Requirements, corev1.NodeSelectorRequirement{Key: requirement.Key, Operator: requirement.Operator, Values: requirement.Values})
			}
			nodeClass.Status.Images = append(nodeClass.Status.Images, statusImage)
		}
		nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
		resolver := imagefamily.NewDefaultResolver(nil, nil, nil, nil)
		for _, arch := range []string{karpv1.ArchitectureAmd64, karpv1.ArchitectureArm64} {
			for _, generation := range []string{v1beta1.HyperVGenerationV1, v1beta1.HyperVGenerationV2} {
				instance := &cloudprovider.InstanceType{Name: "test", Requirements: scheduling.NewRequirements(
					scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, arch),
					scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, corev1.NodeSelectorOpIn, generation),
					scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, "SNP"),
				)}
				id, err := resolver.ResolveNodeImageFromNodeClass(nodeClass, instance)
				if arch == karpv1.ArchitectureAmd64 && generation == v1beta1.HyperVGenerationV2 {
					Expect(err).ToNot(HaveOccurred())
					Expect(id).To(Equal(images[3].ID))
				} else {
					Expect(err).To(HaveOccurred())
				}
			}
		}
		// A CVM-only response proves the latest-version path uses the composed inventory.
		nodeImageVersionsAPI.OverrideNodeImageVersions = []*armcontainerservice.NodeImageVersion{{
			OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr(definition), Version: lo.ToPtr(laterSIGImageVersion),
		}}
		Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(laterSIGImageVersion))
		cached, err := nodeImageProvider.List(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(cached).To(Equal(images))
	},
		Entry("default before 1.34", nil, "1.33.9", imagefamily.Ubuntu2004Gen2CVMImageDefinition),
		Entry("default at 1.34", nil, "1.34.0", imagefamily.Ubuntu2404Gen2CVMImageDefinition),
		Entry("Ubuntu before 1.34", lo.ToPtr(v1beta1.UbuntuImageFamily), "1.33.9", imagefamily.Ubuntu2004Gen2CVMImageDefinition),
		Entry("Ubuntu at 1.34", lo.ToPtr(v1beta1.UbuntuImageFamily), "1.34.0", imagefamily.Ubuntu2404Gen2CVMImageDefinition),
		Entry("explicit 2404 before 1.34", lo.ToPtr(v1beta1.Ubuntu2404ImageFamily), "1.33.9", imagefamily.Ubuntu2404Gen2CVMImageDefinition),
		Entry("explicit 2404 at 1.34", lo.ToPtr(v1beta1.Ubuntu2404ImageFamily), "1.34.0", imagefamily.Ubuntu2404Gen2CVMImageDefinition),
	)

	Context("List CIG Images", func() {
		It("should fail if KubernetesVersionReady is false", func() {
			nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeKubernetesVersionReady, "KubernetesVersionFalseForTesting", "testing false kubernetes version status")
			_, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).To(HaveOccurred())
			Expect(err).To(Equal(fmt.Errorf("NodeClass condition %s, is in Ready=%s, %s", v1beta1.ConditionTypeKubernetesVersionReady, "False", "testing false kubernetes version status")))
		})

		It("should match expected images for Ubuntu2204 when Kubernetes version <1.34", func() {
			// Parse K8s version to determine Ubuntu2204 applicability
			version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
			Expect(err).ToNot(HaveOccurred())

			if !version.GE(semver.Version{Major: 1, Minor: 34}) {
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedCIGNodeImages(&imagefamily.Ubuntu2204{}, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			}
		})

		It("should match expected images for Ubuntu2404 when Kubernetes version >=1.34", func() {
			// Parse K8s version to determine Ubuntu2404 applicability
			version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
			Expect(err).ToNot(HaveOccurred())

			if version.GE(semver.Version{Major: 1, Minor: 34}) {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2404ImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedCIGNodeImages(&imagefamily.Ubuntu2404{}, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			}
		})

		// This test changes depending on the Kubernetes version, in effect making the following version-specific tests unnecessary.
		// They are still kept for clarity and to ensure that the behavior is explicitly tested.
		It("should match expected images for AzureLinux, depending on the Kubernetes version", func() {
			nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)

			foundImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			// Parse K8s version to determine AzureLinux version
			version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
			Expect(err).ToNot(HaveOccurred())

			var fam imagefamily.ImageFamily
			if version.GE(semver.Version{Major: 1, Minor: 32}) {
				fam = &imagefamily.AzureLinux3{}
			} else {
				fam = &imagefamily.AzureLinux{}
			}
			expectedImages := renderExpectedCIGNodeImages(fam, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))
		})

		It("should match expected images for AzureLinux with version < 1.32", func() {
			nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
			nodeClass.Status.KubernetesVersion = lo.ToPtr("1.31.0")

			foundImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			expectedImages := renderExpectedCIGNodeImages(&imagefamily.AzureLinux{}, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))
		})

		It("should match expected images for AzureLinux with version >= 1.32", func() {
			nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
			nodeClass.Status.KubernetesVersion = lo.ToPtr("1.32.0")

			foundImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			expectedImages := renderExpectedCIGNodeImages(&imagefamily.AzureLinux3{}, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))
			// Explicitly verify ARM64 image is included in CIG (Community Image Gallery) - was disabled in the past
			Expect(foundImages).To(ContainElement(HaveField("ID", ContainSubstring(imagefamily.AzureLinux3Gen2ArmImageDefinition))))
		})

		Context("List TrustedLaunch Images", func() {
			BeforeEach(func() {
				nodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{
						VTPM:       lo.ToPtr(true),
						SecureBoot: lo.ToPtr(true),
					},
				}
			})

			DescribeTable("should match expected TrustedLaunch images",
				func(imageFamily *string, kubernetesVersion string, fam imagefamily.ImageFamily) {
					nodeClass.Spec.ImageFamily = imageFamily
					nodeClass.Status.KubernetesVersion = lo.ToPtr(kubernetesVersion)

					foundImages, err := nodeImageProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					Expect(nodeClass.IsTrustedLaunchEnabled()).To(BeTrue())

					expectedImages := renderExpectedCIGNodeImages(fam, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
					Expect(foundImages).To(Equal(expectedImages))
				},
				Entry("for Ubuntu2204", lo.ToPtr(v1beta1.Ubuntu2204ImageFamily), "1.31.0", &imagefamily.Ubuntu2204{}),
				Entry("for Ubuntu2404", lo.ToPtr(v1beta1.Ubuntu2404ImageFamily), "1.31.0", &imagefamily.Ubuntu2404{}),
				Entry("for AzureLinux with version < 1.32", lo.ToPtr(v1beta1.AzureLinuxImageFamily), "1.31.0", &imagefamily.AzureLinux{}),
				Entry("for AzureLinux with version >= 1.32", lo.ToPtr(v1beta1.AzureLinuxImageFamily), "1.32.0", &imagefamily.AzureLinux3{}),
			)
		})
	})

	Context("List SIG Images", func() {
		BeforeEach(func() {
			testOptions = options.FromContext(ctx)
			testOptions.UseSIG = true
			testOptions.SIGSubscriptionID = sigSubscription
			testOptions.SIGAccessTokenServerURL = "http://valid-url.com"
			ctx = options.ToContext(ctx, testOptions)
		})

		DescribeTable("should resolve AzureContainerLinux SIG images",
			func(fipsMode *v1beta1.FIPSMode, kata bool, definitions []string) {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
				nodeClass.Spec.FIPSMode = fipsMode
				nodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
				if kata {
					nodeClass.Spec.WorkloadRuntime = lo.ToPtr(v1beta1.WorkloadRuntimeKataVMIsolation)
				}
				// Seed the new ACL variants locally until they appear in the feed snapshot.
				versions, err := nodeImageVersionsAPI.List(ctx, fake.Region)
				Expect(err).ToNot(HaveOccurred())
				nodeImageVersionsAPI.OverrideNodeImageVersions = append([]*armcontainerservice.NodeImageVersion{}, versions...)
				for _, definition := range []string{"aclgen2CVM", "aclgen2fipsCVM"} {
					nodeImageVersionsAPI.OverrideNodeImageVersions = append(nodeImageVersionsAPI.OverrideNodeImageVersions, &armcontainerservice.NodeImageVersion{
						FullName: lo.ToPtr("AKSAzureLinux-" + definition + "-" + sigImageVersion),
						OS:       lo.ToPtr("AKSAzureLinux"),
						SKU:      lo.ToPtr(definition),
						Version:  lo.ToPtr(sigImageVersion),
					})
				}

				images, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(images).To(HaveLen(len(definitions)))
				for i, definition := range definitions {
					Expect(images[i].ID).To(Equal(imagefamily.BuildImageIDSIG(sigSubscription, "AKS-AzureLinux", "AKSAzureLinux", definition, sigImageVersion)))
					if strings.HasSuffix(definition, "CVM") {
						Expect(images[i].Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Values()).To(ConsistOf("SNP"))
					} else {
						Expect(images[i].Requirements.Has(v1beta1.LabelSKUConfidentialComputingType)).To(BeFalse())
					}
				}
			},
			Entry("default", nil, false, []string{"aclgen2TL", "aclgen2arm64TL", "aclgen2CVM"}),
			Entry("FIPS disabled", &v1beta1.FIPSModeDisabled, false, []string{"aclgen2TL", "aclgen2arm64TL", "aclgen2CVM"}),
			Entry("FIPS enabled", &v1beta1.FIPSModeFIPS, false, []string{"aclgen2fipsTL", "aclgen2arm64fipsTL", "aclgen2fipsCVM"}),
			Entry("Kata", nil, true, []string{}),
			Entry("Kata with FIPS disabled", &v1beta1.FIPSModeDisabled, true, []string{}),
			Entry("Kata with FIPS enabled", &v1beta1.FIPSModeFIPS, true, []string{}),
		)

		Context("List TrustedLaunch Images", func() {
			BeforeEach(func() {
				nodeClass.Spec.FIPSMode = nil
				nodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{
						VTPM:       lo.ToPtr(true),
						SecureBoot: lo.ToPtr(true),
					},
				}
			})

			DescribeTable("should match expected TrustedLaunch images",
				func(imageFamily *string, kubernetesVersion string, fam imagefamily.ImageFamily) {
					nodeClass.Spec.ImageFamily = imageFamily
					nodeClass.Status.KubernetesVersion = lo.ToPtr(kubernetesVersion)

					foundImages, err := nodeImageProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					Expect(nodeClass.IsTrustedLaunchEnabled()).To(BeTrue())

					expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
					Expect(foundImages).To(Equal(expectedImages))
				},
				Entry("for Ubuntu2204", lo.ToPtr(v1beta1.Ubuntu2204ImageFamily), "1.31.0", &imagefamily.Ubuntu2204{}),
				Entry("for Ubuntu2404", lo.ToPtr(v1beta1.Ubuntu2404ImageFamily), "1.31.0", &imagefamily.Ubuntu2404{}),
				Entry("for AzureLinux with version < 1.32", lo.ToPtr(v1beta1.AzureLinuxImageFamily), "1.31.0", &imagefamily.AzureLinux{}),
				Entry("for AzureLinux with version >= 1.32", lo.ToPtr(v1beta1.AzureLinuxImageFamily), "1.32.0", &imagefamily.AzureLinux3{}),
			)
		})

		Context("List FIPS Images When FIPSMode Is Explicitly FIPS", func() {
			BeforeEach(func() {
				nodeClass.Spec.FIPSMode = &v1beta1.FIPSModeFIPS
			})

			DescribeTable("should match expected FIPS images when using generic Ubuntu",
				func(kubernetesVersion string, trustedLaunch bool, fam imagefamily.ImageFamily) {
					nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
					nodeClass.Status.KubernetesVersion = lo.ToPtr(kubernetesVersion)
					if trustedLaunch {
						nodeClass.Spec.Security = &v1beta1.Security{
							TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)},
						}
					}
					foundImages, err := nodeImageProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
					Expect(foundImages).To(Equal(expectedImages))
				},
				Entry("for Kubernetes < 1.35", "1.34.0", false, &imagefamily.Ubuntu2004{}),
				Entry("for Kubernetes >= 1.35", "1.35.0", false, &imagefamily.Ubuntu2204{}),
				Entry("for Kubernetes < 1.35 with Trusted Launch", "1.34.0", true, &imagefamily.Ubuntu2204{}),
			)

			It("should match expected images for FIPS Ubuntu2204", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2204ImageFamily)

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2204{}, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should match expected images for FIPS Ubuntu2204 with TrustedLaunch", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2204ImageFamily)
				nodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{
						VTPM:       lo.ToPtr(true),
						SecureBoot: lo.ToPtr(true),
					},
				}

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(nodeClass.IsTrustedLaunchEnabled()).To(BeTrue())
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2204{}, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			// This test changes depending on the Kubernetes version, in effect making version-specific tests unnecessary.
			// They are still kept for clarity and to ensure that the behavior is explicitly tested.
			It("should match expected images for FIPS AzureLinux, depending on the Kubernetes version", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Parse K8s version to determine AzureLinux version
				version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				var fam imagefamily.ImageFamily
				if version.GE(semver.Version{Major: 1, Minor: 32}) {
					fam = &imagefamily.AzureLinux3{}
				} else {
					fam = &imagefamily.AzureLinux{}
				}
				expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should match expected images for Windows2025", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Windows2025ImageFamily)
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.32.0")
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImagesWithVersion(&imagefamily.Windows2025{}, nodeClass.Spec.FIPSMode, windows2025SIGImageVersion, false)
				Expect(foundImages).To(Equal(expectedImages))
			})

		})

		// current behavior for not setting FIPSMode is effectively setting it to Disabled
		Context("List Default Images When FIPSMode Is Not Explicitly Set", func() {
			BeforeEach(func() {
				nodeClass.Spec.FIPSMode = nil
			})

			It("should match expected images for generic Ubuntu", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Parse version to determine which Ubuntu version to expect
				version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				// Generic Ubuntu defaults to Ubuntu2404 for K8s >= 1.34, Ubuntu2204 otherwise
				var fam imagefamily.ImageFamily
				if version.GE(semver.Version{Major: 1, Minor: 34}) {
					fam = &imagefamily.Ubuntu2404{}
				} else {
					fam = &imagefamily.Ubuntu2204{}
				}
				expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled(), imagefamily.Ubuntu2004Gen2CVMImageDefinition)
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should match expected images for Ubuntu2204", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2204ImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2204{}, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should match expected images for Ubuntu2404", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2404ImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2404{}, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should not return Windows2025 images before Kubernetes 1.32", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Windows2025ImageFamily)
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.31.9")
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(foundImages).To(BeEmpty())
			})

			It("should return Windows2025 images on Kubernetes 1.32 and newer", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Windows2025ImageFamily)
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.32.0")
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImagesWithVersion(&imagefamily.Windows2025{}, nil, windows2025SIGImageVersion, false)
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should return the Windows2025 Trusted Launch image when requested", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Windows2025ImageFamily)
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.32.0")
				nodeClass.Spec.Security = &v1beta1.Security{
					TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true)},
				}
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImagesWithVersion(&imagefamily.Windows2025{}, nil, windows2025SIGImageVersion, true)
				Expect(foundImages).To(Equal(expectedImages))
			})

			// This test changes depending on the Kubernetes version, in effect making version-specific tests unnecessary.
			// They are still kept for clarity and to ensure that the behavior is explicitly tested.
			It("should match expected images for default AzureLinux, depending on the Kubernetes version", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Parse K8s version to determine AzureLinux version
				version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				var fam imagefamily.ImageFamily
				if version.GE(semver.Version{Major: 1, Minor: 32}) {
					fam = &imagefamily.AzureLinux3{}
				} else {
					fam = &imagefamily.AzureLinux{}
				}
				expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

		})

		Context("List Default Images When FIPSMode Is Explicitly Disabled", func() {
			BeforeEach(func() {
				nodeClass.Spec.FIPSMode = &v1beta1.FIPSModeDisabled
			})

			It("should match expected images for generic Ubuntu", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				// Generic Ubuntu defaults to Ubuntu2404 for K8s >= 1.34, Ubuntu2204 otherwise
				var fam imagefamily.ImageFamily
				if version.GE(semver.Version{Major: 1, Minor: 34}) {
					fam = &imagefamily.Ubuntu2404{}
				} else {
					fam = &imagefamily.Ubuntu2204{}
				}
				expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled(), imagefamily.Ubuntu2004Gen2CVMImageDefinition)
				Expect(foundImages).To(Equal(expectedImages))

			})

			It("should match expected images for Ubuntu2204", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2204ImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2204{}, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should match expected images for Ubuntu2404", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2404ImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2404{}, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			// This test changes depending on the Kubernetes version, in effect making version-specific tests unnecessary.
			// They are still kept for clarity and to ensure that the behavior is explicitly tested.
			It("should match expected images for default AzureLinux, depending on the Kubernetes version", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Parse K8s version to determine AzureLinux version
				version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				var fam imagefamily.ImageFamily
				if version.GE(semver.Version{Major: 1, Minor: 32}) {
					fam = &imagefamily.AzureLinux3{}
				} else {
					fam = &imagefamily.AzureLinux{}
				}
				expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})
		})

		DescribeTable("should match expected images",
			func(imageFamily *string, fipsMode *v1beta1.FIPSMode, kubernetesVersion string) {
				nodeClass.Spec.ImageFamily = imageFamily
				nodeClass.Spec.FIPSMode = fipsMode
				nodeClass.Status.KubernetesVersion = lo.ToPtr(kubernetesVersion)

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Parse K8s version to determine AzureLinux version
				k8sVersion, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				var fam imagefamily.ImageFamily
				if k8sVersion.GE(semver.Version{Major: 1, Minor: 32}) {
					fam = &imagefamily.AzureLinux3{}
				} else {
					fam = &imagefamily.AzureLinux{}
				}
				expectedImages := renderExpectedSIGNodeImages(fam, fipsMode, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))

				if k8sVersion.GE(semver.Version{Major: 1, Minor: 32}) && lo.FromPtr(nodeClass.Spec.FIPSMode) != v1beta1.FIPSModeFIPS {
					// Explicitly verify ARM64 image is still included in SIG (Shared Image Gallery)
					// - it was previously disabled and re-enabled for CIG (Community Image Gallery)
					Expect(foundImages).To(ContainElement(And(
						HaveField("ID", ContainSubstring(imagefamily.AzureLinux3Gen2ArmImageDefinition)),
						Not(HaveField("ID", ContainSubstring(imagefamily.AzureLinux3Gen2Arm64FIPSImageDefinition))),
					)))
				}
			},
			Entry("for default AzureLinux with version < 1.32 when FIPSMode is explicitly set to Disabled", lo.ToPtr(v1beta1.AzureLinuxImageFamily), &v1beta1.FIPSModeDisabled, "1.31.0"),
			Entry("for default AzureLinux with version < 1.32 when FIPSMode is not explicitly set", lo.ToPtr(v1beta1.AzureLinuxImageFamily), nil, "1.31.0"),
			Entry("for FIPS AzureLinux with version < 1.32 when FIPSMode is explicitly set to FIPS", lo.ToPtr(v1beta1.AzureLinuxImageFamily), &v1beta1.FIPSModeFIPS, "1.31.0"),
			Entry("for default AzureLinux with version >= 1.32 when FIPSMode is explicitly set to Disabled", lo.ToPtr(v1beta1.AzureLinuxImageFamily), &v1beta1.FIPSModeDisabled, "1.32.0"),
			Entry("for default AzureLinux with version >= 1.32 when FIPSMode is not explicitly set", lo.ToPtr(v1beta1.AzureLinuxImageFamily), nil, "1.32.0"),
			Entry("for FIPS AzureLinux with version >= 1.32 when FIPSMode is explicitly set to FIPS", lo.ToPtr(v1beta1.AzureLinuxImageFamily), &v1beta1.FIPSModeFIPS, "1.32.0"),
		)

		Context("Ubuntu default image selection based on Kubernetes version", func() {
			// This test changes depending on the Kubernetes version, in effect making version-specific tests unnecessary.
			// They are still kept for clarity and to ensure that the behavior is explicitly tested.
			It("should match expected images for default Ubuntu, depending on the Kubernetes version", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Parse version, stripping any 'v' prefix if present
				version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
				Expect(err).ToNot(HaveOccurred())

				// Generic Ubuntu defaults to Ubuntu2404 for K8s >= 1.34, Ubuntu2204 otherwise
				var fam imagefamily.ImageFamily
				if version.GE(semver.Version{Major: 1, Minor: 34}) {
					fam = &imagefamily.Ubuntu2404{}
				} else {
					fam = &imagefamily.Ubuntu2204{}
				}

				// Verify the version boundaries
				if version.Minor >= 34 {
					Expect(version.Minor).To(BeNumerically(">=", 34))
				} else {
					Expect(version.Minor).To(BeNumerically("<", 34))
				}

				expectedImages := renderExpectedSIGNodeImages(fam, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled(), imagefamily.Ubuntu2004Gen2CVMImageDefinition)
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should select Ubuntu2204 for generic Ubuntu when K8s < 1.34", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
				nodeClass.Spec.FIPSMode = nil
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.33.0")

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Should use Ubuntu2204 for K8s < 1.34
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2204{}, nil, nodeClass.IsTrustedLaunchEnabled(), imagefamily.Ubuntu2004Gen2CVMImageDefinition)
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should select Ubuntu2404 for generic Ubuntu when K8s >= 1.34", func() {
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.UbuntuImageFamily)
				nodeClass.Spec.FIPSMode = nil
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.34.0")

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Should use Ubuntu2404 for K8s >= 1.34
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2404{}, nil, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})

			// Default case when no image family is specified
			It("should select Ubuntu2204 as default when K8s < 1.34 and no image family specified", func() {
				nodeClass.Spec.ImageFamily = nil // No image family specified
				nodeClass.Spec.FIPSMode = nil
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.33.0")

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Should default to Ubuntu2204 for K8s < 1.34
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2204{}, nil, nodeClass.IsTrustedLaunchEnabled(), imagefamily.Ubuntu2004Gen2CVMImageDefinition)
				Expect(foundImages).To(Equal(expectedImages))
			})

			It("should select Ubuntu2404 as default when K8s >= 1.34 and no image family specified", func() {
				nodeClass.Spec.ImageFamily = nil // No image family specified
				nodeClass.Spec.FIPSMode = nil
				nodeClass.Status.KubernetesVersion = lo.ToPtr("1.34.0")

				foundImages, err := nodeImageProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Should default to Ubuntu2404 for K8s >= 1.34
				expectedImages := renderExpectedSIGNodeImages(&imagefamily.Ubuntu2404{}, nil, nodeClass.IsTrustedLaunchEnabled())
				Expect(foundImages).To(Equal(expectedImages))
			})
		})
	})

	Context("Caching tests", func() {
		Context("Latest image refresh", func() {
			BeforeEach(func() {
				testOptions.UseSIG = true
				ctx = options.ToContext(ctx, testOptions)
				nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.Ubuntu2204ImageFamily)
			})

			It("should refresh only after fifteen minutes", func() {
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(sigImageVersion))
				nodeImageVersionsAPI.OverrideNodeImageVersions = []*armcontainerservice.NodeImageVersion{
					{OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr(imagefamily.Ubuntu2204Gen2ImageDefinition), Version: lo.ToPtr(laterSIGImageVersion)},
				}

				fakeClock.Step(imagefamily.LatestImageRefreshInterval - time.Nanosecond)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(sigImageVersion))
				fakeClock.Step(time.Nanosecond)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(laterSIGImageVersion))
			})

			It("should cache a cold-start failure for five minutes and then recover", func() {
				apiErr := fmt.Errorf("node image API unavailable")
				nodeImageVersionsAPI.Error = apiErr

				version, err := nodeImageProvider.GetLatestVersion(ctx, nodeClass)
				Expect(version).To(BeEmpty())
				Expect(err).To(MatchError(apiErr))

				nodeImageVersionsAPI.Error = nil
				fakeClock.Step(imagefamily.LatestImageRetryInterval - time.Nanosecond)
				version, err = nodeImageProvider.GetLatestVersion(ctx, nodeClass)
				Expect(version).To(BeEmpty())
				Expect(err).To(MatchError(apiErr))

				fakeClock.Step(time.Nanosecond)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(sigImageVersion))
			})

			It("should retry failed refreshes within grace and fail once grace expires", func() {
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(sigImageVersion))
				apiErr := fmt.Errorf("node image API unavailable")
				nodeImageVersionsAPI.Error = apiErr

				fakeClock.Step(imagefamily.LatestImageRefreshInterval)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(sigImageVersion))

				nodeImageVersionsAPI.Error = nil
				nodeImageVersionsAPI.OverrideNodeImageVersions = []*armcontainerservice.NodeImageVersion{
					{OS: lo.ToPtr("AKSUbuntu"), SKU: lo.ToPtr(imagefamily.Ubuntu2204Gen2ImageDefinition), Version: lo.ToPtr(laterSIGImageVersion)},
				}
				fakeClock.Step(imagefamily.LatestImageRetryInterval - time.Nanosecond)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(sigImageVersion))
				fakeClock.Step(time.Nanosecond)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(laterSIGImageVersion))

				nodeImageVersionsAPI.Error = apiErr
				fakeClock.Step(imagefamily.LatestImageGracePeriod)
				version, err := nodeImageProvider.GetLatestVersion(ctx, nodeClass)
				Expect(version).To(BeEmpty())
				Expect(err).To(MatchError(apiErr))

				nodeImageVersionsAPI.Error = nil
				fakeClock.Step(imagefamily.LatestImageRetryInterval)
				Expect(nodeImageProvider.GetLatestVersion(ctx, nodeClass)).To(Equal(laterSIGImageVersion))
			})
		})

		It("should get the latest image version independently from the List cache", func() {
			cachedImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			communityImageVersionsAPI.Reset()
			laterCIGImageVersionTest := laterCIGImageVersion
			communityImageVersionsAPI.ImageVersions.Append(&armcompute.CommunityGalleryImageVersion{Name: &laterCIGImageVersionTest})

			latestVersion, err := nodeImageProvider.GetLatestVersion(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(latestVersion).To(Equal(laterCIGImageVersion))

			foundImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(foundImages).To(Equal(cachedImages))
		})

		It("should return an empty latest image version when no images are available", func() {
			communityImageVersionsAPI.Reset()

			latestVersion, err := nodeImageProvider.GetLatestVersion(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(latestVersion).To(BeEmpty())
		})

		It("should ensure List images uses cached data", func() {
			// Parse K8s version to determine ImageFamily versions
			version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
			Expect(err).ToNot(HaveOccurred())

			foundImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			var ubFam imagefamily.ImageFamily
			if version.GE(semver.Version{Major: 1, Minor: 34}) {
				ubFam = &imagefamily.Ubuntu2404{}
			} else {
				ubFam = &imagefamily.Ubuntu2204{}
			}

			expectedImages := renderExpectedCIGNodeImages(ubFam, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))

			communityImageVersionsAPI.Reset()
			laterCIGImageVersionTest := laterCIGImageVersion
			communityImageVersionsAPI.ImageVersions.Append(&armcompute.CommunityGalleryImageVersion{Name: &laterCIGImageVersionTest})

			foundImages, err = nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			// Should still use the old version from cache
			expectedImages = renderExpectedCIGNodeImages(ubFam, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))
		})

		It("should ensure List gets new image data if imageFamily changes", func() {
			// Parse K8s version to determine ImageFamily versions
			version, err := semver.ParseTolerant(strings.TrimPrefix(kubernetesVersion, "v"))
			Expect(err).ToNot(HaveOccurred())

			foundImages, err := nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			var ubFam imagefamily.ImageFamily
			if version.GE(semver.Version{Major: 1, Minor: 34}) {
				ubFam = &imagefamily.Ubuntu2404{}
			} else {
				ubFam = &imagefamily.Ubuntu2204{}
			}

			expectedImages := renderExpectedCIGNodeImages(ubFam, nodeClass.Spec.FIPSMode, cigImageVersion, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))

			communityImageVersionsAPI.Reset()
			laterCIGImageVersionTest := laterCIGImageVersion
			communityImageVersionsAPI.ImageVersions.Append(&armcompute.CommunityGalleryImageVersion{Name: &laterCIGImageVersionTest})

			nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureLinuxImageFamily)

			foundImages, err = nodeImageProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())

			var azFam imagefamily.ImageFamily
			if version.GE(semver.Version{Major: 1, Minor: 32}) {
				azFam = &imagefamily.AzureLinux3{}
			} else {
				azFam = &imagefamily.AzureLinux{}
			}
			// Should use the new version since image family changed
			expectedImages = renderExpectedCIGNodeImages(azFam, nodeClass.Spec.FIPSMode, laterCIGImageVersionTest, nodeClass.IsTrustedLaunchEnabled())
			Expect(foundImages).To(Equal(expectedImages))
		})
	})
})
