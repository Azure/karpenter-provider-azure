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

package capacityrecommendation_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	armrecommender "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armrecommender"
	. "github.com/onsi/gomega"
	"github.com/patrickmn/go-cache"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/Azure/karpenter-provider-azure/pkg/fake"
	providermetrics "github.com/Azure/karpenter-provider-azure/pkg/metrics"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/capacityrecommendation"
)

func TestGetRecommendations_ReturnsRecommendations(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	response := recommendationResponse(time.Now().Add(time.Minute), 9, "Standard_D4s_v5", "2")
	response.CapacityLimits = []*armrecommender.SKUMixPlacementCapacityLimit{
		capacityLimit("Standard_D4s_v5", "2", 5),
	}
	client.PostBehavior.Output.Set(response)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	details, err := provider.GetRecommendations(
		t.Context(),
		&capacityrecommendation.RankingInput{
			VMSizes:      []string{"Standard_D2s_v5", "Standard_D4s_v5"},
			Zones:        []string{"1", "2"},
			CapacityType: karpv1.CapacityTypeOnDemand,
			OSType:       corev1.Linux,
			Count:        5,
		})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(details.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D4s_v5", "2", "choice-id", 9, 5),
	}))
	g.Expect(details.CapacityLimits).To(Equal(response.CapacityLimits))
	g.Expect(client.PostBehavior.Calls()).To(Equal(1))

	input := client.PostBehavior.CalledWithInput.Pop()
	g.Expect(input.Location).To(Equal("eastus"))
	g.Expect(*input.Request.CapacityProfile.Capacity).To(Equal(int32(5)))
	g.Expect(*input.Request.CapacityProfile.CapacityType).To(Equal(armrecommender.SKUMixPlacementCapacityTypeVM))
	g.Expect(*input.Request.CapacityProfile.Priority).To(Equal(armrecommender.SKUMixPlacementPriorityRegular))
	g.Expect(*input.Request.CapacityProfile.AllocationStrategy).To(Equal(armrecommender.SKUMixPlacementAllocationStrategyPrioritized))
	g.Expect(*input.Request.CapacityProfile.OSType).To(Equal(armrecommender.SKUMixPlacementOSTypeLinux))
	g.Expect(input.Request.Zones).To(ConsistOf(to.Ptr("1"), to.Ptr("2")))
	g.Expect(input.Request.InstanceDescription.VMSizes).To(HaveLen(2))
	g.Expect(*input.Request.InstanceDescription.VMSizes[0].Name).To(Equal("Standard_D2s_v5"))
	g.Expect(*input.Request.InstanceDescription.VMSizes[0].Rank).To(Equal(int32(0)))
}

func TestGetRecommendations_CacheIgnoresZoneOrderAndCount(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	response := recommendationResponse(time.Now().Add(time.Minute), 8, "Standard_D2s_v5", "1")
	response.CapacityLimits = []*armrecommender.SKUMixPlacementCapacityLimit{
		capacityLimit("Standard_D2s_v5", "1", 5),
	}
	client.PostBehavior.Output.Set(response)
	cache := newCache()
	provider := capacityrecommendation.NewProvider(client, cache, "eastus")

	first, err := provider.GetRecommendations(
		t.Context(),
		&capacityrecommendation.RankingInput{
			VMSizes:      []string{"Standard_D2s_v5", "Standard_D4s_v5"},
			Zones:        []string{"1", "2"},
			CapacityType: karpv1.CapacityTypeOnDemand,
			OSType:       corev1.Linux,
			Count:        5,
		})
	g.Expect(err).NotTo(HaveOccurred())

	// mutate the ID so we can assert the second call doesn't see the mutated ID
	first.Recommendations[0].ID = "caller-mutated"
	*first.CapacityLimits[0].Limit = 0
	second, err := provider.GetRecommendations(
		t.Context(),
		&capacityrecommendation.RankingInput{
			VMSizes:      []string{"Standard_D2s_v5", "Standard_D4s_v5"},
			Zones:        []string{"2", "1"},
			CapacityType: karpv1.CapacityTypeOnDemand,
			OSType:       corev1.Linux,
			Count:        1,
		})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second.Recommendations[0].ID).To(Equal("choice-id"))
	g.Expect(*second.CapacityLimits[0].Limit).To(Equal(int32(5)))
	g.Expect(client.PostBehavior.Calls()).To(Equal(1))
	g.Expect(cache.Items()).To(HaveLen(1))
	for _, item := range cache.Items() {
		cached, ok := item.Object.(capacityrecommendation.RecommendationDetails)
		g.Expect(ok).To(BeTrue())
		g.Expect(cached).To(Equal(second))
	}
}

