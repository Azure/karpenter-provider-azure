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
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/logging"
	"github.com/Azure/karpenter-provider-azure/pkg/metrics"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/bootstrap"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/customscriptsbootstrap"
	types "github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily/types"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/instancetype"
	template "github.com/Azure/karpenter-provider-azure/pkg/providers/launchtemplate/parameters"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/localdns"
	"github.com/Azure/karpenter-provider-azure/pkg/utils"
	"github.com/Azure/skewer"
	"github.com/samber/lo"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

type Resolver interface {
	Resolve(
		ctx context.Context,
		nodeClass *v1beta1.AKSNodeClass,
		nodeClaim *karpv1.NodeClaim,
		instanceType *cloudprovider.InstanceType,
		staticParameters *template.StaticParameters) (*template.Parameters, error)
	ResolveNodeImageFromNodeClass(nodeClass *v1beta1.AKSNodeClass, instanceType *cloudprovider.InstanceType) (string, error)
}

// assert that defaultResolver implements Resolver interface
var _ Resolver = &defaultResolver{}

// defaultResolver is able to fill-in dynamic launch template parameters
// ATTENTION!!!: changes here may NOT be effective on AKS machine nodes (ProvisionModeAKSMachineAPI); See aksmachineinstance.go/aksmachineinstancehelpers.go.
// Refactoring for code unification is not being invested immediately.
type defaultResolver struct {
	nodeBootstrappingProvider types.NodeBootstrappingAPI
	imageProvider             *provider
	instanceTypeProvider      instancetype.Provider
}

// ImageFamily can be implemented to override the default logic for generating dynamic launch template parameters
// ATTENTION!!!: changes here may NOT be effective on AKS machine nodes (ProvisionModeAKSMachineAPI); See aksmachineinstance.go/aksmachineinstancehelpers.go.
// Refactoring for code unification is not being invested immediately.
type ImageFamily interface {
	ScriptlessCustomData(
		kubeletConfig *bootstrap.KubeletConfiguration,
		taints []corev1.Taint,
		labels map[string]string,
		caBundle *string,
		instanceType *cloudprovider.InstanceType,
	) bootstrap.Bootstrapper
	CustomScriptsNodeBootstrapping(
		kubeletConfig *bootstrap.KubeletConfiguration,
		taints []corev1.Taint,
		startupTaints []corev1.Taint,
		labels map[string]string,
		instanceType *cloudprovider.InstanceType,
		imageDistro string,
		storageProfile string,
		nodeBootstrappingClient types.NodeBootstrappingAPI,
		fipsMode *v1beta1.FIPSMode,
		workloadRuntime *v1beta1.WorkloadRuntime,
		localDNS *v1beta1.LocalDNS,
		artifactStreaming *v1beta1.ArtifactStreaming,
		linuxOSConfig *v1beta1.LinuxOSConfiguration,
		vtpmEnabled *bool,
		secureBootEnabled *bool,
	) customscriptsbootstrap.Bootstrapper
	Name() string
	// DefaultImages returns supported AKS node image definitions for this ImageFamily.
	// Our Image Selection logic relies on the ordering of the default images to be ordered from most preferred to least, then we will select the latest image version available for that CommunityImage definition.
	// Our Release pipeline ensures all images are released together within 24 hours of each other for community image gallery, so selecting based on image feature priorities, then by date, and not vice-versa is acceptable.
	// If fipsMode is FIPSModeFIPS or trustedLaunch is enabled, only matching feature-specific images will be returned.
	// If kataEnabled is true, only the AKS Pod Sandboxing (Kata) image variant is
	// returned (AzureLinux 3 only; other families return no images, as Kata is enforced to
	// AzureLinux by AKSNodeClass CEL validation).
	DefaultImages(useSIG bool, fipsMode *v1beta1.FIPSMode, trustedLaunch bool, kataEnabled bool) []types.DefaultImageOutput
}

