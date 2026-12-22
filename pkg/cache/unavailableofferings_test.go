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

package cache

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/profiles/latest/compute/mgmt/compute"
	"github.com/Azure/skewer"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	testUnavailableOfferingsTTL = 2 * time.Second
)

func createTestSKU(name, familyName, size string, cpuCount int) *skewer.SKU {
	return &skewer.SKU{
		Name:   &name,
		Family: &familyName,
		Size:   &size,
		Capabilities: &[]compute.ResourceSkuCapabilities{
			{
				Name:  lo.ToPtr(skewer.VCPUs),
				Value: lo.ToPtr(strconv.Itoa(cpuCount)),
			},
		},
	}
}

func assertOfferingUnavailable(t *testing.T, u *UnavailableOfferings, sku *skewer.SKU, zone, capacityType, message string) {
	t.Helper()
	if !u.IsUnavailable(sku, zone, capacityType) {
		t.Errorf("%s: %s", sku.GetName(), message)
	}
}

func assertOfferingAvailable(t *testing.T, u *UnavailableOfferings, sku *skewer.SKU, zone, capacityType, message string) {
	t.Helper()
	if u.IsUnavailable(sku, zone, capacityType) {
		t.Errorf("%s: %s", sku.GetName(), message)
	}
}

func assertScopedOfferingAvailable(t *testing.T, view *CapacityReservationGroupUnavailableOfferings, sku *skewer.SKU, zone, capacityType, message string) {
	t.Helper()
	if view.IsUnavailable(sku, zone, capacityType) {
		t.Errorf("%s: %s", sku.GetName(), message)
	}
}

func TestUnavailableOfferings(t *testing.T) {
	// create a new cache with a short TTL
	singleInstanceCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	vmFamilyCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, vmFamilyCache)
	testSKU := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)
	largerSKU := createTestSKU("Standard_NV24as_v4", "standardNVasv4Family", "NV24as_v4", 24)
	smallerSKU := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)

	// test that an offering is not marked as unavailable initially
	assertOfferingAvailable(t, u, testSKU, "westus", karpv1.CapacityTypeSpot, "Offering should not be marked as unavailable initially")

	// mark the offering as unavailable
	u.MarkUnavailableWithTTL(t.Context(), "test reason", testSKU, "westus", karpv1.CapacityTypeSpot, testUnavailableOfferingsTTL)

	// test that the offering is now marked as unavailable
	assertOfferingUnavailable(t, u, testSKU, "westus", karpv1.CapacityTypeSpot, "Offering should be marked as unavailable")
	// test that a larger size of the same family is also unavailable (via family CPU count marking)
	assertOfferingUnavailable(t, u, largerSKU, "westus", karpv1.CapacityTypeSpot, "Larger offering of same family should be marked as unavailable")
	// test that a smaller size of the same family is still available
	assertOfferingAvailable(t, u, smallerSKU, "westus", karpv1.CapacityTypeSpot, "Smaller offering of same family should remain available")
	// test that offering is available for different capacity type
	assertOfferingAvailable(t, u, testSKU, "westus", karpv1.CapacityTypeOnDemand, "Offering should be available for different capacity type")

	// wait for the cache entry to expire
	time.Sleep(testUnavailableOfferingsTTL)

	// test that the offering is no longer marked as unavailable
	assertOfferingAvailable(t, u, testSKU, "westus", karpv1.CapacityTypeSpot, "Offering should not be marked as unavailable after cache entry has expired")
	assertOfferingAvailable(t, u, largerSKU, "westus", karpv1.CapacityTypeSpot, "Larger offering should not be marked as unavailable after cache entry has expired")
}

