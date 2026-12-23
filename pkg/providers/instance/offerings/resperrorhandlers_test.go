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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	sdkerrors "github.com/Azure/azure-sdk-for-go-extensions/pkg/errors"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/karpenter-provider-azure/pkg/cache"
	"github.com/Azure/karpenter-provider-azure/pkg/utils/zones"
	"github.com/Azure/skewer"
	. "github.com/onsi/gomega"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
)

type testCaseBuilder struct {
	tc responseErrorTestCase
}

func newTestCase(name string) *testCaseBuilder {
	return &testCaseBuilder{
		tc: responseErrorTestCase{
			testName:                                name,
			originalRequestSKU:                      createDefaultTestSKU(),
			expectedUnavailableOfferingsInformation: []offeringToCheck{},
			expectedAvailableOfferingsInformation:   []offeringToCheck{},
		},
	}
}

func (b *testCaseBuilder) withInstanceType(offerings ...offering) *testCaseBuilder {
	b.tc.instanceType = createInstanceType(offerings...)
	return b
}

func (b *testCaseBuilder) withEmptyInstanceType() *testCaseBuilder {
	b.tc.instanceType = &cloudprovider.InstanceType{}
	return b
}

func (b *testCaseBuilder) withZoneAndCapacity(zone, capacityType string) *testCaseBuilder {
	b.tc.zone = zone
	b.tc.capacityType = capacityType
	return b
}

func (b *testCaseBuilder) withCapacityReservationGroup(id string) *testCaseBuilder {
	b.tc.capacityReservationGroupID = id
	return b
}

func (b *testCaseBuilder) withResponseError(errorCode, errorMessage string) *testCaseBuilder {
	b.tc.responseErr = createResponseError(errorCode, errorMessage)
	return b
}

func (b *testCaseBuilder) expectError(err error) *testCaseBuilder {
	b.tc.expectedErr = err
	return b
}

func (b *testCaseBuilder) expectReason(reason string) *testCaseBuilder {
	b.tc.expectedReason = reason
	return b
}

func (b *testCaseBuilder) expectSharedAcrossGroups() *testCaseBuilder {
	b.tc.expectedSharedAcrossGroups = true
	return b
}

func (b *testCaseBuilder) expectUnavailable(offerings ...offeringToCheck) *testCaseBuilder {
	b.tc.expectedUnavailableOfferingsInformation = offerings
	return b
}

func (b *testCaseBuilder) expectAvailable(offerings ...offeringToCheck) *testCaseBuilder {
	b.tc.expectedAvailableOfferingsInformation = offerings
	return b
}

func (b *testCaseBuilder) build() responseErrorTestCase {
	return b.tc
}

type responseErrorTestCase struct {
	testName                                string
	instanceType                            *cloudprovider.InstanceType
	originalRequestSKU                      *skewer.SKU
	zone                                    string
	capacityType                            string
	capacityReservationGroupID              string
	responseErr                             error
	expectedErr                             error
	expectedReason                          string
	expectedSharedAcrossGroups              bool
	expectedUnavailableOfferingsInformation []offeringToCheck
	expectedAvailableOfferingsInformation   []offeringToCheck
}

// assertHandledError verifies the error returned by a handler dispatch. When a
// reason is expected, the error must be a CreateError carrying that machine-readable
// reason on the Launched condition, with the friendly message preserved. When no
// reason is expected (e.g. InsufficientCapacityError passthrough), the error must
// not carry a Launched reason and its message must match.
func assertHandledError(t *testing.T, actual error, expected error, expectedReason string) {
	t.Helper()
	g := NewWithT(t)
	if expected == nil {
		g.Expect(actual).To(BeNil())
		return
	}
	var ce *cloudprovider.CreateError
	if expectedReason != "" {
		g.Expect(errors.As(actual, &ce)).To(BeTrue(), "expected a CreateError carrying reason %q", expectedReason)
		g.Expect(ce.ConditionReason).To(Equal(expectedReason))
		g.Expect(ce.ConditionMessage).To(Equal(expected.Error()))
	} else {
		g.Expect(errors.As(actual, &ce)).To(BeFalse(), "did not expect a CreateError to be returned")
		g.Expect(actual).To(MatchError(expected.Error()))
	}
}