// NewDefaultResolver constructs a new launch template Resolver
func NewDefaultResolver(_ client.Client, imageProvider *provider, instanceTypeProvider instancetype.Provider, nodeBootstrappingClient types.NodeBootstrappingAPI) *defaultResolver {
	return &defaultResolver{
		imageProvider:             imageProvider,
		nodeBootstrappingProvider: nodeBootstrappingClient,
		instanceTypeProvider:      instanceTypeProvider,
	}
}

// Resolve fills in dynamic launch template parameters.
// The name "imageFamilyResolver.Resolve()" is potentially misleading here.
// Suggestion: refactor would help, but this won't be used by PROVISION_MODE=aksmachineapi anyway. May not be worth it.
// ATTENTION!!!: changes here may NOT be effective on AKS machine nodes (ProvisionModeAKSMachineAPI); See aksmachineinstance.go/aksmachineinstancehelpers.go.
// Refactoring for code unification is not being invested immediately.
func (r *defaultResolver) Resolve(
	ctx context.Context,
	nodeClass *v1beta1.AKSNodeClass,
	nodeClaim *karpv1.NodeClaim,
	instanceType *cloudprovider.InstanceType,
	staticParameters *template.StaticParameters,
) (*template.Parameters, error) {
	kubernetesVersion, err := nodeClass.GetKubernetesVersion()
	if err != nil {
		return nil, err
	}

	// The aksscriptless path builds node custom data locally and has no way to install the Kata host
	// stack, so fail loudly rather than silently provisioning a standard OCI runtime. The
	// bootstrappingclient path sends the runtime to the RP (see provisionclientbootstrap.go) and the
	// AKS machine API path sets it on the machine object, so both are fine.
	if nodeClass.IsKataEnabled() && !options.FromContext(ctx).SupportsWorkloadRuntime() {
		return nil, fmt.Errorf("workloadRuntime %q is not supported with provision-mode %q",
			nodeClass.GetWorkloadRuntime(), options.FromContext(ctx).ProvisionMode)
	}

	imageFamily := GetImageFamily(nodeClass.Spec.ImageFamily, nodeClass.Spec.FIPSMode, nodeClass.IsTrustedLaunchEnabled(), kubernetesVersion, staticParameters)
	imageID, err := r.ResolveNodeImageFromNodeClass(nodeClass, instanceType)
	if err != nil {
		metrics.ImageSelectionErrorCount.WithLabelValues(imageFamily.Name()).Inc()
		return nil, err
	}

	log.FromContext(ctx).Info("resolved image",
		logging.ImageID, imageID,
		logging.InstanceType, instanceType.Name,
	)

	// TODO: as ProvisionModeBootstrappingClient path develops, we will eventually be able to drop the retrieval of imageDistro here.
	useSIG := options.FromContext(ctx).UseSIG
	imageDistro, err := mapToImageDistro(imageID, nodeClass.Spec.FIPSMode, imageFamily, useSIG, nodeClass.IsTrustedLaunchEnabled(), nodeClass.IsKataEnabled())
	if err != nil {
		return nil, err
	}

	generalTaints, startupTaints := utils.ExtractTaints(nodeClaim)
	allTaints := slices.Concat(generalTaints, startupTaints)

	osDiskProfile, err := instancetype.ResolveOSDiskProfileFromInstanceType(
		ctx,
		r.instanceTypeProvider,
		instanceType.Name,
		nodeClass.Spec.OSDiskSizeGB,
		lo.FromPtr(nodeClass.Spec.OSDiskType),
		nodeClass.IsTrustedLaunchEnabled(),
	)
	if err != nil {
		return nil, err
	}
	diskType := lo.Ternary(osDiskProfile.Type == armcontainerservice.OSDiskTypeEphemeral, consts.StorageProfileEphemeral, consts.StorageProfileManagedDisks)
	var vtpmEnabled, secureBootEnabled *bool
	if nodeClass.Spec.Security != nil && nodeClass.Spec.Security.TrustedLaunch != nil {
		vtpmEnabled = nodeClass.Spec.Security.TrustedLaunch.VTPM
		secureBootEnabled = nodeClass.Spec.Security.TrustedLaunch.SecureBoot
	}

	// ATTENTION!!!: changes here will NOT be effective on AKS machine nodes (ProvisionModeAKSMachineAPI); See aksmachineinstance.go/aksmachineinstancehelpers.go.
	// Refactoring for code unification is not being invested immediately.
	template := &template.Parameters{
		StaticParameters: staticParameters,
		ScriptlessCustomData: imageFamily.ScriptlessCustomData(
			prepareKubeletConfiguration(ctx, instanceType, nodeClass),
			allTaints,
			staticParameters.Labels,
			staticParameters.CABundle,
			instanceType,
		),
		CustomScriptsNodeBootstrapping: imageFamily.CustomScriptsNodeBootstrapping(
			prepareKubeletConfiguration(ctx, instanceType, nodeClass),
			generalTaints,
			startupTaints,
			staticParameters.Labels,
			instanceType,
			imageDistro,
			diskType,
			r.nodeBootstrappingProvider,
			nodeClass.Spec.FIPSMode,
			nodeClass.Spec.WorkloadRuntime,
			localdns.ResolveForWire(nodeClass, instanceType.Requirements),
			nodeClass.Spec.ArtifactStreaming,
			nodeClass.Spec.LinuxOSConfig,
			vtpmEnabled,
			secureBootEnabled,
		),
		StorageProfileDiskType:    diskType,
		StorageProfileIsEphemeral: osDiskProfile.Type == armcontainerservice.OSDiskTypeEphemeral,
		StorageProfilePlacement:   lo.FromPtr(osDiskProfile.Placement),
		StorageProfileSizeGB:      osDiskProfile.SizeGB,
		ImageID:                   imageID,
		EnableFIPS1403Encryption:  requiresFIPS1403Encryption(imageDistro),
		IsWindows:                 false, // TODO(Windows)
	}

	return template, nil
}

