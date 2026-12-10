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

package storageclass_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/storageclass"
)

func scOptions() storageclass.Options {
	return storageclass.Options{ManagedBy: "module", Finalizer: "module.example/finalizer"}
}
func scBuildOptions() storageclass.BuildOptions {
	return storageclass.BuildOptions{ManagedBy: "module", Finalizer: "module.example/finalizer"}
}
func desiredSC() *storagev1.StorageClass {
	return storageclass.Build(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "class", Labels: map[string]string{"module": "label"}}}, storageclass.Spec{Provisioner: "driver", Parameters: map[string]string{"pool": "one"}}, scBuildOptions())
}
func TestBuildCopiesInputsAndFiltersLabels(t *testing.T) {
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "class", Namespace: "ignored", Labels: map[string]string{"keep": "yes", "drop/key": "no", storageclass.ManagedByLabel: "spoof"}}}
	opts := scBuildOptions()
	opts.IgnoredLabelPrefixes = []string{"drop/", ""}
	parameters := map[string]string{"pool": "one"}
	sc := storageclass.Build(owner, storageclass.Spec{Provisioner: "driver", Parameters: parameters}, opts)
	require.Empty(t, sc.Namespace)
	require.Equal(t, map[string]string{"keep": "yes", storageclass.ManagedByLabel: "module"}, sc.Labels)
	require.Equal(t, []string{opts.Finalizer}, sc.Finalizers)
	require.Equal(t, corev1.PersistentVolumeReclaimDelete, *sc.ReclaimPolicy)
	sc.Parameters["pool"] = "two"
	sc.Labels["keep"] = "changed"
	require.Equal(t, "one", parameters["pool"])
	require.Equal(t, "yes", owner.Labels["keep"])
}
func TestStorageClassLifecycle(t *testing.T) {
	ctx := context.Background()
	c := enginetest.Builder(t).Build()
	opts := scOptions()
	opts.UncachedReader = c
	desired := desiredSC()
	outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Created, outcome)
	outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Unchanged, outcome)
	current := &storagev1.StorageClass{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), current))
	current.Labels["foreign"] = "label"
	current.Annotations = map[string]string{"foreign": "annotation"}
	require.NoError(t, c.Update(ctx, current))
	desired.MountOptions = []string{"discard"}
	expand := true
	desired.AllowVolumeExpansion = &expand
	desired.AllowedTopologies = []corev1.TopologySelectorTerm{{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: "zone", Values: []string{"a"}}}}}
	outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Updated, outcome)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), current))
	require.NotContains(t, current.Labels, "foreign")
	require.Equal(t, "annotation", current.Annotations["foreign"])
	desired.Parameters["pool"] = "two"
	outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Recreated, outcome)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), current))
	require.Equal(t, "two", current.Parameters["pool"])
	require.Equal(t, "annotation", current.Annotations["foreign"])
	outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Unchanged, outcome)
	for range 2 {
		outcome, err = storageclass.Delete(ctx, c, c, desired.Name, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Deleted, outcome)
	}
}
func TestStorageClassForeignAndProtection(t *testing.T) {
	ctx := context.Background()
	for _, change := range []func(*storagev1.StorageClass){func(sc *storagev1.StorageClass) { sc.Labels = nil }, func(sc *storagev1.StorageClass) { sc.Labels[storageclass.ManagedByLabel] = "foreign" }, func(sc *storagev1.StorageClass) { sc.Provisioner = "other" }} {
		old := desiredSC()
		change(old)
		c := enginetest.Builder(t, old).Build()
		_, err := storageclass.Reconcile(ctx, c, desiredSC(), scOptions())
		var foreign *storageclass.ForeignError
		require.ErrorAs(t, err, &foreign)
		if old.Labels[storageclass.ManagedByLabel] != "module" {
			outcome, err := storageclass.Delete(ctx, c, c, old.Name, scOptions())
			require.NoError(t, err)
			require.Equal(t, storageclass.NotOwned, outcome)
		}
	}
	for _, dependent := range []client.Object{
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "class"}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "another"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: func() *string { s := "class"; return &s }()}},
	} {
		old := desiredSC()
		c := enginetest.Builder(t, old, dependent).Build()
		opts := scOptions()
		opts.UncachedReader = c
		_, err := storageclass.Delete(ctx, c, c, old.Name, opts)
		var used *inuse.Error
		require.ErrorAs(t, err, &used)
		require.True(t, used.Usage.InUse())
		desired := old.DeepCopy()
		desired.Parameters["pool"] = "two"
		outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
		require.Empty(t, outcome)
		require.True(t, inuse.IsInUse(err))
		got := &storagev1.StorageClass{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
		require.Equal(t, old.Finalizers, got.Finalizers)
		require.True(t, got.DeletionTimestamp.IsZero())
		require.Equal(t, "one", got.Parameters["pool"])
		opts.DeletionPolicy = storageclass.DeleteAlways
		outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Recreated, outcome)
		outcome, err = storageclass.Delete(ctx, c, c, old.Name, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Deleted, outcome)
	}
}
func TestStorageClassFreshUsageAndWaitingForForeignFinalizer(t *testing.T) {
	ctx := context.Background()
	old := desiredSC()
	c := enginetest.Builder(t, old).Build()
	opts := scOptions()
	reader := enginetest.Builder(t, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "new-pv"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: old.Name}}).Build()
	_, err := storageclass.Delete(ctx, c, reader, old.Name, opts)
	var used *inuse.Error
	require.ErrorAs(t, err, &used)
	old = desiredSC()
	old.Finalizers = append(old.Finalizers, "foreign.example/finalizer")
	c = enginetest.Builder(t, old).Build()
	opts.UncachedReader = c
	desired := desiredSC()
	desired.Parameters["pool"] = "two"
	outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.WaitingForDeletion, outcome)
	got := &storagev1.StorageClass{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
	require.Equal(t, []string{"foreign.example/finalizer"}, got.Finalizers)
	require.Equal(t, "one", got.Parameters["pool"])
	outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.WaitingForDeletion, outcome)
}
func TestStorageClassReadAndWriteFailures(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("failure")
	for _, operation := range []string{"get", "create", "update", "list", "patch", "delete"} {
		t.Run(operation, func(t *testing.T) {
			var objects []client.Object
			if operation != "create" {
				objects = []client.Object{desiredSC()}
			}
			funcs := interceptor.Funcs{}
			switch operation {
			case "get":
				funcs.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return sentinel
				}
			case "create":
				funcs.Create = func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return sentinel }
			case "update":
				funcs.Update = func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return sentinel }
			case "list":
				funcs.List = func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return sentinel
				}
			case "patch":
				funcs.Patch = func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return sentinel
				}
			case "delete":
				funcs.Delete = func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return sentinel }
			}
			c := enginetest.Builder(t, objects...).WithInterceptorFuncs(funcs).Build()
			desired := desiredSC()
			desired.MountOptions = []string{"discard"}
			var err error
			if operation == "list" || operation == "patch" || operation == "delete" {
				_, err = storageclass.Delete(ctx, c, c, desired.Name, scOptions())
			} else {
				_, err = storageclass.Reconcile(ctx, c, desired, scOptions())
			}
			require.ErrorIs(t, err, sentinel)
		})
	}
}