func TestGetRecommendations_CacheKeyIncludesVMSizeOrder(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(recommendationResponse(time.Now().Add(time.Minute), 8, "Standard_D2s_v5", "1"))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_D2s_v5", "Standard_D4s_v5"}
	_, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())

	input.VMSizes = []string{"Standard_D4s_v5", "Standard_D2s_v5"}
	_, err = provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(client.PostBehavior.Calls()).To(Equal(2))
}

func TestGetRecommendations_CacheKeyIncludesOSType(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(recommendationResponse(time.Now().Add(time.Minute), 9, "Standard_D2s_v5", "1"))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	linuxInput := capacityRecommendationInput()
	_, err := provider.GetRecommendations(t.Context(), linuxInput)
	g.Expect(err).NotTo(HaveOccurred())

	windowsInput := capacityRecommendationInput()
	windowsInput.OSType = corev1.Windows
	_, err = provider.GetRecommendations(t.Context(), windowsInput)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(client.PostBehavior.Calls()).To(Equal(2))
}

func TestGetRecommendations_APIErrorIsPropagated(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Error.Set(errors.New("recommendation API unavailable"))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).To(MatchError("recommendation API unavailable"))
	g.Expect(recommendations).To(Equal(capacityrecommendation.RecommendationDetails{}))
	g.Expect(client.PostBehavior.Calls()).To(Equal(1))
}

func TestGetRecommendations_InvalidInputErrorIsReturned(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(
		t.Context(),
		&capacityrecommendation.RankingInput{
			CapacityType: karpv1.CapacityTypeOnDemand,
			Count:        5,
		})
	g.Expect(recommendations).To(Equal(capacityrecommendation.RecommendationDetails{}))
	g.Expect(err).To(MatchError(ContainSubstring("no VM sizes specified")))
	g.Expect(client.PostBehavior.Calls()).To(Equal(0))
}

func TestGetRecommendations_InvalidResponseErrorIsReturned(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(&armrecommender.SKUMixPlacementScoresClientPostResponse{})
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).To(MatchError(ContainSubstring("no placement choices")))
	g.Expect(recommendations).To(Equal(capacityrecommendation.RecommendationDetails{}))
}

func TestGetRecommendations_MissingResponseIDReturnsEmptyRecommendationID(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	response := recommendationResponse(time.Now().Add(time.Minute), 9, "Standard_D4s_v5", "2")
	response.ID = nil
	client.PostBehavior.Output.Set(response)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D4s_v5", "2", "", 9, 5),
	}))
}

func TestGetRecommendations_ExpandsOneChoiceIntoSizeZoneEntries(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(
		placementResponse(
			placementChoice(9,
				placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 2),
				placementSplit("Standard_D8s_v5", "2", armrecommender.SKUMixPlacementPriorityRegular, 2),
				placementSplit("Standard_D8s_v5", "3", armrecommender.SKUMixPlacementPriorityRegular, 1),
			),
		),
	)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 9, 2),
		recommendation("Standard_D8s_v5", "2", "response-id", 9, 2),
		recommendation("Standard_D8s_v5", "3", "response-id", 9, 1),
	}))
}

func TestGetRecommendations_CombinesUniqueEntriesFromChoices(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(
		placementResponse(
			placementChoice(9,
				placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 1),
				placementSplit("Standard_D8s_v5", "2", armrecommender.SKUMixPlacementPriorityRegular, 1),
				placementSplit("Standard_E8s_v5", "3", armrecommender.SKUMixPlacementPriorityRegular, 1),
			),
			placementChoice(9,
				placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 2),
				placementSplit("Standard_D8s_v5", "2", armrecommender.SKUMixPlacementPriorityRegular, 2),
				placementSplit("Standard_D8s_v6", "3", armrecommender.SKUMixPlacementPriorityRegular, 1),
			),
		),
	)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_D8s_v5", "Standard_D8s_v6", "Standard_E8s_v5"}
	input.Zones = []string{"1", "2", "3"}

	recommendations, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 9, 2),
		recommendation("Standard_D8s_v5", "2", "response-id", 9, 2),
		recommendation("Standard_D8s_v6", "3", "response-id", 9, 1),
		recommendation("Standard_E8s_v5", "3", "response-id", 9, 1),
	}))
}