// Ubuntu 22.04 FIPS images require Compute's FIPS 140-3 encryption for
// guest-agent certificates and protected extension settings. This applies
// to all currently supported variants: Gen1, Gen2, and Trusted Launch Gen2.
// Use the resolved distro so generic Ubuntu and explicit Ubuntu2204 receive
// the same behavior.
//
// Revisit this mapping when adding image families or FIPS image variants;
// FIPS mode alone does not imply this capability is required.
func requiresFIPS1403Encryption(distro string) bool {
	switch distro {
	case "aks-ubuntu-fips-containerd-22.04", "aks-ubuntu-fips-containerd-22.04-gen2", "aks-ubuntu-fips-containerd-22.04-tl-gen2":
		return true
	default:
		return false
	}
}

func mapToImageDistro(imageID string, fipsMode *v1beta1.FIPSMode, imageFamily ImageFamily, useSIG bool, trustedLaunch bool, kataEnabled bool) (string, error) {
	var imageInfo types.DefaultImageOutput
	imageInfo.PopulateImageTraitsFromID(imageID)
	for _, defaultImage := range imageFamily.DefaultImages(useSIG, fipsMode, trustedLaunch, kataEnabled) {
		if defaultImage.ImageDefinition == imageInfo.ImageDefinition {
			return defaultImage.Distro, nil
		}
	}
	return "", fmt.Errorf("no distro found for image id %s", imageID)
}

