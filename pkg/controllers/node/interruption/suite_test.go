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

package interruption

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corefake "sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/node/termination"
	"sigs.k8s.io/karpenter/pkg/controllers/node/termination/terminator"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"

	"github.com/Azure/karpenter-provider-azure/pkg/apis"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/Azure/karpenter-provider-azure/pkg/cloudprovider"
)

var ctx context.Context
var env *coretest.Environment

func TestInterruption(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "Spot Interruption")
}

type lifecycleProvider struct{ *corefake.CloudProvider }

func (*lifecycleProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1beta1.AKSNodeClass{}}
}

var _ = BeforeSuite(func() {
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{NodeRepair: lo.ToPtr(true)}, LegacyNodeRepair: lo.ToPtr(false)}))
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithFieldIndexers(coretest.NodeClaimProviderIDFieldIndexer(ctx), coretest.NodeProviderIDFieldIndexer(ctx)))
})
var _ = AfterSuite(func() {
	if env != nil {
		Expect(env.Stop()).To(Succeed())
	}
})

var _ = Describe("Mandatory Spot interruption", func() {
	var node *corev1.Node
	var claim *karpv1.NodeClaim
	var provider *cloudprovider.CloudProvider
	var controller *Controller
	var recorder *coretest.EventRecorder
	BeforeEach(func() {
		env.Clock.SetTime(time.Now().UTC().Truncate(time.Second))
		provider = cloudprovider.New(nil, nil, nil, nil, nil, nil, nil, false, cloudprovider.WithSeparateSpotSignals(true))
		recorder = coretest.NewEventRecorder()
		controller = NewController(env.Client, provider, recorder, env.Clock)
		claim, node = coretest.NodeClaimAndNode(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Finalizers: []string{karpv1.TerminationFinalizer}, Labels: map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot}},
			Spec:       karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Group: v1beta1.Group, Kind: "AKSNodeClass", Name: "default"}},
		})
		node.Status.Conditions = []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			{Type: preemptionCondition, Status: corev1.ConditionTrue, Message: "Preempt Scheduled: " + env.Clock.Now().Add(13*time.Second).Format(time.RFC1123) + "."},
			{Type: cloudprovider.SpotConditionRebalanceRecommended, Status: corev1.ConditionTrue},
		}
	})
	AfterEach(func() { ExpectCleanedUp(ctx, env.Client) })

	DescribeTable("terminates actual Preempt with simultaneous advisory in either repair mode", func(legacy bool) {
		provider = cloudprovider.New(nil, nil, nil, nil, nil, nil, nil, legacy, cloudprovider.WithSeparateSpotSignals(true))
		controller = NewController(env.Client, provider, recorder, env.Clock)
		ExpectApplied(ctx, env.Client, claim, node)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		stored := ExpectExists(ctx, env.Client, claim)
		Expect(stored.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(stored.Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey]).To(Equal(env.Clock.Now().Add(13 * time.Second).Format(time.RFC3339)))
	}, Entry("legacy", true), Entry("budget-aware", false))

	DescribeTable("does not terminate advisory or unknown messages", func(message string) {
		node.Status.Conditions[1].Message = message
		ExpectApplied(ctx, env.Client, claim, node)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(ExpectExists(ctx, env.Client, claim).Annotations).NotTo(HaveKey(karpv1.NodeClaimTerminationTimestampAnnotationKey))
	}, Entry("combined advisory", "SpotRebalanceRecommendation Advisory."), Entry("dated advisory", "SpotRebalanceRecommendation Advisory: Wed, 2 Dec 2026 12:00:00 GMT."), Entry("unknown", "SpotEvictionIncoming"))

	It("caps configured grace on first handoff and never restarts it", func() {
		claim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: 5 * time.Second}
		ExpectApplied(ctx, env.Client, claim, node)
		expected := env.Clock.Now().Add(5 * time.Second).Format(time.RFC3339)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		env.Clock.Step(2 * time.Second)
		controller = NewController(env.Client, provider, recorder, env.Clock)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		Expect(ExpectExists(ctx, env.Client, claim).Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey]).To(Equal(expected))
	})

	DescribeTable("ignores unrelated nodes and inactive conditions", func(change func()) {
		change()
		ExpectApplied(ctx, env.Client, claim, node)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeTrue())
	},
		Entry("regular capacity", func() { claim.Labels[karpv1.CapacityTypeLabelKey] = karpv1.CapacityTypeOnDemand }),
		Entry("unmanaged claim", func() { claim.Spec.NodeClassRef.Group = "other.example.com" }),
		Entry("false condition", func() { node.Status.Conditions[1].Status = corev1.ConditionFalse }),
		Entry("missing provider ID", func() { node.Spec.ProviderID = "" }),
	)

	It("does not extend the deadline after delete failure and restart", func() {
		claim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: 5 * time.Second}
		ExpectApplied(ctx, env.Client, claim, node)
		controller.client = &deleteFailureClient{Client: env.Client}
		expected := env.Clock.Now().Add(5 * time.Second).Format(time.RFC3339)
		_, err := controller.Reconcile(ctx, node)
		Expect(err).To(HaveOccurred())
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeTrue())
		env.Clock.Step(2 * time.Second)
		controller = NewController(env.Client, provider, recorder, env.Clock)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		Expect(ExpectExists(ctx, env.Client, claim).Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey]).To(Equal(expected))
	})

	DescribeTable("preserves earlier bounds", func(existing bool) {
		expected := env.Clock.Now().Add(3 * time.Second)
		if existing {
			claim.Annotations = map[string]string{karpv1.NodeClaimTerminationTimestampAnnotationKey: expected.Format(time.RFC3339)}
		} else {
			claim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: 3 * time.Second}
		}
		ExpectApplied(ctx, env.Client, claim, node)
		if !existing {
			Expect(env.Client.Delete(ctx, claim)).To(Succeed())
			claim = ExpectExists(ctx, env.Client, claim)
			expected = claim.DeletionTimestamp.Add(3 * time.Second)
		}
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		Expect(ExpectExists(ctx, env.Client, claim).Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey]).To(Equal(expected.UTC().Format(time.RFC3339)))
	}, Entry("persisted deadline", true), Entry("already deleting without lifecycle annotation", false))

	It("interrupts replacement waiting without deleting replacement or extending the deadline", func() {
		ExpectApplied(ctx, env.Client, claim, node)
		matcher, err := health.NewRepairPolicyMatcher(ctx, provider)
		Expect(err).NotTo(HaveOccurred())
		cluster := state.NewCluster(env.Clock, env.Client, provider, state.WithRepairPolicyMatcher(matcher))
		queue := disruption.NewQueue(env.Client, recorder, cluster, env.Clock, nil)
		replacement := coretest.NodeClaim(karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{karpv1.TerminationFinalizer}}})
		ExpectApplied(ctx, env.Client, replacement)
		command := &disruption.Command{
			Method: disruption.NewRepair(disruption.MakeConsolidation(env.Clock, cluster, env.Client, nil, provider, recorder, queue)), CreationTimestamp: env.Clock.Now(),
			Candidates:   []*disruption.Candidate{{StateNode: &state.StateNode{Node: node, NodeClaim: claim}, NodePool: coretest.NodePool(), TerminationGracePeriod: lo.ToPtr(time.Minute)}},
			Replacements: []*disruption.Replacement{{Name: replacement.Name, NodeClaim: &pscheduling.NodeClaim{NodeClaimTemplate: *pscheduling.NewNodeClaimTemplate(coretest.NodePool())}}},
		}
		queue.ProviderIDToCommand[claim.Status.ProviderID] = command
		ExpectObjectReconciled(ctx, env.Client, queue, claim)
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeTrue())
		expected := env.Clock.Now().Add(13 * time.Second).Format(time.RFC3339)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(ExpectExists(ctx, env.Client, replacement).DeletionTimestamp.IsZero()).To(BeTrue())
		env.Clock.Step(40 * time.Second)
		replacement = ExpectExists(ctx, env.Client, replacement)
		replacement.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
		Expect(env.Client.Status().Update(ctx, replacement)).To(Succeed())
		ExpectObjectReconciled(ctx, env.Client, queue, claim)
		Expect(ExpectExists(ctx, env.Client, claim).Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey]).To(Equal(expected))
		Expect(queue.IsEmpty()).To(BeTrue())
		// A second interruption can remove the anchor before readiness completes.
		queue.ProviderIDToCommand[claim.Status.ProviderID] = command
		ExpectFinalizersRemoved(ctx, env.Client, claim)
		Eventually(func() bool {
			return apierrors.IsNotFound(env.Client.Get(ctx, client.ObjectKeyFromObject(claim), &karpv1.NodeClaim{}))
		}).Should(BeTrue())
		cleanup := &queueCleanup{queue: queue, client: env.Client}
		_, err = cleanup.reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: claim.Name, Namespace: claim.Status.ProviderID}})
		Expect(err).NotTo(HaveOccurred())
		Expect(queue.IsEmpty()).To(BeTrue())
		Expect(ExpectExists(ctx, env.Client, replacement).DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("handles a late claim through registered watches without a new node event", func() {
		ExpectApplied(ctx, env.Client, node)
		managerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		mgr, err := controllerruntime.NewManager(env.Config, controllerruntime.Options{Scheme: env.Scheme, Metrics: server.Options{BindAddress: "0"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(coretest.NodeClaimProviderIDFieldIndexer(managerCtx)(mgr.GetCache())).To(Succeed())
		Expect(coretest.NodeProviderIDFieldIndexer(managerCtx)(mgr.GetCache())).To(Succeed())
		Expect(NewController(mgr.GetClient(), provider, recorder, env.Clock).Register(managerCtx, mgr)).To(Succeed())
		done := make(chan error, 1)
		go func() { done <- mgr.Start(managerCtx) }()
		defer func() { cancel(); Eventually(done, 10*time.Second).Should(Receive(Succeed())) }()
		Expect(mgr.GetCache().WaitForCacheSync(managerCtx)).To(BeTrue())
		ExpectApplied(ctx, env.Client, claim)
		Eventually(func(g Gomega) {
			g.Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeFalse())
		}, 10*time.Second).Should(Succeed())
	})

	DescribeTable("hands the remaining notice to pod termination", func(notice time.Duration, expected int64) {
		node.Status.Conditions[1].Message = "Preempt Scheduled: " + env.Clock.Now().Add(notice).Format(time.RFC1123) + "."
		claim.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
		pod := coretest.Pod(coretest.PodOptions{NodeName: node.Name, TerminationGracePeriodSeconds: lo.ToPtr[int64](30), ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{karpv1.DoNotDisruptAnnotationKey: "true"}}})
		ExpectApplied(ctx, env.Client, claim, node, pod)
		ExpectObjectReconciled(ctx, env.Client, controller, node)
		fakeProvider := &lifecycleProvider{CloudProvider: corefake.NewCloudProvider()}
		ExpectObjectReconciled(ctx, env.Client, lifecycle.NewController(env.Clock, env.Client, fakeProvider, recorder, nil, nil, nil), claim)
		queue := terminator.NewQueue(env.Clock, env.Client, recorder)
		term := termination.NewController(env.Clock, env.Client, fakeProvider, terminator.NewTerminator(env.Clock, env.Client, queue, recorder), recorder)
		ExpectObjectReconciled(ctx, env.Client, term, node)
		ExpectObjectReconciled(ctx, env.Client, queue, pod)
		Expect(ExpectExists(ctx, env.Client, pod).DeletionGracePeriodSeconds).To(Equal(lo.ToPtr(expected)))
	}, Entry("13s rather than 1s", 13*time.Second, int64(13)), Entry("expired uses upstream floor", -time.Second, int64(1)))

	It("does not delete after a failed deadline patch", func() {
		ExpectApplied(ctx, env.Client, claim, node)
		controller.client = &patchFailureClient{Client: env.Client}
		_, err := controller.Reconcile(ctx, node)
		Expect(err).To(HaveOccurred())
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("refuses ambiguous claims", func() {
		duplicate := claim.DeepCopy()
		duplicate.Name += "-duplicate"
		ExpectApplied(ctx, env.Client, claim, duplicate, node)
		_, err := controller.Reconcile(ctx, node)
		Expect(err).To(HaveOccurred())
		Expect(ExpectExists(ctx, env.Client, claim).DeletionTimestamp.IsZero()).To(BeTrue())
	})
})

type patchFailureClient struct{ client.Client }

func (c *patchFailureClient) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return apierrors.NewConflict(schema.GroupResource{Group: "karpenter.sh", Resource: "nodeclaims"}, "claim", fmt.Errorf("concurrent update"))
}

type deleteFailureClient struct{ client.Client }

func (*deleteFailureClient) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return fmt.Errorf("delete failed")
}