func TestGetRecommendations_PreservesFirstEntryForDuplicateKeyWithEqualZoneCoverage(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(
		placementResponse(
			placementChoice(4,
				placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 5),
			),
			placementChoice(9,
				placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 2),
			),
		),
	)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 4, 5),
	}))
}

func TestGetRecommendations_TreatsCapacityTypeAsPartOfRecommendationIdentity(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(placementResponse(
		placementChoice(9,
			// Note: It is not actually possible to get a regular + spot in the same response right now, but
			// we're just testing here to ensure that if/when that is supported we can handle it correctly.
			placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 1),
			placementSplit("Standard_D8s_v5", "1", armrecommender.SKUMixPlacementPrioritySpot, 2),
		),
	))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 9, 1),
		{VMSize: "Standard_D8s_v5", Zone: "1", CapacityType: karpv1.CapacityTypeSpot, Score: 9, ID: "response-id", Count: 2},
	}))
}

func TestGetRecommendations_PreservesAPIReturnOrderForCompleteChoiceTie(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(placementResponse(
		placementChoice(9,
			placementSplit("Standard_D2s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 1),
		),
		placementChoice(9,
			placementSplit("Standard_D2s_v5", "1", armrecommender.SKUMixPlacementPriorityRegular, 1),
		),
	))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D2s_v5", "1", "response-id", 9, 1),
	}))
}

func TestGetRecommendations_ReturnsErrorIfSplitAPIMissingPriorityInResponse(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(placementResponse(
		placementChoice(9, &armrecommender.SKUMixPlacementItem{
			Name: to.Ptr("Standard_D2s_v5"), Zone: to.Ptr("1"), Capacity: to.Ptr(int32(1)),
		}),
	))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).To(MatchError(ContainSubstring("invalid SKU split")))
	g.Expect(recommendations).To(Equal(capacityrecommendation.RecommendationDetails{}))
}

func TestGetRecommendations_PrefersSKUZoneCoverageOverScore(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(withRegularPriority(&armrecommender.SKUMixPlacementScoresClientPostResponse{
		SKUMixPlacementResponse: armrecommender.SKUMixPlacementResponse{
			ID:         to.Ptr("response-id"),
			ValidUntil: to.Ptr(time.Now().Add(time.Minute)),
			PlacementChoices: []*armrecommender.SKUMixPlacementDeploymentChoice{
				{
					Score: to.Ptr(int32(4)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D2s_v5"), Capacity: to.Ptr(int32(5)), Zone: to.Ptr("1")},
					},
				},
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D4s_v5"), Capacity: to.Ptr(int32(3)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("3")},
					},
				},
			},
		},
	}))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	recommendations, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D2s_v5", "1", "response-id", 4, 5),
		recommendation("Standard_D4s_v5", "2", "response-id", 9, 3),
		recommendation("Standard_D8s_v5", "3", "response-id", 9, 2),
	}))
}

func TestGetRecommendations_PrefersZoneCoverageInRequestedSKUOrder(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(withRegularPriority(&armrecommender.SKUMixPlacementScoresClientPostResponse{
		SKUMixPlacementResponse: armrecommender.SKUMixPlacementResponse{
			ID:         to.Ptr("response-id"),
			ValidUntil: to.Ptr(time.Now().Add(time.Minute)),
			PlacementChoices: []*armrecommender.SKUMixPlacementDeploymentChoice{
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D2s_v3"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D2s_v3"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_D2s_v3"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("3")},
					},
				},
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("3")},
					},
				},
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(3)), Zone: to.Ptr("3")},
					},
				},
			},
		},
	}))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_D8s_v5", "Standard_D2s_v3", "Standard_E2s_v3"}
	input.Zones = []string{"1", "2", "3"}

	recommendations, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 9, 2),
		recommendation("Standard_D8s_v5", "2", "response-id", 9, 2),
		recommendation("Standard_D8s_v5", "3", "response-id", 9, 1),
		recommendation("Standard_E2s_v3", "3", "response-id", 9, 3),
		recommendation("Standard_D2s_v3", "1", "response-id", 9, 2),
		recommendation("Standard_D2s_v3", "2", "response-id", 9, 2),
		recommendation("Standard_D2s_v3", "3", "response-id", 9, 1),
	}))
}

