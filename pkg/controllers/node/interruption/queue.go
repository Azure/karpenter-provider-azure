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

	operatorcontroller "github.com/awslabs/operatorpkg/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
)

// WithQueueCleanup handles mandatory interruption deleting a repair command's
// anchor before its replacement initializes. Upstream's object reconciler skips
// missing NodeClaims, so that command otherwise remains in the queue indefinitely.
// Remove this adapter when upstream queue reconciliation handles deleted anchors.
func WithQueueCleanup(controllers []operatorcontroller.Controller, c client.Client) []operatorcontroller.Controller {
	for _, candidate := range controllers {
		if queue, ok := candidate.(*disruption.Queue); ok {
			return append(controllers, &queueCleanup{queue: queue, client: c})
		}
	}
	panic("Spot interruption requires an upstream disruption queue")
}

type queueCleanup struct {
	queue  *disruption.Queue
	client client.Client
}

func (*queueCleanup) Name() string { return "node.interruption.queue-cleanup" }

func (c *queueCleanup) Register(_ context.Context, mgr manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(mgr).Named(c.Name()).
		Watches(&karpv1.NodeClaim{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			claim := obj.(*karpv1.NodeClaim)
			if claim.Status.ProviderID == "" {
				return nil
			}
			// Retain the queue key on deletion events. This is a controller-local
			// request, not the namespace of the cluster-scoped NodeClaim.
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: claim.Name, Namespace: claim.Status.ProviderID}}}
		})).Complete(reconcile.Func(c.reconcile))
}

func (c *queueCleanup) reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	err := c.client.Get(ctx, types.NamespacedName{Name: request.Name}, &karpv1.NodeClaim{})
	if !apierrors.IsNotFound(err) {
		return reconcile.Result{}, err
	}
	c.queue.Lock()
	defer c.queue.Unlock()
	// Repair commands have one candidate. Do not touch multi-node consolidation
	// or mutable command fields concurrently updated by queue reconciliation.
	if cmd, ok := c.queue.ProviderIDToCommand[request.Namespace]; ok && cmd.Reason() == karpv1.DisruptionReasonUnhealthy && len(cmd.Candidates) == 1 {
		delete(c.queue.ProviderIDToCommand, request.Namespace)
	}
	// The old node is gone. Keep its replacement for ordinary provisioning to use.
	return reconcile.Result{}, nil
}