func TestUnavailableOfferingsVMFamilyCoreLimitAllowsFewerCores(t *testing.T) {
	// create a new cache with a short TTL
	singleInstanceCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	vmFamilyCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, vmFamilyCache)

	nv8 := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	nv16 := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)
	nv24 := createTestSKU("Standard_NV24as_v4", "standardNVasv4Family", "NV24as_v4", 24)
	skus := []*skewer.SKU{nv8, nv16, nv24}

	// Test that offerings are not marked as unavailable initially
	for _, sku := range skus {
		assertOfferingAvailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should not be marked as unavailable initially")
	}

	// Mark part of the VM family as unavailable (>= 16 CPUs)
	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv16, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Test that 16+ CPU offerings are marked as unavailable, but 8 CPU is not
	assertOfferingAvailable(t, u, nv8, "westus-1", karpv1.CapacityTypeOnDemand, "8 CPU offering should remain available after partial family marking")
	assertOfferingUnavailable(t, u, nv16, "westus-1", karpv1.CapacityTypeOnDemand, "16 CPU offering should be unavailable after partial family marking")
	assertOfferingUnavailable(t, u, nv24, "westus-1", karpv1.CapacityTypeOnDemand, "24 CPU offering should be unavailable after partial family marking")

	// Wait for cache expiration
	time.Sleep(testUnavailableOfferingsTTL)

	// Test that offerings are no longer marked as unavailable after expiration
	for _, sku := range skus {
		assertOfferingAvailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should not be marked as unavailable after cache expiration")
	}
}

func TestUnavailableOfferingsVMFamilyBlocksAll(t *testing.T) {
	// create a new cache with a short TTL
	singleInstanceCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	vmFamilyCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, vmFamilyCache)

	nv8 := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	nv16 := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)
	nv24 := createTestSKU("Standard_NV24as_v4", "standardNVasv4Family", "NV24as_v4", 24)
	skus := []*skewer.SKU{nv8, nv16, nv24}

	// Test that offerings are not marked as unavailable initially
	for _, sku := range skus {
		assertOfferingAvailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should not be marked as unavailable initially")
	}

	// Mark the entire VM family as unavailable
	u.MarkFamilyUnavailable(t.Context(), nv8, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Test that offerings all offerings from the VM family are marked as unavailable in specific zone
	for _, sku := range skus {
		assertOfferingUnavailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should be marked as unavailable after entire family marking")
	}

	// Test that offering from same VM family and version but in a different zone are available
	for _, sku := range skus {
		assertOfferingAvailable(t, u, sku, "westus-2", karpv1.CapacityTypeOnDemand, "Offering in a different zone should be available")
	}

	// Test that offerings from same VM family but different version are available
	differentVersionSKU := createTestSKU("Standard_NV16as_v5", "standardNVasv5Family", "NV16as_v5", 16)
	assertOfferingAvailable(t, u, differentVersionSKU, "westus-1", karpv1.CapacityTypeOnDemand, "Offering from a different version of the same VM family should be available")

	// Wait for cache expiration
	time.Sleep(testUnavailableOfferingsTTL)

	// Test that all offerings are now marked as available after expiration
	for _, sku := range skus {
		assertOfferingAvailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should not be marked as unavailable after cache expiration")
	}
}

func TestUnavailableOfferings_KeyGeneration(t *testing.T) {
	tests := []struct {
		name     string
		scope    unavailableOfferingsScope
		expected string
	}{
		{
			name:     "unscoped",
			scope:    unreservedScope,
			expected: "spot:NV16as_v4:westus",
		},
		{
			name:     "capacity reservation group",
			scope:    capacityReservationGroupScope("group-id"),
			expected: "crg:group-id:spot:NV16as_v4:westus",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := singleInstanceKey(tt.scope, "NV16as_v4", "westus", "spot")
			if key != tt.expected {
				t.Errorf("Expected key to be %s, but got %s", tt.expected, key)
			}
		})
	}
}

