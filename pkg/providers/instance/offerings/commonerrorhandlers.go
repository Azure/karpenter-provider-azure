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

package offerings

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Azure/karpenter-provider-azure/pkg/cache"
	"github.com/Azure/karpenter-provider-azure/pkg/utils/zones"
	"github.com/Azure/skewer"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
)

var (
	SubscriptionQuotaReachedReason              = "SubscriptionQuotaReached"
	RegionalQuotaReachedReason                  = "RegionalQuotaReached"
	AllocationFailureReason                     = "AllocationFailure"
	ZonalAllocationFailureReason                = "ZonalAllocationFailure"
	OverconstrainedZonalAllocationFailureReason = "OverconstrainedZonalAllocationFailure"
	OverconstrainedAllocationFailureReason      = "OverconstrainedAllocationFailure"
	SKUNotAvailableReason                       = "SKUNotAvailable"
	// InvalidAvailabilityZoneReason is the Compute error code and the normalized
	// reporting reason for rejected SKU-zone placements from Compute and AKS Machines.
	InvalidAvailabilityZoneReason = "InvalidAvailabilityZone"

	// LowQuotaTTL is the TTL for offerings that return a quota error but the quota limit is not 0.
	// This means there is still some quota available, just not enough to fulfill the current request.
	// We set this to some value "reasonably lower" than SubscriptionQuotaReachedTTL.
	// It needs to be long enough that we can attempt multiple sizes in the same family in descending order and still have the entry
	// in the cache when we get to the smaller sizes, to allow failover to another family.
	// For example, if we're trying to fit 64 cores worth of pods and we only have quota for 10 cores of Dv2:
	// D64_v2  -> D32_v2 -> D16_v2 all fail before one D8_v2 finally succeeds, but we need more cores than that so we proceed on to D4_v2 and D2_v2 (one of which succeeds).
	// This effectively utilizes all the quota, but requires that we don't have the D64 cache entry expire before we've tried all the sizes in the family down to the one that works,
	// otherwise we might allocate a D8_v2 and then go back and try D64_v2 again - in the worst case we can get caught in a "loop" doing this and never actually proceed to a size
	// that works.
	// TODO: If/when we factor in actual quota API usage we may be able to reduce this TTL and use the quota API data to inform which sizes we try first.
	LowQuotaTTL = 10 * time.Minute
	// CapacityReservationQuotaReachedTTL controls how often to retry a capacity reservation
	// member that had no reserved headroom when total regional quota prevented overallocation.
	// This limits repeated failed creates while periodically probing for returned reserved
	// headroom or newly available regional quota.
	CapacityReservationQuotaReachedTTL = 10 * time.Minute
	// SubscriptionQuotaReachedTTL is the TTL for offerings that return a quota error with a limit of 0, meaning there is no quota available for that SKU family at all in the subscription.
	// This is often the case if the user doesn't have any quota for that offering at all, hence the longer TTL.
	// TODO: If/when we factor in actual quota API usage in the future we may be able to get rid of this longer TTL and just rely on LowQuotaTTL.
	SubscriptionQuotaReachedTTL = 1 * time.Hour
	// AllocationFailureTTL is the TTL for offerings that returned an allocation failure from Azure. AllocationFailure usually means that there is a capacity
	// crunch of some kind (for that zone, for that offering, etc). It's unlikely that the capacity crunch resolves itself in a very short amount of time, hence the longer TTL.
	AllocationFailureTTL = 1 * time.Hour
	// InvalidAvailabilityZoneTTL controls how often to retry a rejected SKU-zone placement.
	InvalidAvailabilityZoneTTL = 4 * time.Hour
	// SKUNotAvailableSpotTTL can happen if the SKU isn't available at all, OR if it's out of capacity for Spot.
	// In the first case we'd ideally set a longer TTL like we do for on-demand below, but in the other case it may resolve more quickly,
	// so we set a 1h TTL.
	SKUNotAvailableSpotTTL = 1 * time.Hour
	// SKUNotAvailableOnDemandTTL is the TTL for SKU not available errors for on-demand capacity.
	// This generally indicates that the SKU is not available in the region. It is unlikely to resolve quickly so we set a very long TTL.
	SKUNotAvailableOnDemandTTL = 23 * time.Hour
)

