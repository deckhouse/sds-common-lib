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
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/storageclass"
	"github.com/deckhouse/sds-common-lib/utils"
)

func TestAPIServerStorageClassFields(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the real apiserver test")
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, storagev1.AddToScheme(scheme))
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := context.Background()
	opts := storageclass.Options{ManagedBy: "test", Finalizer: "test.example/finalizer"}
	opts.UncachedReader = c
	base := func(name string) *storagev1.StorageClass {
		return storageclass.Build(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, storageclass.Spec{Provisioner: "test.example", Parameters: map[string]string{"pool": "one"}}, storageclass.BuildOptions{ManagedBy: opts.ManagedBy, Finalizer: opts.Finalizer})
	}
	cases := []struct {
		name      string
		immutable bool
		change    func(*storagev1.StorageClass)
	}{
		{"provisioner", true, func(sc *storagev1.StorageClass) { sc.Provisioner = "other.example" }},
		{"parameters", true, func(sc *storagev1.StorageClass) { sc.Parameters["pool"] = "two" }},
		{"reclaim-policy", true, func(sc *storagev1.StorageClass) { sc.ReclaimPolicy = utils.Ptr(corev1.PersistentVolumeReclaimRetain) }},
		{"binding-mode", true, func(sc *storagev1.StorageClass) {
			sc.VolumeBindingMode = utils.Ptr(storagev1.VolumeBindingWaitForFirstConsumer)
		}},
		{"expansion", false, func(sc *storagev1.StorageClass) { sc.AllowVolumeExpansion = utils.Ptr(true) }},
		{"mount-options", false, func(sc *storagev1.StorageClass) { sc.MountOptions = []string{"discard"} }},
		{"topologies", false, func(sc *storagev1.StorageClass) {
			sc.AllowedTopologies = []corev1.TopologySelectorTerm{{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: "topology.example/zone", Values: []string{"a"}}}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := base(tc.name)
			require.NoError(t, c.Create(ctx, sc))
			uid := sc.UID
			want := sc.DeepCopy()
			tc.change(want)
			err := c.Update(ctx, want)
			if tc.immutable {
				require.True(t, apierrors.IsInvalid(err), "expected immutable rejection, got %v", err)
			} else {
				require.NoError(t, err)
			}
			t.Logf("%s immutable=%t", tc.name, tc.immutable)
			if tc.name == "provisioner" {
				_, err = storageclass.Reconcile(ctx, c, want, opts)
				var foreign *storageclass.ForeignError
				require.ErrorAs(t, err, &foreign)
				return
			}
			if !tc.immutable {
				// Restore the original field through the engine, verifying an in-place update.
				want = sc.DeepCopy()
			}
			outcome, err := storageclass.Reconcile(ctx, c, want, opts)
			require.NoError(t, err)
			got := &storagev1.StorageClass{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sc), got))
			if tc.immutable {
				require.Equal(t, storageclass.Recreated, outcome)
				require.NotEqual(t, uid, got.UID)
			} else {
				require.Equal(t, storageclass.Updated, outcome)
				require.Equal(t, uid, got.UID)
			}
			outcome, err = storageclass.Reconcile(ctx, c, want, opts)
			require.NoError(t, err)
			require.Equal(t, storageclass.Unchanged, outcome)
		})
	}
	t.Run("metadata-through-engine", func(t *testing.T) {
		original := base("metadata-engine")
		_, err := storageclass.Reconcile(ctx, c, original, opts)
		require.NoError(t, err)
		got := &storagev1.StorageClass{}
		key := client.ObjectKeyFromObject(original)
		require.NoError(t, c.Get(ctx, key, got))
		uid := got.UID
		desired := original.DeepCopy()
		desired.Labels["extra"] = "label"
		desired.Annotations = map[string]string{"extra": "annotation"}
		outcome, err := storageclass.Reconcile(ctx, c, desired, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Updated, outcome)
		require.NoError(t, c.Get(ctx, key, got))
		require.Equal(t, uid, got.UID)
		require.Equal(t, "label", got.Labels["extra"])
		require.Equal(t, "annotation", got.Annotations["extra"])
		outcome, err = storageclass.Reconcile(ctx, c, original, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Updated, outcome)
		require.NoError(t, c.Get(ctx, key, got))
		require.Equal(t, uid, got.UID)
		require.NotContains(t, got.Labels, "extra")
		require.Equal(t, "annotation", got.Annotations["extra"])
		remove := opts
		remove.RemoveAnnotationKeys = []string{"extra"}
		outcome, err = storageclass.Reconcile(ctx, c, original, remove)
		require.NoError(t, err)
		require.Equal(t, storageclass.Updated, outcome)
		require.NoError(t, c.Get(ctx, key, got))
		require.Equal(t, uid, got.UID)
		require.NotContains(t, got.Annotations, "extra")
	})
	t.Run("recreate-default-annotation-and-finalizers", func(t *testing.T) {
		original := base("default-recreate")
		original.Annotations = map[string]string{"storageclass.kubernetes.io/is-default-class": "true", "ours": "old"}
		original.Finalizers = append(original.Finalizers, "foreign.example/finalizer")
		require.NoError(t, c.Create(ctx, original))
		uid := original.UID
		desired := base(original.Name)
		desired.Parameters["pool"] = "two"
		desired.Annotations = map[string]string{"ours": "new"}
		// Emulate the foreign finalizer's controller after the real Delete request.
		wrapped := interceptor.NewClient(c, interceptor.Funcs{Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, options ...client.DeleteOption) error {
			if err := cl.Delete(ctx, obj, options...); err != nil {
				return err
			}
			terminating := &storagev1.StorageClass{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), terminating); err != nil {
				return err
			}
			require.False(t, terminating.DeletionTimestamp.IsZero())
			require.Equal(t, []string{"foreign.example/finalizer"}, terminating.Finalizers)
			terminating.Finalizers = nil
			return cl.Update(ctx, terminating)
		}})
		outcome, err := storageclass.Reconcile(ctx, wrapped, desired, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Recreated, outcome)
		got := &storagev1.StorageClass{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), got))
		require.NotEqual(t, uid, got.UID)
		require.Equal(t, []string{opts.Finalizer}, got.Finalizers)
		require.Equal(t, "true", got.Annotations["storageclass.kubernetes.io/is-default-class"])
		require.Equal(t, "new", got.Annotations["ours"])
	})
	t.Run("legacy-ownership-adoption-and-delete", func(t *testing.T) {
		legacyOpts := opts
		legacyOpts.LegacyManagedBy = []string{"d8-hpe-storage-class-controller"}
		original := base("legacy-adoption")
		original.Labels[storageclass.ManagedByLabel] = legacyOpts.LegacyManagedBy[0]
		original.Labels["obsolete"] = "label"
		original.Annotations = map[string]string{"foreign": "keep"}
		require.NoError(t, c.Create(ctx, original))
		uid := original.UID
		desired := base(original.Name)
		outcome, err := storageclass.Reconcile(ctx, c, desired, legacyOpts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Updated, outcome)
		got := &storagev1.StorageClass{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), got))
		require.Equal(t, uid, got.UID)
		require.Equal(t, desired.Labels, got.Labels)
		require.Equal(t, original.Annotations, got.Annotations)
		outcome, err = storageclass.Reconcile(ctx, c, desired, legacyOpts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Unchanged, outcome)
		outcome, err = storageclass.Delete(ctx, c, c, original.Name, legacyOpts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Deleted, outcome)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(original), got)))

		original = base("legacy-direct-delete")
		original.Labels[storageclass.ManagedByLabel] = legacyOpts.LegacyManagedBy[0]
		require.NoError(t, c.Create(ctx, original))
		outcome, err = storageclass.Delete(ctx, c, c, original.Name, legacyOpts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Deleted, outcome)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(original), got)))
	})
	t.Run("foreign-delete-is-not-owned", func(t *testing.T) {
		for _, owner := range []string{"", "foreign"} {
			original := base("foreign-delete-" + owner + "class")
			if owner == "" {
				original.Labels = nil
			} else {
				original.Labels[storageclass.ManagedByLabel] = owner
			}
			original.Annotations = map[string]string{"foreign": "keep"}
			original.Finalizers = append(original.Finalizers, "foreign.example/finalizer")
			require.NoError(t, c.Create(ctx, original))
			_, err := storageclass.Reconcile(ctx, c, base(original.Name), opts)
			var foreign *storageclass.ForeignError
			require.ErrorAs(t, err, &foreign)
			outcome, err := storageclass.Delete(ctx, c, c, original.Name, opts)
			require.NoError(t, err)
			require.Equal(t, storageclass.NotOwned, outcome)
			got := &storagev1.StorageClass{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), got))
			require.Equal(t, original, got)
		}
	})
	t.Run("retained-volume-class-deletion", func(t *testing.T) {
		original := base("retained-volume-class")
		require.NoError(t, c.Create(ctx, original))
		volume := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "retained-volume"},
			Spec: corev1.PersistentVolumeSpec{
				StorageClassName:              original.Name,
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
				AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				PersistentVolumeSource:        corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "test.example", VolumeHandle: "retained"}},
			},
		}
		require.NoError(t, c.Create(ctx, volume))
		volume.Status.Phase = corev1.VolumeBound
		require.NoError(t, c.Status().Update(ctx, volume))
		_, err := storageclass.Delete(ctx, c, c, original.Name, opts)
		require.True(t, inuse.IsInUse(err))
		got := &storagev1.StorageClass{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), got))
		require.Equal(t, original.Finalizers, got.Finalizers)
		volume.Status.Phase = corev1.VolumeReleased
		require.NoError(t, c.Status().Update(ctx, volume))
		outcome, err := storageclass.Delete(ctx, c, c, original.Name, opts)
		require.NoError(t, err)
		require.Equal(t, storageclass.Deleted, outcome)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(original), got)))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(volume), &corev1.PersistentVolume{}))
	})

}