func TestGetRecommendations_PrefersRequestedZoneCoverageOverCapacity(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(withRegularPriority(&armrecommender.SKUMixPlacementScoresClientPostResponse{
		SKUMixPlacementResponse: armrecommender.SKUMixPlacementResponse{
			ID:         to.Ptr("response-id"),
			ValidUntil: to.Ptr(time.Now().Add(time.Minute)),
			PlacementChoices: []*armrecommender.SKUMixPlacementDeploymentChoice{
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(20)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("3")},
					},
				},
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(2)), Zone: to.Ptr("3")},
					},
				},
			},
		},
	}))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_D8s_v5", "Standard_D2s_v3", "Standard_E2s_v3"}
	input.Zones = []string{"1", "2", "3"}

	recommendations, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 9, 2),
		recommendation("Standard_D8s_v5", "2", "response-id", 9, 1),
		recommendation("Standard_E2s_v3", "3", "response-id", 9, 2),
		recommendation("Standard_E2s_v3", "1", "response-id", 9, 2),
	}))
}

func TestGetRecommendations_PreservesAPIOrderAfterPerSKUZoneCoverageTie(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(withRegularPriority(&armrecommender.SKUMixPlacementScoresClientPostResponse{
		SKUMixPlacementResponse: armrecommender.SKUMixPlacementResponse{
			ID:         to.Ptr("response-id"),
			ValidUntil: to.Ptr(time.Now().Add(time.Minute)),
			PlacementChoices: []*armrecommender.SKUMixPlacementDeploymentChoice{
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("2")},
					},
				},
				{
					Score: to.Ptr(int32(9)),
					SKUSplit: []*armrecommender.SKUMixPlacementItem{
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("1")},
						{Name: to.Ptr("Standard_D8s_v5"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("2")},
						{Name: to.Ptr("Standard_E2s_v3"), Capacity: to.Ptr(int32(1)), Zone: to.Ptr("3")},
					},
				},
			},
		},
	}))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_D8s_v5", "Standard_E2s_v3"}
	input.Zones = []string{"1", "2", "3"}
	input.Count = 4

	recommendations, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recommendations.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_D8s_v5", "1", "response-id", 9, 1),
		recommendation("Standard_D8s_v5", "2", "response-id", 9, 1),
		recommendation("Standard_E2s_v3", "1", "response-id", 9, 1),
		recommendation("Standard_E2s_v3", "2", "response-id", 9, 1),
		recommendation("Standard_E2s_v3", "3", "response-id", 9, 1),
	}))
}

func TestGetRecommendations_RegionalChoicesPreserveAPIOrder(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	regular := armrecommender.SKUMixPlacementPriorityRegular
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(placementResponse(
		placementChoice(9,
			&armrecommender.SKUMixPlacementItem{
				Name: to.Ptr("Standard_B"), Capacity: to.Ptr(int32(1)), Priority: to.Ptr(regular),
			},
		),
		placementChoice(4,
			&armrecommender.SKUMixPlacementItem{
				Name: to.Ptr("Standard_A"), Capacity: to.Ptr(int32(10)), Priority: to.Ptr(regular),
			},
		),
	))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_A", "Standard_B"}
	input.Zones = nil

	details, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(details.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_B", "", "response-id", 9, 1),
		recommendation("Standard_A", "", "response-id", 4, 10),
	}))
}

func TestGetRecommendations_HonorsValidUntil(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	cache := newCache()
	validUntil := time.Now().Add(time.Minute)
	client.PostBehavior.Output.Set(recommendationResponse(validUntil, 9, "Standard_D2s_v5", "1"))
	provider := capacityrecommendation.NewProvider(client, cache, "eastus")

	_, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())

	items := cache.Items()
	g.Expect(items).To(HaveLen(1))
	for _, item := range items {
		g.Expect(time.Unix(0, item.Expiration)).To(BeTemporally("~", validUntil, time.Millisecond))
	}
}

func TestGetRecommendations_UsesDefaultTTLWhenValidUntilIsShort(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	const expectedDefaultTTL = 45 * time.Second
	client := &fake.SKUMixPlacementScoresAPI{}
	cache := newCache()
	validUntil := time.Now().Add(time.Second)
	client.PostBehavior.Output.Set(recommendationResponse(validUntil, 9, "Standard_D2s_v5", "1"))
	provider := capacityrecommendation.NewProvider(client, cache, "eastus")
	startedAt := time.Now()

	_, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	completedAt := time.Now()

	items := cache.Items()
	g.Expect(items).To(HaveLen(1))
	for _, item := range items {
		expiresAt := time.Unix(0, item.Expiration)
		g.Expect(expiresAt).To(BeTemporally(">=", startedAt.Add(expectedDefaultTTL)))
		g.Expect(expiresAt).To(BeTemporally("<=", completedAt.Add(expectedDefaultTTL)))
		g.Expect(expiresAt).To(BeTemporally(">", validUntil))
	}
}

