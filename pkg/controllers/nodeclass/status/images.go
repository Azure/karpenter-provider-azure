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

package status

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/awslabs/operatorpkg/reasonable"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"

	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/utils"

	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"
)

const (
	nodeImageReconcilerName = "nodeclass.images"

	// ConfigMap consts
	maintenanceWindowConfigMapName = "upcoming-maintenance-window"
	nodeOSMaintenanceWindowChannel = "aksManagedNodeOSUpgradeSchedule"
	configMapStartTimeFormat       = "%s-start"
	configMapEndTimeFormat         = "%s-end"
	nodeImageVersionPinnedReason   = "NodeImageVersionPinned"

	requeueTime = 5 * time.Minute
)

type NodeImageReconciler struct {
	nodeImageProvider            imagefamily.NodeImageProvider
	inClusterKubernetesInterface kubernetes.Interface
	systemNamespace              string
	cm                           *pretty.ChangeMonitor
	// refreshedWindows records, per NodeClass, the start of the last maintenance window the image list was refreshed for.
	refreshedWindows *cache.Cache
}

func NewNodeImageReconciler(
	provider imagefamily.NodeImageProvider,
	inClusterKubernetesInterface kubernetes.Interface,
	systemNamespace string,
) *NodeImageReconciler {
	return &NodeImageReconciler{
		nodeImageProvider:            provider,
		inClusterKubernetesInterface: inClusterKubernetesInterface,
		systemNamespace:              systemNamespace,
		cm:                           pretty.NewChangeMonitor(),
		refreshedWindows:             cache.New(imagefamily.ImageExpirationInterval, imagefamily.ImageCacheCleaningInterval),
	}
}

func (r *NodeImageReconciler) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(nodeImageReconcilerName).
		For(&v1beta1.AKSNodeClass{}).
		WithOptions(controller.Options{
			RateLimiter: reasonable.RateLimiter(),
			// TODO: Document why this magic number used. If we want to consistently use it accoss reconcilers, refactor to a reused const.
			// Comments thread discussing this: https://github.com/Azure/karpenter-provider-azure/pull/729#discussion_r2006629809
			MaxConcurrentReconciles: 10,
		}).
		Complete(reconcile.AsReconciler(m.GetClient(), r))
}

