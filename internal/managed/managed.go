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

// Package managed implements shared metadata and deletion mechanics.
package managed

import (
	"context"
	"fmt"
	"maps"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/conditions"
)

// Label is the shared resource ownership label.
const Label = "storage.deckhouse.io/managed-by"

// Outcome describes a successful operation or a dependency wait.
// An accompanying non-nil error always takes precedence over the outcome.
type Outcome string

const (
	// Unchanged means no write was necessary.
	Unchanged Outcome = "Unchanged"
	// Created means the object was created.
	Created Outcome = "Created"
	// Updated means existing fields were updated.
	Updated Outcome = "Updated"
	// Recreated means deletion and creation both completed.
	Recreated Outcome = "Recreated"
	// Deleted means the object is absent.
	Deleted Outcome = "Deleted"
	// NotOwned means Delete left a foreign object untouched. The owner may finish
	// teardown without waiting for that object; this is not a reconciliation error.
	NotOwned Outcome = "NotOwned"
	// WaitingForDeletion requires another pass after finalization.
	WaitingForDeletion Outcome = "WaitingForDeletion"
	// CRDAbsent means the optional API is not installed.
	CRDAbsent Outcome = "CRDAbsent"
	// AlreadyExists means a create raced with another writer; requeue to read ownership.
	AlreadyExists Outcome = "AlreadyExists"
	// RecreateFailed means deletion completed but creation failed; retry from desired.
	RecreateFailed Outcome = "RecreateFailed"
)

// Reason maps an outcome to the shared condition vocabulary.
func (o Outcome) Reason() string {
	if o == RecreateFailed {
		return conditions.ReasonReconcileFailed
	}
	if o == WaitingForDeletion || o == CRDAbsent || o == AlreadyExists {
		return conditions.ReasonWaitingForDependency
	}
	return conditions.ReasonReconciled
}

// ForeignError reports an ownership or driver mismatch.
type ForeignError struct{ Kind, Name, ManagedBy string }

// Error describes the resource without including its data.
func (e *ForeignError) Error() string {
	return fmt.Sprintf("%s %q does not belong to %q or has a different driver", e.Kind, e.Name, e.ManagedBy)
}

// Reason returns the shared reconciliation failure reason.
func (*ForeignError) Reason() string { return conditions.ReasonReconcileFailed }

// ValidateOwnership requires a current owner and nonempty legacy values.
// Legacy values must differ from managedBy; duplicate legacy entries are harmless.
func ValidateOwnership(managedBy string, legacy []string) error {
	if managedBy == "" {
		return fmt.Errorf("managed-by must not be empty")
	}
	for _, value := range legacy {
		if value == "" || value == managedBy {
			return fmt.Errorf("legacy managed-by values must be nonempty and differ from managed-by")
		}
	}
	return nil
}

// Check accepts the current ownership label or an explicitly configured legacy value.
func Check(obj client.Object, kind, managedBy string, legacy ...string) error {
	if err := ValidateOwnership(managedBy, legacy); err != nil {
		return err
	}
	owner := obj.GetLabels()[Label]
	if owner != managedBy && !slices.Contains(legacy, owner) {
		return &ForeignError{Kind: kind, Name: obj.GetName(), ManagedBy: managedBy}
	}
	return nil
}

// Merge preserves foreign keys, removes obsolete keys, and overlays desired keys.
func Merge(existing, desired map[string]string, remove []string) map[string]string {
	result := maps.Clone(existing)
	if result == nil {
		result = map[string]string{}
	}
	for _, key := range remove {
		delete(result, key)
	}
	maps.Copy(result, desired)
	return result
}

// Metadata merges labels and annotations and ensures the optional finalizer.
func Metadata(dst, desired client.Object, finalizer string, removeLabels, removeAnnotations []string) {
	labels := Merge(dst.GetLabels(), desired.GetLabels(), removeLabels)
	if !maps.Equal(dst.GetLabels(), labels) {
		dst.SetLabels(labels)
	}
	annotations := Merge(dst.GetAnnotations(), desired.GetAnnotations(), removeAnnotations)
	if !maps.Equal(dst.GetAnnotations(), annotations) {
		dst.SetAnnotations(annotations)
	}
	AddFinalizer(dst, finalizer)
}

// AddFinalizer adds a nonempty finalizer if absent.
func AddFinalizer(obj client.Object, f string) {
	if f != "" && !slices.Contains(obj.GetFinalizers(), f) {
		obj.SetFinalizers(append(obj.GetFinalizers(), f))
	}
}

// GetForDeletion confirms a cached NotFound through an uncached reader before
// teardown may treat an object as absent. Other cache errors are returned unchanged.
// Both readers must be non-nil; the caller validates its required configuration.
func GetForDeletion(ctx context.Context, cached, uncached client.Reader, key client.ObjectKey, obj client.Object) error {
	err := cached.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) {
		return uncached.Get(ctx, key, obj)
	}
	return err
}

// Delete uses both identity and version preconditions, including after releasing
// our finalizer. A foreign finalizer leaves the resource in WaitingForDeletion.
// reader verifies absence after Delete; teardown callers must pass an uncached
// reader so cache lag cannot hide an object still waiting for finalization.
func Delete(ctx context.Context, c client.Client, reader client.Reader, obj client.Object, finalizer string) (Outcome, error) {
	if finalizer != "" && slices.Contains(obj.GetFinalizers(), finalizer) {
		base := obj.DeepCopyObject().(client.Object)
		obj.SetFinalizers(slices.DeleteFunc(slices.Clone(obj.GetFinalizers()), func(f string) bool { return f == finalizer }))
		if err := c.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsNotFound(err) {
				return Deleted, nil
			}
			return "", err
		}
	}
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	err := c.Delete(ctx, obj, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	if apierrors.IsNotFound(err) {
		return Deleted, nil
	}
	if err != nil {
		return "", err
	}
	remaining := obj.DeepCopyObject().(client.Object)
	if err = reader.Get(ctx, client.ObjectKeyFromObject(obj), remaining); apierrors.IsNotFound(err) {
		return Deleted, nil
	}
	if err != nil {
		return "", err
	}
	return WaitingForDeletion, nil
}

// PrepareCreate clears server-populated metadata without changing desired metadata.
func PrepareCreate(obj client.Object) {
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetCreationTimestamp(metav1.Time{})
	obj.SetManagedFields(nil)
	obj.SetGeneration(0)
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)
	obj.SetSelfLink("")
}

// Create prepares a fresh object and turns a create race into a retry outcome.
// It mutates only the supplied object, which callers must copy from their inputs.
func Create(ctx context.Context, c client.Client, obj client.Object) (Outcome, error) {
	PrepareCreate(obj)
	err := c.Create(ctx, obj)
	if apierrors.IsAlreadyExists(err) {
		return AlreadyExists, nil
	}
	if err != nil {
		return "", err
	}
	return Created, nil
}

// RemoveFinalizer releases only our finalizer with optimistic concurrency.
// It does not issue a Delete request; use it for already terminating objects.
func RemoveFinalizer(ctx context.Context, c client.Client, obj client.Object, f string) error {
	if f == "" || !slices.Contains(obj.GetFinalizers(), f) {
		return nil
	}
	base := obj.DeepCopyObject().(client.Object)
	obj.SetFinalizers(slices.DeleteFunc(slices.Clone(obj.GetFinalizers()), func(v string) bool { return v == f }))
	return client.IgnoreNotFound(c.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}