type errorHandle func(ctx context.Context, unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings, sku *skewer.SKU, instanceType *corecloudprovider.InstanceType, zone, capacityType, errorCode, errorMessage string) error

// markOfferingsUnavailableForCapacityTypeAndPlacement marks every offering for
// the attempted capacity type within the attempted placement scope. The zone
// parameter identifies the selected offering and is used to infer placement
// scope; for a zonal offering this intentionally includes sibling zones, except
// inside a capacity reservation group, where sibling zones are separate members.
func markOfferingsUnavailableForCapacityTypeAndPlacement(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone string,
	capacityType string,
	reason string,
	ttl time.Duration,
) {
	selectedPlacementScope := zones.PlacementScopeForZone(zone)
	for _, offering := range instanceType.Offerings {
		if getOfferingCapacityType(offering) != capacityType || zones.PlacementScopeForOffering(offering) != selectedPlacementScope {
			continue
		}
		// Each CRG zone is backed by a separate member reservation, so only block the attempted zone.
		if unavailableOfferings.IsForCapacityReservationGroup() && getOfferingZone(offering) != zone {
			continue
		}
		unavailableOfferings.MarkUnavailableWithTTL(ctx, reason, sku, getOfferingZone(offering), capacityType, ttl)
	}
}

// markOfferingsUnavailableForPlacementForBothCapacityTypes marks every offering
// within the attempted placement scope for both capacity types. The zone
// parameter identifies the selected offering and is used to infer placement
// scope; for a zonal offering this intentionally includes sibling zones, except
// inside a capacity reservation group, where sibling zones are separate members.
func markOfferingsUnavailableForPlacementForBothCapacityTypes(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone string,
	reason string,
	ttl time.Duration,
) {
	selectedPlacementScope := zones.PlacementScopeForZone(zone)
	zonesToBlock := make(map[string]struct{})
	for _, offering := range instanceType.Offerings {
		if zones.PlacementScopeForOffering(offering) != selectedPlacementScope {
			continue
		}
		offeringZone := getOfferingZone(offering)
		// Each CRG zone is backed by a separate member reservation, so only block the attempted zone.
		if unavailableOfferings.IsForCapacityReservationGroup() && offeringZone != zone {
			continue
		}
		zonesToBlock[offeringZone] = struct{}{}
	}
	for blockedZone := range zonesToBlock {
		unavailableOfferings.MarkUnavailableWithTTL(ctx, reason, sku, blockedZone, karpv1.CapacityTypeOnDemand, ttl)
		unavailableOfferings.MarkUnavailableWithTTL(ctx, reason, sku, blockedZone, karpv1.CapacityTypeSpot, ttl)
	}
}

// markAllPlacementsUnavailableForBothCapacityTypes marks every placement for
// both capacity types. Use this for restrictions that are not scoped to the
// attempted zonal or regional placement.
func markAllPlacementsUnavailableForBothCapacityTypes(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	reason string,
	ttl time.Duration,
) {
	zonesToBlock := make(map[string]struct{})
	for _, offering := range instanceType.Offerings {
		offeringZone := getOfferingZone(offering)
		zonesToBlock[offeringZone] = struct{}{}
	}
	for blockedZone := range zonesToBlock {
		unavailableOfferings.MarkUnavailableWithTTL(ctx, reason, sku, blockedZone, karpv1.CapacityTypeOnDemand, ttl)
		unavailableOfferings.MarkUnavailableWithTTL(ctx, reason, sku, blockedZone, karpv1.CapacityTypeSpot, ttl)
	}
}

