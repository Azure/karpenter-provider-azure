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
	"fmt"

	v1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/bootstrap"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/customscriptsbootstrap"
	types "github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/types"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/launchtemplate/parameters"
	"github.com/samber/lo"
)

const (
	AzureContainerLinuxGen2ImageDefinition        = "aclgen2TL"
	AzureContainerLinuxGen2ArmImageDefinition     = "aclgen2arm64TL"
	AzureContainerLinuxGen2FIPSImageDefinition    = "aclgen2fipsTL"
	AzureContainerLinuxGen2ArmFIPSImageDefinition = "aclgen2arm64fipsTL"
)

// ACLCandidateImage returns only the configured candidate, never a published-image fallback.
// The metadata is supplied by CI; the Machine API remains responsible for authorizing access.
func ACLCandidateImage(ctx context.Context, nodeClass *v1beta1.AKSNodeClass) (*NodeImage, error) {
	opts := options.FromContext(ctx)
	if opts.TestOnlyACLImageID == "" || lo.FromPtr(nodeClass.Spec.ImageFamily) != v1beta1.AzureContainerLinuxImageFamily {
		return nil, nil
	}
	if err := opts.ValidateTestOnlyACLImage(); err != nil {
		return nil, err
	}
	id, err := opts.TestOnlyACLImageResourceID()
	if err != nil {
		return nil, err
	}
	if !nodeClass.IsVTPMEnabled() || !nodeClass.IsSecureBootEnabled() || nodeClass.IsKataEnabled() ||
		nodeClass.IsFIPSEnabled() != (opts.TestOnlyACLImageFIPSMode == string(v1beta1.FIPSModeFIPS)) {
		return nil, fmt.Errorf("ACL candidate image requires matching FIPS mode, vTPM, Secure Boot, and no Kata")
	}
	if nodeClass.Spec.Versions != nil && nodeClass.Spec.Versions.NodeImageVersion != nil {
		return nil, fmt.Errorf("ACL candidate images cannot be combined with nodeImageVersion pinning")
	}
	return &NodeImage{
		ID:      opts.TestOnlyACLImageID,
		Version: id.Name,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(v1.LabelArchStable, v1.NodeSelectorOpIn, opts.TestOnlyACLImageArchitecture),
			scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, v1.NodeSelectorOpIn, v1beta1.HyperVGenerationV2),
		),
	}, nil
}

type AzureContainerLinux struct {
	Options *parameters.StaticParameters
}

func (a AzureContainerLinux) Name() string {
	return v1beta1.AzureContainerLinuxImageFamily
}

func (a AzureContainerLinux) DefaultImages(useSIG bool, fipsMode *v1beta1.FIPSMode, trustedLaunch bool, kataEnabled bool) []types.DefaultImageOutput {
	// ACL requires Machine API, whose image conversion currently supports only SIG IDs.
	// ACL has no non-Trusted Launch or Kata variants.
	if !useSIG || !trustedLaunch || kataEnabled {
		return []types.DefaultImageOutput{}
	}
	if lo.FromPtr(fipsMode) == v1beta1.FIPSModeFIPS {
		return []types.DefaultImageOutput{
			azureContainerLinuxImage(AzureContainerLinuxGen2FIPSImageDefinition, "aks-acl-gen2-fips-tl", karpv1.ArchitectureAmd64),
			azureContainerLinuxImage(AzureContainerLinuxGen2ArmFIPSImageDefinition, "aks-acl-arm64-gen2-fips-tl", karpv1.ArchitectureArm64),
		}
	}
	return []types.DefaultImageOutput{
		azureContainerLinuxImage(AzureContainerLinuxGen2ImageDefinition, "aks-acl-gen2-tl", karpv1.ArchitectureAmd64),
		azureContainerLinuxImage(AzureContainerLinuxGen2ArmImageDefinition, "aks-acl-arm64-gen2-tl", karpv1.ArchitectureArm64),
	}
}

func azureContainerLinuxImage(imageDefinition, distro, architecture string) types.DefaultImageOutput {
	return types.DefaultImageOutput{
		GalleryResourceGroup: AKSAzureLinuxResourceGroup,
		GalleryName:          AKSAzureLinuxGalleryName,
		ImageDefinition:      imageDefinition,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(v1.LabelArchStable, v1.NodeSelectorOpIn, architecture),
			scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, v1.NodeSelectorOpIn, v1beta1.HyperVGenerationV2),
		),
		Distro: distro,
	}
}

type unsupportedScriptlessBootstrap struct{}

func (unsupportedScriptlessBootstrap) Script() (string, error) {
	return "", fmt.Errorf("AzureContainerLinux requires an AKS Machine API provision mode")
}

type unsupportedCustomScriptsBootstrap struct{}

func (unsupportedCustomScriptsBootstrap) GetCustomDataAndCSE(context.Context) (string, string, error) {
	return "", "", fmt.Errorf("AzureContainerLinux requires an AKS Machine API provision mode")
}

func (a AzureContainerLinux) ScriptlessCustomData(
	_ *bootstrap.KubeletConfiguration,
	_ []v1.Taint,
	_ map[string]string,
	_ *string,
	_ *cloudprovider.InstanceType,
) bootstrap.Bootstrapper {
	return unsupportedScriptlessBootstrap{}
}

func (a AzureContainerLinux) CustomScriptsNodeBootstrapping(
	_ *bootstrap.KubeletConfiguration,
	_ []v1.Taint,
	_ []v1.Taint,
	_ map[string]string,
	_ *cloudprovider.InstanceType,
	_ string,
	_ string,
	_ types.NodeBootstrappingAPI,
	_ *v1beta1.FIPSMode,
	_ *v1beta1.WorkloadRuntime,
	_ *v1beta1.LocalDNS,
	_ *v1beta1.ArtifactStreaming,
	_ *v1beta1.LinuxOSConfiguration,
	_ *bool,
	_ *bool,
) customscriptsbootstrap.Bootstrapper {
	return unsupportedCustomScriptsBootstrap{}
}