// ATTENTION!!!: changes here may NOT be effective on AKS machine nodes (ProvisionModeAKSMachineAPI); See aksmachineinstance.go/aksmachineinstancehelpers.go.
// Refactoring for code unification is not being invested immediately.
func prepareKubeletConfiguration(ctx context.Context, instanceType *cloudprovider.InstanceType, nodeClass *v1beta1.AKSNodeClass) *bootstrap.KubeletConfiguration {
	kubeletConfig := &bootstrap.KubeletConfiguration{}

	if nodeClass.Spec.Kubelet != nil {
		kubeletConfig.KubeletConfiguration = *nodeClass.Spec.Kubelet
	}

	kubeletConfig.MaxPods = utils.GetMaxPods(nodeClass, options.FromContext(ctx).NetworkPlugin, options.FromContext(ctx).NetworkPluginMode)
	kubeletConfig.ClusterDNSServiceIP = options.FromContext(ctx).DNSServiceIP

	// TODO: revisit computeResources implementation
	kubeletConfig.KubeReserved = utils.StringMap(instanceType.Overhead.KubeReserved)
	kubeletConfig.SystemReserved = utils.StringMap(instanceType.Overhead.SystemReserved)
	kubeletConfig.EvictionHard = map[string]string{
		instancetype.MemoryAvailable:  instanceType.Overhead.EvictionThreshold.Memory().String(),
		instancetype.NodeFSAvailable:  instancetype.HardEvictionNodeFSAvailable,
		instancetype.NodeFSInodesFree: instancetype.HardEvictionNodeFSInodesFree,
	}

	opts := options.FromContext(ctx)
	enableNodeHardening := opts.ShouldUseNodeHardening()
	if enableNodeHardening {
		totalMemoryMiB := lo.Must(strconv.ParseInt(instanceType.Requirements.Get(v1beta1.LabelSKUMemory).Any(), 10, 64))
		softEvictionThreshold := instancetype.SoftEvictionThreshold(totalMemoryMiB)
		kubeletConfig.EvictionSoft = map[string]string{
			instancetype.MemoryAvailable:  softEvictionThreshold.Memory().String(),
			instancetype.NodeFSAvailable:  instancetype.SoftEvictionNodeFSAvailable,
			instancetype.NodeFSInodesFree: instancetype.SoftEvictionNodeFSInodesFree,
		}
		kubeletConfig.EvictionSoftGracePeriod = map[string]metav1.Duration{
			instancetype.MemoryAvailable:  {Duration: instancetype.SoftEvictionMemoryGracePeriod},
			instancetype.NodeFSAvailable:  {Duration: instancetype.SoftEvictionNodeFSGracePeriod},
			instancetype.NodeFSInodesFree: {Duration: instancetype.SoftEvictionNodeFSInodesGracePeriod},
		}
		kubeletConfig.EvictionMaxPodGracePeriod = lo.ToPtr(instancetype.SoftEvictionMaxPodGracePeriodSeconds)

		// Signal node hardening to AgentBaker, which owns the reserved-cgroup paths.
		// Mirrors nodeAllocatableEnforcementHardened in the AKS RP.
		kubeletConfig.EnforceNodeAllocatable = []string{"pods", "kube-reserved", "system-reserved"}
	} else {
		kubeletConfig.KubeReserved["pid"] = instancetype.KubeReservedPIDs
		kubeletConfig.EvictionHard[instancetype.PIDAvailable] = instancetype.HardEvictionPIDAvailable
	}

	overlayKubeletConfiguration(kubeletConfig, nodeClass.Spec.Kubelet)
	return kubeletConfig
}

func overlayKubeletConfiguration(kubeletConfig *bootstrap.KubeletConfiguration, overrides *v1beta1.KubeletConfiguration) {
	if overrides == nil {
		return
	}
	kubeletConfig.KubeReserved = lo.Assign(kubeletConfig.KubeReserved, instancetype.KubeReservedOverrides(overrides.KubeReserved))
	kubeletConfig.EvictionHard = lo.Assign(kubeletConfig.EvictionHard, evictionThresholdMap(overrides.EvictionHard))
	kubeletConfig.EvictionSoft = lo.Assign(kubeletConfig.EvictionSoft, evictionThresholdMap(overrides.EvictionSoft))
	kubeletConfig.EvictionSoftGracePeriod = lo.Assign(kubeletConfig.EvictionSoftGracePeriod, evictionGracePeriodMap(overrides.EvictionSoftGracePeriod))
	if overrides.EvictionMaxPodGracePeriod != nil {
		kubeletConfig.EvictionMaxPodGracePeriod = lo.ToPtr(*overrides.EvictionMaxPodGracePeriod)
	}
}

