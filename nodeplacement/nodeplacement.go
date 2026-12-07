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

// Package nodeplacement maintains CSI scheduling labels using selector unions
// and VolumeAttachments as the removal guard.
package nodeplacement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/deckhouse/sds-common-lib/inuse"
)

// Selection is a union of label selectors, optionally restricted to Ready,
// schedulable nodes. An empty union selects no nodes; an empty LabelSelector
// selects all nodes. MatchExpressions are supported.
type Selection struct {
	Selectors            []metav1.LabelSelector
	ReadySchedulableOnly bool
}

// SelectorSource reads module configuration or connection CRs and returns the
// current selection. A partial selection plus error permits additions from valid
// selectors but disables all removals for that pass.
type SelectorSource func(context.Context) (Selection, error)

// Matches evaluates selection against a node without mutating either input.
func Matches(node *corev1.Node, selection Selection) (bool, error) {
	selectors, err := compile(selection)
	return matches(node, selection, selectors), err
}
func compile(selection Selection) ([]labels.Selector, error) {
	selectors := make([]labels.Selector, 0, len(selection.Selectors))
	var errs []error
	for i, sel := range selection.Selectors {
		compiled, err := metav1.LabelSelectorAsSelector(&sel)
		if err != nil {
			errs = append(errs, fmt.Errorf("selector %d: %w", i, err))
			continue
		}
		selectors = append(selectors, compiled)
	}
	return selectors, errors.Join(errs...)
}
func matches(node *corev1.Node, selection Selection, selectors []labels.Selector) bool {
	if selection.ReadySchedulableOnly {
		ready := slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		})
		if node.Spec.Unschedulable || !ready {
			return false
		}
	}
	return slices.ContainsFunc(selectors, func(s labels.Selector) bool { return s.Matches(labels.Set(node.Labels)) })
}

// Diff is the desired label map and whether an attachment prevented removal.
type Diff struct {
	Labels  map[string]string
	Changed bool
	Kept    bool
}

// LabelDiff computes a node's labels. Nodes guarded by an attachment retain all managed labels
// (and recover missing ones), even outside the selection. Only supplied label
// keys are owned; other keys are preserved.
func LabelDiff(node *corev1.Node, maintained map[string]string, selected, attached bool) Diff {
	result := maps.Clone(node.Labels)
	if result == nil {
		result = map[string]string{}
	}
	if selected || attached {
		maps.Copy(result, maintained)
	} else {
		for key := range maintained {
			delete(result, key)
		}
	}
	return Diff{Labels: result, Changed: !maps.Equal(node.Labels, result), Kept: !selected && attached && len(maintained) > 0}
}

// Result contains sorted node names changed or retained by the attachment guard.
type Result struct {
	ChangedNodes []string
	KeptNodes    []string
	FailedNodes  []string
}

// Reconciler is a controller-runtime reconciler. Each event reconciles the full
// selection. Different label sets (e.g. Yadro control/data planes) use distinct
// instances with non-overlapping maintained keys.
type Reconciler struct {
	Client client.Client
	// Reader serves watched Nodes and VolumeAttachments; defaults to manager cache.
	Reader client.Reader
	// UncachedReader lists attachments lazily before the first label removal.
	// The full result is reused for the rest of that pass.
	UncachedReader client.Reader
	// SkipAttachmentCheck explicitly opts out of both attachment checks.
	SkipAttachmentCheck bool
	Labels              map[string]string
	Selectors           SelectorSource
	Drivers             []string
	// RequeueAfter defaults to one minute, covering missed selector events.
	RequeueAfter time.Duration
	// Observe receives each result, including partial results on failure.
	Observe func(context.Context, Result, error)
}