func handleLowPriorityQuotaError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	// Mark in cache that spot quota has been reached for this subscription
	unavailableOfferings.MarkSpotUnavailableWithTTL(ctx, SubscriptionQuotaReachedTTL)
	err := fmt.Errorf("this subscription has reached the regional vCPU quota for spot (LowPriorityQuota). To scale beyond this limit, please review the quota increase process here: https://docs.microsoft.com/en-us/azure/azure-portal/supportability/low-priority-quota")
	return corecloudprovider.NewCreateError(err, SubscriptionQuotaReachedReason, err.Error())
}

func handleSKUFamilyQuotaError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	// Subscription quota has been reached for this VM SKU, mark the instance type as unavailable in all zones available to the offering
	// This will also update the TTL for an existing offering in the cache that is already unavailable

	for _, offering := range instanceType.Offerings {
		if getOfferingCapacityType(offering) != capacityType {
			continue
		}
		// Family quota is regional, so it normally implicates every zone. Not inside a
		// capacity reservation group: another member's reserved units were paid for when the
		// reservation was created and are not governed by the quota this launch exhausted.
		if unavailableOfferings.IsForCapacityReservationGroup() && getOfferingZone(offering) != zone {
			continue
		}
		// If we have a quota limit of 0 vcpus, we mark the offerings unavailable for an hour.
		// CPU limits of 0 are usually due to a subscription having no allocated quota for that instance type at all on the subscription.
		if cpuLimitIsZero(errorMessage) {
			unavailableOfferings.MarkUnavailableWithTTL(ctx, SubscriptionQuotaReachedReason, sku, getOfferingZone(offering), capacityType, SubscriptionQuotaReachedTTL)
		} else {
			unavailableOfferings.MarkUnavailableWithTTL(ctx, SubscriptionQuotaReachedReason, sku, getOfferingZone(offering), capacityType, LowQuotaTTL)
		}
	}
	err := fmt.Errorf("subscription level %s vCPU quota for %s has been reached (may try provision an alternative instance type)", capacityType, instanceType.Name)
	return corecloudprovider.NewCreateError(err, SubscriptionQuotaReachedReason, err.Error())
}

func handleSKUNotAvailableError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	// https://aka.ms/azureskunotavailable: either not available for a location or zone, or out of capacity for Spot.
	// We only expect to observe the Spot case, not location or zone restrictions, because:
	// - SKUs with location restriction are already filtered out via sku.HasLocationRestriction
	// - zonal restrictions are filtered out internally by sku.AvailabilityZones, and don't get offerings
	skuNotAvailableTTL := SKUNotAvailableSpotTTL
	if capacityType == karpv1.CapacityTypeOnDemand { // should not happen, defensive check
		skuNotAvailableTTL = SKUNotAvailableOnDemandTTL // still mark all offerings as unavailable, but with a longer TTL
	}
	markOfferingsUnavailableForCapacityTypeAndPlacement(ctx, unavailableOfferings, sku, instanceType, zone, capacityType, SKUNotAvailableReason, skuNotAvailableTTL)

	err := fmt.Errorf(
		"the requested SKU is unavailable for instance type %s in zone %s with capacity type %s, for more details please visit: https://aka.ms/azureskunotavailable",
		instanceType.Name,
		zone,
		capacityType)
	return corecloudprovider.NewCreateError(err, SKUNotAvailableReason, err.Error())
}

const (
	invalidParameterErrorCode = "InvalidParameter"
	// From "The requested VM size <size> is not available in the current region. The sizes available in the current region are: <sizes>."
	vmSizeNotAvailableInRegionPrefix = "The requested VM size "
	vmSizeNotAvailableInRegionTerm   = " is not available in the current region"
)

func isVMSizeNotAvailableInRegionError(code, message string) bool {
	return code == invalidParameterErrorCode && strings.Contains(message, vmSizeNotAvailableInRegionTerm)
}

