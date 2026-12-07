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

package nodeplacement_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/nodeplacement"
)

var maintained = map[string]string{"storage.example/node": "", "topology.example/protocol": "driver"}

func node(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}
func TestSelectionSemantics(t *testing.T) {
	ready := node("node", map[string]string{"zone": "a"})
	ready.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	sel := nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"zone": "b"}}, {MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "zone", Operator: metav1.LabelSelectorOpIn, Values: []string{"a"}}}}}}
	match, err := nodeplacement.Matches(ready, sel)
	require.NoError(t, err)
	require.True(t, match)
	match, err = nodeplacement.Matches(ready, nodeplacement.Selection{})
	require.NoError(t, err)
	require.False(t, match)
	all := nodeplacement.Selection{Selectors: []metav1.LabelSelector{{}}, ReadySchedulableOnly: true}
	match, err = nodeplacement.Matches(ready, all)
	require.NoError(t, err)
	require.True(t, match)
	ready.Spec.Unschedulable = true
	match, err = nodeplacement.Matches(ready, all)
	require.NoError(t, err)
	require.False(t, match)
	ready.Spec.Unschedulable = false
	ready.Status.Conditions = nil
	match, err = nodeplacement.Matches(ready, all)
	require.NoError(t, err)
	require.False(t, match)
	_, err = nodeplacement.Matches(ready, nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "zone", Operator: "invalid"}}}}})
	require.Error(t, err)
}
func TestPureDiff(t *testing.T) {
	for _, tc := range []struct {
		name               string
		selected, attached bool
		labels             map[string]string
		changed, kept      bool
	}{
		{"add empty-valued label", true, false, nil, true, false},
		{"no-op", true, false, maintained, false, false},
		{"remove", false, false, maintained, true, false},
		{"keep attached", false, true, maintained, false, true},
		{"recover attached", false, true, nil, true, true},
		{"empty", false, false, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := node("node", tc.labels)
			before := n.DeepCopy()
			diff := nodeplacement.LabelDiff(n, maintained, tc.selected, tc.attached)
			require.Equal(t, tc.changed, diff.Changed)
			require.Equal(t, tc.kept, diff.Kept)
			require.Equal(t, before, n)
			if tc.selected || tc.attached {
				require.Equal(t, maintained, diff.Labels)
			} else {
				require.Empty(t, diff.Labels)
			}
		})
	}
	n := node("node", map[string]string{"foreign": "keep", "storage.example/node": ""})
	diff := nodeplacement.LabelDiff(n, maintained, false, false)
	require.Equal(t, map[string]string{"foreign": "keep"}, diff.Labels)
}
func TestApplyAndAttachmentRemoval(t *testing.T) {
	selected := node("selected", map[string]string{"zone": "a"})
	kept := node("kept", map[string]string{"storage.example/node": "", "foreign": "keep"})
	removed := node("removed", map[string]string{"storage.example/node": ""})
	va := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", NodeName: "kept"}, Status: storagev1.VolumeAttachmentStatus{Attached: true}}
	foreign := va.DeepCopy()
	foreign.Name = "foreign"
	foreign.Spec.Attacher = "other"
	foreign.Spec.NodeName = "removed"
	pending := va.DeepCopy()
	pending.Name = "pending"
	pending.Spec.NodeName = "pending"
	pending.Status.Attached = false
	c := enginetest.Builder(t, selected, kept, removed, node("pending", maintained), va, foreign, pending).Build()
	r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: c, Labels: maintained, Drivers: []string{"driver"}, Selectors: func(context.Context) (nodeplacement.Selection, error) {
		return nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"zone": "a"}}}}, nil
	}}
	ctx := context.Background()
	result, err := r.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"kept", "pending"}, result.KeptNodes)
	require.Equal(t, []string{"kept", "removed", "selected"}, result.ChangedNodes)
	result, err = r.Apply(ctx)
	require.NoError(t, err)
	require.Empty(t, result.ChangedNodes)
	require.Equal(t, []string{"kept", "pending"}, result.KeptNodes)
	require.NoError(t, c.Delete(ctx, va))
	result, err = r.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"pending"}, result.KeptNodes)
	require.Equal(t, []string{"kept"}, result.ChangedNodes)
	require.NoError(t, c.Delete(ctx, pending))
	result, err = r.Apply(ctx)
	require.NoError(t, err)
	require.Empty(t, result.KeptNodes)
	require.Equal(t, []string{"pending"}, result.ChangedNodes)
	got := &corev1.Node{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "kept"}, got))
	require.Equal(t, map[string]string{"foreign": "keep"}, got.Labels)
	observed := false
	r.Observe = func(_ context.Context, _ nodeplacement.Result, err error) { observed = true; require.NoError(t, err) }
	ctrlResult, err := r.Reconcile(ctx, ctrl.Request{})
	require.NoError(t, err)
	require.True(t, observed)
	require.Equal(t, time.Minute, ctrlResult.RequeueAfter)
}
func TestFailureDoesNotUnlabel(t *testing.T) {
	sentinel := errors.New("denied")
	for _, stage := range []string{"selector", "list", "patch", "invalid-selector"} {
		t.Run(stage, func(t *testing.T) {
			funcs := interceptor.Funcs{}
			if stage == "list" {
				funcs.List = func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return sentinel
				}
			}
			if stage == "patch" {
				funcs.Patch = func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return sentinel
				}
			}
			c := enginetest.Builder(t, node("node", maintained)).WithInterceptorFuncs(funcs).Build()
			r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: c, Labels: maintained, Drivers: []string{"driver"}, Selectors: func(context.Context) (nodeplacement.Selection, error) {
				if stage == "selector" {
					return nodeplacement.Selection{}, sentinel
				}
				if stage == "invalid-selector" {
					return nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "zone", Operator: "bad"}}}}}, nil
				}
				return nodeplacement.Selection{}, nil
			}}
			_, err := r.Apply(context.Background())
			require.Error(t, err)
			got := &corev1.Node{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "node"}, got))
			require.Equal(t, maintained, got.Labels)
		})
	}
}

