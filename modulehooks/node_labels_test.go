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
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type labelClient struct {
	client.Client
	patches int
}

func (c *labelClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.patches++
	switch obj.GetName() {
	case "gone":
		return apierrors.NewNotFound(corev1.Resource("nodes"), obj.GetName())
	case "denied", "blocked":
		return errors.New("patch denied")
	case "changed":
		if c.patches == 1 {
			current := &corev1.Node{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
				return err
			}
			current.Labels["protocol"] = "other-driver"
			current.Labels["new"] = ""
			if err := c.Update(ctx, current); err != nil {
				return err
			}
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func labelledNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		"marker": "", "protocol": "ours", "ready": "true", "custom": "", "foreign": "keep",
	}}}
}

func TestRemoveNodeLabelsRechecksOwnershipOnConflict(t *testing.T) {
	ctx := t.Context()
	cl := &labelClient{Client: fake.NewClientBuilder().WithObjects(labelledNode("changed")).Build()}
	owned := NodeLabels{"marker": "", "protocol": "ours", "ready": "true"}
	for range 2 {
		if err := RemoveNodeLabels(ctx, cl, owned.Owns); err != nil {
			t.Fatal(err)
		}
	}
	got := &corev1.Node{}
	if err := cl.Get(ctx, client.ObjectKey{Name: "changed"}, got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"protocol": "other-driver", "foreign": "keep", "custom": "", "new": ""}
	if !maps.Equal(got.Labels, want) || cl.patches != 2 {
		t.Fatalf("labels %v, patches %d; want %v and only one retry", got.Labels, cl.patches, want)
	}
}

func TestRemoveNodeLabelsContinuesAfterErrors(t *testing.T) {
	ctx := t.Context()
	cl := &labelClient{Client: fake.NewClientBuilder().WithObjects(
		labelledNode("blocked"), labelledNode("denied"), labelledNode("gone"), labelledNode("ok"),
	).Build()}
	err := RemoveNodeLabels(ctx, cl, NodeLabels{"marker": ""}.Owns)
	if err == nil || !strings.Contains(err.Error(), "blocked") || !strings.Contains(err.Error(), "denied") || strings.Contains(err.Error(), "gone") {
		t.Fatalf("expected only the two denied nodes, got %v", err)
	}
	got := &corev1.Node{}
	if err := cl.Get(ctx, client.ObjectKey{Name: "ok"}, got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Labels["marker"]; ok {
		t.Fatal("skipped healthy node")
	}
}