func createDefaultTestSKU() *skewer.SKU {
	return createTestSKU(testInstanceName, testInstanceVMSize, testInstanceFamilyName, "2")
}

func createResponseError(errorCode, errorMessage string) error {
	errorBody := fmt.Sprintf(`{"error": {"code": "%s", "message": "%s"}}`, errorCode, errorMessage)
	return &azcore.ResponseError{
		ErrorCode: errorCode,
		RawResponse: &http.Response{
			Body: io.NopCloser(strings.NewReader(errorBody)),
		},
	}
}

// newTestResponseErrorHandling creates a test provider with default configuration
func newTestResponseErrorHandling() *ResponseErrorHandler {
	return NewResponseErrorHandler(cache.NewUnavailableOfferings())
}

func assertOfferingsState(t *testing.T, unavailableOfferings *cache.UnavailableOfferings, capacityReservationGroupID string, sharedAcrossGroups bool, unavailable, available []offeringToCheck) {
	t.Helper()
	g := NewWithT(t)
	view := unavailableOfferings.ForCapacityReservationGroup(capacityReservationGroupID)

	for _, info := range unavailable {
		g.Expect(view.IsUnavailable(info.skuToCheck, info.zone, info.capacityType)).To(BeTrue(),
			"Expected offering %s in zone %s with capacity type %s to be unavailable",
			info.skuToCheck.GetName(), info.zone, info.capacityType,
		)
		if capacityReservationGroupID != "" {
			g.Expect(unavailableOfferings.IsUnavailable(info.skuToCheck, info.zone, info.capacityType)).To(Equal(sharedAcrossGroups),
				"Unexpected propagation from reserved to unreserved offering %s in zone %s with capacity type %s",
				info.skuToCheck.GetName(), info.zone, info.capacityType,
			)
		}
	}

	for _, info := range available {
		g.Expect(view.IsUnavailable(info.skuToCheck, info.zone, info.capacityType)).To(BeFalse(),
			"Expected offering %s in zone %s with capacity type %s to be available",
			info.skuToCheck.GetName(), info.zone, info.capacityType,
		)
	}
}

