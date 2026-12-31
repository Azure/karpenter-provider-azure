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

package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const karpenterExcludeBalancersLabelValue = "karpenter"

// NewCoreControllerClient returns the Kubernetes client to pass to upstream Karpenter core
// controllers. When disableLBExclusionOnTermination is true, it strips Karpenter's
// node.kubernetes.io/exclude-from-external-load-balancers=karpenter label write from merge
// patches on terminating Nodes so the API server preserves the existing label state (absent or
// user-supplied) during graceful pod shutdown.
//
// Upstream sigs.k8s.io/karpenter v1.15.1 sets corev1.LabelNodeExcludeBalancers="karpenter"
// unconditionally in Terminator.Taint before pod draining, with no option to disable it:
// https://github.com/kubernetes-sigs/karpenter/blob/v1.15.1/pkg/controllers/node/termination/terminator/terminator.go
// On AKS, Azure CCM excludes labeled nodes from Load Balancer backend pools based on label
// presence (regardless of value), which can interrupt established connections during drain:
// https://github.com/kubernetes-sigs/cloud-provider-azure/blob/e2712175252faaf96b39313b303f94b79a1d1171/pkg/provider/azure.go#L851-L868
// https://learn.microsoft.com/en-us/azure/aks/load-balancer-standard
func NewCoreControllerClient(base client.Client, disableLBExclusionOnTermination bool) client.Client {
	if !disableLBExclusionOnTermination {
		return base
	}
	return &stripLBExclusionClient{Client: base}
}

type stripLBExclusionClient struct {
	client.Client
}

func (c *stripLBExclusionClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	node, ok := obj.(*corev1.Node)
	if !ok || node == nil || node.DeletionTimestamp.IsZero() || patch.Type() != types.MergePatchType {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}

	data, err := patch.Data(obj)
	if err != nil {
		return fmt.Errorf("computing merge patch for node %q: %w", node.Name, err)
	}
	if !bytes.Contains(data, []byte(corev1.LabelNodeExcludeBalancers)) {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}

	updated, stripped, noOp, err := stripKarpenterLBExclusionLabel(data)
	if err != nil {
		return fmt.Errorf("stripping %s label from merge patch for node %q: %w", corev1.LabelNodeExcludeBalancers, node.Name, err)
	}
	if !stripped {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	if noOp {
		// Upstream Terminator.Taint retries setting the label on every drain reconcile even after
		// the taint is already present. Skip sending an empty/resourceVersion-only patch.
		return nil
	}
	return c.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, updated), opts...)
}

func stripKarpenterLBExclusionLabel(data []byte) ([]byte, bool, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	var patchMap map[string]any
	if err := dec.Decode(&patchMap); err != nil {
		return nil, false, false, err
	}

	metadata, ok := patchMap["metadata"].(map[string]any)
	if !ok {
		return data, false, false, nil
	}
	labels, ok := metadata["labels"].(map[string]any)
	if !ok {
		return data, false, false, nil
	}
	val, exists := labels[corev1.LabelNodeExcludeBalancers]
	if !exists {
		return data, false, false, nil
	}
	strVal, ok := val.(string)
	if !ok || strVal != karpenterExcludeBalancersLabelValue {
		return data, false, false, nil
	}

	delete(labels, corev1.LabelNodeExcludeBalancers)
	if len(labels) == 0 {
		delete(metadata, "labels")
	}
	if !hasEffectiveMergePatchChanges(patchMap) {
		return nil, true, true, nil
	}
	if len(metadata) == 0 {
		delete(patchMap, "metadata")
	}

	updated, err := json.Marshal(patchMap)
	if err != nil {
		return nil, false, false, err
	}
	return updated, true, false, nil
}

func hasEffectiveMergePatchChanges(patchMap map[string]any) bool {
	if len(patchMap) == 0 {
		return false
	}
	if len(patchMap) != 1 {
		return true
	}
	metadata, ok := patchMap["metadata"].(map[string]any)
	if !ok {
		return true
	}
	for key := range metadata {
		if key != "resourceVersion" {
			return true
		}
	}
	return false
}