func evictionThresholdMap(config *v1beta1.EvictionThreshold) map[string]string {
	if config == nil {
		return nil
	}
	result := map[string]string{}
	if config.MemoryAvailable != nil {
		result[instancetype.MemoryAvailable] = *config.MemoryAvailable
	}
	if config.NodeFsAvailable != nil {
		result[instancetype.NodeFSAvailable] = *config.NodeFsAvailable
	}
	if config.NodeFsInodesFree != nil {
		result[instancetype.NodeFSInodesFree] = *config.NodeFsInodesFree
	}
	return result
}

func evictionGracePeriodMap(config *v1beta1.EvictionSoftGracePeriod) map[string]metav1.Duration {
	if config == nil {
		return nil
	}
	result := map[string]metav1.Duration{}
	if config.MemoryAvailable != nil && config.MemoryAvailable.Duration != nil {
		result[instancetype.MemoryAvailable] = metav1.Duration{Duration: *config.MemoryAvailable.Duration}
	}
	if config.NodeFsAvailable != nil && config.NodeFsAvailable.Duration != nil {
		result[instancetype.NodeFSAvailable] = metav1.Duration{Duration: *config.NodeFsAvailable.Duration}
	}
	if config.NodeFsInodesFree != nil && config.NodeFsInodesFree.Duration != nil {
		result[instancetype.NodeFSInodesFree] = metav1.Duration{Duration: *config.NodeFsInodesFree.Duration}
	}
	return result
}

func getSupportedImages(familyName *string, fipsMode *v1beta1.FIPSMode, kubernetesVersion string, useSIG bool, trustedLaunch bool, kataEnabled bool) []types.DefaultImageOutput {
	// TODO: Options aren't used within DefaultImages, so safe to be using nil here. Refactor so we don't actually need to pass in Options for getting DefaultImage.
	imageFamily := GetImageFamily(familyName, fipsMode, trustedLaunch, kubernetesVersion, nil)
	images := imageFamily.DefaultImages(useSIG, fipsMode, trustedLaunch, kataEnabled)
	family := lo.FromPtr(familyName)
	supportsCVM := family == "" || family == v1beta1.UbuntuImageFamily || family == v1beta1.Ubuntu2404ImageFamily
	if !supportsCVM || !useSIG || lo.FromPtr(fipsMode) == v1beta1.FIPSModeFIPS || trustedLaunch || kataEnabled {
		return images
	}
	// Generic Ubuntu uses 20.04 for CVM before 1.34; ordinary nodes retain 22.04.
	definition, distro := Ubuntu2004Gen2CVMImageDefinition, "aks-ubuntu-containerd-20.04-cvm-gen2"
	if family == v1beta1.Ubuntu2404ImageFamily || UseUbuntu2404(kubernetesVersion) {
		definition, distro = Ubuntu2404Gen2CVMImageDefinition, "aks-ubuntu-containerd-24.04-cvm-gen2"
	}
	return append(images, types.DefaultImageOutput{
		GalleryResourceGroup: AKSUbuntuResourceGroup,
		GalleryName:          AKSUbuntuGalleryName,
		ImageDefinition:      definition,
		Distro:               distro,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, karpv1.ArchitectureAmd64),
			scheduling.NewRequirement(v1beta1.LabelSKUHyperVGeneration, corev1.NodeSelectorOpIn, v1beta1.HyperVGenerationV2),
			scheduling.NewRequirement(v1beta1.LabelSKUConfidentialComputingType, corev1.NodeSelectorOpIn, skewer.ConfidentialComputingTypeSNP),
		),
	})
}

// IsCompatibleConfidentialMachineImage checks a stored Machine image against supported
// definitions, not current gallery availability. Previously published versions remain reusable.
func IsCompatibleConfidentialMachineImage(nodeClass *v1beta1.AKSNodeClass, instanceType *cloudprovider.InstanceType, kubernetesVersion, nodeImageVersion string) bool {
	return lo.ContainsBy(getSupportedImages(nodeClass.Spec.ImageFamily, nodeClass.Spec.FIPSMode, kubernetesVersion, true, nodeClass.IsTrustedLaunchEnabled(), nodeClass.IsKataEnabled()), func(image types.DefaultImageOutput) bool {
		confidential := image.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType)
		prefix := image.GalleryName + "-" + image.ImageDefinition + "-"
		return confidential.Len() == 1 && confidential.Has(skewer.ConfidentialComputingTypeSNP) &&
			instanceType.Requirements.Compatible(image.Requirements, v1beta1.AllowUndefinedWellKnownAndRestrictedLabels) == nil &&
			strings.HasPrefix(nodeImageVersion, prefix) && len(nodeImageVersion) > len(prefix)
	})
}

