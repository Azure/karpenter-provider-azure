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

package operator_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/node/termination/terminator"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/Azure/karpenter-provider-azure/pkg/operator"
)

type recordingPatchClient struct {
	client.Client
	patchCount int
	lastType   types.PatchType
	lastData   []byte
	patchErr   error
}

func (r *recordingPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	r.patchCount++
	r.lastType = patch.Type()
	data, err := patch.Data(obj)
	if err == nil {
		r.lastData = append([]byte(nil), data...)
	}
	if r.patchErr != nil {
		return r.patchErr
	}
	return r.Client.Patch(ctx, obj, patch, opts...)
}

func newTerminatingNode(name string, labels map[string]string) *corev1.Node {
	now := metav1.NewTime(time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC))
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			ResourceVersion:   "42",
			DeletionTimestamp: &now,
			Finalizers:        []string{karpv1.TerminationFinalizer},
			Labels:            labels,
		},
	}
}

func hasTaint(node *corev1.Node, target corev1.Taint) bool {
	for _, t := range node.Spec.Taints {
		if t.MatchTaint(&target) {
			return true
		}
	}
	return false
}

func newTestTerminator(c client.Client) *terminator.Terminator {
	clk := clocktesting.NewFakeClock(time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC))
	recorder := events.NewRecorder(&record.FakeRecorder{})
	queue := terminator.NewQueue(clk, c, recorder)
	return terminator.NewTerminator(clk, c, queue, recorder)
}

func TestNewCoreControllerClient_DisabledReturnsBaseClient(t *testing.T) {
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	wrapped := operator.NewCoreControllerClient(base, false)
	if wrapped != base {
		t.Fatalf("expected unwrapped base client when disabled")
	}
}

func TestNewCoreControllerClient_DefaultPreservesUpstreamLabel(t *testing.T) {
	ctx := context.Background()
	node := newTerminatingNode("node-default", map[string]string{"env": "test"})
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
	rec := &recordingPatchClient{Client: base}

	term := newTestTerminator(operator.NewCoreControllerClient(rec, false))
	if err := term.Taint(ctx, node, karpv1.DisruptedNoScheduleTaint); err != nil {
		t.Fatalf("Taint returned unexpected error: %v", err)
	}

	got := &corev1.Node{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(node), got); err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !hasTaint(got, karpv1.DisruptedNoScheduleTaint) {
		t.Fatalf("expected disrupted taint to be added")
	}
	if got.Labels[corev1.LabelNodeExcludeBalancers] != "karpenter" {
		t.Fatalf("expected %s=%q, got %q", corev1.LabelNodeExcludeBalancers, "karpenter", got.Labels[corev1.LabelNodeExcludeBalancers])
	}
	if rec.patchCount != 1 {
		t.Fatalf("expected 1 patch call, got %d", rec.patchCount)
	}
}

func TestNewCoreControllerClient_OmitsLabelAndSkipsNoOpRetry(t *testing.T) {
	ctx := context.Background()
	node := newTerminatingNode("node-omit", map[string]string{"env": "test"})
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
	rec := &recordingPatchClient{Client: base}
	wrapped := operator.NewCoreControllerClient(rec, true)
	term := newTestTerminator(wrapped)

	if err := term.Taint(ctx, node, karpv1.DisruptedNoScheduleTaint); err != nil {
		t.Fatalf("first Taint returned unexpected error: %v", err)
	}

	got := &corev1.Node{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(node), got); err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !hasTaint(got, karpv1.DisruptedNoScheduleTaint) {
		t.Fatalf("expected disrupted taint to be added")
	}
	if _, exists := got.Labels[corev1.LabelNodeExcludeBalancers]; exists {
		t.Fatalf("expected %s label to remain absent, got %q", corev1.LabelNodeExcludeBalancers, got.Labels[corev1.LabelNodeExcludeBalancers])
	}
	if rec.patchCount != 1 {
		t.Fatalf("expected 1 patch call on initial taint, got %d", rec.patchCount)
	}

	// Re-fetch and reconcile again: taint is already present, so no API patch should be sent.
	if err := term.Taint(ctx, got, karpv1.DisruptedNoScheduleTaint); err != nil {
		t.Fatalf("second Taint returned unexpected error: %v", err)
	}
	if rec.patchCount != 1 {
		t.Fatalf("expected retry with only karpenter exclusion label to be skipped, got %d patch calls", rec.patchCount)
	}
}

func TestNewCoreControllerClient_PreservesUserExclusionLabel(t *testing.T) {
	ctx := context.Background()
	node := newTerminatingNode("node-user-label", map[string]string{
		corev1.LabelNodeExcludeBalancers: "true",
	})
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
	rec := &recordingPatchClient{Client: base}
	term := newTestTerminator(operator.NewCoreControllerClient(rec, true))

	if err := term.Taint(ctx, node, karpv1.DisruptedNoScheduleTaint); err != nil {
		t.Fatalf("first Taint returned unexpected error: %v", err)
	}

	got := &corev1.Node{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(node), got); err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !hasTaint(got, karpv1.DisruptedNoScheduleTaint) {
		t.Fatalf("expected disrupted taint to be added")
	}
	if got.Labels[corev1.LabelNodeExcludeBalancers] != "true" {
		t.Fatalf("expected user exclusion label %q to be preserved, got %q", "true", got.Labels[corev1.LabelNodeExcludeBalancers])
	}
	if rec.patchCount != 1 {
		t.Fatalf("expected 1 patch call on initial taint, got %d", rec.patchCount)
	}

	if err := term.Taint(ctx, got, karpv1.DisruptedNoScheduleTaint); err != nil {
		t.Fatalf("second Taint returned unexpected error: %v", err)
	}
	if rec.patchCount != 1 {
		t.Fatalf("expected retry to be skipped, got %d patch calls", rec.patchCount)
	}
}

