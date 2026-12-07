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

package backendsecret_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/backendsecret"
	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/inuse"
)

func options() backendsecret.Options {
	return backendsecret.Options{ManagedBy: "module", Finalizer: "module.example/finalizer", Drivers: []string{"driver"}}
}
func desiredSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "backend", Labels: map[string]string{"module": "label"}}, Data: map[string][]byte{"key": []byte("old")}, StringData: map[string]string{"key": "value"}}
}
func TestSecretLifecycleAndStringDataNoOp(t *testing.T) {
	ctx := context.Background()
	c := enginetest.Builder(t).Build()
	desired := desiredSecret()
	before := desired.DeepCopy()
	opts := options()
	outcome, err := backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Created, outcome)
	require.Equal(t, before, desired)
	got := &corev1.Secret{}
	key := client.ObjectKeyFromObject(desired)
	require.NoError(t, c.Get(ctx, key, got))
	require.Equal(t, []byte("value"), got.Data["key"])
	require.Nil(t, got.StringData)
	rv := got.ResourceVersion
	for range 2 {
		outcome, err = backendsecret.Reconcile(ctx, c, c, desired, opts)
		require.NoError(t, err)
		require.Equal(t, backendsecret.Unchanged, outcome)
	}
	require.NoError(t, c.Get(ctx, key, got))
	require.Equal(t, rv, got.ResourceVersion)
	got.Labels["foreign"] = "label"
	got.Annotations = map[string]string{"foreign": "annotation", "obsolete": "value"}
	require.NoError(t, c.Update(ctx, got))
	desired.Data = nil
	desired.StringData = map[string]string{"new": "data"}
	desired.Annotations = map[string]string{"ours": "annotation"}
	opts.RemoveAnnotationKeys = []string{"obsolete"}
	outcome, err = backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Updated, outcome)
	require.NoError(t, c.Get(ctx, key, got))
	require.Equal(t, map[string][]byte{"new": []byte("data")}, got.Data)
	require.Equal(t, "label", got.Labels["foreign"])
	require.Equal(t, map[string]string{"foreign": "annotation", "ours": "annotation"}, got.Annotations)
	for range 2 {
		outcome, err = backendsecret.Delete(ctx, c, c, key, opts)
		require.NoError(t, err)
		require.Equal(t, backendsecret.Deleted, outcome)
	}
}
func TestSecretForeignAndUncachedUsage(t *testing.T) {
	ctx := context.Background()
	desired := desiredSecret()
	key := client.ObjectKeyFromObject(desired)
	foreign := desired.DeepCopy()
	foreign.Labels = map[string]string{"storage.deckhouse.io/managed-by": "other"}
	c := enginetest.Builder(t, foreign).Build()
	_, err := backendsecret.Reconcile(ctx, c, c, desired, options())
	var ownership *backendsecret.ForeignError
	require.ErrorAs(t, err, &ownership)
	notOwned, err := backendsecret.Delete(ctx, c, c, key, options())
	require.NoError(t, err)
	require.Equal(t, backendsecret.NotOwned, notOwned)
	c = enginetest.Builder(t).Build()
	_, err = backendsecret.Reconcile(ctx, c, c, desired, options())
	require.NoError(t, err)
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "fresh-pv"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver", NodeStageSecretRef: &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace}}}}}
	live := enginetest.Builder(t, pv).Build()
	_, err = backendsecret.Delete(ctx, c, live, key, options())
	var used *inuse.Error
	require.ErrorAs(t, err, &used)
	require.Equal(t, []string{"fresh-pv"}, used.Usage.PersistentVolumes.Names)
	got := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, key, got))
	require.Equal(t, []string{options().Finalizer}, got.Finalizers)
	require.True(t, got.DeletionTimestamp.IsZero())
	_, err = backendsecret.Delete(ctx, c, nil, key, options())
	require.Error(t, err)
	opts := options()
	opts.Drivers = nil
	_, err = backendsecret.Delete(ctx, c, c, key, opts)
	var configuration *inuse.ConfigurationError
	require.ErrorAs(t, err, &configuration)
	opts.SkipUsageCheck = true
	_, err = backendsecret.Delete(ctx, c, nil, key, opts)
	require.ErrorAs(t, err, &configuration)
	outcome, err := backendsecret.Delete(ctx, c, c, key, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Deleted, outcome)
}
func TestSecretOptionalFinalizerAndFailure(t *testing.T) {
	ctx := context.Background()
	opts := options()
	opts.Finalizer = ""
	c := enginetest.Builder(t).Build()
	desired := desiredSecret()
	_, err := backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	got := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), got))
	require.Empty(t, got.Finalizers)
	sentinel := errors.New("list denied")
	reader := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return sentinel
	}}).Build()
	_, err = backendsecret.Delete(ctx, c, reader, client.ObjectKeyFromObject(desired), opts)
	require.ErrorIs(t, err, sentinel)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), got))
}