func TestUnavailableOfferingsRestrictiveLimitPreservation(t *testing.T) {
	// create a new cache with a long TTL to avoid expiration during test
	singleInstanceCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	vmFamilyCache := cache.New(testUnavailableOfferingsTTL, testUnavailableOfferingsTTL)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, vmFamilyCache)

	nv8 := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	nv16 := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)
	nv24 := createTestSKU("Standard_NV24as_v4", "standardNVasv4Family", "NV24as_v4", 24)
	nv32 := createTestSKU("Standard_NV32as_v4", "standardNVasv4Family", "NV32as_v4", 32)
	skus := []*skewer.SKU{nv8, nv16, nv24, nv32}

	// Test 1: Set a limit at 16 CPUs, then try to set a less restrictive limit at 24 CPUs
	// The 16 CPU limit should be preserved
	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv16, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Verify initial state: 8 CPU available, 16+ CPUs unavailable
	assertOfferingAvailable(t, u, nv8, "westus-1", karpv1.CapacityTypeOnDemand, "8 CPU offering should be available with 16 CPU limit")
	assertOfferingUnavailable(t, u, nv16, "westus-1", karpv1.CapacityTypeOnDemand, "16 CPU offering should be unavailable with 16 CPU limit")
	assertOfferingUnavailable(t, u, nv24, "westus-1", karpv1.CapacityTypeOnDemand, "24 CPU offering should be unavailable with 16 CPU limit")

	// Try to set a less restrictive limit (24 CPUs) - should preserve the 16 CPU limit
	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv24, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Verify the 16 CPU limit is preserved
	assertOfferingAvailable(t, u, nv8, "westus-1", karpv1.CapacityTypeOnDemand, "8 CPU offering should remain available after less restrictive limit attempt")
	assertOfferingUnavailable(t, u, nv16, "westus-1", karpv1.CapacityTypeOnDemand, "16 CPU offering should remain unavailable after less restrictive limit attempt")
	assertOfferingUnavailable(t, u, nv24, "westus-1", karpv1.CapacityTypeOnDemand, "24 CPU offering should remain unavailable after less restrictive limit attempt")

	// Test 2: Set a more restrictive limit (8 CPUs) - should override the 16 CPU limit
	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv8, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Verify the 8 CPU limit is now in effect
	assertOfferingUnavailable(t, u, nv8, "westus-1", karpv1.CapacityTypeOnDemand, "8 CPU offering should be unavailable with 8 CPU limit")
	assertOfferingUnavailable(t, u, nv16, "westus-1", karpv1.CapacityTypeOnDemand, "16 CPU offering should be unavailable with 8 CPU limit")
	assertOfferingUnavailable(t, u, nv24, "westus-1", karpv1.CapacityTypeOnDemand, "24 CPU offering should be unavailable with 8 CPU limit")

	// Test 3: Set whole family blocked (-1) - should override any CPU limit
	u.MarkFamilyUnavailable(t.Context(), nv8, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Verify all offerings are unavailable
	for _, sku := range skus {
		assertOfferingUnavailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "All offerings should be unavailable when whole family is blocked")
	}

	// Test 4: Try to set a less restrictive limit after whole family is blocked - should preserve -1
	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv32, "westus-1", karpv1.CapacityTypeOnDemand, testUnavailableOfferingsTTL)

	// Verify all offerings remain unavailable
	for _, sku := range skus {
		assertOfferingUnavailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "All offerings should remain unavailable after attempting to override whole family block")
	}

	// Wait for cache expiration
	time.Sleep(testUnavailableOfferingsTTL)

	// Verify all offerings are available again after expiration
	for _, sku := range skus {
		assertOfferingAvailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should not be marked as unavailable after cache expiration")
	}
}

