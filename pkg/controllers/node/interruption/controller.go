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
	"maps"
	"time"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"
)

const preemptionCondition corev1.NodeConditionType = "PreemptionScheduled"

type Controller struct {
	client   client.Client
	provider cloudprovider.CloudProvider
	recorder events.Recorder
	clock    clock.Clock
}

func NewController(c client.Client, provider cloudprovider.CloudProvider, recorder events.Recorder, clk clock.Clock) *Controller {
	return &Controller{client: c, provider: provider, recorder: recorder, clock: clk}
}

func (*Controller) Name() string { return "node.interruption" }

func (c *Controller) Reconcile(ctx context.Context, node *corev1.Node) (reconcile.Result, error) {
	condition := nodeutils.GetCondition(node, preemptionCondition)
	if condition.Status != corev1.ConditionTrue || node.Spec.ProviderID == "" || !nodeutils.IsManaged(node, c.provider) {
		return reconcile.Result{}, nil
	}
	deadline, mandatory, noticeErr := preemptDeadline(condition.Message, c.clock.Now())
	if !mandatory {
		return reconcile.Result{}, nil
	}
	claim, err := nodeutils.NodeClaimForNode(ctx, c.client, node)
	if nodeutils.IsNodeClaimNotFoundError(err) {
		return reconcile.Result{}, nil // NodeClaim watch retries a late registration.
	}
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("resolving preempted nodeclaim: %w", err)
	}
	return reconcile.Result{}, c.handlePreempt(ctx, node, claim, deadline, noticeErr)
}

func (c *Controller) handlePreempt(ctx context.Context, node *corev1.Node, claim *karpv1.NodeClaim, deadline time.Time, noticeErr error) error {
	if claim == nil || !nodeclaimutils.IsManaged(claim, c.provider) || claim.Labels[karpv1.CapacityTypeLabelKey] != karpv1.CapacityTypeSpot {
		return nil
	}
	if noticeErr != nil {
		c.publish(node, corev1.EventTypeWarning, "UnknownSpotEvictionDeadline", noticeErr.Error())
	}
	if err := c.terminate(ctx, claim, deadline); err != nil {
		return err
	}
	c.publish(node, corev1.EventTypeNormal, "SpotInterrupted", "Mandatory Spot preemption initiated termination without waiting for replacement initialization")
	return nil
}

func (c *Controller) terminate(ctx context.Context, claim *karpv1.NodeClaim, deadline time.Time) error {
	start := c.clock.Now()
	if !claim.DeletionTimestamp.IsZero() {
		start = claim.DeletionTimestamp.Time
	}
	if grace := claim.Spec.TerminationGracePeriod; grace != nil {
		deadline = earlier(deadline, start.Add(grace.Duration))
	}
	if value, ok := claim.Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey]; ok {
		previous, err := time.Parse(time.RFC3339, value)
		if err == nil {
			deadline = earlier(deadline, previous)
		}
	}
	value := deadline.UTC().Format(time.RFC3339)
	if claim.Annotations[karpv1.NodeClaimTerminationTimestampAnnotationKey] != value {
		stored := claim.DeepCopy()
		claim.Annotations = lo.Assign(claim.Annotations, map[string]string{karpv1.NodeClaimTerminationTimestampAnnotationKey: value})
		if err := c.client.Patch(ctx, claim, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("persisting Spot termination deadline: %w", err)
		}
	}
	if claim.DeletionTimestamp.IsZero() {
		// Persist the deadline before deletion, and reject concurrent updates rather
		// than deleting a recreated claim or extending another termination path.
		return client.IgnoreNotFound(c.client.Delete(ctx, claim, client.Preconditions{UID: &claim.UID, ResourceVersion: &claim.ResourceVersion}))
	}
	return nil
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (c *Controller) publish(node *corev1.Node, eventType, reason, message string) {
	c.recorder.Publish(events.Event{InvolvedObject: node, Type: eventType, Reason: reason, Message: message, DedupeValues: []string{string(node.UID)}})
}

func (c *Controller) Register(_ context.Context, mgr manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(mgr).
		Named(c.Name()).
		For(&corev1.Node{}, builder.WithPredicates(nodeutils.IsManagedPredicateFuncs(c.provider), noticePredicate())).
		Watches(&karpv1.NodeClaim{}, nodeutils.NodeClaimEventHandler(c.client)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 10}).
		Complete(reconcile.AsReconciler(mgr.GetClient(), c))
}

func noticePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return nodeutils.GetCondition(e.Object.(*corev1.Node), preemptionCondition).Status == corev1.ConditionTrue
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, newNode := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
			oldCondition, newCondition := nodeutils.GetCondition(oldNode, preemptionCondition), nodeutils.GetCondition(newNode, preemptionCondition)
			// Advisory -> Preempt can keep Status=True and the same transition time.
			return newCondition.Status == corev1.ConditionTrue && (oldCondition.Status != newCondition.Status || oldCondition.Message != newCondition.Message ||
				oldNode.Spec.ProviderID != newNode.Spec.ProviderID || !maps.Equal(oldNode.Labels, newNode.Labels))
		},
	}
}