func TestGetRecommendations_DeduplicatesConcurrentRequests(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(recommendationResponse(time.Now().Add(time.Minute), 9, "Standard_D2s_v5", "1"))
	started := make(chan struct{})
	release := make(chan struct{})
	client.PostBehavior.SetCustomTransformer(func(input *fake.SKUMixPlacementScoresPostInput, next func(*fake.SKUMixPlacementScoresPostInput) (armrecommender.SKUMixPlacementScoresClientPostResponse, error)) (armrecommender.SKUMixPlacementScoresClientPostResponse, error) {
		close(started)
		<-release
		return next(input)
	})
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	var wg sync.WaitGroup
	type result struct {
		details capacityrecommendation.RecommendationDetails
		err     error
	}
	results := make(chan result, 6)
	request := func() {
		defer wg.Done()
		details, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
		results <- result{details: details, err: err}
	}

	wg.Add(1)
	go request()
	<-started
	for range 5 {
		wg.Add(1)
		go request()
	}
	close(release)
	wg.Wait()
	close(results)

	for result := range results {
		g.Expect(result.err).NotTo(HaveOccurred())
		g.Expect(result.details.Recommendations).To(HaveLen(1))
		g.Expect(result.details.Recommendations[0].ID).To(Equal("choice-id"))
	}
	g.Expect(client.PostBehavior.Calls()).To(Equal(1))
}

func TestGetRecommendations_RecordsSuccessfulAPIMetrics(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(recommendationResponse(time.Now().Add(time.Minute), 9, "Standard_D2s_v5", "1"))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	_, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	_, err = provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())

	labels := map[string]string{
		providermetrics.CapacityTypeLabel:       karpv1.CapacityTypeOnDemand,
		providermetrics.AllocationStrategyLabel: "prioritized",
		providermetrics.OSTypeLabel:             "linux",
		providermetrics.PlacementScopeLabel:     "zonal",
		providermetrics.ResultLabel:             "success",
	}
	requestMetric, err := providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_requests_total", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(requestMetric).NotTo(BeNil())
	g.Expect(requestMetric.GetCounter().GetValue()).To(BeNumerically("==", 1))

	durationMetric, err := providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_request_duration_seconds", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(durationMetric).NotTo(BeNil())
	g.Expect(durationMetric.GetHistogram().GetSampleCount()).To(BeNumerically("==", 1))

	// Verify the cache and API paths emit the same request labels, differing only in result.
	labels[providermetrics.ResultLabel] = "miss"
	cacheMetric, err := providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_cache_requests_total", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cacheMetric).NotTo(BeNil())
	g.Expect(cacheMetric.GetCounter().GetValue()).To(BeNumerically("==", 1))
}

func TestGetRecommendations_RecordsCacheRequestMetrics(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(recommendationResponse(time.Now().Add(time.Minute), 9, "Standard_D2s_v5", "1"))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")

	_, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())
	_, err = provider.GetRecommendations(t.Context(), capacityRecommendationInput())
	g.Expect(err).NotTo(HaveOccurred())

	labels := map[string]string{
		providermetrics.CapacityTypeLabel:       karpv1.CapacityTypeOnDemand,
		providermetrics.AllocationStrategyLabel: "prioritized",
		providermetrics.OSTypeLabel:             "linux",
		providermetrics.PlacementScopeLabel:     "zonal",
		providermetrics.ResultLabel:             "miss",
	}
	metric, err := providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_cache_requests_total", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(metric).NotTo(BeNil())
	g.Expect(metric.GetCounter().GetValue()).To(BeNumerically("==", 1))

	labels[providermetrics.ResultLabel] = "hit"
	metric, err = providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_cache_requests_total", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(metric).NotTo(BeNil())
	g.Expect(metric.GetCounter().GetValue()).To(BeNumerically("==", 1))
}

