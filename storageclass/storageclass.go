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

// Package storageclass builds and reconciles module-managed StorageClasses.
// The module retains CR validation, driver parameters, dependencies and status.
package storageclass

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/internal/managed"
	"github.com/deckhouse/sds-common-lib/inuse"
)

// ManagedByLabel identifies the module that owns the generated resource.
const ManagedByLabel = managed.Label

// Outcome identifies a completed operation or a dependency wait.
type Outcome = managed.Outcome

// Reconciliation outcomes. WaitingForDeletion requires another reconcile pass.
const (
	Unchanged          = managed.Unchanged
	Created            = managed.Created
	Updated            = managed.Updated
	Recreated          = managed.Recreated
	Deleted            = managed.Deleted
	WaitingForDeletion = managed.WaitingForDeletion
	AlreadyExists      = managed.AlreadyExists
	RecreateFailed     = managed.RecreateFailed
)

// NotOwned means Delete left a foreign object untouched; the owner may finish
// teardown. It is returned with a nil error and maps to ReasonReconciled.
const NotOwned = managed.NotOwned

// ForeignError means the object cannot be mutated by this module.
type ForeignError = managed.ForeignError

// DeletionPolicy controls whether dependents block deletion or recreation.
type DeletionPolicy string

const (
	// DeleteWhenUnused is the default, protecting PVs and unbound PVCs.
	DeleteWhenUnused DeletionPolicy = ""
	// DeleteAlways permits deletion even while the class has dependents.
	DeleteAlways DeletionPolicy = "Always"
)

// BuildOptions controls label propagation and metadata of a newly built class.
type BuildOptions struct {
	ManagedBy            string
	Finalizer            string
	IgnoredLabelPrefixes []string
}

// Options configures reconciliation ownership, annotations and deletion policy.
// Labels are authoritative; annotations preserve unrelated existing keys.
type Options struct {
	// LegacyManagedBy accepts these previous ownership labels during Reconcile and
	// Delete. Reconcile writes ManagedBy. Entries must be nonempty and differ from it.
	LegacyManagedBy      []string
	ManagedBy            string
	Finalizer            string
	DeletionPolicy       DeletionPolicy
	RemoveAnnotationKeys []string
	// UncachedReader is required when reconciliation must recreate a class.
	// It must list PVs and PVCs cluster-wide without a cache.
	UncachedReader client.Reader
}

// Spec is the driver-neutral desired state. Nil reclaim/binding policies use
// Kubernetes defaults (Delete and Immediate); nil expansion means disabled.
type Spec struct {
	Provisioner          string
	Parameters           map[string]string
	ReclaimPolicy        *corev1.PersistentVolumeReclaimPolicy
	VolumeBindingMode    *storagev1.VolumeBindingMode
	AllowVolumeExpansion *bool
	MountOptions         []string
	AllowedTopologies    []corev1.TopologySelectorTerm
	Annotations          map[string]string
}

// Build constructs an independent cluster-scoped object named after owner.
// It does not set ownerReferences: module finalization controls resource lifetime.
func Build(owner client.Object, spec Spec, opts BuildOptions) *storagev1.StorageClass {
	labels := map[string]string{}
	for k, v := range owner.GetLabels() {
		ignored := slices.ContainsFunc(opts.IgnoredLabelPrefixes, func(p string) bool { return p != "" && strings.HasPrefix(k, p) })
		if !ignored {
			labels[k] = v
		}
	}
	labels[ManagedByLabel] = opts.ManagedBy
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: owner.GetName(), Labels: labels, Annotations: maps.Clone(spec.Annotations)},
		Provisioner: spec.Provisioner, Parameters: spec.Parameters, ReclaimPolicy: spec.ReclaimPolicy,
		VolumeBindingMode: spec.VolumeBindingMode, AllowVolumeExpansion: spec.AllowVolumeExpansion,
		MountOptions: spec.MountOptions, AllowedTopologies: spec.AllowedTopologies,
	}
	managed.AddFinalizer(sc, opts.Finalizer)
	sc = sc.DeepCopy()
	defaults(sc)
	return sc
}
func defaults(sc *storagev1.StorageClass) {
	if sc.ReclaimPolicy == nil {
		p := corev1.PersistentVolumeReclaimDelete
		sc.ReclaimPolicy = &p
	}
	if sc.VolumeBindingMode == nil {
		p := storagev1.VolumeBindingImmediate
		sc.VolumeBindingMode = &p
	}
}
func validate(opts Options) error {
	if err := managed.ValidateOwnership(opts.ManagedBy, opts.LegacyManagedBy); err != nil {
		return err
	}
	if opts.DeletionPolicy != DeleteWhenUnused && opts.DeletionPolicy != DeleteAlways {
		return fmt.Errorf("unknown deletion policy %q", opts.DeletionPolicy)
	}
	return nil
}
func immutableDiff(a, b *storagev1.StorageClass) bool {
	return a.Provisioner != b.Provisioner || !maps.Equal(a.Parameters, b.Parameters) ||
		!equality.Semantic.DeepEqual(a.ReclaimPolicy, b.ReclaimPolicy) || !equality.Semantic.DeepEqual(a.VolumeBindingMode, b.VolumeBindingMode)
}
func checkUsage(ctx context.Context, reader client.Reader, name string, opts Options) error {
	if opts.DeletionPolicy == DeleteAlways {
		return nil
	}
	usage, err := inuse.StorageClassUsage(ctx, reader, name)
	if err != nil {
		return err
	}
	if usage.InUse() {
		return &inuse.Error{Resource: "StorageClass " + name, Usage: usage}
	}
	return nil
}