// The image version reconciler will detect reasons to bump the node image version as follows in order:
//
// Scenario A: Update all image versions to latest
//   - 1. Initializes the images versions for a newly created AKSNodeClass, based on customer configuration.
//   - 2. Indirectly handle image bump for k8s upgrade
//   - 3. Can indirectly handle bumps for any images unsupported by node features, if required to in the future
//     Note: Currently there are no node features to be handled in this way.
//   - 4. Update Images to latest if in an open maintenance window [retrieved from ConfigMap]. The cached image list
//     is refreshed once per explicitly defined window, so images released while the list was cached aren't skipped.
//
// Scenario B: Calculate images to be updated based on delta of available images
//   - 5. Handles update cases when customer changes image family, SIG usage, or other means of image selectors
//   - 6. Handles softly adding newest image version of any newly supported SKUs by Karpenter
//
// Note: While we'd currently only need to store a SKU -> version mapping in the status for avilaible Images
// we decided to store the full image ID, plus Requirements associated with it. Storing the complete ID is a simple
// and clean approach while allowing us to extend future capabilities off of it. Additionally, while the decision to
// store Requirements adds minor bloat, it also provides extra visibility into the avilaible images and how their
// selection will work, which is seen as worth the tradeoff.
//
//nolint:gocyclo // Keep the established automatic image update flow together; pinning is isolated in helpers below.
func (r *NodeImageReconciler) Reconcile(ctx context.Context, nodeClass *v1beta1.AKSNodeClass) (reconcile.Result, error) {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithName(nodeImageReconcilerName))
	logger := log.FromContext(ctx)

	// validate FIPS + useSIG
	useSIG := options.FromContext(ctx).UseSIG
	if nodeClass.IsFIPSEnabled() && !useSIG {
		nodeClass.Status.Images = nil
		nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "SIGRequiredForFIPS", "FIPS images require UseSIG to be enabled, but UseSIG is false (note: UseSIG is only supported in AKS managed NAP)")
		logger.Info("FIPS images require SIG", "error", fmt.Errorf("FIPS images require UseSIG to be enabled, but UseSIG is false (note: UseSIG is only supported in AKS managed NAP)"))
		return reconcile.Result{}, nil
	}

	reqImgVer, reqK8sVer := requestedVersions(nodeClass)
	if reqImgVer != "" && !validatePinning(reqImgVer, reqK8sVer, nodeClass) {
		return reconcile.Result{RequeueAfter: requeueTime}, nil
	}

	// Unpinning occurs when no requested image version is specified and the current image is pinned.
	// Note: Unpinning restores the images to what is returned by List, not necessarily the latest version from GetLatestVersion.
	unpinning := reqImgVer == "" && nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).Reason == nodeImageVersionPinnedReason

	latestImageVersion, err := r.nodeImageProvider.GetLatestVersion(ctx, nodeClass)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("getting latest node image version, %w", err)
	}

	nodeImages, err := r.nodeImageProvider.List(ctx, nodeClass)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("getting nodeimages, %w", err)
	}
	goalImages := toStatusNodeImages(nodeImages)

	var pinningShouldUpdate bool
	if reqImgVer != "" {
		var valid bool
		goalImages, valid = applyImagePinning(nodeClass, goalImages, reqImgVer)
		if !valid {
			return reconcile.Result{RequeueAfter: requeueTime}, nil
		}

		// Update if the current image is not pinned to the requested version.
		pinningShouldUpdate = len(nodeClass.Status.Images) == 0 || parseVersion(nodeClass.Status.Images[0].ID) != reqImgVer
	}

	// Scenario A: Check if we should do a full update to latest before processing any partial update
	//
	// Note: We want to handle cases 1-3 regardless of maintenance window state, since they are either
	// for initialization, based off an underlying customer operation, or a different update we're
	// dependant upon which would have already been preformed within its required maintenance Window.
	shouldUpdate := imageVersionsUnready(nodeClass) || pinningShouldUpdate || unpinning
	if !shouldUpdate {
		// Case 4: Check if the maintenance window is open
		var windowStart time.Time
		shouldUpdate, windowStart, err = r.isMaintenanceWindowOpen(ctx)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("checking maintenance window, %w", err)
		}
		// The image list is cached for ImageExpirationInterval, which can span a whole window. Refresh it once per window
		// so that an image released after the list was cached is rolled out in this window rather than the next one.
		if shouldUpdate && reqImgVer == "" && r.needsWindowRefresh(nodeClass, windowStart) {
			// On failure, fall back to the cached images and retry the refresh on the next reconcile
			if refreshedImages, refreshErr := r.nodeImageProvider.Refresh(ctx, nodeClass); refreshErr != nil {
				logger.Error(refreshErr, "failed to refresh available images for open maintenance window, using cached images", "maintenanceWindowStart", windowStart)
			} else {
				r.refreshedWindows.SetDefault(string(nodeClass.UID), windowStart)
				logger.Info("refreshed available images for open maintenance window", "maintenanceWindowStart", windowStart)
				goalImages = toStatusNodeImages(refreshedImages)
			}
			// Refresh calls Azure, so recheck the window to avoid publishing image updates after it closed
			shouldUpdate, _, err = r.isMaintenanceWindowOpen(ctx)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("checking maintenance window, %w", err)
			}
		}
	}
	if !shouldUpdate {
		// Scenario B: Calculate any partial update based on image selectors, or newly supports SKUs
		goalImages = overrideAnyGoalStateVersionsWithExisting(nodeClass, goalImages)
	}

	if len(goalImages) == 0 {
		nodeClass.Status.Images = nil
		nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "ImagesNotFound", "ImageSelectors did not match any Images")
		logger.Info("no available node images")
		return reconcile.Result{RequeueAfter: requeueTime}, nil
	}

	// We care about the ordering of the slices here, as it translates to priority during selection, so not treating them as sets
	if utils.HasChanged(nodeClass.Status.Images, goalImages, &hashstructure.HashOptions{SlicesAsSets: false}) {
		logger.Info("new available images updated for nodeclass", "existingImages", nodeClass.Status.Images, "newImages", goalImages)
	}
	nodeClass.Status.Images = goalImages
	if nodeClass.Status.ObservedVersions == nil {
		nodeClass.Status.ObservedVersions = &v1beta1.ObservedVersions{}
	}
	nodeClass.Status.ObservedVersions.LatestImageVersion = &latestImageVersion

	// Set the ImagesReady condition based on whether the image version is pinned or not.
	if reqImgVer != "" {
		nodeClass.StatusConditions().SetTrueWithReason(v1beta1.ConditionTypeImagesReady, nodeImageVersionPinnedReason, "Node image version is pinned")
	} else {
		nodeClass.StatusConditions().SetTrue(v1beta1.ConditionTypeImagesReady)
	}
	return reconcile.Result{RequeueAfter: requeueTime}, nil
}

