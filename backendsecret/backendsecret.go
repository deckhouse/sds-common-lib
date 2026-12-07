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

// Package backendsecret reconciles the credentials a CSI driver reads.
package backendsecret

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/internal/managed"
	"github.com/deckhouse/sds-common-lib/inuse"
)

// Outcome identifies the operation performed.
type Outcome = managed.Outcome

// Reconciliation outcomes. WaitingForDeletion requires a subsequent pass.
const (
	Unchanged          = managed.Unchanged
	Created            = managed.Created
	Updated            = managed.Updated
	Deleted            = managed.Deleted
	WaitingForDeletion = managed.WaitingForDeletion
	AlreadyExists      = managed.AlreadyExists
)

// NotOwned means Delete left a foreign object untouched; the owner may finish
// teardown. It is returned with a nil error and maps to ReasonReconciled.
const NotOwned = managed.NotOwned

// ForeignError rejects credentials owned by another module.
type ForeignError = managed.ForeignError

// Options configures ownership, optional finalization and usage protection.
type Options struct {
	// LegacyManagedBy accepts these previous ownership labels during Reconcile and
	// Delete. Reconcile writes ManagedBy. Entries must be nonempty and differ from it.
	LegacyManagedBy []string
	ManagedBy       string
	Finalizer       string
	Drivers         []string
	// SkipUsageCheck explicitly disables usage protection.
	SkipUsageCheck       bool
	RemoveLabelKeys      []string
	RemoveAnnotationKeys []string
}

// Reconcile folds StringData into Data (StringData wins), then creates or
// updates changed data, desired metadata or our optional finalizer.
// Data is authoritative; omitted data keys are removed. Foreign metadata is
// retained. Empty type defaults to Opaque. Inputs are never mutated.
// Drivers and an uncached reader are required on every pass unless SkipUsageCheck
// is set. Type changes and data changes on an immutable Secret return MutationError.
// Terminating Secrets still receive data/metadata updates. An uncached usage
// check then releases our finalizer only if no users remain. No new finalizer
// is added to a terminating Secret. NotFound or Conflict during its update returns
// WaitingForDeletion without error. Requeue WaitingForDeletion to recreate it.
// A configured LegacyManagedBy label is accepted and replaced with ManagedBy.
func Reconcile(ctx context.Context, c client.Client, uncachedReader client.Reader, desired *corev1.Secret, opts Options) (Outcome, error) {
	if err := managed.ValidateOwnership(opts.ManagedBy, opts.LegacyManagedBy); err != nil {
		return "", err
	}
	if err := validateUsage(uncachedReader, opts); err != nil {
		return "", err
	}
	want := desired.DeepCopy()
	if want.Data == nil {
		want.Data = map[string][]byte{}
	}
	for k, v := range want.StringData {
		want.Data[k] = []byte(v)
	}
	want.StringData = nil
	if want.Type == "" {
		want.Type = corev1.SecretTypeOpaque
	}
	want.Labels = managed.Merge(want.Labels, map[string]string{managed.Label: opts.ManagedBy}, nil)
	managed.AddFinalizer(want, opts.Finalizer)
	old := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKeyFromObject(want), old)
	if apierrors.IsNotFound(err) {
		return managed.Create(ctx, c, want)
	}
	if err != nil {
		return "", err
	}
	if err = managed.Check(old, "Secret", opts.ManagedBy, opts.LegacyManagedBy...); err != nil {
		return "", err
	}
	oldType := old.Type
	if oldType == "" {
		oldType = corev1.SecretTypeOpaque
	}
	if oldType != want.Type {
		return "", &MutationError{Name: old.Name, Field: "type"}
	}
	if old.Immutable != nil && *old.Immutable {
		if !equality.Semantic.DeepEqual(old.Data, want.Data) {
			return "", &MutationError{Name: old.Name, Field: "data of immutable Secret"}
		}
		if want.Immutable != nil && !*want.Immutable {
			return "", &MutationError{Name: old.Name, Field: "immutable"}
		}
	}
	terminating := !old.DeletionTimestamp.IsZero()
	finalizer := opts.Finalizer
	if terminating {
		finalizer = ""
	}
	next := old.DeepCopy()
	next.Data = want.Data
	next.StringData = nil
	next.Type = want.Type
	if want.Immutable != nil {
		next.Immutable = want.Immutable
	}
	managed.Metadata(next, want, finalizer, opts.RemoveLabelKeys, opts.RemoveAnnotationKeys)
	outcome := Unchanged
	if !equality.Semantic.DeepEqual(old, next) {
		if err := c.Update(ctx, next); err != nil {
			if terminating && (apierrors.IsNotFound(err) || apierrors.IsConflict(err)) {
				return WaitingForDeletion, nil
			}
			return "", err
		}
		outcome = Updated
	}
	if !terminating {
		return outcome, nil
	}
	if err := checkUsage(ctx, uncachedReader, client.ObjectKeyFromObject(next), opts); err != nil {
		return WaitingForDeletion, err
	}
	if err := managed.RemoveFinalizer(ctx, c, next, opts.Finalizer); err != nil {
		return WaitingForDeletion, err
	}
	return WaitingForDeletion, nil
}