func TestImmutableFieldsRecreateAndDefaultsConverge(t *testing.T) {
	for name, change := range map[string]func(*storagev1.StorageClass){
		"reclaim": func(sc *storagev1.StorageClass) {
			policy := corev1.PersistentVolumeReclaimRetain
			sc.ReclaimPolicy = &policy
		},
		"binding": func(sc *storagev1.StorageClass) {
			mode := storagev1.VolumeBindingWaitForFirstConsumer
			sc.VolumeBindingMode = &mode
		},
	} {
		t.Run(name, func(t *testing.T) {
			old := desiredSC()
			c := enginetest.Builder(t, old).Build()
			desired := desiredSC()
			change(desired)
			opts := scOptions()
			opts.UncachedReader = c
			outcome, err := storageclass.Reconcile(context.Background(), c, desired, opts)
			require.NoError(t, err)
			require.Equal(t, storageclass.Recreated, outcome)
		})
	}
	old := desiredSC()
	c := enginetest.Builder(t, old).Build()
	desired := old.DeepCopy()
	desired.ReclaimPolicy = nil
	desired.VolumeBindingMode = nil
	outcome, err := storageclass.Reconcile(context.Background(), c, desired, scOptions())
	require.NoError(t, err)
	require.Equal(t, storageclass.Unchanged, outcome)
}