// Handles case 1: This is a new AKSNodeClass, where images haven't been populated yet
// Handles case 2: This is indirectly handling k8s version image bump, since k8s version sets this status to false
// Handles case 3: Note: like k8s we would also indirectly handle node features that required an image version bump, but none required atm.
func imageVersionsUnready(nodeClass *v1beta1.AKSNodeClass) bool {
	return !nodeClass.StatusConditions().Get(v1beta1.ConditionTypeImagesReady).IsTrue()
}

// Handles case 4: check if the maintenance window is open
// TODO (charliedmcb): remove nolint on gocyclo. Added for now in order to pass "make verify"
// I think the best way to get rid of gocyclo is to break the section retrieving the maintenance window
// range from the ConfigMap into its own helper function using channel as a parameter.
//
//nolint:gocyclo
func (r *NodeImageReconciler) isMaintenanceWindowOpen(ctx context.Context) (bool, time.Time, error) {
	logger := log.FromContext(ctx)
	if r.systemNamespace == "" {
		// We fail open here, since the default case should be to upgrade
		return true, time.Time{}, nil
	}

	mwConfigMap, err := r.inClusterKubernetesInterface.CoreV1().ConfigMaps(r.systemNamespace).Get(ctx, maintenanceWindowConfigMapName, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			// We fail open here, since the default case should be to upgrade
			return true, time.Time{}, nil
		}
		return false, time.Time{}, fmt.Errorf("error getting maintenance window configmap, %w", err)
	}
	// Monitoring the entire ConfigMap's data might catch more data changes than we care about. However, I think it makes sense to monitor
	//     here as it does catch the entire spread of cases we care about, and will give us direct insight on the raw data.
	// Note: we don't need to add the nodeclass name into the monitoring here, as we actually want the entries to collide, since
	//     maintenance windows are a cluster level concept, rather that a nodeclass level type, meaning we'd have repeat redundant info
	//     if scoping to the nodeclass.
	// TODO: In the longer run, the maintenance window handling should be factored out into a sharable provider, rather than being contained
	//     within the image controller itself.
	if r.cm.HasChanged("nodeclass-maintenancewindowdata", mwConfigMap.Data) {
		logger.Info("new maintenance window data discovered", "maintenanceWindowData", mwConfigMap.Data)
	}
	if len(mwConfigMap.Data) == 0 {
		// An empty configmap means there's no maintenance windows defined, and its up to us when to preform maintenance
		return true, time.Time{}, nil
	}

	nextNodeOSMWStartStr, okStart := mwConfigMap.Data[fmt.Sprintf(configMapStartTimeFormat, nodeOSMaintenanceWindowChannel)]
	nextNodeOSMWEndStr, okEnd := mwConfigMap.Data[fmt.Sprintf(configMapEndTimeFormat, nodeOSMaintenanceWindowChannel)]
	// Treat empty string values as missing, since the ConfigMap may have keys present with empty values
	if nextNodeOSMWStartStr == "" {
		okStart = false
	}
	if nextNodeOSMWEndStr == "" {
		okEnd = false
	}
	if !okStart && !okEnd {
		// No maintenance window defined for aksManagedNodeOSUpgradeSchedule, so its up to us when to preform maintenance
		return true, time.Time{}, nil
	} else if (okStart && !okEnd) || (!okStart && okEnd) {
		return false, time.Time{}, fmt.Errorf("unexpected state, with incomplete maintenance window data for channel %s", nodeOSMaintenanceWindowChannel)
	}

	nextNodeOSMWStart, err := time.Parse(time.RFC3339, nextNodeOSMWStartStr)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("error parsing maintenance window start time for channel %s, %w", nodeOSMaintenanceWindowChannel, err)
	}
	nextNodeOSMWEnd, err := time.Parse(time.RFC3339, nextNodeOSMWEndStr)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("error parsing maintenance window end time for channel %s, %w", nodeOSMaintenanceWindowChannel, err)
	}

	now := time.Now().UTC()

	return now.After(nextNodeOSMWStart.UTC()) && now.Before(nextNodeOSMWEnd.UTC()), nextNodeOSMWStart.UTC(), nil
}