// Delete checks dependents through an uncached, cluster-wide reader immediately
// before releasing our finalizer and deleting the Secret. Drivers are mandatory
// unless SkipUsageCheck is explicitly set. NotFound is success; an *inuse.Error blocks deletion.
// The caller must stop new consumers before teardown (checks are not atomic).
// Foreign ownership returns NotOwned with no mutation and no error; legacy owners
// configured in LegacyManagedBy are treated as ours.
// A cached NotFound is confirmed through uncachedReader before returning Deleted.
// The same reader verifies deletion when other finalizers may still retain the object.
// uncachedReader is mandatory even with SkipUsageCheck.
func Delete(ctx context.Context, c client.Client, uncachedReader client.Reader, key types.NamespacedName, opts Options) (Outcome, error) {
	if err := managed.ValidateOwnership(opts.ManagedBy, opts.LegacyManagedBy); err != nil {
		return "", err
	}
	if err := validateUsage(uncachedReader, opts); err != nil {
		return "", err
	}
	if uncachedReader == nil {
		return "", &inuse.ConfigurationError{Message: "uncached cluster-wide reader is required even with SkipUsageCheck"}
	}
	old := &corev1.Secret{}
	if err := managed.GetForDeletion(ctx, c, uncachedReader, key, old); err != nil {
		if apierrors.IsNotFound(err) {
			return Deleted, nil
		}
		return "", err
	}
	if err := managed.Check(old, "Secret", opts.ManagedBy, opts.LegacyManagedBy...); err != nil {
		return NotOwned, nil
	}
	if err := checkUsage(ctx, uncachedReader, key, opts); err != nil {
		return "", err
	}

	return managed.Delete(ctx, c, uncachedReader, old, opts.Finalizer)
}

// MutationError rejects an unsupported Secret mutation without exposing data.
type MutationError struct {
	Name  string
	Field string
}

// Error describes the rejected immutable field.
func (e *MutationError) Error() string {
	return fmt.Sprintf("Secret %q cannot change %s; explicit replacement is required", e.Name, e.Field)
}

// Reason returns the shared failure reason.
func (*MutationError) Reason() string { return conditions.ReasonReconcileFailed }

func validateUsage(reader client.Reader, opts Options) error {
	if opts.SkipUsageCheck {
		return nil
	}
	if err := inuse.ValidateDrivers(opts.Drivers); err != nil {
		return err
	}
	if reader == nil {
		return &inuse.ConfigurationError{Message: "uncached cluster-wide reader is required"}
	}
	return nil
}
func checkUsage(ctx context.Context, reader client.Reader, key types.NamespacedName, opts Options) error {
	if err := validateUsage(reader, opts); err != nil {
		return err
	}
	if opts.SkipUsageCheck {
		return nil
	}
	usage, err := inuse.SecretUsage(ctx, reader, key, opts.Drivers)
	if err != nil {
		return err
	}
	if usage.InUse() {
		return &inuse.Error{Resource: "Secret " + key.String(), Usage: usage}
	}
	return nil
}
