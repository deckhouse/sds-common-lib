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

// Package snapshotclass manages VolumeSnapshotClasses without a snapshot client
// dependency. Optional snapshot APIs are discovered through the client's RESTMapper.
package snapshotclass

import (
	"context"
	"fmt"
	"maps"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/internal/managed"
)

// Outcome describes the operation or an absent optional API.
type Outcome = managed.Outcome

// Reconciliation outcomes.
const (
	Unchanged          = managed.Unchanged
	Created            = managed.Created
	Updated            = managed.Updated
	Deleted            = managed.Deleted
	WaitingForDeletion = managed.WaitingForDeletion
	CRDAbsent          = managed.CRDAbsent
	AlreadyExists      = managed.AlreadyExists
)

// NotOwned means Delete left a foreign object untouched; the owner may finish
// teardown. It is returned with a nil error and maps to ReasonReconciled.
const NotOwned = managed.NotOwned

// ForeignError rejects resources without the requested managed-by label.
type ForeignError = managed.ForeignError

// Spec contains the snapshotter's desired fields and extra metadata.
type Spec struct {
	Driver         string
	DeletionPolicy string
	Parameters     map[string]string
	Labels         map[string]string
	Annotations    map[string]string
}

// Options identifies ownership and obsolete module metadata keys to remove.
type Options struct {
	// LegacyManagedBy accepts these previous ownership labels during Reconcile and
	// Delete. Reconcile writes ManagedBy. Entries must be nonempty and differ from it.
	LegacyManagedBy      []string
	ManagedBy            string
	RemoveLabelKeys      []string
	RemoveAnnotationKeys []string
}

func gvk() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"}
}
func object(name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk())
	obj.SetName(name)
	return obj
}

// Build creates a cluster-scoped class. Empty deletionPolicy defaults to Delete.
func Build(name string, spec Spec, opts Options) *unstructured.Unstructured {
	obj := object(name)
	obj.SetLabels(managed.Merge(spec.Labels, map[string]string{managed.Label: opts.ManagedBy}, nil))
	obj.SetAnnotations(maps.Clone(spec.Annotations))
	policy := spec.DeletionPolicy
	if policy == "" {
		policy = "Delete"
	}
	obj.Object["driver"] = spec.Driver
	obj.Object["deletionPolicy"] = policy
	params := map[string]interface{}{}
	for k, v := range spec.Parameters {
		params[k] = v
	}
	obj.Object["parameters"] = params
	return obj
}
func available(c client.Client, opts Options) (bool, error) {
	if err := managed.ValidateOwnership(opts.ManagedBy, opts.LegacyManagedBy); err != nil {
		return false, err
	}
	_, err := c.RESTMapper().RESTMapping(gvk().GroupKind(), gvk().Version)
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return err == nil, err
}

// Reconcile creates or updates only our class, retaining foreign metadata.
// Driver changes return ForeignError. CRDAbsent is a successful skip, while
// discovery errors other than NoMatch are returned to the caller.
// A configured LegacyManagedBy label is accepted and replaced with ManagedBy.
func Reconcile(ctx context.Context, c client.Client, desired *unstructured.Unstructured, opts Options) (Outcome, error) {
	ok, err := available(c, opts)
	if err != nil {
		return "", err
	}
	if !ok {
		return CRDAbsent, nil
	}
	want := desired.DeepCopy()
	want.SetGroupVersionKind(gvk())
	want.SetNamespace("")
	want.SetLabels(managed.Merge(want.GetLabels(), map[string]string{managed.Label: opts.ManagedBy}, nil))
	old := object(want.GetName())
	err = c.Get(ctx, client.ObjectKeyFromObject(old), old)
	if apierrors.IsNotFound(err) {
		return managed.Create(ctx, c, want)
	}
	if err != nil {
		return "", err
	}
	if err = managed.Check(old, "VolumeSnapshotClass", opts.ManagedBy, opts.LegacyManagedBy...); err != nil {
		return "", err
	}
	if !old.GetDeletionTimestamp().IsZero() {
		return WaitingForDeletion, nil
	}
	if !equality.Semantic.DeepEqual(old.Object["driver"], want.Object["driver"]) {
		return "", &ForeignError{Kind: "VolumeSnapshotClass", Name: old.GetName(), ManagedBy: opts.ManagedBy}
	}
	next := old.DeepCopy()
	managed.Metadata(next, want, "", opts.RemoveLabelKeys, opts.RemoveAnnotationKeys)
	for _, field := range []string{"parameters", "deletionPolicy"} {
		if value, ok := want.Object[field]; ok {
			next.Object[field] = value
		} else {
			delete(next.Object, field)
		}
	}
	if equality.Semantic.DeepEqual(old.Object, next.Object) {
		return Unchanged, nil
	}
	return Updated, c.Update(ctx, next)
}

// Delete deletes only our class; absent objects and absent CRDs are successful.
// Foreign ownership returns NotOwned with no mutation and no error; legacy owners
// configured in LegacyManagedBy are treated as ours.
// A cached NotFound is confirmed through uncachedReader before returning Deleted.
// The same reader verifies deletion when other finalizers may still retain the object.
// It must be non-nil when the CRD is present, even if unstructured caching is disabled.
func Delete(ctx context.Context, c client.Client, uncachedReader client.Reader, name string, opts Options) (Outcome, error) {
	ok, err := available(c, opts)
	if err != nil {
		return "", err
	}
	if !ok {
		return CRDAbsent, nil
	}
	if uncachedReader == nil {
		return "", fmt.Errorf("uncached cluster-wide reader is required")
	}
	old := object(name)
	if err = managed.GetForDeletion(ctx, c, uncachedReader, client.ObjectKey{Name: name}, old); err != nil {
		if apierrors.IsNotFound(err) {
			return Deleted, nil
		}
		return "", err
	}
	if err = managed.Check(old, "VolumeSnapshotClass", opts.ManagedBy, opts.LegacyManagedBy...); err != nil {
		return NotOwned, nil
	}
	return managed.Delete(ctx, c, uncachedReader, old, "")
}