func TestGetRecommendations_RecordsFailedRegionalAPIMetrics(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Error.Set(errors.New("recommendation API unavailable"))
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.Zones = nil
	input.CapacityType = karpv1.CapacityTypeSpot
	input.OSType = corev1.Windows

	_, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).To(MatchError("recommendation API unavailable"))

	labels := map[string]string{
		providermetrics.CapacityTypeLabel:       karpv1.CapacityTypeSpot,
		providermetrics.AllocationStrategyLabel: "prioritized",
		providermetrics.OSTypeLabel:             "windows",
		providermetrics.PlacementScopeLabel:     "regional",
		providermetrics.ResultLabel:             "error",
	}
	requestMetric, err := providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_requests_total", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(requestMetric).NotTo(BeNil())
	g.Expect(requestMetric.GetCounter().GetValue()).To(BeNumerically("==", 1))

	durationMetric, err := providermetrics.FindMetricWithLabelValues("karpenter_capacity_recommendation_request_duration_seconds", labels)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(durationMetric).NotTo(BeNil())
	g.Expect(durationMetric.GetHistogram().GetSampleCount()).To(BeNumerically("==", 1))
}

func TestGetRecommendations_SupplementsMissingZonesInSKUPriorityOrder(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	regular := armrecommender.SKUMixPlacementPriorityRegular
	response := placementResponse(placementChoice(9,
		placementSplit("Standard_A", "1", regular, 2),
		placementSplit("Standard_A", "2", regular, 2),
		placementSplit("Standard_B", "3", regular, 1),
		placementSplit("Standard_C", "3", regular, 1),
	))
	unavailable := capacityLimit("Standard_B", "1", 0)
	unavailable.Reason = to.Ptr(armrecommender.SKUMixPlacementCapacityLimitReasonSKUNotAvailable)
	wrongPriority := capacityLimit("Standard_B", "1", 1)
	wrongPriority.Priority = to.Ptr(armrecommender.SKUMixPlacementPrioritySpot)
	response.CapacityLimits = []*armrecommender.SKUMixPlacementCapacityLimit{
		capacityLimit("Standard_B", "2", 1), // Among the first two SKUs with capacity; add the missing zone.
		capacityLimit("Standard_A", "3", 1), // Among the first two SKUs with capacity; add the missing zone.
		capacityLimit("Standard_A", "3", 1), // Duplicate limit must not produce a second recommendation.
		capacityLimit("Standard_A", "1", 5), // Already in the split; preserve its original count.
		capacityLimit("Standard_A", "2", 2),
		capacityLimit("Standard_B", "3", 1),
		capacityLimit("Standard_C", "3", 1),
		unavailable,
		capacityLimit("Standard_C", "2", 0),
		capacityLimit("Standard_C", "1", 1), // Not among the first two SKUs with capacity; do not supplement.
		wrongPriority,
		capacityLimit("Standard_A", "4", 1),
		capacityLimit("Standard_A", "", 1),
		capacityLimit("Standard_D", "1", 1),
		capacityLimit("Standard_E", "1", 1), // Not a requested SKU; do not supplement.
	}
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(response)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_A", "Standard_B", "Standard_C", "Standard_D"}
	input.Zones = []string{"1", "2", "3"}
	details, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(details.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_A", "1", "response-id", 9, 2),
		recommendation("Standard_A", "2", "response-id", 9, 2),
		recommendation("Standard_A", "3", "response-id", 0, 0),
		recommendation("Standard_B", "3", "response-id", 9, 1),
		recommendation("Standard_B", "2", "response-id", 0, 0),
		recommendation("Standard_C", "3", "response-id", 9, 1),
	}))
	g.Expect(details.CapacityLimits).To(Equal(response.CapacityLimits))

	cached, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cached).To(Equal(details))
	g.Expect(client.PostBehavior.Calls()).To(Equal(1))
	g.Expect(response.PlacementChoices[0].SKUSplit).To(HaveLen(4))
}

func TestGetRecommendations_SupplementsRegionalSpotOfferings(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	existing := placementSplit("Standard_B", "", armrecommender.SKUMixPlacementPrioritySpot, 1)
	existing.Zone = nil
	response := placementResponse(placementChoice(9, existing))
	available := capacityLimit("Standard_A", "", 1)
	available.Priority = to.Ptr(armrecommender.SKUMixPlacementPrioritySpot)
	available.Zone = nil
	available.Reason = to.Ptr(armrecommender.SKUMixPlacementCapacityLimitReasonInsufficientQuota)
	response.CapacityLimits = []*armrecommender.SKUMixPlacementCapacityLimit{
		available,
		capacityLimit("Standard_A", "", 1),
		capacityLimit("Standard_A", "1", 1),
	}
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(response)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_A", "Standard_B"}
	input.Zones = nil
	input.CapacityType = karpv1.CapacityTypeSpot

	details, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(details.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		{VMSize: "Standard_A", CapacityType: karpv1.CapacityTypeSpot, ID: "response-id"},
		{VMSize: "Standard_B", CapacityType: karpv1.CapacityTypeSpot, ID: "response-id", Score: 9, Count: 1},
	}))
}