func setupTestCases() []responseErrorTestCase {
	return []responseErrorTestCase{
		newTestCase("AKS-specific availability zone error is not handled by VM").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("AvailabilityZoneNotSupported", "The requested availability zone is not supported.").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newTestCase("Invalid availability zone for on-demand").
			withInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("InvalidAvailabilityZone", "The requested zone is not supported.").
			expectError(fmt.Errorf(errMsgInvalidAvailabilityZoneFmt, testZone2, testInstanceName)).
			expectReason(InvalidAvailabilityZoneReason).
			expectSharedAcrossGroups().
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
			).
			expectAvailable(
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
				offeringInformation(testZone2, karpv1.CapacityTypeSpot, "Standard_E2s_v5", "E2s_v5", "standardEsv5Family", "2"),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeSpot),
			).
			build(),
		newTestCase("Invalid availability zone for reserved capacity").
			withInstanceType(zone2OnDemand, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withCapacityReservationGroup(testCapacityReservationGroupID).
			withResponseError("InvalidAvailabilityZone", "The requested zone is not supported.").
			expectError(fmt.Errorf(errMsgInvalidAvailabilityZoneFmt, testZone2, testInstanceName)).
			expectReason(InvalidAvailabilityZoneReason).
			expectSharedAcrossGroups().
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
			).
			expectAvailable(
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
			).
			build(),
		newTestCase("Unrelated error mentioning invalid availability zone is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("BadRequest", "InvalidAvailabilityZone").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newTestCase("VM size unavailable in eligible hardware clusters for reserved capacity").
			withInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withCapacityReservationGroup(testCapacityReservationGroupID).
			withResponseError("InvalidParameter", fmt.Sprintf("The requested VM size '%s' is not available in the hardware clusters the VM can be allocated in.", testInstanceName)).
			expectError(fmt.Errorf("the requested VM size %s is unavailable in the selected placement (will try another eligible offering)", testInstanceName)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)).
			expectAvailable(
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
			).
			build(),
		newTestCase("Hardware-cluster wording with another error code is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("BadRequest", fmt.Sprintf("The requested VM size '%s' is not available in the hardware clusters the VM can be allocated in.", testInstanceName)).
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newTestCase("Hardware-cluster error naming another VM size is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("InvalidParameter", "The requested VM size 'Standard_D4als_v6' is not available in the hardware clusters the VM can be allocated in.").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newTestCase("Attempted VM size mentioned separately from another unavailable size is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("InvalidParameter", fmt.Sprintf("The requested VM size '%s' uses an unsupported disk configuration. The requested VM size 'Standard_D4als_v6' is not available in the hardware clusters the VM can be allocated in.", testInstanceName)).
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newTestCase("Multiple unavailable sizes include the attempted VM size").
			withInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("InvalidParameter", fmt.Sprintf("The requested VM size 'Standard_D4als_v6' is not available in the hardware clusters the VM can be allocated in. The requested VM size '%s' is not available in the hardware clusters the VM can be allocated in.", testInstanceName)).
			expectError(fmt.Errorf("the requested VM size %s is unavailable in the selected placement (will try another eligible offering)", testInstanceName)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)).
			expectAvailable(
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
			).
			build(),
		newTestCase("Unrelated InvalidParameter is not handled").
			withInstanceType(zone2OnDemand, regionalOnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("InvalidParameter", "The selected VM size does not support the requested disk configuration.").
			expectAvailable(allDefaultTestOfferingInfo()...).
			build(),
		newTestCase("Response error is nil").
			withEmptyInstanceType().
			withZoneAndCapacity("", karpv1.CapacityTypeOnDemand).
			expectError(nil).
			build(),

		newTestCase("Low priority quota has been reached").
			withEmptyInstanceType().
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeSpot).
			withResponseError(sdkerrors.OperationNotAllowed, sdkerrors.LowPriorityQuotaExceededTerm).
			expectError(fmt.Errorf("%s", errMsgLowPriorityQuota)).
			expectReason(SubscriptionQuotaReachedReason).
			expectUnavailable(defaultTestOfferingInfo("", karpv1.CapacityTypeSpot)).
			build(),

		newTestCase("SKU family quota has been reached").
			withInstanceType(zone2OnDemand, zone3OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.OperationNotAllowed, sdkerrors.SKUFamilyQuotaExceededTerm).
			expectError(fmt.Errorf(errMsgSKUFamilyQuotaFmt, karpv1.CapacityTypeOnDemand, testInstanceName)).
			expectReason(SubscriptionQuotaReachedReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
			).
			build(),

		// The assertion also checks that unreserved capacity is left alone, so this
		// covers both directions of the scoping. Only the attempted zone is marked:
		// another zonal member of the same group is separately reserved capacity, and a
		// quota this launch exhausted does not govern it.
		newTestCase("Failure launching into a capacity reservation group stays in that group and zone").
			withInstanceType(zone2OnDemand, zone3OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withCapacityReservationGroup("/subscriptions/1234/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/crg").
			withResponseError(sdkerrors.OperationNotAllowed, sdkerrors.SKUFamilyQuotaExceededTerm).
			expectError(fmt.Errorf(errMsgSKUFamilyQuotaFmt, karpv1.CapacityTypeOnDemand, testInstanceName)).
			expectReason(SubscriptionQuotaReachedReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
			).
			expectAvailable(
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
			).
			build(),

		newTestCase("SKU not available for spot").
			withInstanceType(zone2OnDemand, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeSpot).
			withResponseError(sdkerrors.SKUNotAvailableErrorCode, "").
			expectError(fmt.Errorf(errMsgSKUNotAvailableFmt, testInstanceName, testZone2, karpv1.CapacityTypeSpot)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot)).
			expectAvailable(defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)).
			build(),

		newTestCase("SKU not available for on-demand").
			withInstanceType(zone2OnDemand, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.SKUNotAvailableErrorCode, "").
			expectError(fmt.Errorf(errMsgSKUNotAvailableFmt, testInstanceName, testZone2, karpv1.CapacityTypeOnDemand)).
			expectReason(SKUNotAvailableReason).
			expectUnavailable(defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)).
			expectAvailable(defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot)).
			build(),

		newTestCase("Zonal allocation failure").
			withInstanceType(zone2OnDemand, zone2Spot, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.ZoneAllocationFailed, "").
			expectError(fmt.Errorf(errMsgZonalAllocationFailureFmt, testZone2)).
			expectReason(ZonalAllocationFailureReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
			).
			expectAvailable(
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D2s_v4", "D2s_v4", "standardDsv4Family", "2"),
			).
			build(),

		newTestCase("Allocation failure").
			withInstanceType(zone1Spot, zone2OnDemand, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.AllocationFailed, "").
			expectError(fmt.Errorf(errMsgAllocationFailureFmt, testInstanceName)).
			expectReason(AllocationFailureReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone1, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone1, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot),
			).
			build(),

		newTestCase("Overconstrained zonal allocation failure").
			withInstanceType(zone2OnDemand, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.OverconstrainedZonalAllocationRequest, "").
			expectError(fmt.Errorf(errMsgOverconstrainedZonalFmt, testZone2, karpv1.CapacityTypeOnDemand, testInstanceName)).
			expectReason(OverconstrainedZonalAllocationFailureReason).
			expectUnavailable(defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)).
			expectAvailable(defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot)).
			build(),

		newTestCase("Overconstrained allocation failure").
			withInstanceType(zone1OnDemand, zone2OnDemand, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.OverconstrainedAllocationRequest, "").
			expectError(fmt.Errorf(errMsgOverconstrainedAllocationFmt, karpv1.CapacityTypeOnDemand, testInstanceName)).
			expectReason(OverconstrainedAllocationFailureReason).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
				defaultTestOfferingInfo(testZone1, karpv1.CapacityTypeOnDemand),
			).
			expectAvailable(defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeSpot)).
			build(),

		newTestCase("Regional quota exceeded").
			withInstanceType(zone2OnDemand, zone3Spot).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError(sdkerrors.OperationNotAllowed, sdkerrors.RegionalQuotaExceededTerm).
			expectError(cloudprovider.NewInsufficientCapacityError(fmt.Errorf("%s", errMsgRegionalQuotaExceeded))).
			build(),

		// Nothing is marked for unreserved capacity above, since regional quota admits no
		// alternative. Inside a group the attempted member is full and a sibling may not be,
		// so the bucket is marked to let the next attempt move on.
		newTestCase("Regional quota exceeded inside a capacity reservation group").
			withInstanceType(zone2OnDemand, zone3OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withCapacityReservationGroup("/subscriptions/1234/resourceGroups/rg/providers/Microsoft.Compute/capacityReservationGroups/crg").
			withResponseError(sdkerrors.OperationNotAllowed, sdkerrors.RegionalQuotaExceededTerm).
			expectError(cloudprovider.NewInsufficientCapacityError(fmt.Errorf("%s", errMsgRegionalQuotaExceeded))).
			expectUnavailable(
				defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
			).
			expectAvailable(
				defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
			).
			build(),

		newTestCase("Unknown error code - no handler matches").
			withInstanceType(zone2OnDemand).
			withZoneAndCapacity(testZone2, karpv1.CapacityTypeOnDemand).
			withResponseError("UnknownErrorCode", "Some unknown error message").
			expectError(nil).
			build(),

		newTestCase("Generic Azure error - no handler matches").
			withInstanceType(zone1Spot, zone2OnDemand).
			withZoneAndCapacity(testZone1, karpv1.CapacityTypeSpot).
			withResponseError("InternalServerError", "Azure service temporarily unavailable").
			expectError(nil).
			build(),

		newTestCase("Non-Azure error - no handler matches").
			withInstanceType(zone1OnDemand).
			withZoneAndCapacity(testZone1, karpv1.CapacityTypeOnDemand).
			withResponseError("NetworkError", "Network connection timeout").
			expectError(nil).
			build(),
	}
}

