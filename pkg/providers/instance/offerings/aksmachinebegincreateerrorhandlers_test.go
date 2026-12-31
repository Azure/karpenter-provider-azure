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
	"testing"

	"github.com/Azure/karpenter-provider-azure/pkg/cache"
	"github.com/Azure/karpenter-provider-azure/pkg/utils/zones"
	"github.com/Azure/skewer"
	. "github.com/onsi/gomega"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	cloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
)

type aksMachineBeginCreateErrorTestCaseBuilder struct {
	tc aksMachineBeginCreateErrorTestCase
}

func newAKSMachineBeginCreateErrorTestCase(name string) *aksMachineBeginCreateErrorTestCaseBuilder {
	return &aksMachineBeginCreateErrorTestCaseBuilder{
		tc: aksMachineBeginCreateErrorTestCase{
			testName:                                name,
			originalRequestSKU:                      createDefaultTestSKU(),
			expectedUnavailableOfferingsInformation: []offeringToCheck{},
			expectedAvailableOfferingsInformation:   []offeringToCheck{},
		},
	}
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) withInstanceType(offerings ...offering) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.instanceType = createInstanceType(offerings...)
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) withZoneAndCapacity(zone, capacityType string) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.zone = zone
	b.tc.capacityType = capacityType
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) withCapacityReservationGroup(id string) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.capacityReservationGroupID = id
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) withHandlableError(code, message string) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.he = &HandlableError{Code: code, Message: message}
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) expectError(err error) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.expectedErr = err
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) expectReason(reason string) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.expectedReason = reason
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) expectUnavailable(offerings ...offeringToCheck) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.expectedUnavailableOfferingsInformation = offerings
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) expectAvailable(offerings ...offeringToCheck) *aksMachineBeginCreateErrorTestCaseBuilder {
	b.tc.expectedAvailableOfferingsInformation = offerings
	return b
}

func (b *aksMachineBeginCreateErrorTestCaseBuilder) build() aksMachineBeginCreateErrorTestCase {
	return b.tc
}

type aksMachineBeginCreateErrorTestCase struct {
	testName                                string
	instanceType                            *cloudprovider.InstanceType
	originalRequestSKU                      *skewer.SKU
	zone                                    string
	capacityType                            string
	capacityReservationGroupID              string
	he                                      *HandlableError
	expectedErr                             error
	expectedReason                          string
	expectedUnavailableOfferingsInformation []offeringToCheck
	expectedAvailableOfferingsInformation   []offeringToCheck
}

func newTestAKSMachineBeginCreateErrorHandler() *AKSMachineBeginCreateErrorHandler {
	return NewAKSMachineBeginCreateErrorHandler(cache.NewUnavailableOfferings())
}

// nodePublicIPBeginCreateErrorTestCase builds a case for an AKS rejection caused by the NodeClass's node
// public IP settings. These are configuration errors, not capacity errors: they must stay unhandled,
// so AKS's code and message reach the NodeClaim, and they must not mark any offering unavailable.
func nodePublicIPBeginCreateErrorTestCase(name, code, message string) aksMachineBeginCreateErrorTestCase {
	return newAKSMachineBeginCreateErrorTestCase(name+" - node public IP - not handled").
		withInstanceType(zone1OnDemand, zone2Spot, zone3OnDemand, regionalSpot).
		withZoneAndCapacity(testZone2, karpv1.CapacityTypeSpot).
		withHandlableError(code, message).
		expectError(nil).
		expectAvailable(allDefaultTestOfferingInfo()...).
		build()
}

