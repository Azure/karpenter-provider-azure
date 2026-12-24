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

package status_test

import (
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclass/status"
	"github.com/Azure/karpenter-provider-azure/pkg/fake"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/test"

	"github.com/samber/lo"

	opstatus "github.com/awslabs/operatorpkg/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

const (
	oldcigImageVersion   = "202410.09.0"
	newCIGImageVersion   = "202501.02.0"
	oldSIGImageVersion   = "202410.09.0"
	newSIGImageVersion   = "202608.26.0"
	rollbackImageVersion = "202409.03.0"
)

func getExpectedTestCommunityImages(
	k8sVersion string,
	apiVersion string,
) []v1beta1.NodeImage {
	//TODO: This is too close to replicating the logic in the actual controller;
	// We should instead assert on properties of the resulting NodeImage objects rather than replicating the controller logic.
	var kubernetesVersion *version.Version
	if k8sVersion != "" {
		kubernetesVersion = version.MustParseSemantic(k8sVersion)
	}

	galleryURL := "AKSUbuntu-38d80f77-467a-481f-a8d4-09b6d4220bd2"
	gen1 := imagefamily.Ubuntu2204Gen1ImageDefinition
	gen2 := imagefamily.Ubuntu2204Gen2ImageDefinition
	arm := imagefamily.Ubuntu2204Gen2ArmImageDefinition

	// From Kubernetes version 1.34, default to Ubuntu 2404
	v134 := version.MustParse("1.34.0")
	if kubernetesVersion != nil && kubernetesVersion.AtLeast(v134) {
		// Logic for Ubuntu 2404 images can be added here
		gen1 = imagefamily.Ubuntu2404Gen1ImageDefinition
		gen2 = imagefamily.Ubuntu2404Gen2ImageDefinition
		arm = imagefamily.Ubuntu2404Gen2ArmImageDefinition
	}

	return []v1beta1.NodeImage{
		{
			ID: imagefamily.BuildImageIDCIG(galleryURL, gen2, apiVersion),
			Requirements: []corev1.NodeSelectorRequirement{
				{
					Key:      corev1.LabelArchStable,
					Operator: "In",
					Values:   []string{"amd64"},
				},
				{
					Key:      v1beta1.LabelSKUHyperVGeneration,
					Operator: "In",
					Values:   []string{"2"},
				},
			},
		},
		{
			ID: imagefamily.BuildImageIDCIG(galleryURL, gen1, apiVersion),
			Requirements: []corev1.NodeSelectorRequirement{
				{
					Key:      corev1.LabelArchStable,
					Operator: "In",
					Values:   []string{"amd64"},
				},
				{
					Key:      v1beta1.LabelSKUHyperVGeneration,
					Operator: "In",
					Values:   []string{"1"},
				},
			},
		},
		{
			ID: imagefamily.BuildImageIDCIG(galleryURL, arm, apiVersion),
			Requirements: []corev1.NodeSelectorRequirement{
				{
					Key:      corev1.LabelArchStable,
					Operator: "In",
					Values:   []string{"arm64"},
				},
				{
					Key:      v1beta1.LabelSKUHyperVGeneration,
					Operator: "In",
					Values:   []string{"2"},
				},
			},
		},
	}
}

func getExpectedTestSIGImages(version string) []v1beta1.NodeImage {
	nodeClass := test.AKSNodeClass()
	nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
	test.ApplySIGImagesWithVersion(nodeClass, version)
	return nodeClass.Status.Images
}

func getClosedMWConfigMap() *corev1.ConfigMap {
	configMap := getEmptyMWConfigMap()
	startTime := time.Now().Add(time.Hour).UTC()
	endTime := time.Now().Add(2 * time.Hour).UTC()
	configMap.Data["aksManagedNodeOSUpgradeSchedule-start"] = startTime.Format(time.RFC3339)
	configMap.Data["aksManagedNodeOSUpgradeSchedule-end"] = endTime.Format(time.RFC3339)
	return configMap
}

func getOpenMWConfigMap() *corev1.ConfigMap {
	configMap := getEmptyMWConfigMap()
	startTime := time.Now().Add(-time.Hour).UTC()
	endTime := time.Now().Add(time.Hour).UTC()
	configMap.Data["aksManagedNodeOSUpgradeSchedule-start"] = startTime.Format(time.RFC3339)
	configMap.Data["aksManagedNodeOSUpgradeSchedule-end"] = endTime.Format(time.RFC3339)
	return configMap
}

func getEmptyMWConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "upcoming-maintenance-window",
			Namespace: "kube-system",
		},
		Data: map[string]string{},
	}
}

