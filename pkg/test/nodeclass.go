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

package test

import (
	"context"
	"fmt"
	"sort"

	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/types"
	"github.com/Azure/skewer"
	opstatus "github.com/awslabs/operatorpkg/status"
	"github.com/blang/semver/v4"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	coretest "sigs.k8s.io/karpenter/pkg/test"
)

const (
	DefaultCIGImageVersion = "202501.02.0"
	DefaultSIGImageVersion = "202410.09.0"
)

func AKSNodeClass(options ...AKSNodeClassOption) *v1beta1.AKSNodeClass {
	result := v1beta1.AKSNodeClass{}
	for _, applyOption := range options {
		applyOption(&result)
	}

	return &v1beta1.AKSNodeClass{
		ObjectMeta: coretest.ObjectMeta(result.ObjectMeta),
		Spec:       result.Spec,
		Status:     result.Status,
	}
}

// TODO: Pass in test.Options if we want to use more options within this func
func ApplyDefaultStatus(nodeClass *v1beta1.AKSNodeClass, env *coretest.Environment, useSIG bool) {
	nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)

	testK8sVersion := lo.Must(semver.ParseTolerant(lo.Must(env.KubernetesInterface.Discovery().ServerVersion()).String())).String()
	nodeClass.Status.KubernetesVersion = lo.ToPtr(testK8sVersion)
	nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeKubernetesVersionReady)
	nodeClass.StatusConditions().SetTrue(opstatus.ConditionReady)
	nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeSubnetsReady)
	nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeValidationSucceeded)
	nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeLocalDNSReady)

	if useSIG {
		ApplySIGImages(nodeClass)
	} else {
		ApplyCIGImages(nodeClass)
	}

	nodeClassConditions := nodeClass.GetConditions()
	conditions := make([]opstatus.Condition, 0, len(nodeClassConditions))
	for _, condition := range nodeClassConditions {
		// Using the magic number 1, as it appears the Generation is always equal to 1 on the NodeClass in testing. If that appears to not be the case,
		// than we should add some function for allows bumps as needed to match.
		condition.ObservedGeneration = 1
		conditions = append(conditions, condition)
	}
	nodeClass.SetConditions(conditions)
}

func ApplyCIGImages(nodeClass *v1beta1.AKSNodeClass) {
	ApplyCIGImagesWithVersion(nodeClass, DefaultCIGImageVersion)
}