func TestNewCoreControllerClient_StripsOnlyKarpenterLabelAndKeepsResourceVersion(t *testing.T) {
	ctx := context.Background()
	node := newTerminatingNode("node-other-label", map[string]string{"keep": "yes"})
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
	rec := &recordingPatchClient{Client: base}
	wrapped := operator.NewCoreControllerClient(rec, true)

	stored := node.DeepCopy()
	node.Labels["added"] = "value"
	node.Labels[corev1.LabelNodeExcludeBalancers] = "karpenter"
	node.Annotations = map[string]string{"big-number": "9007199254740993"}
	node.Spec.Taints = append(node.Spec.Taints, karpv1.DisruptedNoScheduleTaint)

	if err := wrapped.Patch(ctx, node, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		t.Fatalf("Patch returned unexpected error: %v", err)
	}

	got := &corev1.Node{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(node), got); err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if got.Labels["added"] != "value" {
		t.Fatalf("expected unrelated label change to be preserved")
	}
	if _, exists := got.Labels[corev1.LabelNodeExcludeBalancers]; exists {
		t.Fatalf("expected %s label to be stripped", corev1.LabelNodeExcludeBalancers)
	}

	var sent map[string]any
	if err := json.Unmarshal(rec.lastData, &sent); err != nil {
		t.Fatalf("failed to unmarshal forwarded patch: %v", err)
	}
	metadata, ok := sent["metadata"].(map[string]any)
	if !ok || metadata["resourceVersion"] != "42" {
		t.Fatalf("expected optimistic lock resourceVersion %q in forwarded patch, got %v", "42", sent["metadata"])
	}
}

func TestNewCoreControllerClient_PreservesLargeIntegers(t *testing.T) {
	ctx := context.Background()
	node := newTerminatingNode("node-large-int", map[string]string{})
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
	rec := &recordingPatchClient{Client: base}
	wrapped := operator.NewCoreControllerClient(rec, true)

	raw := []byte(`{"metadata":{"generation":9007199254740993,"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter","other":"1"}}}`)
	if err := wrapped.Patch(ctx, node, client.RawPatch(types.MergePatchType, raw)); err != nil {
		t.Fatalf("Patch returned unexpected error: %v", err)
	}

	if got := string(rec.lastData); got != `{"metadata":{"generation":9007199254740993,"labels":{"other":"1"}}}` {
		t.Fatalf("unexpected rewritten patch: %s", got)
	}
}

func TestNewCoreControllerClient_PropagatesConflictError(t *testing.T) {
	ctx := context.Background()
	node := newTerminatingNode("node-conflict", nil)
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()
	conflictErr := apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, node.Name, nil)
	rec := &recordingPatchClient{Client: base, patchErr: conflictErr}
	term := newTestTerminator(operator.NewCoreControllerClient(rec, true))

	err := term.Taint(ctx, node, karpv1.DisruptedNoScheduleTaint)
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestNewCoreControllerClient_TypedNilNodePassthrough(t *testing.T) {
	ctx := context.Background()
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	wantErr := apierrors.NewBadRequest("nil node")
	rec := &recordingPatchClient{Client: base, patchErr: wantErr}
	wrapped := operator.NewCoreControllerClient(rec, true)

	var nilNode *corev1.Node
	err := wrapped.Patch(ctx, nilNode, client.RawPatch(types.MergePatchType, []byte(`{}`)))
	if !apierrors.IsBadRequest(err) {
		t.Fatalf("expected delegated bad request error, got %v", err)
	}
	if rec.patchCount != 1 {
		t.Fatalf("expected 1 delegated patch call, got %d", rec.patchCount)
	}
}

func TestNewCoreControllerClient_PassthroughCases(t *testing.T) {
	ctx := context.Background()

	nonDeleting := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-live", Labels: map[string]string{}},
	}
	deleting := newTerminatingNode("node-deleting", map[string]string{corev1.LabelNodeExcludeBalancers: "karpenter"})
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default", Labels: map[string]string{}},
	}
	base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nonDeleting, deleting, cm).Build()
	rec := &recordingPatchClient{Client: base}
	wrapped := operator.NewCoreControllerClient(rec, true)

	cases := []struct {
		name  string
		obj   client.Object
		patch client.Patch
		want  string
	}{
		{
			name:  "non-deleting node with karpenter value",
			obj:   nonDeleting,
			patch: client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter"}}}`)),
			want:  `{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter"}}}`,
		},
		{
			name:  "deleting node with true value",
			obj:   deleting,
			patch: client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"true"}}}`)),
			want:  `{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"true"}}}`,
		},
		{
			name:  "deleting node removing label",
			obj:   deleting,
			patch: client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":null}}}`)),
			want:  `{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":null}}}`,
		},
		{
			name:  "strategic merge patch on deleting node",
			obj:   deleting,
			patch: client.RawPatch(types.StrategicMergePatchType, []byte(`{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter"}}}`)),
			want:  `{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter"}}}`,
		},
		{
			name:  "non-node object",
			obj:   cm,
			patch: client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter"}}}`)),
			want:  `{"metadata":{"labels":{"node.kubernetes.io/exclude-from-external-load-balancers":"karpenter"}}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := wrapped.Patch(ctx, tc.obj, tc.patch); err != nil {
				t.Fatalf("Patch returned unexpected error: %v", err)
			}
			if string(rec.lastData) != tc.want {
				t.Fatalf("expected patch %s to pass through unchanged, got %s", tc.want, string(rec.lastData))
			}
		})
	}
}