// getEmptyValuesMWConfigMap returns a ConfigMap with all maintenance window keys present
// but with empty string values, which may be observed under some circumstances
func getEmptyValuesMWConfigMap() *corev1.ConfigMap {
	configMap := getEmptyMWConfigMap()
	configMap.Data["aksManagedAutoUpgradeSchedule-start"] = ""
	configMap.Data["aksManagedAutoUpgradeSchedule-end"] = ""
	configMap.Data["aksManagedNodeOSUpgradeSchedule-start"] = ""
	configMap.Data["aksManagedNodeOSUpgradeSchedule-end"] = ""
	configMap.Data["default-start"] = ""
	configMap.Data["default-end"] = ""
	return configMap
}

var _ = Describe("NodeClass NodeImage Status Controller", func() {
	var nodeClass *v1beta1.AKSNodeClass

	BeforeEach(func() {
		nodeClass = test.AKSNodeClass()
	})

	testCases := []struct {
		name           string
		useSIG         bool
		oldVersion     string
		latestVersion  string
		expectedImages func(string) []v1beta1.NodeImage
	}{
		{
			name:          "CIG",
			oldVersion:    oldcigImageVersion,
			latestVersion: newCIGImageVersion,
			expectedImages: func(api string) []v1beta1.NodeImage {
				return getExpectedTestCommunityImages(env.Version.String(), api)
			},
		},
		{
			name:           "SIG",
			useSIG:         true,
			oldVersion:     oldSIGImageVersion,
			latestVersion:  newSIGImageVersion,
			expectedImages: getExpectedTestSIGImages,
		},
	}

	for _, testCase := range testCases {

		Context("with "+testCase.name, func() {
			BeforeEach(func() {
				if testCase.useSIG {
					ctx = test.Options(test.OptionsFields{
						UseSIG:            lo.ToPtr(true),
						SIGSubscriptionID: lo.ToPtr("10945678-1234-1234-1234-123456789012"),
					}).ToContext(ctx)
					return
				}

				cigImageVersionTest := testCase.latestVersion
				azureEnv.CommunityImageVersionsAPI.ImageVersions.Append(&armcompute.CommunityGalleryImageVersion{Name: &cigImageVersionTest})
			})

			It("should init Images and its readiness on AKSNodeClass", func() {
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)

				ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
			})

			It("should update Images and its readiness on AKSNodeClass", func() {
				nodeClass.Status.Images = testCase.expectedImages(testCase.oldVersion)
				nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)

				ExpectApplied(ctx, env.Client, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)

				Expect(nodeClass.Status.Images).To(HaveExactElements(testCase.expectedImages(testCase.oldVersion)))
				Expect(nodeClass.StatusConditions().IsTrue(v1beta1.ConditionTypeImagesReady)).To(BeTrue())

				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)

				Expect(nodeClass.Status.Images).To(HaveExactElements(testCase.expectedImages(testCase.latestVersion)))
				Expect(nodeClass.StatusConditions().IsTrue(v1beta1.ConditionTypeImagesReady)).To(BeTrue())
			})

			Context("NodeImageReconciler direct tests", func() {
				BeforeEach(func() {
					// Setup NodeClass
					nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
					nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)

					nodeClass.Status.Images = testCase.expectedImages(testCase.oldVersion)
					nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
				})

				When("versions are requested", func() {
					var imageReconciler *status.NodeImageReconciler

					BeforeEach(func() {
						imageReconciler = status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "kube-system")
						ExpectApplied(ctx, env.Client, getClosedMWConfigMap())

						nodeClass.Status.ObservedVersions = &v1beta1.ObservedVersions{
							CurrentControlPlaneKubernetesVersion: lo.ToPtr(testK8sVersion),
							LatestImageVersion:                   lo.ToPtr(testCase.latestVersion),
						}
					})

					It("should bypass the maintenance window when images are not ready", func() {
						nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "KubernetesVersionChanged", "Kubernetes version changed")
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})

					It("should recover after an invalid image version is corrected", func() {
						nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "NodeImageVersionInvalid", "invalid image version")
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr(testCase.latestVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})

					It("should replace image suffixes with the requested version outside the maintenance window", func() {
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr(testCase.oldVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.oldVersion, testCase.expectedImages)
					})

					It("should immediately return to the latest image when the pin is removed", func() {
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr(testCase.oldVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
						Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason).To(Equal("NodeImageVersionPinned"))

						nodeClass.Spec.Versions.NodeImageVersion = nil
						_, err = imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
						Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason).NotTo(Equal("NodeImageVersionPinned"))
					})

					It("should reject an image version that was not found in status", func() {
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr("not-found"),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						condition := nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady)
						Expect(condition.IsFalse()).To(BeTrue())
						Expect(condition.Reason).To(Equal("NodeImageVersionInvalid"))
						Expect(nodeClass.Status.Images).To(HaveExactElements(testCase.expectedImages(testCase.oldVersion)))
					})

					It("should reject a malformed image version", func() {
						malformedImageVersion := "invalid/version"
						nodeClass.Status.ObservedVersions.LatestImageVersion = &malformedImageVersion
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr(malformedImageVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						condition := nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady)
						Expect(condition.IsFalse()).To(BeTrue())
						Expect(condition.Reason).To(Equal("RequestedNodeImageVersionUnavailable"))
						Expect(nodeClass.Status.Images).To(HaveExactElements(testCase.expectedImages(testCase.oldVersion)))
					})

					It("should roll back to a recently used image version outside the maintenance window", func() {
						nodeClass.Status.ObservedVersions.RecentlyUsedVersions = []v1beta1.RecentlyUsedVersion{
							{
								NodeImageVersion:  lo.ToPtr(rollbackImageVersion),
								KubernetesVersion: lo.ToPtr(testK8sVersion),
							},
						}
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr(rollbackImageVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, rollbackImageVersion, testCase.expectedImages)
					})

					It("should reject a rollback image paired with a different Kubernetes version", func() {
						nodeClass.Status.ObservedVersions.RecentlyUsedVersions = []v1beta1.RecentlyUsedVersion{
							{
								NodeImageVersion:  lo.ToPtr(rollbackImageVersion),
								KubernetesVersion: lo.ToPtr(oldK8sVersion),
							},
						}
						nodeClass.Spec.Versions = &v1beta1.Versions{
							KubernetesVersion: lo.ToPtr(testK8sVersion),
							NodeImageVersion:  lo.ToPtr(rollbackImageVersion),
						}

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						condition := nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady)
						Expect(condition.IsFalse()).To(BeTrue())
						Expect(condition.Reason).To(Equal("RollbackTargetKubernetesVersionMismatch"))
						Expect(nodeClass.Status.Images).To(HaveExactElements(testCase.expectedImages(testCase.oldVersion)))
					})

				})

				When("SYSTEM_NAMESPACE is set", func() {
					var (
						imageReconciler *status.NodeImageReconciler
					)

					BeforeEach(func() {
						imageReconciler = status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "kube-system")
					})

					It("Should update NodeImages when ConfigMap is missing (fail open)", func() {
						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})

					It("Should not update NodeImages when maintenance window is not open", func() {
						ExpectApplied(ctx, env.Client, getClosedMWConfigMap())

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.oldVersion, testCase.expectedImages)
					})

					It("Should update NodeImages when ConfigMap is empty (maintenance window undefined)", func() {
						ExpectApplied(ctx, env.Client, getEmptyMWConfigMap())

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})

					It("Should update NodeImages when ConfigMap has keys with empty string values (fail open)", func() {
						ExpectApplied(ctx, env.Client, getEmptyValuesMWConfigMap())

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})

					It("Should update NodeImages when maintenance window is open", func() {
						ExpectApplied(ctx, env.Client, getOpenMWConfigMap())

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})

					It("Should error when ConfigMap is malformed (missing endtime)", func() {
						configMap := getOpenMWConfigMap()
						delete(configMap.Data, "aksManagedNodeOSUpgradeSchedule-end")
						ExpectApplied(ctx, env.Client, configMap)

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(ContainSubstring("unexpected state, with incomplete maintenance window data for channel aksManagedNodeOSUpgradeSchedule"))

						ExpectReadyWithImages(nodeClass, testCase.oldVersion, testCase.expectedImages)
					})

					It("Should error when ConfigMap is malformed (invalid timestamp)", func() {
						configMap := getOpenMWConfigMap()
						configMap.Data["aksManagedNodeOSUpgradeSchedule-end"] = "invalid-timestamp"
						ExpectApplied(ctx, env.Client, configMap)

						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(ContainSubstring("error parsing maintenance window end time for channel aksManagedNodeOSUpgradeSchedule"))

						ExpectReadyWithImages(nodeClass, testCase.oldVersion, testCase.expectedImages)
					})
				})

				When("the system namespace is not set", func() {
					var (
						imageReconciler *status.NodeImageReconciler
					)

					BeforeEach(func() {
						imageReconciler = status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "")
					})

					It("Should update NodeImages (fail open)", func() {
						_, err := imageReconciler.Reconcile(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())

						ExpectReadyWithImages(nodeClass, testCase.latestVersion, testCase.expectedImages)
					})
				})
			})
		})
	}

	DescribeTable("should refresh legacy ACL requirements without upgrading images outside maintenance", func(fipsMode v1beta1.FIPSMode) {
		ctx = test.Options(test.OptionsFields{
			UseSIG:            lo.ToPtr(true),
			SIGSubscriptionID: lo.ToPtr("10945678-1234-1234-1234-123456789012"),
		}).ToContext(ctx)
		// Seed CVM variants locally until they appear in the feed snapshot.
		versions, err := azureEnv.NodeImageVersionsAPI.List(ctx, fake.Region)
		Expect(err).ToNot(HaveOccurred())
		azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = append([]*armcontainerservice.NodeImageVersion{}, versions...)
		for _, definition := range []string{imagefamily.AzureContainerLinuxGen2CVMImageDefinition, imagefamily.AzureContainerLinuxGen2FIPSCVMImageDefinition} {
			azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = append(azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions, &armcontainerservice.NodeImageVersion{
				FullName: lo.ToPtr("AKSAzureLinux-" + definition + "-" + newSIGImageVersion),
				OS:       lo.ToPtr("AKSAzureLinux"),
				SKU:      lo.ToPtr(definition),
				Version:  lo.ToPtr(newSIGImageVersion),
			})
		}
		nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
		nodeClass.Spec.FIPSMode = lo.ToPtr(fipsMode)
		nodeClass.Spec.Security = &v1beta1.Security{TrustedLaunch: &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)}}
		nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
		nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
		nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
		test.ApplySIGImagesWithVersion(nodeClass, newSIGImageVersion)
		expectedImages := nodeClass.Status.Images
		test.ApplySIGImagesWithVersion(nodeClass, oldSIGImageVersion)
		// Pre-upgrade status contains only TL images, without an SNP discriminator.
		nodeClass.Status.Images = nodeClass.Status.Images[:2]
		for i := range nodeClass.Status.Images {
			expectedImages[i].ID = nodeClass.Status.Images[i].ID
			nodeClass.Status.Images[i].Requirements = lo.Filter(nodeClass.Status.Images[i].Requirements, func(req corev1.NodeSelectorRequirement, _ int) bool {
				return req.Key != v1beta1.LabelSKUConfidentialComputingType
			})
		}
		nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
		ExpectApplied(ctx, env.Client, getClosedMWConfigMap())
		imageReconciler := status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "kube-system")
		resolver := imagefamily.NewDefaultResolver(nil, nil, nil, nil)
		instanceType := &cloudprovider.InstanceType{
			Name: "test-snp",
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, corev1.NodeSelectorOpIn, v1beta1.HyperVGenerationV2),
				scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, "SNP"),
			),
		}
		_, err = resolver.ResolveNodeImageFromNodeClass(nodeClass, instanceType)
		Expect(err).To(MatchError(ContainSubstring("no compatible images found")))

		_, err = imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.Status.Images).To(HaveExactElements(expectedImages))
		Expect(nodeClass.StatusConditions().IsTrue(v1beta1.ConditionTypeImagesReady)).To(BeTrue())
		Expect(lo.FromPtr(nodeClass.Status.ObservedVersions.LatestImageVersion)).To(Equal(newSIGImageVersion))
		for i, image := range nodeClass.Status.Images {
			if i == 2 {
				Expect(image.IsConfidentialVMImage()).To(BeTrue())
			} else {
				Expect(lo.ContainsBy(image.Requirements, func(req corev1.NodeSelectorRequirement) bool {
					return req.Key == v1beta1.LabelSKUConfidentialComputingType
				})).To(BeFalse())
			}
		}
		imageID, err := resolver.ResolveNodeImageFromNodeClass(nodeClass, instanceType)
		Expect(err).ToNot(HaveOccurred())
		Expect(imageID).To(Equal(expectedImages[2].ID))
		definition := imagefamily.AzureContainerLinuxGen2CVMImageDefinition
		if fipsMode == v1beta1.FIPSModeFIPS {
			definition = imagefamily.AzureContainerLinuxGen2FIPSCVMImageDefinition
		}
		Expect(imageID).To(HaveSuffix("/images/" + definition + "/versions/" + newSIGImageVersion))
		instanceType.Requirements[v1beta1.LabelSKUConfidentialComputingType] = scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, "None")
		nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
		imageID, err = resolver.ResolveNodeImageFromNodeClass(nodeClass, instanceType)
		Expect(err).ToNot(HaveOccurred())
		Expect(imageID).To(Equal(expectedImages[0].ID))

		_, err = imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.Status.Images).To(HaveExactElements(expectedImages))
	},
		Entry("non-FIPS", v1beta1.FIPSModeDisabled),
		Entry("FIPS", v1beta1.FIPSModeFIPS),
	)

	DescribeTable("should reconcile missing confidential images without upgrading ordinary images outside maintenance", func(fipsMode v1beta1.FIPSMode) {
		ctx = test.Options(test.OptionsFields{UseSIG: lo.ToPtr(true)}).ToContext(ctx)
		nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
		nodeClass.Spec.FIPSMode = lo.ToPtr(fipsMode)
		nodeClass.Spec.Security = &v1beta1.Security{
			ConfidentialVM: lo.ToPtr(true),
			TrustedLaunch:  &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)},
		}
		nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
		nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
		definitions := []string{imagefamily.AzureContainerLinuxGen2ImageDefinition, imagefamily.AzureContainerLinuxGen2ArmImageDefinition}
		cvmDefinition := imagefamily.AzureContainerLinuxGen2CVMImageDefinition
		if fipsMode == v1beta1.FIPSModeFIPS {
			definitions = []string{imagefamily.AzureContainerLinuxGen2FIPSImageDefinition, imagefamily.AzureContainerLinuxGen2ArmFIPSImageDefinition}
			cvmDefinition = imagefamily.AzureContainerLinuxGen2FIPSCVMImageDefinition
		}
		azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = lo.Map(definitions, func(definition string, _ int) *armcontainerservice.NodeImageVersion {
			return &armcontainerservice.NodeImageVersion{OS: lo.ToPtr("AKSAzureLinux"), SKU: lo.ToPtr(definition), Version: lo.ToPtr(oldSIGImageVersion)}
		})
		ExpectApplied(ctx, env.Client, getClosedMWConfigMap())
		imageReconciler := status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "kube-system")
		result, err := imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason).To(Equal("ConfidentialVMImageNotFound"))
		Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).IsFalse()).To(BeTrue())
		Expect(nodeClass.Status.Images).To(HaveLen(2))
		ordinaryImages := append([]v1beta1.NodeImage{}, nodeClass.Status.Images...)
		for _, image := range ordinaryImages {
			Expect(image.ID).To(HaveSuffix("/versions/" + oldSIGImageVersion))
			Expect(image.IsConfidentialVMImage()).To(BeFalse())
		}

		By("retrying with newer ordinary images while SNP remains missing")
		for _, image := range azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions {
			image.Version = lo.ToPtr(newSIGImageVersion)
		}
		azureEnv.NodeImagesCache.Flush()
		_, err = imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.Status.Images).To(Equal(ordinaryImages))
		Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).IsFalse()).To(BeTrue())

		By("allowing ordinary TL images when confidentialVM is false")
		nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
		_, err = imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.StatusConditions().IsTrue(v1beta1.ConditionTypeImagesReady)).To(BeTrue())
		Expect(nodeClass.Status.Images).To(Equal(ordinaryImages))
		nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(true)
		_, err = imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).IsFalse()).To(BeTrue())

		By("recovering when SNP is published without upgrading existing ordinary images")
		azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = append(azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions,
			&armcontainerservice.NodeImageVersion{OS: lo.ToPtr("AKSAzureLinux"), SKU: lo.ToPtr(cvmDefinition), Version: lo.ToPtr(newSIGImageVersion)})
		azureEnv.NodeImagesCache.Flush()
		_, err = imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.StatusConditions().IsTrue(v1beta1.ConditionTypeImagesReady)).To(BeTrue())
		Expect(nodeClass.Status.Images).To(HaveLen(3))
		Expect(nodeClass.Status.Images[:2]).To(Equal(ordinaryImages))
		Expect(nodeClass.Status.Images[2].IsConfidentialVMImage()).To(BeTrue())
		Expect(nodeClass.Status.Images[2].ID).To(HaveSuffix("/images/" + cvmDefinition + "/versions/" + newSIGImageVersion))
	},
		Entry("non-FIPS", v1beta1.FIPSModeDisabled),
		Entry("FIPS", v1beta1.FIPSModeFIPS),
	)

	DescribeTable("should report missing confidential images even when the entire inventory is empty", func(fipsMode v1beta1.FIPSMode) {
		ctx = test.Options(test.OptionsFields{UseSIG: lo.ToPtr(true)}).ToContext(ctx)
		nodeClass.Spec.ImageFamily = lo.ToPtr(v1beta1.AzureContainerLinuxImageFamily)
		nodeClass.Spec.FIPSMode = lo.ToPtr(fipsMode)
		nodeClass.Spec.Security = &v1beta1.Security{
			ConfidentialVM: lo.ToPtr(true),
			TrustedLaunch:  &v1beta1.TrustedLaunch{VTPM: lo.ToPtr(true), SecureBoot: lo.ToPtr(true)},
		}
		nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
		nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
		azureEnv.NodeImageVersionsAPI.OverrideNodeImageVersions = []*armcontainerservice.NodeImageVersion{}
		imageReconciler := status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "")
		for range 2 {
			result, err := imageReconciler.Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
			Expect(nodeClass.Status.Images).To(BeEmpty())
			condition := nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady)
			Expect(condition.IsFalse()).To(BeTrue())
			Expect(condition.Reason).To(Equal("ConfidentialVMImageNotFound"))
		}
		nodeClass.Spec.Security.ConfidentialVM = lo.ToPtr(false)
		_, err := imageReconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason).To(Equal("ImagesNotFound"))
	},
		Entry("non-FIPS", v1beta1.FIPSModeDisabled),
		Entry("FIPS", v1beta1.FIPSModeFIPS),
	)

	Context("FIPS Validation With UseSIG", func() {
		var imageReconciler *status.NodeImageReconciler

		BeforeEach(func() {
			ctx = test.Options(test.OptionsFields{
				UseSIG: lo.ToPtr(false),
			}).ToContext(ctx)

			nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
			nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
			nodeClass.Status.Images = getExpectedTestCommunityImages(testK8sVersion, oldcigImageVersion)
			nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
			imageReconciler = status.NewNodeImageReconciler(azureEnv.ImageProvider, env.KubernetesInterface, "")
		})

		It("images ready status should be false if FIPS is enabled but UseSIG is false", func() {
			nodeClass.Spec.FIPSMode = &v1beta1.FIPSModeFIPS
			imageFamily := v1beta1.AzureLinuxImageFamily
			nodeClass.Spec.ImageFamily = &imageFamily

			result, err := imageReconciler.Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
			Expect(nodeClass.Status.Images).To(BeNil())

			condition := nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady)
			Expect(condition.IsFalse()).To(BeTrue())
			Expect(condition.Reason).To(Equal("SIGRequiredForFIPS"))
			Expect(condition.Message).To(Equal("FIPS images require UseSIG to be enabled, but UseSIG is false (note: UseSIG is only supported in AKS managed NAP)"))

			readyCondition := nodeClass.StatusConditions().Get(opstatus.ConditionReady)
			Expect(readyCondition.IsFalse()).To(BeTrue())
		})
	})
})

func ExpectReadyWithImages(nodeClass *v1beta1.AKSNodeClass, version string, expectedImages func(string) []v1beta1.NodeImage) {
	GinkgoHelper()

	Expect(nodeClass.Status.Images).To(HaveExactElements(expectedImages(version)))
	Expect(nodeClass.StatusConditions().IsTrue(v1beta1.ConditionTypeImagesReady)).To(BeTrue())
}