func TestSnapshotContentAloneBlocksSecretDeletion(t *testing.T) {
	ctx := context.Background()
	desired := desiredSecret()
	c := enginetest.Builder(t).Build()
	_, err := backendsecret.Reconcile(ctx, c, c, desired, options())
	require.NoError(t, err)
	content := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshotContent",
		"metadata": map[string]interface{}{"name": "snapshot", "annotations": map[string]interface{}{inuse.SnapshotSecretName: desired.Name, inuse.SnapshotSecretNamespace: desired.Namespace}},
		"spec":     map[string]interface{}{"driver": "driver", "deletionPolicy": "Delete"},
	}}
	reader := enginetest.Builder(t, content).Build()
	_, err = backendsecret.Delete(ctx, c, reader, client.ObjectKeyFromObject(desired), options())
	var used *inuse.Error
	require.ErrorAs(t, err, &used)
	require.Equal(t, 1, used.Usage.VolumeSnapshotContents.Count)
	require.Equal(t, 0, used.Usage.PersistentVolumes.Count)
	require.Equal(t, "InUse", used.Reason())
	require.Contains(t, used.Error(), "snapshot")
}

func TestSecretTerminatingAndMetadataOnly(t *testing.T) {
	ctx := context.Background()
	c := enginetest.Builder(t).Build()
	desired := desiredSecret()
	opts := options()
	_, err := backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	desired.Labels["module"] = "changed"
	outcome, err := backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Updated, outcome)
	got := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), got))
	got.Finalizers = append(got.Finalizers, "foreign.example/finalizer")
	require.NoError(t, c.Update(ctx, got))
	outcome, err = backendsecret.Delete(ctx, c, c, client.ObjectKeyFromObject(desired), opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.WaitingForDeletion, outcome)
	outcome, err = backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.WaitingForDeletion, outcome)
}

func TestSecretRejectsTypeAndImmutableDataChanges(t *testing.T) {
	ctx := context.Background()
	for _, field := range []string{"type", "data"} {
		t.Run(field, func(t *testing.T) {
			c := enginetest.Builder(t).Build()
			desired := desiredSecret()
			if field == "data" {
				immutable := true
				desired.Immutable = &immutable
			}
			_, err := backendsecret.Reconcile(ctx, c, c, desired, options())
			require.NoError(t, err)
			if field == "type" {
				desired.Type = corev1.SecretTypeTLS
			} else {
				desired.StringData["key"] = "new-credential"
			}
			_, err = backendsecret.Reconcile(ctx, c, c, desired, options())
			var mutation *backendsecret.MutationError
			require.ErrorAs(t, err, &mutation)
			require.NotContains(t, err.Error(), "new-credential")
			require.Equal(t, "ReconcileFailed", mutation.Reason())
		})
	}
}

func TestTerminatingSecretStaysCurrentUntilUsersAreGone(t *testing.T) {
	ctx := context.Background()
	desired := desiredSecret()
	c := enginetest.Builder(t).Build()
	opts := options()
	_, err := backendsecret.Reconcile(ctx, c, c, desired, opts)
	require.NoError(t, err)
	key := client.ObjectKeyFromObject(desired)
	got := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, key, got))
	got.Labels["obsolete"] = "drop"
	got.Labels["foreign"] = "keep"
	got.Annotations = map[string]string{"obsolete": "drop", "foreign": "keep"}
	require.NoError(t, c.Update(ctx, got))
	require.NoError(t, c.Delete(ctx, got))
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "live-pv"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver", NodeStageSecretRef: &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace}}}}}
	live := enginetest.Builder(t, pv).Build()
	desired.StringData["key"] = "rotated"
	desired.Labels["module"] = "new"
	desired.Annotations = map[string]string{"ours": "new"}
	opts.RemoveLabelKeys = []string{"obsolete"}
	opts.RemoveAnnotationKeys = []string{"obsolete"}
	outcome, err := backendsecret.Reconcile(ctx, c, live, desired, opts)
	require.Equal(t, backendsecret.WaitingForDeletion, outcome)
	var used *inuse.Error
	require.ErrorAs(t, err, &used)
	require.NoError(t, c.Get(ctx, key, got))
	require.Equal(t, []byte("rotated"), got.Data["key"])
	require.Equal(t, "new", got.Labels["module"])
	require.Equal(t, "keep", got.Labels["foreign"])
	require.NotContains(t, got.Labels, "obsolete")
	require.NotContains(t, got.Annotations, "obsolete")
	require.Equal(t, "keep", got.Annotations["foreign"])
	require.Contains(t, got.Finalizers, opts.Finalizer)
	require.NoError(t, live.Delete(ctx, pv))
	outcome, err = backendsecret.Reconcile(ctx, c, live, desired, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.WaitingForDeletion, outcome)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, got)))
	outcome, err = backendsecret.Reconcile(ctx, c, live, desired, opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Created, outcome)
}

