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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/backendsecret"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/internal/managed"
	"github.com/deckhouse/sds-common-lib/snapshotclass"
	"github.com/deckhouse/sds-common-lib/storageclass"
)

type ownershipCase struct {
	name                string
	desired             client.Object
	reconcile           func(context.Context, client.Client, []string) (managed.Outcome, error)
	delete              func(context.Context, client.Client, client.Reader, []string) (managed.Outcome, error)
	authoritativeLabels bool
}

func ownershipCases() []ownershipCase {
	sc := storageclass.Build(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "class"}}, storageclass.Spec{Provisioner: "driver"}, storageclass.BuildOptions{ManagedBy: "module", Finalizer: "module.example/finalizer"})
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns", Labels: map[string]string{managed.Label: "module"}, Finalizers: []string{"module.example/finalizer"}}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"key": []byte("value")}}
	snapshot := snapshotclass.Build("snapshot", snapshotclass.Spec{Driver: "driver"}, snapshotclass.Options{ManagedBy: "module"})
	return []ownershipCase{
		{name: "StorageClass", desired: sc, authoritativeLabels: true,
			reconcile: func(ctx context.Context, c client.Client, legacy []string) (managed.Outcome, error) {
				return storageclass.Reconcile(ctx, c, sc, storageclass.Options{ManagedBy: "module", LegacyManagedBy: legacy, Finalizer: "module.example/finalizer"})
			},
			delete: func(ctx context.Context, c client.Client, reader client.Reader, legacy []string) (managed.Outcome, error) {
				return storageclass.Delete(ctx, c, reader, sc.Name, storageclass.Options{ManagedBy: "module", LegacyManagedBy: legacy, Finalizer: "module.example/finalizer"})
			}},
		{name: "Secret", desired: secret,
			reconcile: func(ctx context.Context, c client.Client, legacy []string) (managed.Outcome, error) {
				return backendsecret.Reconcile(ctx, c, c, secret, backendsecret.Options{ManagedBy: "module", LegacyManagedBy: legacy, Finalizer: "module.example/finalizer", Drivers: []string{"driver"}})
			},
			delete: func(ctx context.Context, c client.Client, reader client.Reader, legacy []string) (managed.Outcome, error) {
				return backendsecret.Delete(ctx, c, reader, client.ObjectKeyFromObject(secret), backendsecret.Options{ManagedBy: "module", LegacyManagedBy: legacy, Finalizer: "module.example/finalizer", Drivers: []string{"driver"}})
			}},
		{name: "VolumeSnapshotClass", desired: snapshot,
			reconcile: func(ctx context.Context, c client.Client, legacy []string) (managed.Outcome, error) {
				return snapshotclass.Reconcile(ctx, c, snapshot, snapshotclass.Options{ManagedBy: "module", LegacyManagedBy: legacy})
			},
			delete: func(ctx context.Context, c client.Client, reader client.Reader, legacy []string) (managed.Outcome, error) {
				return snapshotclass.Delete(ctx, c, reader, snapshot.GetName(), snapshotclass.Options{ManagedBy: "module", LegacyManagedBy: legacy})
			}},
	}
}

func TestForeignDeleteIsSuccessfulAndUntouched(t *testing.T) {
	for _, tc := range ownershipCases() {
		for _, owner := range []string{"", "foreign", "unconfigured-legacy"} {
			t.Run(tc.name+"/"+owner, func(t *testing.T) {
				ctx := context.Background()
				old := tc.desired.DeepCopyObject().(client.Object)
				old.SetLabels(map[string]string{"foreign": "keep"})
				if owner != "" {
					old.GetLabels()[managed.Label] = owner
				}
				old.SetAnnotations(map[string]string{"foreign": "keep"})
				old.SetFinalizers([]string{"module.example/finalizer", "foreign.example/finalizer"})
				c := enginetest.Builder(t, old).WithInterceptorFuncs(interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						t.Fatal("foreign deletion must not scan dependents")
						return nil
					},
					Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
						t.Fatal("foreign object must not be updated")
						return nil
					},
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						t.Fatal("foreign finalizers must not be patched")
						return nil
					},
					Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
						t.Fatal("foreign object must not be deleted")
						return nil
					},
				}).Build()
				before := old.DeepCopyObject().(client.Object)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), before))
				legacy := []string{"legacy-one", "legacy-two"}
				_, err := tc.reconcile(ctx, c, legacy)
				var foreign *managed.ForeignError
				require.ErrorAs(t, err, &foreign)
				outcome, err := tc.delete(ctx, c, c, legacy)
				require.NoError(t, err)
				require.Equal(t, managed.NotOwned, outcome)
				require.Equal(t, conditions.ReasonReconciled, outcome.Reason())
				after := old.DeepCopyObject().(client.Object)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), after))
				require.Equal(t, before, after)
			})
		}
	}
}

func TestLegacyOwnershipAdoptionAndDeletion(t *testing.T) {
	for _, tc := range ownershipCases() {
		for _, legacyOwner := range []string{"legacy-one", "legacy-two"} {
			t.Run(tc.name+"/"+legacyOwner, func(t *testing.T) {
				ctx := context.Background()
				old := tc.desired.DeepCopyObject().(client.Object)
				old.SetLabels(map[string]string{managed.Label: legacyOwner, "foreign": "keep"})
				old.SetAnnotations(map[string]string{"foreign": "keep"})
				c := enginetest.Builder(t, old).Build()
				legacy := []string{"legacy-one", "legacy-two"}
				desiredBefore := tc.desired.DeepCopyObject()
				outcome, err := tc.reconcile(ctx, c, legacy)
				require.NoError(t, err)
				require.Equal(t, managed.Updated, outcome)
				require.Equal(t, desiredBefore, tc.desired)
				got := old.DeepCopyObject().(client.Object)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
				require.Equal(t, "module", got.GetLabels()[managed.Label])
				require.Equal(t, "keep", got.GetAnnotations()["foreign"])
				if tc.authoritativeLabels {
					require.NotContains(t, got.GetLabels(), "foreign")
				} else {
					require.Equal(t, "keep", got.GetLabels()["foreign"])
				}
				outcome, err = tc.reconcile(ctx, c, legacy)
				require.NoError(t, err)
				require.Equal(t, managed.Unchanged, outcome)
				outcome, err = tc.delete(ctx, c, c, legacy)
				require.NoError(t, err)
				require.Equal(t, managed.Deleted, outcome)
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(old), got)))
				// Delete must also accept a legacy object without an adoption pass first.
				c = enginetest.Builder(t, old).Build()
				outcome, err = tc.delete(ctx, c, c, legacy)
				require.NoError(t, err)
				require.Equal(t, managed.Deleted, outcome)
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(old), got)))
			})
		}
	}
}

func TestInvalidLegacyOwnershipFailsBeforeAPIRead(t *testing.T) {
	for _, tc := range ownershipCases() {
		for _, invalid := range [][]string{{""}, {"module"}, {"legacy", ""}, {"legacy", "module"}} {
			t.Run(tc.name+"/"+invalid[len(invalid)-1], func(t *testing.T) {
				c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					t.Fatal("invalid legacy configuration must fail before reading objects")
					return nil
				}}).Build()
				outcome, err := tc.reconcile(context.Background(), c, invalid)
				require.ErrorContains(t, err, "legacy managed-by values")
				require.Empty(t, outcome)
				outcome, err = tc.delete(context.Background(), c, c, invalid)
				require.ErrorContains(t, err, "legacy managed-by values")
				require.Empty(t, outcome)
			})
		}
	}
}