func TestGetRecommendations_SupplementsCapacityAfterSkippingUnavailableHigherRankedSKUs(t *testing.T) {
	t.Cleanup(resetSKUMixPlacementMetrics)
	g := NewWithT(t)
	regular := armrecommender.SKUMixPlacementPriorityRegular
	response := placementResponse(placementChoice(9,
		placementSplit("Standard_C", "1", regular, 1),
		placementSplit("Standard_F", "2", regular, 1),
	))
	wrongPriority := capacityLimit("Standard_A", "1", 1)
	wrongPriority.Priority = to.Ptr(armrecommender.SKUMixPlacementPrioritySpot)
	response.CapacityLimits = []*armrecommender.SKUMixPlacementCapacityLimit{
		capacityLimit("Standard_E", "2", 1),
		capacityLimit("Standard_D", "2", 1),
		capacityLimit("Standard_C", "2", 1),
		capacityLimit("Standard_C", "1", 1),
		capacityLimit("Standard_F", "2", 1),
		capacityLimit("Standard_D", "1", 1),
		capacityLimit("Standard_A", "1", 0),
		wrongPriority,
		capacityLimit("Standard_B", "3", 1),
		capacityLimit("Standard_B", "", 1),
	}
	client := &fake.SKUMixPlacementScoresAPI{}
	client.PostBehavior.Output.Set(response)
	provider := capacityrecommendation.NewProvider(client, newCache(), "eastus")
	input := capacityRecommendationInput()
	input.VMSizes = []string{"Standard_A", "Standard_B", "Standard_C", "Standard_D", "Standard_E", "Standard_F"}
	input.Zones = []string{"1", "2"}

	details, err := provider.GetRecommendations(t.Context(), input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(details.Recommendations).To(Equal([]capacityrecommendation.Recommendation{
		recommendation("Standard_C", "1", "response-id", 9, 1),
		recommendation("Standard_C", "2", "response-id", 0, 0),
		recommendation("Standard_D", "2", "response-id", 0, 0),
		recommendation("Standard_D", "1", "response-id", 0, 0),
		recommendation("Standard_F", "2", "response-id", 9, 1),
	}))
}

func TestGetRecommendations_RejectsInvalidCapacityLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit *armrecommender.SKUMixPlacementCapacityLimit
		error string
	}{
		{name: "nil entry", error: "invalid capacity limit"},
		{
			name:  "missing limit",
			limit: &armrecommender.SKUMixPlacementCapacityLimit{Name: to.Ptr("Standard_A"), Priority: to.Ptr(armrecommender.SKUMixPlacementPriorityRegular)},
			error: "invalid capacity limit",
		},
		{
			name:  "negative limit",
			limit: capacityLimit("Standard_A", "1", -1),
			error: "negative capacity limit",
		},
		{
			name: "unsupported priority",
			limit: &armrecommender.SKUMixPlacementCapacityLimit{
				Name: to.Ptr("Standard_A"), Limit: to.Ptr(int32(1)), Priority: to.Ptr(armrecommender.SKUMixPlacementPriority("unknown")),
			},
			error: "unsupported capacity limit priority",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(resetSKUMixPlacementMetrics)
			g := NewWithT(t)
			response := placementResponse(placementChoice(9,
				placementSplit("Standard_A", "1", armrecommender.SKUMixPlacementPriorityRegular, 1),
			))
			response.CapacityLimits = []*armrecommender.SKUMixPlacementCapacityLimit{tc.limit}
			client := &fake.SKUMixPlacementScoresAPI{}
			client.PostBehavior.Output.Set(response)
			cache := newCache()
			provider := capacityrecommendation.NewProvider(client, cache, "eastus")

			details, err := provider.GetRecommendations(t.Context(), capacityRecommendationInput())
			g.Expect(err).To(MatchError(ContainSubstring(tc.error)))
			g.Expect(details).To(Equal(capacityrecommendation.RecommendationDetails{}))
			g.Expect(cache.Items()).To(BeEmpty())
		})
	}
}