// vmSizeNotAvailableInRegionErrorNamesVMSize reports whether the error names vmSize, so an
// error about another size never marks the attempted one unavailable.
func vmSizeNotAvailableInRegionErrorNamesVMSize(message, vmSize string) bool {
	end := strings.Index(message, vmSizeNotAvailableInRegionTerm)
	if end < 0 {
		return false
	}
	start := strings.LastIndex(message[:end], vmSizeNotAvailableInRegionPrefix)
	if start < 0 {
		return false
	}
	// ResponseError.Error() keeps the JSON escaping of the body, so a quoted size can read \"size\".
	return strings.EqualFold(strings.Trim(message[start+len(vmSizeNotAvailableInRegionPrefix):end], `'"\`), vmSize)
}

// handleVMSizeNotAvailableInRegionError handles Compute rejecting a VM size that is not available
// in the region. This is a regional restriction rather than a capacity shortage, so it blocks every
// placement for both capacity types. The error names only this size, and larger sizes of the same
// family can still be available, so it does not widen to the VM family.
func handleVMSizeNotAvailableInRegionError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	if !vmSizeNotAvailableInRegionErrorNamesVMSize(errorMessage, sku.GetName()) {
		return nil
	}
	zonesToBlock := make(map[string]struct{})
	for _, offering := range instanceType.Offerings {
		zonesToBlock[getOfferingZone(offering)] = struct{}{}
	}
	for blockedZone := range zonesToBlock {
		unavailableOfferings.MarkExactUnavailableWithTTL(ctx, SKUNotAvailableReason, sku, blockedZone, karpv1.CapacityTypeOnDemand, SKUNotAvailableOnDemandTTL)
		unavailableOfferings.MarkExactUnavailableWithTTL(ctx, SKUNotAvailableReason, sku, blockedZone, karpv1.CapacityTypeSpot, SKUNotAvailableOnDemandTTL)
	}

	err := fmt.Errorf(
		"VM size %s is not available in this region, for more details please visit: https://aka.ms/azureskunotavailable",
		instanceType.Name)
	return corecloudprovider.NewCreateError(err, SKUNotAvailableReason, err.Error())
}

func handleInvalidAvailabilityZoneError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	_ *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	_,
	_,
	_ string,
) error {
	if zone == "" || zone == zones.Regional {
		return nil
	}
	// Zone validity is treated as SKU-specific, independent of priority or reservations.
	unavailableOfferings.MarkSKUZoneUnavailableWithTTL(ctx, InvalidAvailabilityZoneReason, instanceType.Name, zone, InvalidAvailabilityZoneTTL)
	err := fmt.Errorf("availability zone %s is not supported for instance type %s (will try another available placement)", zone, instanceType.Name)
	return corecloudprovider.NewCreateError(err, InvalidAvailabilityZoneReason, err.Error())
}

// For zonal allocation failure, we will mark all instance types from this SKU family that have >= CPU count as the one that hit the error in this zone
func handleZonalAllocationFailureError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	_,
	errorCode,
	errorMessage string,
) error {
	unavailableOfferings.MarkUnavailableWithTTL(ctx, ZonalAllocationFailureReason, sku, zone, karpv1.CapacityTypeOnDemand, AllocationFailureTTL)
	unavailableOfferings.MarkUnavailableWithTTL(ctx, ZonalAllocationFailureReason, sku, zone, karpv1.CapacityTypeSpot, AllocationFailureTTL)

	err := fmt.Errorf("unable to allocate resources in the selected zone (%s). (will try a different zone to fulfill your request)", zone)
	return corecloudprovider.NewCreateError(err, ZonalAllocationFailureReason, err.Error())
}

// AllocationFailure means that VM allocation to the dedicated host has failed. But it can also mean "Allocation failed. We do not have sufficient capacity for the requested VM size in this region."
//
// Scope: this error is treated as exhaustion across the *attempted placement
// scope* (zonal or regional) for both capacity types, but does NOT block the
// other placement scope. An AllocationFailed for an attempted zonal offering
// leaves regional offerings available as a fallback, and vice versa. Azure
// returns a separate ZonalAllocationFailed code for single-zone exhaustion
// (handled above); plain AllocationFailed is treated as region-wide for the
// requested scope.
func handleAllocationFailureError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	markOfferingsUnavailableForPlacementForBothCapacityTypes(ctx, unavailableOfferings, sku, instanceType, zone, AllocationFailureReason, AllocationFailureTTL)

	err := fmt.Errorf("unable to allocate resources with selected VM size (%s). (will try a different VM size to fulfill your request)", instanceType.Name)
	return corecloudprovider.NewCreateError(err, AllocationFailureReason, err.Error())
}

// OverconstrainedZonalAllocationFailure means that specific zone cannot accommodate the selected size and capacity combination.
func handleOverconstrainedZonalAllocationFailureError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	// OverconstrainedZonalAllocationFailure means that specific zone cannot accommodate the selected size and capacity combination.
	unavailableOfferings.MarkUnavailableWithTTL(ctx, OverconstrainedZonalAllocationFailureReason, sku, zone, capacityType, AllocationFailureTTL)

	err := fmt.Errorf("unable to allocate resources in the selected zone (%s) with %s capacity type and %s VM size. (will try a different zone, capacity type or VM size to fulfill your request)", zone, capacityType, instanceType.Name)
	return corecloudprovider.NewCreateError(err, OverconstrainedZonalAllocationFailureReason, err.Error())
}

// OverconstrainedAllocationFailure means that all zones cannot accommodate the selected size and capacity combination.
func handleOverconstrainedAllocationFailureError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	markOfferingsUnavailableForCapacityTypeAndPlacement(ctx, unavailableOfferings, sku, instanceType, zone, capacityType, OverconstrainedAllocationFailureReason, AllocationFailureTTL)

	err := fmt.Errorf("unable to allocate resources in all zones with %s capacity type and %s VM size. (will try a different capacity type or VM size to fulfill your request)", capacityType, instanceType.Name)
	return corecloudprovider.NewCreateError(err, OverconstrainedAllocationFailureReason, err.Error())
}

func handleRegionalQuotaError(
	ctx context.Context,
	unavailableOfferings *cache.CapacityReservationGroupUnavailableOfferings,
	sku *skewer.SKU,
	instanceType *corecloudprovider.InstanceType,
	zone,
	capacityType,
	errorCode,
	errorMessage string,
) error {
	// Total regional vCPU quota applies to every unreserved launch, so marking one
	// unreserved size or zone would not expose a viable alternative. Capacity reservation
	// members are different: their quota was consumed when the reservation was created, so
	// using reserved headroom requires no incremental quota. A regional quota error while
	// targeting a group therefore means the member matching this size and placement had no
	// reserved headroom and the request would have required overallocation. Mark only that
	// member so a sibling size or placement with reserved headroom remains available.
	if unavailableOfferings.IsForCapacityReservationGroup() {
		unavailableOfferings.MarkUnavailableWithTTL(ctx, RegionalQuotaReachedReason, sku, zone, capacityType, CapacityReservationQuotaReachedTTL)
	}

	// Return an InsufficientCapacityError after recording the scoped availability result so
	// the next attempt can select a viable sibling member, if one exists.
	return corecloudprovider.NewInsufficientCapacityError(
		fmt.Errorf(
			"regional %s vCPU quota limit for subscription has been reached. To scale beyond this limit, please review the quota increase process here: https://learn.microsoft.com/en-us/azure/quotas/regional-quota-requests",
			capacityType))
}

func cpuLimitIsZero(errorMessage string) bool {
	return strings.Contains(errorMessage, "Current Limit: 0")
}