func TestHandleResponseErrors(t *testing.T) {
	testCases := setupTestCases()

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			provider := newTestResponseErrorHandling()

			err := provider.Handle(
				context.Background(),
				tc.originalRequestSKU,
				tc.instanceType,
				tc.zone,
				tc.capacityType,
				tc.capacityReservationGroupID,
				tc.responseErr,
			)

			assertHandledError(t, err, tc.expectedErr, tc.expectedReason)
			assertOfferingsState(t, provider.UnavailableOfferings, tc.capacityReservationGroupID, tc.expectedSharedAcrossGroups, tc.expectedUnavailableOfferingsInformation, tc.expectedAvailableOfferingsInformation)
		})
	}
}

func TestHandleWrappedInvalidAvailabilityZone(t *testing.T) {
	provider := newTestResponseErrorHandling()
	err := provider.Handle(t.Context(), createDefaultTestSKU(), createCommonErrorInstanceType(zone2OnDemand, regionalOnDemand),
		testZone2, karpv1.CapacityTypeSpot, "", fmt.Errorf("creating VM: %w", createResponseError("InvalidAvailabilityZone", "The requested zone is not supported.")))

	assertHandledError(t, err, fmt.Errorf(errMsgInvalidAvailabilityZoneFmt, testZone2, testInstanceName), InvalidAvailabilityZoneReason)
	assertOfferingsState(t, provider.UnavailableOfferings, "", true,
		[]offeringToCheck{
			defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand),
			defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
		},
		[]offeringToCheck{defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand)})
}

