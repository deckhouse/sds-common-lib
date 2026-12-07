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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/backendsecret"
	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/internal/managed"
	"github.com/deckhouse/sds-common-lib/snapshotclass"
	"github.com/deckhouse/sds-common-lib/storageclass"
)

func TestCreateSanitizesMetadataAndRetriesAlreadyExists(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"StorageClass", "Secret", "VolumeSnapshotClass"} {
		for _, race := range []bool{false, true} {
			t.Run(kind+map[bool]string{true: "/race", false: "/create"}[race], func(t *testing.T) {
				calls := 0
				c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					calls++
					require.Empty(t, obj.GetUID())
					require.Empty(t, obj.GetResourceVersion())
					require.Zero(t, obj.GetGeneration())
					require.True(t, obj.GetCreationTimestamp().Time.IsZero())
					require.Nil(t, obj.GetDeletionTimestamp())
					require.Nil(t, obj.GetDeletionGracePeriodSeconds())
					require.Empty(t, obj.GetManagedFields())
					require.Equal(t, "keep", obj.GetAnnotations()["desired"])
					if race {
						return apierrors.NewAlreadyExists(schema.GroupResource{Resource: kind}, obj.GetName())
					}
					return nil
				}}).Build()
				dirty := func(obj client.Object) {
					obj.SetUID("old")
					obj.SetResourceVersion("123")
					obj.SetGeneration(7)
					obj.SetCreationTimestamp(metav1.NewTime(time.Now()))
					now := metav1.Now()
					obj.SetDeletionTimestamp(&now)
					grace := int64(1)
					obj.SetDeletionGracePeriodSeconds(&grace)
					obj.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "old"}})
					obj.SetAnnotations(map[string]string{"desired": "keep"})
				}
				var outcome managed.Outcome
				var err error
				switch kind {
				case "StorageClass":
					obj := storageclass.Build(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "class"}}, storageclass.Spec{Provisioner: "driver"}, storageclass.BuildOptions{ManagedBy: "module"})
					dirty(obj)
					before := obj.DeepCopy()
					outcome, err = storageclass.Reconcile(ctx, c, obj, storageclass.Options{ManagedBy: "module"})
					require.Equal(t, before, obj)
				case "Secret":
					obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns"}}
					dirty(obj)
					before := obj.DeepCopy()
					outcome, err = backendsecret.Reconcile(ctx, c, c, obj, backendsecret.Options{ManagedBy: "module", Drivers: []string{"driver"}})
					require.Equal(t, before, obj)
				case "VolumeSnapshotClass":
					obj := snapshotclass.Build("snapshot", snapshotclass.Spec{Driver: "driver"}, snapshotclass.Options{ManagedBy: "module"})
					dirty(obj)
					before := obj.DeepCopy()
					outcome, err = snapshotclass.Reconcile(ctx, c, obj, snapshotclass.Options{ManagedBy: "module"})
					require.Equal(t, before, obj)
				}
				require.NoError(t, err)
				require.Equal(t, 1, calls)
				if race {
					require.Equal(t, managed.AlreadyExists, outcome)
					require.Equal(t, "WaitingForDependency", outcome.Reason())
				} else {
					require.Equal(t, managed.Created, outcome)
				}
			})
		}
	}
}