func TestUnavailableOfferings_CapacityReservationGroupScope(t *testing.T) {
	const groupID = "/subscriptions/1234/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/crg"
	sku := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)

	t.Run("a failure launching into a group does not poison unreserved capacity", func(t *testing.T) {
		u := NewUnavailableOfferings()
		u.ForCapacityReservationGroup(groupID).MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)

		if !u.ForCapacityReservationGroup(groupID).IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected the reserved offering to be unavailable")
		}
		if u.IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected unreserved capacity to be unaffected by a capacity reservation group failure")
		}
	})

	// This is the direction that matters most: reserved capacity is guaranteed precisely
	// when general capacity is short, so a general shortage must not disable it.
	t.Run("a general capacity shortage does not suppress a reserved offering", func(t *testing.T) {
		u := NewUnavailableOfferings()
		u.MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)

		if !u.IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected the unreserved offering to be unavailable")
		}
		if u.ForCapacityReservationGroup(groupID).IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected the reserved offering to survive a general capacity shortage")
		}
	})

	t.Run("groups do not affect each other", func(t *testing.T) {
		u := NewUnavailableOfferings()
		u.ForCapacityReservationGroup(groupID).MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)

		if u.ForCapacityReservationGroup(groupID+"-other").IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected a different capacity reservation group to be unaffected")
		}
	})

	t.Run("group scope is case insensitive, because ARM is inconsistent about ID casing", func(t *testing.T) {
		u := NewUnavailableOfferings()
		u.ForCapacityReservationGroup(strings.ToUpper(groupID)).MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)

		if !u.ForCapacityReservationGroup(groupID).IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected the same group in different casing to share a scope")
		}
	})

	t.Run("invalidating a group leaves other scopes unchanged", func(t *testing.T) {
		u := NewUnavailableOfferings()
		otherGroupID := groupID + "-other"
		u.ForCapacityReservationGroup(groupID).MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)
		u.ForCapacityReservationGroup(groupID).MarkFamilyUnavailable(t.Context(), sku, "westus-2", karpv1.CapacityTypeOnDemand, time.Hour)
		u.ForCapacityReservationGroup(otherGroupID).MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)
		u.MarkUnavailable(t.Context(), "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand)
		generation := u.SeqNum()

		u.InvalidateCapacityReservationGroup(strings.ToUpper(groupID))

		if u.ForCapacityReservationGroup(groupID).IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected the group's offering to be invalidated")
		}
		if u.ForCapacityReservationGroup(groupID).IsUnavailable(sku, "westus-2", karpv1.CapacityTypeOnDemand) {
			t.Error("expected the group's family entry to be invalidated")
		}
		if !u.ForCapacityReservationGroup(otherGroupID).IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) {
			t.Error("expected another group to be unaffected")
		}
		assertOfferingUnavailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Expected unreserved capacity to be unaffected")
		if u.SeqNum() <= generation {
			t.Error("expected invalidation to advance the cache generation")
		}
	})
}

func TestUnavailableOfferings_MarkSKUZoneUnavailableWithTTL(t *testing.T) {
	for _, groupID := range []string{"", "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/reserved"} {
		t.Run("scope="+groupID, func(t *testing.T) {
			u := NewUnavailableOfferings()
			view := u.ForCapacityReservationGroup(groupID)
			skus := []*skewer.SKU{
				createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8),
				createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16),
				createTestSKU("Standard_D2s_v3", "standardDsv3Family", "D2s_v3", 2),
			}
			view.MarkSKUZoneUnavailableWithTTL(t.Context(), "test reason", skus[0].GetName(), "westus-1", time.Hour)
			u.InvalidateCapacityReservationGroup(groupID)
			for i, sku := range skus {
				for _, capacityType := range []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot} {
					if i != 0 {
						assertOfferingAvailable(t, u, sku, "westus-1", capacityType, "Other sizes and families should stay available")
						if view.IsUnavailable(sku, "westus-1", capacityType) {
							t.Error("expected other reserved SKUs to remain available")
						}
						continue
					}
					assertOfferingUnavailable(t, u, sku, "westus-1", capacityType, "Only the rejected SKU should be excluded")
					if !view.IsUnavailable(sku, "westus-1", capacityType) ||
						!u.ForCapacityReservationGroup(groupID+"-other").IsUnavailable(sku, "westus-1", capacityType) {
						t.Error("expected SKU-zone restriction to be shared across reservation groups")
					}
					for _, zone := range []string{"westus-2", "eastus-1", "0"} {
						assertOfferingAvailable(t, u, sku, zone, capacityType, "Other placements should stay available")
					}
				}
			}
			assertOfferingAvailable(t, NewUnavailableOfferings(), skus[0], "westus-1", karpv1.CapacityTypeOnDemand, "Another provider cache should be unaffected")
			u.Flush()
			assertOfferingAvailable(t, u, skus[0], "westus-1", karpv1.CapacityTypeOnDemand, "Flush should restore SKU-zone availability")
		})
	}
}