func TestRecreateFailureAndAuthoritativeMetadata(t *testing.T) {
	ctx := context.Background()
	old := desiredSC()
	old.Labels["removed-from-cr"] = "old"
	old.Annotations = map[string]string{"storageclass.kubernetes.io/is-default-class": "true", "ours": "old", "obsolete": "value"}
	sentinel := errors.New("create unavailable")
	fail := true
	c := enginetest.Builder(t, old).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			require.Equal(t, []string{scOptions().Finalizer}, obj.GetFinalizers())
			if fail {
				require.Equal(t, "true", obj.GetAnnotations()["storageclass.kubernetes.io/is-default-class"])
				return sentinel
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	desired := desiredSC()
	desired.Parameters["pool"] = "two"
	desired.Annotations = map[string]string{"ours": "new"}
	opts := scOptions()
	opts.RemoveAnnotationKeys = []string{"obsolete"}
	opts.UncachedReader = c
	outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, storageclass.RecreateFailed, outcome)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(old), &storagev1.StorageClass{})))
	fail = false
	outcome, err = storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Created, outcome)
	got := &storagev1.StorageClass{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
	require.Equal(t, desired.Labels, got.Labels)
	require.Equal(t, desired.Annotations, got.Annotations)
}

func TestAuthoritativeLabelsAndAnnotationRemoval(t *testing.T) {
	ctx := context.Background()
	old := desiredSC()
	old.Labels["gone"] = "value"
	old.Annotations = map[string]string{"foreign": "keep", "obsolete": "drop"}
	c := enginetest.Builder(t, old).Build()
	opts := scOptions()
	opts.RemoveAnnotationKeys = []string{"obsolete"}
	outcome, err := storageclass.Reconcile(ctx, c, desiredSC(), opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Updated, outcome)
	got := &storagev1.StorageClass{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
	require.Equal(t, desiredSC().Labels, got.Labels)
	require.Equal(t, map[string]string{"foreign": "keep"}, got.Annotations)
	_, err = storageclass.Delete(ctx, c, nil, old.Name, opts)
	require.Error(t, err)
}

func TestRecreateKeepsDefaultAnnotationButNotForeignFinalizer(t *testing.T) {
	ctx := context.Background()
	old := desiredSC()
	old.Finalizers = append(old.Finalizers, "foreign.example/finalizer")
	old.Annotations = map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}
	c := enginetest.Builder(t, old).WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if err := c.Delete(ctx, obj, opts...); err != nil {
			return err
		}
		remaining := &storagev1.StorageClass{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), remaining); err != nil {
			return err
		}
		require.Equal(t, []string{"foreign.example/finalizer"}, remaining.Finalizers)
		remaining.Finalizers = nil
		return c.Update(ctx, remaining)
	}}).Build()
	desired := desiredSC()
	desired.Parameters["pool"] = "two"
	opts := scOptions()
	opts.UncachedReader = c
	outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, storageclass.Recreated, outcome)
	got := &storagev1.StorageClass{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), got))
	require.Equal(t, []string{scOptions().Finalizer}, got.Finalizers)
	require.Equal(t, "true", got.Annotations["storageclass.kubernetes.io/is-default-class"])
}

func TestTerminatingStorageClassReleasesOwnFinalizer(t *testing.T) {
	for _, foreignFinalizer := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign-finalizer=%t", foreignFinalizer), func(t *testing.T) {
			ctx := context.Background()
			desired := desiredSC()
			old := desired.DeepCopy()
			old.Annotations = map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}
			if foreignFinalizer {
				old.Finalizers = append(old.Finalizers, "foreign.example/finalizer")
			}
			c := enginetest.Builder(t, old).Build()
			require.NoError(t, c.Delete(ctx, old))
			outcome, err := storageclass.Reconcile(ctx, c, desired, scOptions())
			require.NoError(t, err)
			require.Equal(t, storageclass.WaitingForDeletion, outcome)
			got := &storagev1.StorageClass{}
			key := client.ObjectKeyFromObject(desired)
			if foreignFinalizer {
				require.NoError(t, c.Get(ctx, key, got))
				require.Equal(t, []string{"foreign.example/finalizer"}, got.Finalizers)
				require.Equal(t, old.Annotations, got.Annotations)
				outcome, err = storageclass.Reconcile(ctx, c, desired, scOptions())
				require.NoError(t, err)
				require.Equal(t, storageclass.WaitingForDeletion, outcome)
				got.Finalizers = nil
				require.NoError(t, c.Update(ctx, got))
			}
			require.True(t, apierrors.IsNotFound(c.Get(ctx, key, got)))
			outcome, err = storageclass.Reconcile(ctx, c, desired, scOptions())
			require.NoError(t, err)
			require.Equal(t, storageclass.Created, outcome)
			require.NoError(t, c.Get(ctx, key, got))
			require.Equal(t, []string{scOptions().Finalizer}, got.Finalizers)
			require.Empty(t, got.Annotations, "foreign annotations cannot survive recreation across passes")
		})
	}
}