// Reconcile creates, updates mutable fields, or recreates an owned class when
// parameters, reclaimPolicy or volumeBindingMode change. A different provisioner
// is always a ForeignError. Recreation checks usage through UncachedReader before
// deleting the existing class. Labels are authoritative; annotations merge.
// Only our finalizer is installed on the replacement. RecreateFailed with an error
// means deletion completed but creation failed; the next pass builds from desired.
// Call again on WaitingForDeletion or AlreadyExists.
// A terminating owned class releases our finalizer and waits for deletion, so a
// later pass can recreate it while the owner remains alive. Foreign annotations
// are lost if recreation spans passes (foreign finalizers or RecreateFailed),
// unless the caller persists them in desired state.
// A configured LegacyManagedBy label is accepted and replaced with ManagedBy.
func Reconcile(ctx context.Context, c client.Client, desired *storagev1.StorageClass, opts Options) (Outcome, error) {
	if err := validate(opts); err != nil {
		return "", err
	}
	want := desired.DeepCopy()
	want.Labels = managed.Merge(want.Labels, map[string]string{ManagedByLabel: opts.ManagedBy}, nil)
	want.Finalizers = nil
	managed.AddFinalizer(want, opts.Finalizer)
	defaults(want)
	old := &storagev1.StorageClass{}
	err := c.Get(ctx, client.ObjectKey{Name: want.Name}, old)
	if apierrors.IsNotFound(err) {
		return managed.Create(ctx, c, want)
	}
	if err != nil {
		return "", err
	}
	if err = managed.Check(old, "StorageClass", opts.ManagedBy, opts.LegacyManagedBy...); err != nil {
		return "", err
	}
	if old.Provisioner != want.Provisioner {
		return "", &ForeignError{Kind: "StorageClass", Name: old.Name, ManagedBy: opts.ManagedBy}
	}
	if !old.DeletionTimestamp.IsZero() {
		return WaitingForDeletion, managed.RemoveFinalizer(ctx, c, old, opts.Finalizer)
	}
	next := old.DeepCopy()
	managed.Metadata(next, want, opts.Finalizer, nil, opts.RemoveAnnotationKeys)
	next.Labels = maps.Clone(want.Labels)
	next.Parameters = want.Parameters
	next.ReclaimPolicy = want.ReclaimPolicy
	next.VolumeBindingMode = want.VolumeBindingMode
	next.AllowVolumeExpansion = want.AllowVolumeExpansion
	next.MountOptions = want.MountOptions
	next.AllowedTopologies = want.AllowedTopologies
	normalized := old.DeepCopy()
	defaults(normalized)
	if immutableDiff(normalized, next) {
		if opts.UncachedReader == nil {
			return "", fmt.Errorf("uncached cluster-wide reader is required to recreate StorageClass %s", old.Name)
		}
		if err := checkUsage(ctx, opts.UncachedReader, old.Name, opts); err != nil {
			return "", err
		}
		result, err := managed.Delete(ctx, c, opts.UncachedReader, old, opts.Finalizer)
		if err != nil || result != Deleted {
			return result, err
		}
		next.ObjectMeta = metav1.ObjectMeta{Name: next.Name, Labels: next.Labels, Annotations: next.Annotations, Finalizers: nil}
		managed.AddFinalizer(next, opts.Finalizer)
		created, err := managed.Create(ctx, c, next)
		if err != nil {
			return RecreateFailed, err
		}
		if created == AlreadyExists {
			return created, nil
		}
		return Recreated, nil
	}
	if equality.Semantic.DeepEqual(old, next) {
		return Unchanged, nil
	}
	return Updated, c.Update(ctx, next)
}

// Delete removes only our finalizer and deletes an owned class. NotFound is
// success. An *inuse.Error leaves the object and its finalizers untouched.
// uncachedReader must be non-nil and cluster-wide, even with DeleteAlways.
// Foreign ownership returns NotOwned with no mutation and no error; legacy owners
// configured in LegacyManagedBy are treated as ours.
// A cached NotFound is confirmed through uncachedReader before returning Deleted.
// The same reader verifies deletion when other finalizers may still retain the object.
func Delete(ctx context.Context, c client.Client, uncachedReader client.Reader, name string, opts Options) (Outcome, error) {
	if err := validate(opts); err != nil {
		return "", err
	}
	if uncachedReader == nil {
		return "", fmt.Errorf("uncached cluster-wide reader is required")
	}
	old := &storagev1.StorageClass{}
	if err := managed.GetForDeletion(ctx, c, uncachedReader, client.ObjectKey{Name: name}, old); err != nil {
		if apierrors.IsNotFound(err) {
			return Deleted, nil
		}
		return "", err
	}
	if err := managed.Check(old, "StorageClass", opts.ManagedBy, opts.LegacyManagedBy...); err != nil {
		return NotOwned, nil
	}
	if err := checkUsage(ctx, uncachedReader, name, opts); err != nil {
		return "", err
	}
	return managed.Delete(ctx, c, uncachedReader, old, opts.Finalizer)
}
