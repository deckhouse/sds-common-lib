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

package managed_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/internal/managed"
)

func TestDeletionUsesIdentityAndVersion(t *testing.T) {
	ctx := context.Background()
	obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns", UID: types.UID("original"), Finalizers: []string{"ours"}}}
	called := false
	c := enginetest.Builder(t, obj).WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		called = true
		options := &client.DeleteOptions{}
		for _, opt := range opts {
			opt.ApplyToDelete(options)
		}
		require.NotNil(t, options.Preconditions)
		require.Equal(t, types.UID("original"), *options.Preconditions.UID)
		require.NotEmpty(t, *options.Preconditions.ResourceVersion)
		require.Equal(t, obj.GetResourceVersion(), *options.Preconditions.ResourceVersion)
		require.NotContains(t, obj.GetFinalizers(), "ours")
		return c.Delete(ctx, obj, opts...)
	}}).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
	outcome, err := managed.Delete(ctx, c, c, obj, "ours")
	require.NoError(t, err)
	require.Equal(t, managed.Deleted, outcome)
	require.True(t, called)
}
func TestConflictNeverDeletesAndDeletionRaces(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"conflict", "patch-notfound", "delete-notfound", "read-error"} {
		t.Run(stage, func(t *testing.T) {
			obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns", Finalizers: []string{"ours"}}}
			sentinel := errors.New("unavailable")
			conflict := apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.Name, sentinel)
			missing := apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, obj.Name)
			funcs := interceptor.Funcs{}
			if stage == "conflict" || stage == "patch-notfound" {
				funcs.Patch = func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					if stage == "conflict" {
						return conflict
					}
					return missing
				}
				funcs.Delete = func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("delete after unsuccessful patch")
					return nil
				}
			}
			if stage == "delete-notfound" {
				funcs.Delete = func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return missing }
			}
			if stage == "read-error" {
				funcs.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return sentinel
				}
			}
			c := enginetest.Builder(t, obj).WithInterceptorFuncs(funcs).Build()
			obj.ResourceVersion = "999"
			outcome, err := managed.Delete(ctx, c, c, obj, "ours")
			switch stage {
			case "conflict":
				require.ErrorIs(t, err, conflict)
			case "read-error":
				require.ErrorIs(t, err, sentinel)
			default:
				require.NoError(t, err)
				require.Equal(t, managed.Deleted, outcome)
			}
		})
	}
}
func TestConditionReasons(t *testing.T) {
	require.Equal(t, conditions.ReasonWaitingForDependency, managed.CRDAbsent.Reason())
	require.Equal(t, conditions.ReasonWaitingForDependency, managed.WaitingForDeletion.Reason())
	require.Equal(t, conditions.ReasonReconciled, managed.Unchanged.Reason())
	foreign := &managed.ForeignError{Kind: "Secret", Name: "secret", ManagedBy: "module"}
	require.Equal(t, conditions.ReasonReconcileFailed, foreign.Reason())
	require.Contains(t, foreign.Error(), "secret")
}