// Apply executes one pass and returns node-level details without logging.
func (r *Reconciler) Apply(ctx context.Context) (Result, error) {
	var result Result
	if r.Client == nil || r.Reader == nil || r.Selectors == nil {
		return result, &inuse.ConfigurationError{Message: "client, cache reader and selector source are required"}
	}
	if !r.SkipAttachmentCheck {
		if err := inuse.ValidateDrivers(r.Drivers); err != nil {
			return result, err
		}
		if r.UncachedReader == nil {
			return result, &inuse.ConfigurationError{Message: "uncached attachment reader is required"}
		}
	}
	selection, sourceErr := r.Selectors(ctx)
	selectors, selectorErr := compile(selection)
	invalid := sourceErr != nil || selectorErr != nil
	errs := []error{sourceErr, selectorErr}
	nodes := &corev1.NodeList{}
	if err := r.Reader.List(ctx, nodes); err != nil {
		return result, errors.Join(append(errs, fmt.Errorf("list Nodes: %w", err))...)
	}
	attached := map[string]bool{}
	if !r.SkipAttachmentCheck {
		vas := &storagev1.VolumeAttachmentList{}
		if err := r.Reader.List(ctx, vas); err != nil {
			return result, errors.Join(append(errs, fmt.Errorf("list VolumeAttachments: %w", err))...)
		}
		for _, va := range vas.Items {
			if slices.Contains(r.Drivers, va.Spec.Attacher) {
				attached[va.Spec.NodeName] = true
			}
		}
	}
	slices.SortFunc(nodes.Items, func(a, b corev1.Node) int { return strings.Compare(a.Name, b.Name) })
	var liveAttached map[string]bool
	var liveErr error
	liveChecked := false
	for _, node := range nodes.Items {
		selected := matches(&node, selection, selectors)
		guarded := attached[node.Name]
		if invalid && !selected && !guarded {
			continue
		}
		diff := LabelDiff(&node, r.Labels, selected, guarded)
		if !selected && !guarded && diff.Changed && !r.SkipAttachmentCheck {
			if !liveChecked {
				liveAttached, liveErr = attachmentNodes(ctx, r.UncachedReader, r.Drivers)
				liveChecked = true
			}
			if liveErr != nil {
				errs = append(errs, fmt.Errorf("check attachments for Node %s: %w", node.Name, liveErr))
				result.FailedNodes = append(result.FailedNodes, node.Name)
				continue
			}
			guarded = liveAttached[node.Name]
			diff = LabelDiff(&node, r.Labels, selected, guarded)
		}
		if diff.Kept {
			result.KeptNodes = append(result.KeptNodes, node.Name)
		}
		if !diff.Changed {
			continue
		}
		changes := map[string]interface{}{}
		for key := range r.Labels {
			before, had := node.Labels[key]
			after, has := diff.Labels[key]
			if had == has && before == after {
				continue
			}
			if has {
				changes[key] = after
			} else {
				changes[key] = nil
			}
		}
		data, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"labels": changes}})
		if err == nil {
			err = r.Client.Patch(ctx, &node, client.RawPatch(types.MergePatchType, data))
		}
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("patch Node %s: %w", node.Name, err))
			result.FailedNodes = append(result.FailedNodes, node.Name)
			continue
		}
		result.ChangedNodes = append(result.ChangedNodes, node.Name)
	}
	return result, errors.Join(errs...)
}

func attachmentNodes(ctx context.Context, reader client.Reader, drivers []string) (map[string]bool, error) {
	attached := map[string]bool{}
	token := ""
	for {
		vas := &storagev1.VolumeAttachmentList{}
		if err := reader.List(ctx, vas, client.Limit(500), client.Continue(token)); err != nil {
			return nil, err
		}
		next := vas.Continue
		// controller-runtime's cache returns this unexported sentinel for a
		// truncated list, but rejects it as an input continuation token.
		if next == "continue-not-supported" {
			if err := reader.List(ctx, vas); err != nil {
				return nil, err
			}
			next = ""
		}
		for _, va := range vas.Items {
			if slices.Contains(drivers, va.Spec.Attacher) {
				attached[va.Spec.NodeName] = true
			}
		}
		if next == "" {
			return attached, nil
		}
		if next == token {
			return nil, fmt.Errorf("repeated attachment continuation token")
		}
		token = next
	}
}

// NodePredicate watches membership-affecting changes and ignores heartbeat-only
// status updates. Ready status includes transitions to or from a missing condition.
func NodePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, ok := e.ObjectOld.(*corev1.Node)
			if !ok {
				return false
			}
			next, ok := e.ObjectNew.(*corev1.Node)
			if !ok {
				return false
			}
			return !maps.Equal(old.Labels, next.Labels) || old.Spec.Unschedulable != next.Spec.Unschedulable || readyStatus(old) != readyStatus(next)
		},
	}
}
func readyStatus(node *corev1.Node) corev1.ConditionStatus {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status
		}
	}
	return ""
}

// Reconcile implements reconcile.Reconciler and retries periodically.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	result, err := r.Apply(ctx)
	if r.Observe != nil {
		r.Observe(ctx, result, err)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	interval := r.RequeueAfter
	if interval <= 0 {
		interval = time.Minute
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

// SetupWithManager watches Nodes and VolumeAttachments plus caller-provided
// selector-change sources (for example source.Kind or source.Channel). All
// built-in events share one request key so full-cluster passes are serialized.
func (r *Reconciler) SetupWithManager(mgr manager.Manager, name string, triggers ...source.Source) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	if r.Reader == nil {
		r.Reader = mgr.GetCache()
	}
	if r.UncachedReader == nil {
		r.UncachedReader = mgr.GetAPIReader()
	}
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	})
	b := ctrl.NewControllerManagedBy(mgr).Named(name).WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Watches(&corev1.Node{}, enqueue, builder.WithPredicates(NodePredicate())).
		Watches(&storagev1.VolumeAttachment{}, enqueue)
	for _, trigger := range triggers {
		b = b.WatchesRawSource(trigger)
	}
	return b.Complete(r)
}