func TestUnavailableOfferings_MarkSKUZoneUnavailableWithTTLExpiration(t *testing.T) {
	singleInstanceCache := cache.New(testUnavailableOfferingsTTL, time.Hour)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, cache.New(testUnavailableOfferingsTTL, time.Hour))
	view := u.ForCapacityReservationGroup("")
	sku := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	u.MarkSKUZoneUnavailableWithTTL(t.Context(), "test reason", sku.GetName(), "westus-1", testUnavailableOfferingsTTL)
	if u.SeqNum() != 1 {
		t.Fatal("expected the first mark to advance the cache generation")
	}
	key := skuZoneKey(sku.GetName(), "westus-1")
	_, expiration, found := singleInstanceCache.GetWithExpiration(key)
	if !found || time.Until(expiration) > testUnavailableOfferingsTTL || time.Until(expiration) <= 0 {
		t.Fatal("expected the supplied TTL to be used")
	}
	view.MarkSKUZoneUnavailableWithTTL(t.Context(), "test reason", sku.GetName(), "westus-1", testUnavailableOfferingsTTL)
	_, refreshedExpiration, _ := singleInstanceCache.GetWithExpiration(key)
	if !refreshedExpiration.After(expiration) || u.SeqNum() != 1 {
		t.Fatal("expected a duplicate mark to refresh the TTL without changing the generation")
	}

	time.Sleep(testUnavailableOfferingsTTL)
	singleInstanceCache.DeleteExpired()
	if view.IsUnavailable(sku, "westus-1", karpv1.CapacityTypeOnDemand) || u.SeqNum() != 2 {
		t.Fatal("expected expiry to restore availability and advance the cache generation")
	}
	for _, capacityType := range []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot} {
		if u.ForCapacityReservationGroup("other").IsUnavailable(sku, "westus-1", capacityType) {
			t.Error("expected SKU-zone expiry to restore both capacity types and reservation groups")
		}
	}
}

func TestUnavailableOfferings_MarkExactUnavailableDoesNotWiden(t *testing.T) {
	const groupID = "/subscriptions/1234/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/crg"
	for _, scope := range []string{"", groupID} {
		t.Run("scope="+scope, func(t *testing.T) {
			verifyExactUnavailableScope(t, scope, groupID)
		})
	}
}

func verifyExactUnavailableScope(t *testing.T, scope, groupID string) {
	t.Helper()
	small := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	large := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)
	u := NewUnavailableOfferings()
	view := u.ForCapacityReservationGroup(scope)
	view.MarkExactUnavailableWithTTL(t.Context(), "test reason", small, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)

	if !view.IsUnavailable(small, "westus-1", karpv1.CapacityTypeOnDemand) {
		t.Error("expected the exact failed offering to be unavailable")
	}
	if got := u.SeqNum(); got != 1 {
		t.Fatalf("expected the first exact mark to advance one generation, got %d", got)
	}
	key := singleInstanceKey(capacityReservationGroupScope(scope), small.GetName(), "westus-1", karpv1.CapacityTypeOnDemand)
	_, expiration, found := u.singleOfferingCache.GetWithExpiration(key)
	if !found {
		t.Fatal("expected the exact cache entry to exist")
	}
	view.MarkExactUnavailableWithTTL(t.Context(), "test reason", small, "westus-1", karpv1.CapacityTypeOnDemand, 2*time.Hour)
	_, refreshedExpiration, _ := u.singleOfferingCache.GetWithExpiration(key)
	if got := u.SeqNum(); got != 1 {
		t.Fatalf("expected a duplicate exact mark to refresh its TTL without advancing the generation, got %d", got)
	}
	if !refreshedExpiration.After(expiration) {
		t.Fatal("expected a duplicate exact mark to refresh its TTL")
	}

	assertScopedOfferingAvailable(t, view, large, "westus-1", karpv1.CapacityTypeOnDemand, "larger same-family size should remain available")
	assertScopedOfferingAvailable(t, view, small, "westus-2", karpv1.CapacityTypeOnDemand, "another zone should remain available")
	assertScopedOfferingAvailable(t, view, small, "westus-1", karpv1.CapacityTypeSpot, "another capacity type should remain available")
	assertScopedOfferingAvailable(t, u.ForCapacityReservationGroup(groupID+"-other"), small, "westus-1", karpv1.CapacityTypeOnDemand, "another reservation scope should remain available")
	if scope != "" {
		assertOfferingAvailable(t, u, small, "westus-1", karpv1.CapacityTypeOnDemand, "unreserved capacity should remain available")
	}
}