func TestTerminatingStorageClassFinalizerFailureAndOwnership(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign=%t", foreign), func(t *testing.T) {
			ctx := context.Background()
			old := desiredSC()
			if foreign {
				old.Labels[storageclass.ManagedByLabel] = "other"
			}
			failure := errors.New("finalizer patch failed")
			patches := 0
			c := enginetest.Builder(t, old).WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				patches++
				return failure
			}}).Build()
			require.NoError(t, c.Delete(ctx, old))
			outcome, err := storageclass.Reconcile(ctx, c, desiredSC(), scOptions())
			if foreign {
				var ownership *storageclass.ForeignError
				require.ErrorAs(t, err, &ownership)
				require.Zero(t, patches)
			} else {
				require.ErrorIs(t, err, failure)
				require.Equal(t, storageclass.WaitingForDeletion, outcome)
				require.Equal(t, 1, patches)
			}
		})
	}
}

func TestLegacyStorageClassDriverAndUsageGuards(t *testing.T) {
	ctx := context.Background()
	opts := scOptions()
	opts.LegacyManagedBy = []string{"d8-hpe-storage-class-controller"}
	old := desiredSC()
	old.Labels[storageclass.ManagedByLabel] = opts.LegacyManagedBy[0]
	old.Provisioner = "foreign"
	c := enginetest.Builder(t, old).Build()
	_, err := storageclass.Reconcile(ctx, c, desiredSC(), opts)
	var foreign *storageclass.ForeignError
	require.ErrorAs(t, err, &foreign)
	for _, phase := range []corev1.PersistentVolumePhase{corev1.VolumeBound, corev1.VolumeAvailable, corev1.VolumeReleased, corev1.VolumeFailed} {
		t.Run(string(phase), func(t *testing.T) {
			old := desiredSC()
			old.Labels[storageclass.ManagedByLabel] = opts.LegacyManagedBy[0]
			pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "volume"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: old.Name, PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain}, Status: corev1.PersistentVolumeStatus{Phase: phase}}
			c := enginetest.Builder(t, old, pv).Build()
			outcome, err := storageclass.Delete(ctx, c, c, old.Name, opts)
			if phase == corev1.VolumeReleased || phase == corev1.VolumeFailed {
				require.NoError(t, err)
				require.Equal(t, storageclass.Deleted, outcome)
			} else {
				require.True(t, inuse.IsInUse(err))
				got := &storagev1.StorageClass{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
				require.Equal(t, old.Finalizers, got.Finalizers)
				require.Equal(t, old.Labels, got.Labels)
			}
			gotPV := &corev1.PersistentVolume{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pv), gotPV))
		})
	}
}

func TestRecreateChecksUncachedUsageBeforeDeleting(t *testing.T) {
	ctx := context.Background()
	old := desiredSC()
	c := enginetest.Builder(t, old).Build()
	desired := desiredSC()
	desired.Parameters["pool"] = "two"
	opts := scOptions()
	_, err := storageclass.Reconcile(ctx, c, desired, opts)
	require.ErrorContains(t, err, "uncached cluster-wide reader is required")

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "new-volume"},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: old.Name,
		},
	}
	opts.UncachedReader = enginetest.Builder(t, pv).Build()
	outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
	require.Empty(t, outcome)
	require.True(t, inuse.IsInUse(err))
	got := &storagev1.StorageClass{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
	require.Equal(t, "one", got.Parameters["pool"])
	require.True(t, got.DeletionTimestamp.IsZero())
}