func GetImageFamily(familyName *string, fipsMode *v1beta1.FIPSMode, trustedLaunch bool, kubernetesVersion string, parameters *template.StaticParameters) ImageFamily {
	switch lo.FromPtr(familyName) {
	case v1beta1.Ubuntu2204ImageFamily:
		return &Ubuntu2204{Options: parameters}
	case v1beta1.Ubuntu2404ImageFamily:
		return &Ubuntu2404{Options: parameters}
	case v1beta1.AzureLinuxImageFamily:
		if UseAzureLinux3(kubernetesVersion) {
			return &AzureLinux3{Options: parameters}
		}
		return &AzureLinux{Options: parameters}
	case v1beta1.Windows2022ImageFamily:
		return &Windows2022{Options: parameters}
	case v1beta1.Windows2025ImageFamily:
		return &Windows2025{Options: parameters}
	case v1beta1.AzureContainerLinuxImageFamily:
		return &AzureContainerLinux{Options: parameters}
	case v1beta1.UbuntuImageFamily:
		fallthrough
	default:
		return defaultUbuntu(fipsMode, trustedLaunch, kubernetesVersion, parameters)
	}
}

func defaultUbuntu(
	fipsMode *v1beta1.FIPSMode,
	trustedLaunch bool,
	kubernetesVersion string,
	parameters *template.StaticParameters,
) ImageFamily {
	if lo.FromPtr(fipsMode) == v1beta1.FIPSModeFIPS {
		if UseUbuntu2204FIPS(kubernetesVersion, trustedLaunch) {
			return &Ubuntu2204{Options: parameters}
		}

		return &Ubuntu2004{Options: parameters}
	}

	// We no longer need to restrict trustedLaunch to Ubuntu2204 only

	if UseUbuntu2404(kubernetesVersion) {
		return &Ubuntu2404{Options: parameters}
	}

	return &Ubuntu2204{Options: parameters}
}

// ResolveNodeImageFromNodeClass resolves Distro and image ID for the given node class and instance type. Images may vary due to architecture, accelerator, etc
func (r *defaultResolver) ResolveNodeImageFromNodeClass(nodeClass *v1beta1.AKSNodeClass, instanceType *cloudprovider.InstanceType) (string, error) {
	// ASSUMPTION: nodeImages in a NodeClass are always sorted by priority order.
	nodeImages, err := nodeClass.GetImages()
	if err != nil {
		return "", err
	}
	requiresSNP := instanceType.Requirements.Has(v1beta1.LabelSKUConfidentialComputingType) &&
		instanceType.Requirements.Get(v1beta1.LabelSKUConfidentialComputingType).Has(skewer.ConfidentialComputingTypeSNP)
	// Status intentionally retains both security types for existing-node lifecycle
	// operations. Never resolve a new launch across the requested security boundary.
	if requiresSNP != nodeClass.IsConfidentialVMEnabled() {
		return "", fmt.Errorf("instance type %s does not match security.confidentialVM", instanceType.Name)
	}
	for _, availableImage := range nodeImages {
		imageRequirements := scheduling.NewNodeSelectorRequirements(availableImage.Requirements...)
		// Persisted ordinary images lack the discriminator and must not match SNP instances.
		if requiresSNP && !availableImage.IsConfidentialVMImage() {
			continue
		}
		if err := instanceType.Requirements.Compatible(
			imageRequirements,
			v1beta1.AllowUndefinedWellKnownAndRestrictedLabels,
		); err == nil {
			return availableImage.ID, nil
		}
	}
	return "", fmt.Errorf("no compatible images found for instance type %s", instanceType.Name)
}
