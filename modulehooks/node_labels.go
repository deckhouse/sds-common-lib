/*
Copyright 2026 Flant JSC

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

package modulehooks

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NodeLabels matches the exact key/value pairs written by a module.
type NodeLabels map[string]string

func (labels NodeLabels) Owns(_ string, key, value string) bool {
	expected, ok := labels[key]
	return ok && value == expected
}

// RemoveNodeLabels removes only labels owned by the module. On conflict, check
// ownership again: another driver may have taken over a shared topology key.
func RemoveNodeLabels(ctx context.Context, cl client.Client, owns func(nodeName, key, value string) bool) error {
	var nodes corev1.NodeList
	if err := cl.List(ctx, &nodes); err != nil {
		return fmt.Errorf("list Nodes: %w", err)
	}
	var result error
	for i := range nodes.Items {
		node := &nodes.Items[i]
		key := client.ObjectKeyFromObject(node)
		uid := node.UID
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if node == nil {
				node = &corev1.Node{}
				if err := cl.Get(ctx, key, node); err != nil {
					return err
				}
				if node.UID != uid {
					return nil
				}
			}
			var before *corev1.Node
			for k, v := range node.Labels {
				if owns(node.Name, k, v) {
					if before == nil {
						before = node.DeepCopy()
					}
					delete(node.Labels, k)
				}
			}
			if before == nil {
				return nil
			}
			err := cl.Patch(ctx, node, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
			node = nil
			return err
		})
		if err := client.IgnoreNotFound(err); err != nil {
			result = errors.Join(result, fmt.Errorf("remove labels from Node %s: %w", key.Name, err))
		}
	}
	return result
}