// needsWindowRefresh reports whether the image list hasn't been refreshed yet for the open maintenance window starting at
// windowStart. A zero windowStart means no window is explicitly defined, in which case the regular image cache cadence applies.
func (r *NodeImageReconciler) needsWindowRefresh(nodeClass *v1beta1.AKSNodeClass, windowStart time.Time) bool {
	if windowStart.IsZero() {
		return false
	}
	refreshedStart, ok := r.refreshedWindows.Get(string(nodeClass.UID))
	return !ok || !refreshedStart.(time.Time).Equal(windowStart)
}

func toStatusNodeImages(nodeImages []imagefamily.NodeImage) []v1beta1.NodeImage {
	return lo.Map(nodeImages, func(nodeImage imagefamily.NodeImage, _ int) v1beta1.NodeImage {
		reqs := lo.Map(nodeImage.Requirements.NodeSelectorRequirements(), func(item v1.NodeSelectorRequirementWithMinValues, _ int) corev1.NodeSelectorRequirement {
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

// overrideAnyGoalStateVersionsWithExisting: will look over all the discovered images, and choose to either keep the existing version if already found in the status
// or merge the new version in. This will discard any images that are no longer selected for as well. Results in picking up new images, while also not bumping
// image versions outside of a maintenance window for existing ones.
//
// Handles case 5: users updating image selectors.
//   - Currently, this is just image family, and/or usage of SIG, which means that we should just be looking at the baseID of the images
//
// Handles case 6: We will softly add newly supported SKUs by Karpenter on their latest version
//   - Note: I think this should be re-assessed if this is the exact behavior we want to give users before any actual new SKU support is released.
//
// TODO: Need longer term design for handling newly supported versions, and other image selectors.
func overrideAnyGoalStateVersionsWithExisting(nodeClass *v1beta1.AKSNodeClass, discoveredImages []v1beta1.NodeImage) []v1beta1.NodeImage {
	existingBaseIDMapping := mapImageBasesToImages(nodeClass.Status.Images)

	updatedImages := []v1beta1.NodeImage{}
	// Note: we have to range over the discovered images here, instead of converting to a baseIDMapping, to keep the ordering consistent
	for i := range discoveredImages {
		discoveredImage := discoveredImages[i]
		discoveredBaseImageID := trimVersionSuffix(discoveredImage.ID)
		if existingImage, ok := existingBaseIDMapping[discoveredBaseImageID]; ok {
			updatedImages = append(updatedImages, *existingImage)
		} else {
			updatedImages = append(updatedImages, discoveredImage)
		}
	}
	return updatedImages
}

func mapImageBasesToImages(images []v1beta1.NodeImage) map[string]*v1beta1.NodeImage {
	imagesBaseMapping := map[string]*v1beta1.NodeImage{}
	for i := range images {
		baseID := trimVersionSuffix(images[i].ID)
		imagesBaseMapping[baseID] = &images[i]
	}
	return imagesBaseMapping
}

// Trims off the version suffix, and leaves just the image base id
// Examples:
//
// - CIG:
//   - Input: /CommunityGalleries/AKSUbuntu-38d80f77-467a-481f-a8d4-09b6d4220bd2/images/2204gen2containerd/versions/2022.10.03
//   - Output: /CommunityGalleries/AKSUbuntu-38d80f77-467a-481f-a8d4-09b6d4220bd2/images/2204gen2containerd
//
// - SIG:
//   - Input: /subscriptions/10945678-1234-1234-1234-123456789012/resourceGroups/AKS-Ubuntu/providers/Microsoft.Compute/galleries/AKSUbuntu/images/2204gen2containerd/versions/2022.10.03
//   - Output: /subscriptions/10945678-1234-1234-1234-123456789012/resourceGroups/AKS-Ubuntu/providers/Microsoft.Compute/galleries/AKSUbuntu/images/2204gen2containerd
func trimVersionSuffix(imageID string) string {
	imageIDParts := strings.Split(imageID, "/")
	baseID := strings.Join(imageIDParts[0:len(imageIDParts)-2], "/")
	return baseID
}

// Trims off the version prefix, and leaves just the image version
// Examples:
//
// - CIG:
//   - Input: /CommunityGalleries/AKSUbuntu-38d80f77-467a-481f-a8d4-09b6d4220bd2/images/2204gen2containerd/versions/2022.10.03
//   - Output: 2022.10.03
//
// - SIG:
//   - Input: /subscriptions/10945678-1234-1234-1234-123456789012/resourceGroups/AKS-Ubuntu/providers/Microsoft.Compute/galleries/AKSUbuntu/images/2204gen2containerd/versions/2022.10.03
//   - Output: 2022.10.03
func parseVersion(imageID string) string {
	imageIDParts := strings.Split(imageID, "/")
	if len(imageIDParts) < 2 {
		return ""
	}
	version := imageIDParts[len(imageIDParts)-1]
	return version
}

// ValidatePinning validates that the request image/ kubernetes version pair is acceptable.
func validatePinning(reqImgVer, reqK8sVer string, nodeClass *v1beta1.AKSNodeClass) bool {
	currentImgVer := ""
	if len(nodeClass.Status.Images) > 0 {
		currentImgVer = parseVersion(nodeClass.Status.Images[0].ID)
	}

	latestImgVer := ""
	if nodeClass.Status.ObservedVersions != nil {
		latestImgVer = lo.FromPtr(nodeClass.Status.ObservedVersions.LatestImageVersion)
	}

	// We already check that the Kubernetes version matches the current version before considering the pinning to current or latest image version valid,
	// so we just need to check the Kubernetes version ready state.
	if reqImgVer == currentImgVer || reqImgVer == latestImgVer {
		return nodeClass.StatusConditions().Get(v1beta1.ConditionTypeKubernetesVersionReady).IsTrue()
	}

	return validateRollback(reqK8sVer, reqImgVer, nodeClass)
}

func validateRollback(reqK8sVersion, reqImageVersion string, nodeClass *v1beta1.AKSNodeClass) bool {
	if nodeClass.Status.ObservedVersions == nil {
		nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "NodeImageVersionInvalid", "requested node image version cannot be validated because version status is unavailable")
		return false
	}

	imageFound, pairFound := findRecentlyUsedPair(reqK8sVersion, reqImageVersion, nodeClass)
	if pairFound {
		return true
	}

	if imageFound {
		nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "RollbackTargetKubernetesVersionMismatch", "requested image version is not paired with the requested Kubernetes version")
	} else {
		nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "NodeImageVersionInvalid", "requested image version was not found")
	}

	return false
}

func findRecentlyUsedPair(reqK8sVersion, reqImageVersion string, nodeClass *v1beta1.AKSNodeClass) (imageFound, pairFound bool) {
	if nodeClass.Status.ObservedVersions == nil {
		return false, false
	}

	for _, used := range nodeClass.Status.ObservedVersions.RecentlyUsedVersions {
		if lo.FromPtr(used.NodeImageVersion) != reqImageVersion {
			continue
		}

		imageFound = true
		if lo.FromPtr(used.KubernetesVersion) == reqK8sVersion {
			return true, true
		}
	}

	return imageFound, false
}

func replaceSuffixes(images []v1beta1.NodeImage, newSuffix string) ([]v1beta1.NodeImage, error) {
	if newSuffix == "" || strings.Contains(newSuffix, "/") {
		return nil, fmt.Errorf("invalid image version suffix %q", newSuffix)
	}

	updated := make([]v1beta1.NodeImage, len(images))
	copy(updated, images)

	for i := range updated {
		parts := strings.Split(updated[i].ID, "/")
		if len(parts) < 3 || parts[len(parts)-2] != "versions" || parts[len(parts)-1] == "" {
			return nil, fmt.Errorf("image ID does not have expected versions suffix: %s", updated[i].ID)
		}

		parts[len(parts)-1] = newSuffix
		updated[i].ID = strings.Join(parts, "/")
	}

	return updated, nil
}

func applyImagePinning(nodeClass *v1beta1.AKSNodeClass, defaultImages []v1beta1.NodeImage, reqImgVer string) ([]v1beta1.NodeImage, bool) {
	if reqImgVer == "" {
		return defaultImages, true
	}

	pinnedImages, err := replaceSuffixes(defaultImages, reqImgVer)
	if err != nil {
		nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "RequestedNodeImageVersionUnavailable", fmt.Sprintf("replacing image suffixes: %v", err))
		return nil, false
	}

	return pinnedImages, true
}