type registrationManager struct {
	manager.Manager
	client client.Client
	added  bool
}

func (m *registrationManager) GetClient() client.Client              { return m.client }
func (m *registrationManager) GetAPIReader() client.Reader           { return m.client }
func (*registrationManager) GetCache() cache.Cache                   { return nil }
func (*registrationManager) GetLogger() logr.Logger                  { return logr.Discard() }
func (*registrationManager) GetControllerOptions() config.Controller { return config.Controller{} }
func (m *registrationManager) Add(manager.Runnable) error            { m.added = true; return nil }

func TestSetupAcceptsSelectorChangeSource(t *testing.T) {
	c := enginetest.Builder(t).Build()
	mgr := &registrationManager{client: c}
	r := &nodeplacement.Reconciler{Labels: maintained, Selectors: func(context.Context) (nodeplacement.Selection, error) { return nodeplacement.Selection{}, nil }}
	events := make(chan event.GenericEvent)
	trigger := source.Channel(events, &handler.EnqueueRequestForObject{})
	require.NoError(t, r.SetupWithManager(mgr, "test-placement-registration", trigger))
	require.True(t, mgr.added)
	require.Equal(t, c, r.Client)
	require.Equal(t, mgr.GetCache(), r.Reader)
	require.Equal(t, c, r.UncachedReader)
}

func TestCachedSelectionAndUncachedRemovalGuard(t *testing.T) {
	ctx := context.Background()
	selected := node("selected", map[string]string{"zone": "a"})
	remove := node("remove", maintained)
	alreadyEmpty := node("empty", nil)
	c := enginetest.Builder(t, selected, remove, alreadyEmpty).Build()
	reads := 0
	live := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		vas, ok := list.(*storagev1.VolumeAttachmentList)
		require.True(t, ok, "uncached reader must only read attachments")
		options := &client.ListOptions{}
		for _, o := range opts {
			o.ApplyToList(options)
		}
		require.Equal(t, int64(500), options.Limit)
		reads++
		vas.Items = []storagev1.VolumeAttachment{{ObjectMeta: metav1.ObjectMeta{Name: "fresh"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", NodeName: "remove"}}}
		return nil
	}}).Build()
	r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: live, Labels: maintained, Drivers: []string{"driver"}, Selectors: func(context.Context) (nodeplacement.Selection, error) {
		return nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"zone": "a"}}}}, nil
	}}
	result, err := r.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, reads)
	require.Equal(t, []string{"remove"}, result.KeptNodes)
	require.Equal(t, []string{"selected"}, result.ChangedNodes)
}

