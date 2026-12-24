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

package cloudprovider

import (
	"context"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/test"
	"github.com/Azure/karpenter-provider-azure/pkg/utils/zones"
	opstatus "github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateNodeClassRejectsNonFIPSBeforeStatusReconciliation(t *testing.T) {
	g := NewWithT(t)
	ctx := options.ToContext(context.Background(), test.Options(test.OptionsFields{EnableFIPS: lo.ToPtr(true)}))
	nodeClass := &v1beta1.AKSNodeClass{
		Spec: v1beta1.AKSNodeClassSpec{},
	}
	nodeClass.StatusConditions().SetTrue("Ready")

	err := (&CloudProvider{}).validateNodeClass(ctx, nodeClass)

	g.Expect(err).To(MatchError(ContainSubstring("spec.fipsMode must be set to FIPS")))
}

func TestValidateNodeClassForReuse(t *testing.T) {
	testCases := []struct {
		name              string
		condition         *opstatus.Condition
		missingValidation bool
		fips              bool
		terminating       *metav1.Time
		optedOut          bool
	}{
		{name: ""},
		{name: "false", condition: &opstatus.Condition{Type: v1beta1.ConditionTypeValidationSucceeded, Status: metav1.ConditionFalse, ObservedGeneration: 2}},
		{name: "unknown", condition: &opstatus.Condition{Type: v1beta1.ConditionTypeValidationSucceeded, Status: metav1.ConditionUnknown, ObservedGeneration: 2}},
		{name: "stale", condition: &opstatus.Condition{Type: v1beta1.ConditionTypeValidationSucceeded, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		{name: "missing", missingValidation: true},
		{name: "stale images", condition: &opstatus.Condition{Type: v1beta1.ConditionTypeImagesReady, Status: metav1.ConditionFalse, Reason: "ConfidentialVMImageNotFound", ObservedGeneration: 1}},
		{name: "other image reason", condition: &opstatus.Condition{Type: v1beta1.ConditionTypeImagesReady, Status: metav1.ConditionFalse, Reason: "ImagesNotFound", ObservedGeneration: 2}},
		{name: "FIPS", fips: true},
		{name: "terminating", terminating: lo.ToPtr(metav1.Now())},
		{name: "opted out", optedOut: true},
	}
	for _, mode := range []string{consts.ProvisionModeAKSMachineAPI, consts.ProvisionModeAKSMachineAPIHeaderBatch} {
		for _, tc := range testCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				g := NewWithT(t)
				opts := test.Options(test.OptionsFields{ProvisionMode: lo.ToPtr(mode), EnableFIPS: lo.ToPtr(tc.fips)})
				ctx := options.ToContext(context.Background(), opts)
				nodeClass := &v1beta1.AKSNodeClass{
					ObjectMeta: metav1.ObjectMeta{Generation: 2},
					Spec:       v1beta1.AKSNodeClassSpec{Security: &v1beta1.Security{ConfidentialVM: lo.ToPtr(!tc.optedOut)}},
					Status:     v1beta1.AKSNodeClassStatus{KubernetesVersion: lo.ToPtr("1.36.2")},
				}
				for _, condition := range nodeClass.StatusConditions().List() {
					nodeClass.StatusConditions().SetTrue(condition.Type)
				}
				nodeClass.StatusConditions().SetFalse(v1beta1.ConditionTypeImagesReady, "ConfidentialVMImageNotFound", "no SNP images")
				nodeClass.DeletionTimestamp = tc.terminating
				// Change dependents directly so the stored aggregate remains stale.
				nodeClass.Status.Conditions = lo.Filter(nodeClass.Status.Conditions, func(condition opstatus.Condition, _ int) bool {
					return !tc.missingValidation || condition.Type != v1beta1.ConditionTypeValidationSucceeded
				})
				if tc.condition != nil {
					for i := range nodeClass.Status.Conditions {
						if nodeClass.Status.Conditions[i].Type == tc.condition.Type {
							nodeClass.Status.Conditions[i] = *tc.condition
						}
					}
				}
				provider := &CloudProvider{}
				readinessErr := provider.validateNodeClass(ctx, nodeClass)
				g.Expect(readinessErr).To(HaveOccurred())
				before := nodeClass.DeepCopy()
				err := provider.validateNodeClassForReuse(ctx, nodeClass, readinessErr)
				if tc.name == "" {
					g.Expect(err).ToNot(HaveOccurred(), "empty image inventory does not prevent reuse")
				} else {
					g.Expect(err).To(HaveOccurred())
				}
				g.Expect(nodeClass).To(Equal(before), "reuse validation must not change persisted conditions")
			})
		}
	}
}

