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

package snapshotclass_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/snapshotclass"
)

func opts() snapshotclass.Options { return snapshotclass.Options{ManagedBy: "module"} }
func desiredVSC() *unstructured.Unstructured {
	return snapshotclass.Build("class", snapshotclass.Spec{Driver: "driver", Parameters: map[string]string{"pool": "one"}}, opts())
}
func TestSnapshotClassLifecycle(t *testing.T) {
	ctx := context.Background()
	c := enginetest.Builder(t).Build()
	desired := desiredVSC()
	outcome, err := snapshotclass.Reconcile(ctx, c, desired, opts())
	require.NoError(t, err)
	require.Equal(t, snapshotclass.Created, outcome)
	outcome, err = snapshotclass.Reconcile(ctx, c, desired, opts())
	require.NoError(t, err)
	require.Equal(t, snapshotclass.Unchanged, outcome)
	got := desired.DeepCopy()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), got))
	got.SetAnnotations(map[string]string{"foreign": "keep"})
	require.NoError(t, c.Update(ctx, got))
	desired.Object["parameters"] = map[string]interface{}{"pool": "two"}
	outcome, err = snapshotclass.Reconcile(ctx, c, desired, opts())
	require.NoError(t, err)
	require.Equal(t, snapshotclass.Updated, outcome)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(desired), got))
	require.Equal(t, "keep", got.GetAnnotations()["foreign"])
	for range 2 {
		outcome, err = snapshotclass.Delete(ctx, c, c, desired.GetName(), opts())
		require.NoError(t, err)
		require.Equal(t, snapshotclass.Deleted, outcome)
	}
}
func TestSnapshotClassForeignAbsentAndDriver(t *testing.T) {
	ctx := context.Background()
	for _, labels := range []map[string]string{nil, {"storage.deckhouse.io/managed-by": "other"}} {
		old := desiredVSC()
		old.SetLabels(labels)
		c := enginetest.Builder(t, old).Build()
		_, err := snapshotclass.Reconcile(ctx, c, desiredVSC(), opts())
		var foreign *snapshotclass.ForeignError
		require.ErrorAs(t, err, &foreign)
		outcome, err := snapshotclass.Delete(ctx, c, c, old.GetName(), opts())
		require.NoError(t, err)
		require.Equal(t, snapshotclass.NotOwned, outcome)
	}
	c := enginetest.Builder(t).WithRESTMapper(meta.NewDefaultRESTMapper(nil)).Build()
	outcome, err := snapshotclass.Reconcile(ctx, c, desiredVSC(), opts())
	require.NoError(t, err)
	require.Equal(t, snapshotclass.CRDAbsent, outcome)
	outcome, err = snapshotclass.Delete(ctx, c, c, "class", opts())
	require.NoError(t, err)
	require.Equal(t, snapshotclass.CRDAbsent, outcome)
	old := desiredVSC()
	c = enginetest.Builder(t, old).Build()
	desired := old.DeepCopy()
	desired.Object["driver"] = "other"
	_, err = snapshotclass.Reconcile(ctx, c, desired, opts())
	var immutable *snapshotclass.ForeignError
	require.ErrorAs(t, err, &immutable)
}
func TestSnapshotClassReadErrors(t *testing.T) {
	sentinel := errors.New("forbidden")
	c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return sentinel
	}}).Build()
	_, err := snapshotclass.Reconcile(context.Background(), c, desiredVSC(), opts())
	require.ErrorIs(t, err, sentinel)
	_, err = snapshotclass.Delete(context.Background(), c, c, "class", opts())
	require.ErrorIs(t, err, sentinel)
}

func TestSnapshotMetadataRemovalPreservesForeignKeys(t *testing.T) {
	ctx := context.Background()
	old := desiredVSC()
	labels := old.GetLabels()
	labels["obsolete"] = "drop"
	labels["foreign"] = "keep"
	old.SetLabels(labels)
	old.SetAnnotations(map[string]string{"obsolete": "drop", "foreign": "keep"})
	c := enginetest.Builder(t, old).Build()
	options := opts()
	options.RemoveLabelKeys = []string{"obsolete"}
	options.RemoveAnnotationKeys = []string{"obsolete"}
	outcome, err := snapshotclass.Reconcile(ctx, c, desiredVSC(), options)
	require.NoError(t, err)
	require.Equal(t, snapshotclass.Updated, outcome)
	got := desiredVSC()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(got), got))
	require.NotContains(t, got.GetLabels(), "obsolete")
	require.Equal(t, "keep", got.GetLabels()["foreign"])
	require.Equal(t, map[string]string{"foreign": "keep"}, got.GetAnnotations())
}

func TestLegacySnapshotClassDriverGuard(t *testing.T) {
	ctx := context.Background()
	options := opts()
	options.LegacyManagedBy = []string{"legacy"}
	old := desiredVSC()
	old.SetLabels(map[string]string{"storage.deckhouse.io/managed-by": "legacy"})
	old.Object["driver"] = "foreign"
	c := enginetest.Builder(t, old).Build()
	_, err := snapshotclass.Reconcile(ctx, c, desiredVSC(), options)
	var foreign *snapshotclass.ForeignError
	require.ErrorAs(t, err, &foreign)
	got := old.DeepCopy()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
	require.Equal(t, old.GetLabels(), got.GetLabels())
}