func TestUnavailableOfferings_MarkExactUnavailablePreservesLongestTTL(t *testing.T) {
	const groupID = "/subscriptions/1234/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/crg"
	sku := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	key := singleInstanceKey(capacityReservationGroupScope(groupID), sku.GetName(), "westus-1", karpv1.CapacityTypeOnDemand)

	t.Run("short exact mark does not replace a stronger exclusion", func(t *testing.T) {
		u := NewUnavailableOfferings()
		view := u.ForCapacityReservationGroup(groupID)
		view.MarkUnavailableWithTTL(t.Context(), "strong reason", sku, "westus-1", karpv1.CapacityTypeOnDemand, 23*time.Hour)
		_, strongExpiration, _ := u.singleOfferingCache.GetWithExpiration(key)

		view.MarkExactUnavailableWithTTL(t.Context(), "short reason", sku, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
		_, observedExpiration, _ := u.singleOfferingCache.GetWithExpiration(key)
		if !observedExpiration.Equal(strongExpiration) {
			t.Fatalf("expected the stronger expiration %s to be preserved, got %s", strongExpiration, observedExpiration)
		}
	})

	t.Run("strong exclusion extends a short exact mark", func(t *testing.T) {
		u := NewUnavailableOfferings()
		view := u.ForCapacityReservationGroup(groupID)
		view.MarkExactUnavailableWithTTL(t.Context(), "short reason", sku, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
		_, shortExpiration, _ := u.singleOfferingCache.GetWithExpiration(key)

		view.MarkUnavailableWithTTL(t.Context(), "strong reason", sku, "westus-1", karpv1.CapacityTypeOnDemand, 23*time.Hour)
		_, observedExpiration, _ := u.singleOfferingCache.GetWithExpiration(key)
		if !observedExpiration.After(shortExpiration) {
			t.Fatalf("expected the stronger exclusion to extend %s, got %s", shortExpiration, observedExpiration)
		}
	})
}

// Each member of a group is a separately reserved block, so a failure on one size must not
// suppress a larger sibling the user has also reserved.
func TestUnavailableOfferings_CapacityReservationGroupDoesNotWidenByFamily(t *testing.T) {
	const groupID = "/subscriptions/1234/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/crg"
	small := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	large := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)

	u := NewUnavailableOfferings()
	scoped := u.ForCapacityReservationGroup(groupID)
	scoped.MarkUnavailable(t.Context(), "test reason", small, "westus-1", karpv1.CapacityTypeOnDemand)

	if !scoped.IsUnavailable(small, "westus-1", karpv1.CapacityTypeOnDemand) {
		t.Error("expected the failed size to be unavailable within the group")
	}
	if scoped.IsUnavailable(large, "westus-1", karpv1.CapacityTypeOnDemand) {
		t.Error("expected a larger reserved member of the same family to stay available")
	}

	// Outside a group the widening heuristic is unchanged.
	u.MarkUnavailable(t.Context(), "test reason", small, "westus-1", karpv1.CapacityTypeOnDemand)
	if !u.IsUnavailable(large, "westus-1", karpv1.CapacityTypeOnDemand) {
		t.Error("expected unreserved capacity to still widen to larger sizes of the family")
	}
}

func TestUnavailableOfferingsSeqNumChangesOnlyWhenAvailabilityChanges(t *testing.T) {
	singleInstanceCache := cache.New(time.Hour, time.Hour)
	vmFamilyCache := cache.New(time.Hour, time.Hour)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, vmFamilyCache)

	nv8 := createTestSKU("Standard_NV8as_v4", "standardNVasv4Family", "NV8as_v4", 8)
	nv16 := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)
	nv24 := createTestSKU("Standard_NV24as_v4", "standardNVasv4Family", "NV24as_v4", 24)

	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv16, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
	if got := u.SeqNum(); got != 1 {
		t.Fatalf("expected first mark to advance one generation, got %d", got)
	}

	_, singleExpiration, _ := singleInstanceCache.GetWithExpiration(singleInstanceKey(unreservedScope, nv16.GetName(), "westus-1", karpv1.CapacityTypeOnDemand))
	_, familyExpiration, _ := vmFamilyCache.GetWithExpiration(vmFamilyKey(unreservedScope, nv16.GetFamilyName(), "westus-1", karpv1.CapacityTypeOnDemand))
	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv16, "westus-1", karpv1.CapacityTypeOnDemand, 2*time.Hour)
	if got := u.SeqNum(); got != 1 {
		t.Fatalf("expected duplicate mark to keep generation 1, got %d", got)
	}
	_, refreshedSingleExpiration, _ := singleInstanceCache.GetWithExpiration(singleInstanceKey(unreservedScope, nv16.GetName(), "westus-1", karpv1.CapacityTypeOnDemand))
	_, refreshedFamilyExpiration, _ := vmFamilyCache.GetWithExpiration(vmFamilyKey(unreservedScope, nv16.GetFamilyName(), "westus-1", karpv1.CapacityTypeOnDemand))
	if !refreshedSingleExpiration.After(singleExpiration) || !refreshedFamilyExpiration.After(familyExpiration) {
		t.Fatal("expected duplicate mark to refresh both cache expirations")
	}

	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv24, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
	if got := u.SeqNum(); got != 1 {
		t.Fatalf("expected redundant mark under stricter family limit to keep generation 1, got %d", got)
	}

	u.MarkUnavailableWithTTL(t.Context(), "test reason", nv8, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
	if got := u.SeqNum(); got != 2 {
		t.Fatalf("expected stricter family limit to advance generation to 2, got %d", got)
	}

	u.MarkFamilyUnavailable(t.Context(), nv8, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
	if got := u.SeqNum(); got != 3 {
		t.Fatalf("expected whole-family block to advance generation to 3, got %d", got)
	}
	u.MarkFamilyUnavailable(t.Context(), nv8, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
	if got := u.SeqNum(); got != 3 {
		t.Fatalf("expected duplicate whole-family block to keep generation 3, got %d", got)
	}

	u.MarkSpotUnavailableWithTTL(t.Context(), time.Hour)
	if got := u.SeqNum(); got != 4 {
		t.Fatalf("expected first global spot block to advance generation to 4, got %d", got)
	}
	u.MarkSpotUnavailableWithTTL(t.Context(), time.Hour)
	if got := u.SeqNum(); got != 4 {
		t.Fatalf("expected duplicate global spot block to keep generation 4, got %d", got)
	}
}

func TestUnavailableOfferingsConcurrentDuplicateMarksAdvanceOneGeneration(t *testing.T) {
	singleInstanceCache := cache.New(time.Hour, time.Hour)
	vmFamilyCache := cache.New(time.Hour, time.Hour)
	u := NewUnavailableOfferingsWithCache(singleInstanceCache, vmFamilyCache)
	sku := createTestSKU("Standard_NV16as_v4", "standardNVasv4Family", "NV16as_v4", 16)

	var wg sync.WaitGroup
	start := make(chan struct{})
	ctx := t.Context()
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			u.MarkUnavailableWithTTL(ctx, "test reason", sku, "westus-1", karpv1.CapacityTypeOnDemand, time.Hour)
		}()
	}
	close(start)
	wg.Wait()

	if got := u.SeqNum(); got != 1 {
		t.Fatalf("expected concurrent duplicate marks to advance one generation, got %d", got)
	}
	assertOfferingUnavailable(t, u, sku, "westus-1", karpv1.CapacityTypeOnDemand, "Offering should be unavailable after concurrent marks")
}