func TestPatchConflictContinuesAndPatchTouchesOnlyOwnedKeys(t *testing.T) {
	ctx := context.Background()
	failure := apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "b", errors.New("concurrent write"))
	c := enginetest.Builder(t, node("a", maintained), node("b", maintained), node("c", maintained)).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		raw, err := patch.Data(obj)
		require.NoError(t, err)
		require.Equal(t, types.MergePatchType, patch.Type())
		var body map[string]interface{}
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Equal(t, map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"storage.example/node": nil, "topology.example/protocol": nil}}}, body)
		if obj.GetName() == "b" {
			return failure
		}
		current := &corev1.Node{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
		current.Labels["concurrent-foreign"] = "keep"
		require.NoError(t, c.Update(ctx, current))
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: c, Labels: maintained, Drivers: []string{"driver"}, Selectors: func(context.Context) (nodeplacement.Selection, error) { return nodeplacement.Selection{}, nil }}
	result, err := r.Apply(ctx)
	require.ErrorIs(t, err, failure)
	require.Equal(t, []string{"a", "c"}, result.ChangedNodes)
	require.Equal(t, []string{"b"}, result.FailedNodes)
	for _, name := range []string{"a", "c"} {
		got := &corev1.Node{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: name}, got))
		require.Equal(t, map[string]string{"concurrent-foreign": "keep"}, got.Labels)
	}
}

func TestInvalidSelectorAllowsAdditionsButNeverRemovals(t *testing.T) {
	ctx := context.Background()
	keep := node("keep", maintained)
	add := node("add", map[string]string{"zone": "a"})
	c := enginetest.Builder(t, keep, add).Build()
	selection := nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "zone", Operator: "invalid"}}}, {MatchLabels: map[string]string{"zone": "a"}}}}
	r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: c, Drivers: []string{"driver"}, Labels: maintained, Selectors: func(context.Context) (nodeplacement.Selection, error) { return selection, nil }}
	result, err := r.Apply(ctx)
	require.ErrorContains(t, err, "selector 0")
	require.Equal(t, []string{"add"}, result.ChangedNodes)
	got := &corev1.Node{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "keep"}, got))
	require.Equal(t, maintained, got.Labels)
	match, err := nodeplacement.Matches(add, selection)
	require.True(t, match)
	require.Error(t, err)
	r.Drivers = nil
	_, err = r.Apply(ctx)
	var configuration *inuse.ConfigurationError
	require.ErrorAs(t, err, &configuration)
	r.SkipAttachmentCheck = true
	r.UncachedReader = nil
	r.Selectors = func(context.Context) (nodeplacement.Selection, error) { return nodeplacement.Selection{}, nil }
	result, err = r.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"add", "keep"}, result.ChangedNodes)
}

func TestNodeWatchPredicates(t *testing.T) {
	p := nodeplacement.NodePredicate()
	base := node("node", map[string]string{"zone": "a"})
	base.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	require.True(t, p.Create(event.CreateEvent{Object: base}))
	require.True(t, p.Delete(event.DeleteEvent{Object: base}))
	require.False(t, p.Generic(event.GenericEvent{Object: base}))
	for _, tc := range []struct {
		name    string
		changed bool
		mutate  func(*corev1.Node)
	}{
		{"heartbeat", false, func(n *corev1.Node) { n.Status.Conditions[0].LastHeartbeatTime = metav1.Now() }},
		{"status-message", false, func(n *corev1.Node) { n.Status.Conditions[0].Message = "different" }},
		{"other-condition", false, func(n *corev1.Node) {
			n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue})
		}},
		{"label", true, func(n *corev1.Node) { n.Labels["zone"] = "b" }},
		{"unschedulable", true, func(n *corev1.Node) { n.Spec.Unschedulable = true }},
		{"ready", true, func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }},
		{"ready-removed", true, func(n *corev1.Node) { n.Status.Conditions = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := base.DeepCopy()
			tc.mutate(next)
			require.Equal(t, tc.changed, p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: next}))
		})
	}
}