func TestHandleWrappedVMSizeUnavailableInHardwareClusters(t *testing.T) {
	provider := newTestResponseErrorHandling()
	message := fmt.Sprintf("The requested VM size '%s' is not available in the hardware clusters the VM can be allocated in. The sizes available are: .", testInstanceName)
	err := provider.Handle(t.Context(), createDefaultTestSKU(), createCommonErrorInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand),
		testZone2, karpv1.CapacityTypeOnDemand, "", fmt.Errorf("creating VM: %w", createResponseError("InvalidParameter", message)))

	assertHandledError(t, err, fmt.Errorf("the requested VM size %s is unavailable in the selected placement (will try another eligible offering)", testInstanceName), SKUNotAvailableReason)
	assertOfferingsState(t, provider.UnavailableOfferings, "", false,
		[]offeringToCheck{defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)},
		[]offeringToCheck{
			offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
			defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
			defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
			defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
		})
}

func TestHandleVMSizeUnavailableInHardwareClustersUsesStructuredResponseBody(t *testing.T) {
	provider := newTestResponseErrorHandling()
	message := fmt.Sprintf("The requested VM size '%s' is not available in the hardware clusters the VM can be allocated in.", testInstanceName)

	var responseError azcore.ResponseError
	g := NewWithT(t)
	g.Expect(json.Unmarshal([]byte(`{
		"errorCode": "InvalidParameter",
		"statusCode": 400,
		"errorMessage": "non-contractual rendered error"
	}`), &responseError)).To(Succeed())
	var rawResponseError *azcore.ResponseError
	g.Expect(errors.As(createResponseError("InvalidParameter", message), &rawResponseError)).To(BeTrue())
	responseError.RawResponse = rawResponseError.RawResponse

	err := provider.Handle(t.Context(), createDefaultTestSKU(), createCommonErrorInstanceType(zone2OnDemand, zone2Spot, zone3OnDemand, regionalOnDemand),
		testZone2, karpv1.CapacityTypeOnDemand, "", &responseError)

	assertHandledError(t, err, fmt.Errorf("the requested VM size %s is unavailable in the selected placement (will try another eligible offering)", testInstanceName), SKUNotAvailableReason)
	assertOfferingsState(t, provider.UnavailableOfferings, "", false,
		[]offeringToCheck{defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeOnDemand)},
		[]offeringToCheck{
			offeringInformation(testZone2, karpv1.CapacityTypeOnDemand, "Standard_D16s_v3", "D16s_v3", testInstanceFamilyName, "16"),
			defaultTestOfferingInfo(testZone2, karpv1.CapacityTypeSpot),
			defaultTestOfferingInfo(testZone3, karpv1.CapacityTypeOnDemand),
			defaultTestOfferingInfo(zones.Regional, karpv1.CapacityTypeOnDemand),
		})
}