func TestGenerateNodeClaimName(t *testing.T) {
	tests := []struct {
		name     string
		vmName   string
		expected string
	}{
		{
			name:     "basic",
			vmName:   "aks-default-a1b2c",
			expected: "default-a1b2c",
		},
		{
			name:     "dashes nodepool name",
			vmName:   "aks-node-pool-name-a1b2c",
			expected: "node-pool-name-a1b2c",
		},
		{
			name:     "aks",
			vmName:   "aks-aks-default-a1b2c",
			expected: "aks-default-a1b2c",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			result := GetNodeClaimNameFromVMName(tt.vmName)
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

func TestVmInstanceToNodeClaim_NilProperties(t *testing.T) {
	tests := []struct {
		name                string
		vm                  *armcompute.VirtualMachine
		expectFallbackToNow bool
		expectExactTime     *time.Time
	}{
		{
			name: "nil Properties - fallback to time.Now()",
			vm: &armcompute.VirtualMachine{
				Name: lo.ToPtr("aks-test-vm"),
				ID:   lo.ToPtr("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/aks-test-vm"),
			},
			expectFallbackToNow: true,
		},
		{
			name: "nil TimeCreated - fallback to time.Now()",
			vm: &armcompute.VirtualMachine{
				Name:       lo.ToPtr("aks-test-vm"),
				ID:         lo.ToPtr("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/aks-test-vm"),
				Properties: &armcompute.VirtualMachineProperties{},
			},
			expectFallbackToNow: true,
		},
		{
			name: "valid TimeCreated - use exact time",
			vm: &armcompute.VirtualMachine{
				Name: lo.ToPtr("aks-test-vm"),
				ID:   lo.ToPtr("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/aks-test-vm"),
				Properties: &armcompute.VirtualMachineProperties{
					TimeCreated: lo.ToPtr(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
				},
			},
			expectExactTime: lo.ToPtr(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()

			cp := &CloudProvider{}
			before := time.Now()
			nodeClaim, err := cp.vmInstanceToNodeClaim(ctx, tt.vm, nil)
			after := time.Now()

			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(nodeClaim).ToNot(BeNil())
			g.Expect(nodeClaim.CreationTimestamp).ToNot(Equal(metav1.Time{}))

			if tt.expectFallbackToNow {
				// When TimeCreated is unavailable, should fallback to time.Now() for GC safety
				g.Expect(nodeClaim.CreationTimestamp.Time).To(BeTemporally(">=", before))
				g.Expect(nodeClaim.CreationTimestamp.Time).To(BeTemporally("<=", after))
			}

			if tt.expectExactTime != nil {
				// When TimeCreated is available, should use the exact time from VM
				g.Expect(nodeClaim.CreationTimestamp.Time).To(Equal(*tt.expectExactTime))
			}
		})
	}
}

func TestVmInstanceToNodeClaim_PlacementScope(t *testing.T) {
	tests := []struct {
		name                   string
		zones                  []*string
		expectedZone           string
		expectedPlacementScope string
	}{
		{
			name:                   "zonal VM",
			zones:                  []*string{lo.ToPtr("1")},
			expectedZone:           "eastus-1",
			expectedPlacementScope: v1beta1.PlacementScopeZonal,
		},
		{
			name:                   "regional VM",
			zones:                  nil,
			expectedZone:           zones.Regional,
			expectedPlacementScope: v1beta1.PlacementScopeRegional,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			cp := &CloudProvider{}
			vm := &armcompute.VirtualMachine{
				Name:     lo.ToPtr("aks-test-vm"),
				ID:       lo.ToPtr("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/aks-test-vm"),
				Location: lo.ToPtr("eastus"),
				Zones:    tt.zones,
			}

			nodeClaim, err := cp.vmInstanceToNodeClaim(context.Background(), vm, nil)

			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(nodeClaim.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, tt.expectedZone))
			g.Expect(nodeClaim.Labels).To(HaveKeyWithValue(v1beta1.LabelPlacementScope, tt.expectedPlacementScope))
		})
	}
}