// ApplyCIGImagesWithVersion applies the expected CIG images to the given AKSNodeClass using the specified image version.
// nodeClass is the AKSNodeClass to which the expected CIG images will be applied.
// cigImageVersion is the version of the CIG images to apply.
func ApplyCIGImagesWithVersion(
	nodeClass *v1beta1.AKSNodeClass,
	cigImageVersion string,
) {
	var kubernetesVersion *version.Version
	if nodeClass.Status.KubernetesVersion != nil {
		kubernetesVersion = version.MustParseSemantic(*nodeClass.Status.KubernetesVersion)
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

	nodeClass.Status.Images = []v1beta1.NodeImage{
		{
			ID: imagefamily.BuildImageIDCIG(galleryURL, gen2, cigImageVersion),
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
			ID: imagefamily.BuildImageIDCIG(galleryURL, gen1, cigImageVersion),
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
			ID: imagefamily.BuildImageIDCIG(galleryURL, arm, cigImageVersion),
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

// ApplySIGImages applies the expected SIG images to the given AKSNodeClass based on the provided Kubernetes version.
// nodeClass is the AKSNodeClass to which the expected SIG images will be applied.
func ApplySIGImages(nodeClass *v1beta1.AKSNodeClass) {
	ApplySIGImagesWithVersion(nodeClass, DefaultSIGImageVersion)
}

func ApplySIGImagesWithVersion(
	nodeClass *v1beta1.AKSNodeClass,
	sigImageVersion string,
) {
	var kubernetesVersion string
	if nodeClass.Status.KubernetesVersion != nil {
		kubernetesVersion = *nodeClass.Status.KubernetesVersion
	}

	var family string
	if nodeClass.Spec.ImageFamily != nil {
		family = *nodeClass.Spec.ImageFamily
	}

	imageFamilyNodeImages := getExpectedTestSIGImages(family, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled(), nodeClass.IsKataEnabled(), sigImageVersion, kubernetesVersion)
	nodeClass.Status.Images = translateToStatusNodeImages(imageFamilyNodeImages)
}

func getExpectedTestSIGImages(
	family string,
	fipsMode *v1beta1.FIPSMode,
	trustedLaunch bool,
	kataEnabled bool,
	version string,
	kubernetesVersion string,
) []imagefamily.NodeImage {
	images := imagefamily.GetImageFamily(
		&family, fipsMode, trustedLaunch, kubernetesVersion, nil,
	).DefaultImages(
		true, fipsMode, trustedLaunch, kataEnabled)
	if (family == "" || family == v1beta1.UbuntuImageFamily || family == v1beta1.Ubuntu2404ImageFamily) &&
		lo.FromPtr(fipsMode) != v1beta1.FIPSModeFIPS && !trustedLaunch && !kataEnabled {
		// Generic Ubuntu retains ordinary 22.04 images but adds CVM 20.04 before 1.34.
		definition := imagefamily.Ubuntu2004Gen2CVMImageDefinition
		if family == v1beta1.Ubuntu2404ImageFamily || imagefamily.UseUbuntu2404(kubernetesVersion) {
			definition = imagefamily.Ubuntu2404Gen2CVMImageDefinition
		}
		images = append(images, types.DefaultImageOutput{
			GalleryResourceGroup: imagefamily.AKSUbuntuResourceGroup,
			GalleryName:          imagefamily.AKSUbuntuGalleryName,
			ImageDefinition:      definition,
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, karpv1.ArchitectureAmd64),
				scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, corev1.NodeSelectorOpIn, v1beta1.HyperVGenerationV2),
				scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, skewer.ConfidentialComputingTypeSNP),
			),
		})
	}
	nodeImages := make([]imagefamily.NodeImage, 0, len(images))
	for _, image := range images {
		nodeImages = append(nodeImages, imagefamily.NodeImage{
			ID:           fmt.Sprintf("/subscriptions/10945678-1234-1234-1234-123456789012/resourceGroups/%s/providers/Microsoft.Compute/galleries/%s/images/%s/versions/%s", image.GalleryResourceGroup, image.GalleryName, image.ImageDefinition, version),
			Version:      version,
			Requirements: image.Requirements,
		})
	}
	return nodeImages
}

func translateToStatusNodeImages(imageFamilyNodeImages []imagefamily.NodeImage) []v1beta1.NodeImage {
	return lo.Map(imageFamilyNodeImages, func(nodeImage imagefamily.NodeImage, _ int) v1beta1.NodeImage {
		reqs := lo.Map(nodeImage.Requirements.NodeSelectorRequirements(), func(item karpv1.NodeSelectorRequirementWithMinValues, _ int) corev1.NodeSelectorRequirement {
			return corev1.NodeSelectorRequirement{Key: item.Key, Operator: item.Operator, Values: item.Values}
		})

		// sorted for consistency
		sort.Slice(reqs, func(i, j int) bool {
			if len(reqs[i].Key) != len(reqs[j].Key) {
				return len(reqs[i].Key) < len(reqs[j].Key)
			}
			return reqs[i].Key < reqs[j].Key
		})
		return v1beta1.NodeImage{
			ID:           nodeImage.ID,
			Requirements: reqs,
		}
	})
}

func AKSNodeClassFieldIndexer(ctx context.Context) func(cache.Cache) error {
	return func(c cache.Cache) error {
		return c.IndexField(ctx, &karpv1.NodeClaim{}, "spec.nodeClassRef.name", func(obj client.Object) []string {
			nc := obj.(*karpv1.NodeClaim)
			if nc.Spec.NodeClassRef == nil {
				return []string{""}
			}
			return []string{nc.Spec.NodeClassRef.Name}
		})
	}
}
