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

package enginetest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/internal/managed"
	"github.com/deckhouse/sds-common-lib/inuse"
)

func TestDeleteConfirmsCachedNotFound(t *testing.T) {
	for _, tc := range ownershipCases() {
		for _, scenario := range []string{"owned", "legacy", "foreign", "unlabelled", "in-use", "absent", "live-error", "cache-error", "foreign-finalizer", "verification-error"} {
			if tc.name == "VolumeSnapshotClass" && scenario == "in-use" {
				continue
			}
			t.Run(tc.name+"/"+scenario, func(t *testing.T) {
				ctx := context.Background()
				old := tc.desired.DeepCopyObject().(client.Object)
				old.SetUID("live-object")
				key := client.ObjectKeyFromObject(old)
				switch scenario {
				case "legacy":
					old.SetLabels(map[string]string{managed.Label: "legacy"})
				case "foreign":
					old.SetLabels(map[string]string{managed.Label: "other"})
				case "unlabelled":
					old.SetLabels(nil)
				case "foreign-finalizer":
					old.SetFinalizers(append(old.GetFinalizers(), "foreign.example/finalizer"))
				}
				var objects []client.Object
				if scenario != "absent" {
					objects = append(objects, old)
				}
				if scenario == "in-use" {
					objects = append(objects, &corev1.PersistentVolume{
						ObjectMeta: metav1.ObjectMeta{Name: "dependent"},
						Spec:       corev1.PersistentVolumeSpec{StorageClassName: key.Name, PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver", NodeStageSecretRef: &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace}}}},
					})
				}
				live := enginetest.Builder(t, objects...).Build()
				before := old.DeepCopyObject().(client.Object)
				if scenario != "absent" {
					require.NoError(t, live.Get(ctx, key, before))
				}
				missing := apierrors.NewNotFound(schema.GroupResource{Resource: tc.name}, key.Name)
				failure := errors.New("read unavailable")
				cachedReads, liveReads, writes, deletes := 0, 0, 0, 0
				cached := interceptor.NewClient(live, interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						cachedReads++
						if scenario == "cache-error" {
							return failure
						}
						return missing
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						writes++
						require.Equal(t, before.GetUID(), obj.GetUID())
						require.Equal(t, before.GetResourceVersion(), obj.GetResourceVersion())
						return c.Patch(ctx, obj, patch, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						writes++
						deletes++
						require.Equal(t, before.GetUID(), obj.GetUID())
						require.NotEmpty(t, obj.GetResourceVersion())
						return c.Delete(ctx, obj, opts...)
					},
				})
				reader := interceptor.NewClient(live, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, requested client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						liveReads++
						require.Equal(t, key, requested)
						if scenario == "live-error" || (scenario == "verification-error" && liveReads > 1) {
							return failure
						}
						return c.Get(ctx, requested, obj, opts...)
					},
				})
				outcome, err := tc.delete(ctx, cached, reader, []string{"legacy"})
				require.Equal(t, 1, cachedReads)
				expectedLiveReads := 1
				switch scenario {
				case "owned", "legacy":
					require.NoError(t, err)
					require.Equal(t, managed.Deleted, outcome)
					require.Equal(t, 1, deletes)
					require.True(t, apierrors.IsNotFound(live.Get(ctx, key, old)), "object must actually be gone")
					expectedLiveReads = 2
				case "foreign", "unlabelled":
					require.NoError(t, err)
					require.Equal(t, managed.NotOwned, outcome)
				case "in-use":
					require.True(t, inuse.IsInUse(err))
					require.Empty(t, outcome)
				case "absent":
					require.NoError(t, err)
					require.Equal(t, managed.Deleted, outcome)
				case "cache-error":
					require.ErrorIs(t, err, failure)
					require.Empty(t, outcome)
					expectedLiveReads = 0
				case "live-error":
					require.ErrorIs(t, err, failure)
					require.Empty(t, outcome)
				case "foreign-finalizer":
					require.NoError(t, err)
					require.Equal(t, managed.WaitingForDeletion, outcome)
					require.Equal(t, 1, deletes)
					require.NoError(t, live.Get(ctx, key, old))
					require.False(t, old.GetDeletionTimestamp().IsZero())
					require.Equal(t, []string{"foreign.example/finalizer"}, old.GetFinalizers())
					expectedLiveReads = 2
				case "verification-error":
					require.ErrorIs(t, err, failure)
					require.Empty(t, outcome)
					require.Equal(t, 1, deletes)
					expectedLiveReads = 2
				}
				require.Equal(t, expectedLiveReads, liveReads)
				if expectedLiveReads < 2 {
					require.Zero(t, writes)
					if scenario != "absent" {
						require.NoError(t, live.Get(ctx, key, old))
						require.Equal(t, before, old)
					}
				}
			})
		}
	}
}

func TestDeleteRequiresUncachedReader(t *testing.T) {
	for _, tc := range ownershipCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				t.Fatal("missing reader must fail before object access")
				return nil
			}}).Build()
			outcome, err := tc.delete(context.Background(), c, nil, nil)
			require.ErrorContains(t, err, "uncached")
			require.Empty(t, outcome)
		})
	}
}