func TestReconcileValidatesUsageConfigurationBeforeReads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		drivers []string
		reader  bool
	}{
		{"empty-drivers", nil, true},
		{"empty-driver-name", []string{""}, true},
		{"missing-reader", []string{"driver"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				t.Fatal("invalid configuration must fail before reading or creating a Secret")
				return nil
			}}).Build()
			var reader client.Reader
			if tc.reader {
				reader = c
			}
			opts := options()
			opts.Drivers = tc.drivers
			outcome, err := backendsecret.Reconcile(context.Background(), c, reader, desiredSecret(), opts)
			var configuration *inuse.ConfigurationError
			require.ErrorAs(t, err, &configuration)
			require.Empty(t, outcome)
		})
	}
	ctx := context.Background()
	c := enginetest.Builder(t).Build()
	opts := options()
	opts.Drivers = nil
	opts.SkipUsageCheck = true
	outcome, err := backendsecret.Reconcile(ctx, c, nil, desiredSecret(), opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Created, outcome)
	outcome, err = backendsecret.Reconcile(ctx, c, nil, desiredSecret(), opts)
	require.NoError(t, err)
	require.Equal(t, backendsecret.Unchanged, outcome)
}

func TestTerminatingSecretUpdateRaces(t *testing.T) {
	resource := schema.GroupResource{Resource: "secrets"}
	for _, failure := range []error{
		apierrors.NewNotFound(resource, "secret"),
		apierrors.NewConflict(resource, "secret", errors.New("stale cache")),
		apierrors.NewForbidden(resource, "secret", errors.New("denied")),
	} {
		for _, terminating := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/terminating=%t", apierrors.ReasonForError(failure), terminating), func(t *testing.T) {
				ctx := context.Background()
				c := enginetest.Builder(t).Build()
				desired := desiredSecret()
				_, err := backendsecret.Reconcile(ctx, c, c, desired, options())
				require.NoError(t, err)
				if terminating {
					require.NoError(t, c.Delete(ctx, desired))
				}
				desired.StringData["key"] = "updated"
				updates := 0
				wrapped := interceptor.NewClient(c, interceptor.Funcs{
					Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
						updates++
						return failure
					},
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						t.Fatal("failed update must not proceed to usage checks")
						return nil
					},
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						t.Fatal("failed update must not release finalizer")
						return nil
					},
				})
				outcome, err := backendsecret.Reconcile(ctx, wrapped, wrapped, desired, options())
				require.Equal(t, 1, updates)
				if terminating && !apierrors.IsForbidden(failure) {
					require.NoError(t, err)
					require.Equal(t, backendsecret.WaitingForDeletion, outcome)
				} else {
					require.ErrorIs(t, err, failure)
				}
			})
		}
	}
}

func TestLegacySecretDeletionStillChecksUsage(t *testing.T) {
	ctx := context.Background()
	opts := options()
	opts.LegacyManagedBy = []string{"legacy"}
	old := desiredSecret()
	old.Labels["storage.deckhouse.io/managed-by"] = "legacy"
	old.Finalizers = []string{opts.Finalizer}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "volume"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver", NodeStageSecretRef: &corev1.SecretReference{Name: old.Name, Namespace: old.Namespace}}}}}
	c := enginetest.Builder(t, old, pv).Build()
	_, err := backendsecret.Delete(ctx, c, c, client.ObjectKeyFromObject(old), opts)
	require.True(t, inuse.IsInUse(err))
	got := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
	require.Equal(t, old.Labels, got.Labels)
	require.Equal(t, old.Finalizers, got.Finalizers)
}