func setupAKSMachineBeginCreateErrorTestCases() []aksMachineBeginCreateErrorTestCase {
	return []aksMachineBeginCreateErrorTestCase{
		newAKSMachineBeginCreateErrorTestCase("AKS availability zone not supported").
			withInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("AvailabilityZoneNotSupported", "The zone(s) '2' for resource 'dummy' is not supported. The supported zones for location 'westus' are '3,1'").
			expectError(fmt.Errorf(errMsgInvalidAvailabilityZoneFmt, testZone2, testInstanceName)).
			expectReason(InvalidAvailabilityZoneReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
			).
			expectAvailable(
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
				offeringInformation(testZone2, karpv1.CapacityTypeSpot, "Standard_E2s_v5", "E2s_v5", "standardEsv5Family", "2"),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
			).
			build(),
		newAKSMachineBeginCreateErrorTestCase("AKS availability zone not supported for reserved capacity").
			withInstanceType(zone2OnDemand, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withCapacityReservationGroup(testCapacityReservationGroupID).
			withHandlableError("AvailabilityZoneNotSupported", "The requested availability zone is not supported.").
			expectError(fmt.Errorf(errMsgInvalidAvailabilityZoneFmt, testZone2, testInstanceName)).
			expectReason(InvalidAvailabilityZoneReason).
			expectUnavailable(defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)).
			expectAvailable(
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
			).
			build(),
		newAKSMachineBeginCreateErrorTestCase("AvailabilityZoneNotSupported in an unrelated message is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("BadRequest", "AvailabilityZoneNotSupported").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newAKSMachineBeginCreateErrorTestCase("Compute code is not treated as Machine frontend validation").
			withInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeSpot).
			withHandlableError("InvalidAvailabilityZone", "The requested zone is not supported.").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newAKSMachineBeginCreateErrorTestCase("VM size not available in the region").
			withInstanceType(zone2OnDemand, zone3Spot, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("InvalidParameter", fmt.Sprintf(vmSizeNotAvailableInRegionMessageFmt, testInstanceName)).
			expectError(fmt.Errorf(errMsgVMSizeNotAvailableInRegionFmt, testInstanceName)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeSpot),
			).
			expectAvailable(
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_E2s_v5", "E2s_v5", "standardEsv5Family", "2"),
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D4s_v3", "D4s_v3", testInstanceFamilyName, "4"),
			).
			build(),
		newAKSMachineBeginCreateErrorTestCase("VM size not available in the region, naming another size, is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("InvalidParameter", fmt.Sprintf(vmSizeNotAvailableInRegionMessageFmt, "Standard_D16s_v5")).
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newAKSMachineBeginCreateErrorTestCase("Unrelated InvalidParameter is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("InvalidParameter", "The value of parameter imageReference is invalid.").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newAKSMachineBeginCreateErrorTestCase("VMSizeNotSupported").
			withInstanceType(zone2OnDemand, zone3Spot, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("VMSizeNotSupported", "hello").
			expectError(fmt.Errorf(errMsgSKUNotAvailableForSubscriptionFmt, testInstanceName)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeSpot),
			).
			build(),

		newAKSMachineBeginCreateErrorTestCase("VMSizeNotSupported for a capacity reservation group").
			withInstanceType(zone2OnDemand, zone3OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withCapacityReservationGroup(testCapacityReservationGroupID).
			withHandlableError("VMSizeNotSupported", "not supported").
			expectError(fmt.Errorf(errMsgSKUNotAvailableForSubscriptionFmt, testInstanceName)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
			).
			build(),

		newAKSMachineBeginCreateErrorTestCase("BadRequest - VM size not supported for subscription").
			withInstanceType(zone2OnDemand, zone3Spot, regionalSpot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeSpot).
			withHandlableError("BadRequest",
				fmt.Sprintf("Virtual Machine size: '%s' is not supported for subscription sub-123 in location 'westus'. Please refer to aka.ms/aks/vm-size-selector to find supported VM sizes in location 'westus'.", testInstanceName)).
			expectError(fmt.Errorf(errMsgSKUNotAvailableForSubscriptionFmt, testInstanceName)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeSpot),
			).
			build(),

		// === Negative cases: errors that should NOT be handled ===

		newAKSMachineBeginCreateErrorTestCase("BadRequest without subscription message - not handled").
			withInstanceType(zone2OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("BadRequest", "Some other bad request error").
			expectError(nil).
			build(),

		newAKSMachineBeginCreateErrorTestCase("VMSizeDoesNotSupportEncryptionAtHost - not handled").
			withInstanceType(zone2OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("VMSizeDoesNotSupportEncryptionAtHost",
				fmt.Sprintf("The Virtual Machine size %s does not support EncryptionAtHost.", testInstanceName)).
			expectError(nil).
			build(),

		newAKSMachineBeginCreateErrorTestCase("Unknown error code - not handled").
			withInstanceType(zone2OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withHandlableError("UnknownErrorCode", "Some unknown error").
			expectError(nil).
			build(),

		newAKSMachineBeginCreateErrorTestCase("Internal server error - not handled").
			withInstanceType(zone1Spot, zone2OnDemand).
			withZoneAndCapacity(testZone1, karpv1.CapacityTypeSpot).
			withHandlableError("InternalServerError", "Azure service temporarily unavailable").
			expectError(nil).
			build(),

		nodePublicIPBeginCreateErrorTestCase("LinkedAuthorizationFailed",
			"LinkedAuthorizationFailed", "The client 'clientID' with object id 'objectID' has permission to perform action 'Microsoft.ContainerService/managedClusters/agentPools/machines/write' on scope 'machineID'; however, it does not have permission to perform action(s) 'Microsoft.Network/publicIPPrefixes/join/action' on the linked scope(s) 'prefixID' (respectively) or the linked scope(s) are invalid."),
		nodePublicIPBeginCreateErrorTestCase("UnsupportedIPTagType",
			"UnsupportedIPTagType", "IP tag type UnknownTagType is not supported. Supported values are FirstPartyUsage, NetworkDomain and RoutingPreference."),
		nodePublicIPBeginCreateErrorTestCase("GetPublicIPPrefixByResourceIDError",
			"GetPublicIPPrefixByResourceIDError", "Failed to get public IP prefix object by ID prefixID."),
	}
}

func TestHandleMachineAPISyncErrors(t *testing.T) {
	testCases := setupAKSMachineBeginCreateErrorTestCases()

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			handler := newTestAKSMachineBeginCreateErrorHandler()

			err := handler.Handle(
				context.Background(),
				tc.originalRequestSKU,
				tc.instanceType,
				tc.zone,
				tc.capacityType,
				tc.capacityReservationGroupID,
				tc.he,
			)

			assertHandledError(t, err, tc.expectedErr, tc.expectedReason)
			assertOfferingsState(t, handler.unavailableOfferings, tc.capacityReservationGroupID, tc.he.Code == aksMachineAvailabilityZoneNotSupportedCode, tc.expectedUnavailableOfferingsInformation, tc.expectedAvailableOfferingsInformation)
		})
	}
}

// TestMachineAPISyncErrorMatcherFunctions tests the individual matcher functions directly.
func TestMachineAPISyncErrorMatcherFunctions(t *testing.T) {
	tests := []struct {
		name    string
		matcher func(*HandlableError) bool
		he      *HandlableError
		expect  bool
	}{
		{
			name:    "isSKUNotAvailableForSubscription - matches VMSizeNotSupported",
			matcher: isSKUNotAvailableForSubscription,
			he:      &HandlableError{Code: "VMSizeNotSupported", Message: "Virtual Machine size is not supported"},
			expect:  true,
		},
		{
			name:    "isSKUNotAvailableForSubscription - matches VMSizeNotSupported without subscription message too",
			matcher: isSKUNotAvailableForSubscription,
			he:      &HandlableError{Code: "VMSizeNotSupported", Message: "Some other error"},
			expect:  true,
		},
		{
			name:    "isSKUNotAvailableForSubscription - does not match BadRequest code",
			matcher: isSKUNotAvailableForSubscription,
			he:      &HandlableError{Code: "BadRequest", Message: "is not supported for subscription"},
			expect:  false,
		},
		{
			name:    "isSKUNotAvailableForSubscriptionBadRequest - matches BadRequest with subscription message",
			matcher: isSKUNotAvailableForSubscriptionBadRequest,
			he:      &HandlableError{Code: "BadRequest", Message: "Virtual Machine size: 'Standard_D2s_v3' is not supported for subscription sub-123"},
			expect:  true,
		},
		{
			name:    "isSKUNotAvailableForSubscriptionBadRequest - does not match BadRequest without subscription message",
			matcher: isSKUNotAvailableForSubscriptionBadRequest,
			he:      &HandlableError{Code: "BadRequest", Message: "Some other bad request error"},
			expect:  false,
		},
		{
			name:    "isSKUNotAvailableForSubscriptionBadRequest - does not match VMSizeNotSupported code",
			matcher: isSKUNotAvailableForSubscriptionBadRequest,
			he:      &HandlableError{Code: "VMSizeNotSupported", Message: "is not supported for subscription"},
			expect:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(tt.matcher(tt.he)).To(Equal(tt.expect))
		})
	}
}