func TestRemovalAttachmentScanReusedPerPass(t *testing.T) {
	for _, mode := range []string{"api", "cache", "paginated", "error", "fallback-error"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			c := enginetest.Builder(t, node("a", maintained), node("b", maintained), node("c", maintained)).Build()
			reads := 0
			failure := errors.New("attachment list failed")
			live := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				reads++
				vas, ok := list.(*storagev1.VolumeAttachmentList)
				require.True(t, ok)
				options := (&client.ListOptions{}).ApplyOptions(opts)
				require.NotEqual(t, "continue-not-supported", options.Continue)
				if mode == "error" || (mode == "fallback-error" && options.Limit == 0) {
					return failure
				}
				vas.Items = []storagev1.VolumeAttachment{
					{Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", NodeName: "b"}},
					{Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", NodeName: "c"}},
					{Spec: storagev1.VolumeAttachmentSpec{Attacher: "foreign", NodeName: "a"}},
				}
				vas.Continue = ""
				if mode == "cache" || mode == "fallback-error" {
					vas.Continue = "continue-not-supported"
					if options.Limit != 0 {
						vas.Items = vas.Items[:1]
					}
				}
				if mode == "paginated" {
					if options.Continue == "" {
						vas.Items = vas.Items[:1]
						vas.Continue = "next"
					} else {
						require.Equal(t, "next", options.Continue)
						vas.Items = vas.Items[1:]
					}
				}
				return nil
			}}).Build()
			selection := nodeplacement.Selection{Selectors: []metav1.LabelSelector{{}}}
			r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: live, Drivers: []string{"driver"}, Labels: maintained, Selectors: func(context.Context) (nodeplacement.Selection, error) { return selection, nil }}
			_, err := r.Apply(ctx)
			require.NoError(t, err)
			require.Zero(t, reads, "no removal candidates means no uncached list")
			selection = nodeplacement.Selection{}
			perPass := 1
			if mode == "cache" || mode == "paginated" || mode == "fallback-error" {
				perPass = 2
			}
			for pass := 1; pass <= 2; pass++ {
				result, err := r.Apply(ctx)
				if mode == "error" || mode == "fallback-error" {
					require.ErrorIs(t, err, failure)
					require.Equal(t, []string{"a", "b", "c"}, result.FailedNodes)
					require.Empty(t, result.ChangedNodes)
				} else {
					require.NoError(t, err)
					require.Equal(t, []string{"b", "c"}, result.KeptNodes)
					if pass == 1 {
						require.Equal(t, []string{"a"}, result.ChangedNodes)
					} else {
						require.Empty(t, result.ChangedNodes)
					}
				}
				require.Equal(t, pass*perPass, reads)
			}
		})
	}
}

func TestInvalidSelectionRestoresAttachedNodeLabels(t *testing.T) {
	for _, sourceError := range []bool{false, true} {
		t.Run(fmt.Sprintf("source-error=%t", sourceError), func(t *testing.T) {
			ctx := context.Background()
			c := enginetest.Builder(t, node("restore", map[string]string{"foreign": "keep"}), node("keep", maintained),
				&storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", NodeName: "restore"}}).Build()
			live := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				t.Fatal("invalid selection must not trigger a removal scan")
				return nil
			}}).Build()
			r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: live, Labels: maintained, Drivers: []string{"driver"}, Selectors: func(context.Context) (nodeplacement.Selection, error) {
				if sourceError {
					return nodeplacement.Selection{}, errors.New("configuration unavailable")
				}
				return nodeplacement.Selection{Selectors: []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "zone", Operator: "invalid"}}}}}, nil
			}}
			result, err := r.Apply(ctx)
			require.Error(t, err)
			require.Equal(t, []string{"restore"}, result.ChangedNodes)
			require.Equal(t, []string{"restore"}, result.KeptNodes)
			got := &corev1.Node{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "restore"}, got))
			require.Equal(t, "keep", got.Labels["foreign"])
			for key, value := range maintained {
				require.Contains(t, got.Labels, key)
				require.Equal(t, value, got.Labels[key])
			}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "keep"}, got))
			require.Equal(t, maintained, got.Labels)
		})
	}
}

func TestNodePatchNotFoundIgnored(t *testing.T) {
	ctx := context.Background()
	c := enginetest.Builder(t, node("a", maintained), node("b", maintained), node("c", maintained)).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if obj.GetName() == "b" {
			require.NoError(t, c.Delete(ctx, obj))
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	r := &nodeplacement.Reconciler{Client: c, Reader: c, UncachedReader: c, Drivers: []string{"driver"}, Labels: maintained, Selectors: func(context.Context) (nodeplacement.Selection, error) { return nodeplacement.Selection{}, nil }}
	result, err := r.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "c"}, result.ChangedNodes)
	require.Empty(t, result.FailedNodes)
}
