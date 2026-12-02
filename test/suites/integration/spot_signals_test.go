// Portions Copyright (c) Microsoft Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package integration_test

import (
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/Azure/karpenter-provider-azure/test/pkg/environment/common"
)

var _ = Describe("Separate Spot signals", func() {
	DescribeTable("handles advisory and mandatory Preempt", func(legacy bool) {
		if os.Getenv("RUN_SEPARATE_SPOT_TESTS") != "true" || !env.InClusterController {
			Skip("Requires RUN_SEPARATE_SPOT_TESTS=true and a controller test cluster with the NPD Spot monitor paused")
		}
		env.ExpectSettingsOverridden(corev1.EnvVar{Name: "ENABLE_SPOT_INTERRUPTION", Value: "true"})
		env.ExpectSettingsOverridden(corev1.EnvVar{Name: "LEGACY_NODE_REPAIR", Value: lo.Ternary(legacy, "true", "false")})
		env.ExpectSettingsOverridden(corev1.EnvVar{Name: "FEATURE_GATES", Value: "NodeRepair=true,TerminateFirstRepair=false"})
		nodePool = coretest.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeSpot}})
		dep := coretest.Deployment(coretest.DeploymentOptions{Replicas: 1, PodOptions: coretest.PodOptions{
			ObjectMeta:                    metav1.ObjectMeta{Labels: map[string]string{"app": "spot-signal-test"}, Annotations: map[string]string{karpv1.DoNotDisruptAnnotationKey: "true"}},
			NodeSelector:                  map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
			Tolerations:                   []corev1.Toleration{{Key: "kubernetes.azure.com/scalesetpriority", Operator: corev1.TolerationOpEqual, Value: "spot", Effect: corev1.TaintEffectNoSchedule}},
			TerminationGracePeriodSeconds: lo.ToPtr[int64](30),
		}})
		env.ExpectCreated(nodeClass, nodePool, dep)
		selector := labels.SelectorFromSet(dep.Spec.Selector.MatchLabels)
		pod := env.EventuallyExpectHealthyPodCount(selector, 1)[0]
		node := env.EventuallyExpectInitializedNodeCount("==", 1)[0]
		claims := &karpv1.NodeClaimList{}
		Expect(env.Client.List(env.Context, claims, client.MatchingLabels{karpv1.NodePoolLabelKey: nodePool.Name})).To(Succeed())
		Expect(claims.Items).To(HaveLen(1))
		original := claims.Items[0].DeepCopy()
		// Hold the budget-aware advisory so both modes can first prove that a
		// combined advisory is not interpreted as mandatory preemption.
		nodePool.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: "0"}}
		env.ExpectUpdated(nodePool)
		node = common.ReplaceNodeConditions(node, corev1.NodeCondition{Type: "PreemptionScheduled", Status: corev1.ConditionTrue, Message: "SpotRebalanceRecommendation Advisory.", LastTransitionTime: metav1.Now()})
		node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{Type: "SpotRebalanceRecommended", Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()})
		env.ExpectStatusUpdated(node)
		Consistently(func(g Gomega) {
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(original), original)).To(Succeed())
			g.Expect(original.DeletionTimestamp.IsZero()).To(BeTrue())
		}, 15*time.Second, time.Second).Should(Succeed())
		if !legacy {
			nodePool.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: "100%"}}
			env.ExpectUpdated(nodePool)
			Eventually(func(g Gomega) {
				g.Expect(env.Client.List(env.Context, claims, client.MatchingLabels{karpv1.NodePoolLabelKey: nodePool.Name})).To(Succeed())
				g.Expect(claims.Items).To(HaveLen(2))
			}, 5*time.Minute, time.Second).Should(Succeed())
		}
		deadline := time.Now().UTC().Add(13 * time.Second).Truncate(time.Second)
		Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(node), node)).To(Succeed())
		for i := range node.Status.Conditions {
			if node.Status.Conditions[i].Type == "PreemptionScheduled" {
				node.Status.Conditions[i].Message = "Preempt Scheduled: " + deadline.Format(time.RFC1123) + "."
			}
		}
		env.ExpectStatusUpdated(node)
		Eventually(func(g Gomega) {
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(original), original)).To(Succeed())
			g.Expect(original.DeletionTimestamp.IsZero()).To(BeFalse())
			actual, err := time.Parse(time.RFC3339, original.Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey])
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(actual.After(deadline)).To(BeFalse())
		}, 10*time.Second, time.Second).Should(Succeed())
		env.EventuallyExpectNotFound(pod, node)
		env.EventuallyExpectHealthyPodCount(selector, 1)
	}, Entry("legacy", true), Entry("budget-aware", false))
})