func resetSKUMixPlacementMetrics() {
	capacityrecommendation.SKUMixPlacementRequestMetric.Reset()
	capacityrecommendation.SKUMixPlacementCacheRequestMetric.Reset()
	capacityrecommendation.SKUMixPlacementRequestDurationMetric.Reset()
}

func capacityRecommendationInput() *capacityrecommendation.RankingInput {
	return &capacityrecommendation.RankingInput{
		VMSizes:      []string{"Standard_D2s_v5"},
		Zones:        []string{"1"},
		CapacityType: karpv1.CapacityTypeOnDemand,
		OSType:       corev1.Linux,
		Count:        5,
	}
}

func newCache() *cache.Cache {
	return cache.New(cache.NoExpiration, time.Minute)
}

func recommendation(vmSize, zone, id string, score, count int32) capacityrecommendation.Recommendation {
	return capacityrecommendation.Recommendation{
		VMSize: vmSize, Zone: zone, CapacityType: karpv1.CapacityTypeOnDemand,
		Score: score, ID: id, Count: count,
	}
}

func capacityLimit(vmSize, zone string, limit int32) *armrecommender.SKUMixPlacementCapacityLimit {
	return &armrecommender.SKUMixPlacementCapacityLimit{
		Limit:    to.Ptr(limit),
		Name:     to.Ptr(vmSize),
		Priority: to.Ptr(armrecommender.SKUMixPlacementPriorityRegular),
		Reason:   to.Ptr(armrecommender.SKUMixPlacementCapacityLimitReasonNone),
		Zone:     to.Ptr(zone),
	}
}

func placementSplit(name, zone string, priority armrecommender.SKUMixPlacementPriority, count int32) *armrecommender.SKUMixPlacementItem {
	return &armrecommender.SKUMixPlacementItem{
		Name: to.Ptr(name), Zone: to.Ptr(zone), Priority: to.Ptr(priority), Capacity: to.Ptr(count),
	}
}

func placementChoice(score int32, splits ...*armrecommender.SKUMixPlacementItem) *armrecommender.SKUMixPlacementDeploymentChoice {
	return &armrecommender.SKUMixPlacementDeploymentChoice{
		Score:    to.Ptr(score),
		SKUSplit: splits,
	}
}

func placementResponse(choices ...*armrecommender.SKUMixPlacementDeploymentChoice) *armrecommender.SKUMixPlacementScoresClientPostResponse {
	return &armrecommender.SKUMixPlacementScoresClientPostResponse{
		SKUMixPlacementResponse: armrecommender.SKUMixPlacementResponse{
			ID:               to.Ptr("response-id"),
			ValidUntil:       to.Ptr(time.Now().Add(time.Minute)),
			PlacementChoices: choices,
		},
	}
}

func withRegularPriority(response *armrecommender.SKUMixPlacementScoresClientPostResponse) *armrecommender.SKUMixPlacementScoresClientPostResponse {
	for _, choice := range response.PlacementChoices {
		for _, split := range choice.SKUSplit {
			if split.Priority == nil {
				split.Priority = to.Ptr(armrecommender.SKUMixPlacementPriorityRegular)
			}
		}
	}
	return response
}

func recommendationResponse(validUntil time.Time, score int32, name string, zone string) *armrecommender.SKUMixPlacementScoresClientPostResponse {
	response := recommendationResponseWithSplits(validUntil, "choice-id",
		armrecommender.SKUMixPlacementItem{
			Name:     to.Ptr(name),
			Capacity: to.Ptr(int32(5)),
			Zone:     to.Ptr(zone),
		},
	)
	response.PlacementChoices[0].Score = to.Ptr(score)
	return response
}

func recommendationResponseWithSplits(validUntil time.Time, id string, splits ...armrecommender.SKUMixPlacementItem) *armrecommender.SKUMixPlacementScoresClientPostResponse {
	items := make([]*armrecommender.SKUMixPlacementItem, 0, len(splits))
	for i := range splits {
		items = append(items, &splits[i])
	}
	return withRegularPriority(&armrecommender.SKUMixPlacementScoresClientPostResponse{
		SKUMixPlacementResponse: armrecommender.SKUMixPlacementResponse{
			ID:         to.Ptr(id),
			ValidUntil: to.Ptr(validUntil),
			PlacementChoices: []*armrecommender.SKUMixPlacementDeploymentChoice{
				{
					Score:    to.Ptr(int32(9)),
					SKUSplit: items,
				},
			},
		},
	})
}
