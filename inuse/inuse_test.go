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

package inuse_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/internal/enginetest"
	"github.com/deckhouse/sds-common-lib/inuse"
)

var key = types.NamespacedName{Namespace: "backend", Name: "credentials"}

func source() *corev1.CSIPersistentVolumeSource {
	return &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: "volume"}
}
func pv(name string, csi *corev1.CSIPersistentVolumeSource) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: csi}}}
}
func snapshot(name, driver, ns, secret string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshotContent",
		"metadata": map[string]interface{}{"name": name, "annotations": map[string]interface{}{inuse.SnapshotSecretName: secret, inuse.SnapshotSecretNamespace: ns}},
		"spec":     map[string]interface{}{"driver": driver, "deletionPolicy": "Delete"},
	}}
}
func TestSecretReferences(t *testing.T) {
	setters := []func(*corev1.CSIPersistentVolumeSource, *corev1.SecretReference){
		func(c *corev1.CSIPersistentVolumeSource, r *corev1.SecretReference) { c.ControllerPublishSecretRef = r },
		func(c *corev1.CSIPersistentVolumeSource, r *corev1.SecretReference) { c.NodeStageSecretRef = r },
		func(c *corev1.CSIPersistentVolumeSource, r *corev1.SecretReference) { c.NodePublishSecretRef = r },
		func(c *corev1.CSIPersistentVolumeSource, r *corev1.SecretReference) { c.ControllerExpandSecretRef = r },
		func(c *corev1.CSIPersistentVolumeSource, r *corev1.SecretReference) { c.NodeExpandSecretRef = r },
	}
	for i, set := range setters {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			csi := source()
			set(csi, &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace})
			good := pv("good", csi)
			good.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			good.Status.Phase = corev1.VolumeBound
			otherNS := pv("other-ns", source())
			set(otherNS.Spec.CSI, &corev1.SecretReference{Name: key.Name, Namespace: "elsewhere"})
			otherDriver := good.DeepCopy()
			otherDriver.Name = "other-driver"
			otherDriver.Spec.CSI.Driver = "other"
			c := enginetest.Builder(t, good, otherNS, otherDriver, pv("non-csi", nil)).Build()
			usage, err := inuse.SecretUsage(context.Background(), c, key, []string{"driver"})
			require.NoError(t, err)
			require.Equal(t, inuse.KindUsage{Count: 1, Names: []string{"good"}}, usage.PersistentVolumes)
		})
	}
}
func TestSecretAnnotationsAttachmentsAndSnapshots(t *testing.T) {
	volume := pv("volume", source())
	volume.Annotations = map[string]string{inuse.ProvisionerSecretName: key.Name, inuse.ProvisionerSecretNamespace: key.Namespace}
	inline := source()
	inline.NodeStageSecretRef = &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace}
	attached := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "attached"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &volume.Name}}}
	inlineVA := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "inline"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", Source: storagev1.VolumeAttachmentSource{InlineVolumeSpec: &corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: inline}}}}}
	foreign := attached.DeepCopy()
	foreign.Name = "foreign"
	foreign.Spec.Attacher = "other"
	missing := attached.DeepCopy()
	missing.Name = "missing"
	name := "absent"
	missing.Spec.Source.PersistentVolumeName = &name
	c := enginetest.Builder(t, volume, attached, inlineVA, foreign, missing, snapshot("snap", "driver", key.Namespace, key.Name), snapshot("wrong-driver", "other", key.Namespace, key.Name), snapshot("wrong-ns", "driver", "elsewhere", key.Name)).Build()
	usage, err := inuse.SecretUsage(context.Background(), c, key, []string{"driver"})
	require.NoError(t, err)
	require.Equal(t, 1, usage.PersistentVolumes.Count)
	require.Equal(t, []string{"attached", "inline"}, usage.VolumeAttachments.Names)
	require.Equal(t, []string{"snap"}, usage.VolumeSnapshotContents.Names)
	require.True(t, usage.InUse())
	require.Contains(t, usage.String(), "1 VolumeSnapshotContents [snap]")
}
func TestStorageClassClaimsAndSamples(t *testing.T) {
	class := "class"
	other := "other"
	var objects []client.Object
	for i := 9; i >= 0; i-- {
		v := pv(fmt.Sprintf("pv-%d", i), nil)
		v.Spec.StorageClassName = class
		objects = append(objects, v)
	}
	for _, tc := range []struct {
		name, namespace string
		class           *string
		phase           corev1.PersistentVolumeClaimPhase
	}{
		{"pending", "a", &class, corev1.ClaimPending}, {"pending", "b", &class, ""}, {"bound", "a", &class, corev1.ClaimBound}, {"other", "a", &other, ""}, {"default", "a", nil, ""},
	} {
		objects = append(objects, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: tc.namespace}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: tc.class}, Status: corev1.PersistentVolumeClaimStatus{Phase: tc.phase}})
	}
	usage, err := inuse.StorageClassUsage(context.Background(), enginetest.Builder(t, objects...).Build(), class)
	require.NoError(t, err)
	require.Equal(t, 10, usage.PersistentVolumes.Count)
	require.Equal(t, []string{"pv-0", "pv-1", "pv-2", "pv-3", "pv-4"}, usage.PersistentVolumes.Names)
	require.Equal(t, []string{"a/pending", "b/pending"}, usage.PersistentVolumeClaims.Names)
	require.Equal(t, "no dependents", (inuse.Usage{}).String())
}
func TestReadErrorsFailClosedAndMissingSnapshotKind(t *testing.T) {
	for _, kind := range []string{"PersistentVolumeList", "VolumeAttachmentList", "UnstructuredList", "PersistentVolumeClaimList"} {
		t.Run(kind, func(t *testing.T) {
			sentinel := errors.New("denied")
			c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if fmt.Sprintf("%T", list) == "*v1."+kind || kind == "UnstructuredList" && fmt.Sprintf("%T", list) == "*unstructured.UnstructuredList" {
					return sentinel
				}
				return c.List(ctx, list, opts...)
			}}).Build()
			var err error
			if kind == "PersistentVolumeClaimList" {
				_, err = inuse.StorageClassUsage(context.Background(), c, "class")
			} else {
				_, err = inuse.SecretUsage(context.Background(), c, key, []string{"driver"})
			}
			require.ErrorIs(t, err, sentinel)
		})
	}
	for _, err := range []error{&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotContent"}}, apierrors.NewNotFound(schema.GroupResource{Group: "snapshot.storage.k8s.io", Resource: "volumesnapshotcontents"}, "")} {
		c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*unstructured.UnstructuredList); ok {
				return err
			}
			return c.List(ctx, list, opts...)
		}}).Build()
		usage, gotErr := inuse.SecretUsage(context.Background(), c, key, []string{"driver"})
		require.NoError(t, gotErr)
		require.False(t, usage.InUse())
	}
}

func TestRetainEligibilityAndReusablePredicate(t *testing.T) {
	ctx := context.Background()
	for _, phase := range []corev1.PersistentVolumePhase{corev1.VolumeAvailable, corev1.VolumeBound, corev1.VolumeReleased, corev1.VolumeFailed} {
		for _, hasVA := range []bool{false, true} {
			t.Run(string(phase)+fmt.Sprint(hasVA), func(t *testing.T) {
				volume := pv("volume", source())
				volume.Spec.CSI.VolumeAttributes = map[string]string{"connection": "ours"}
				volume.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
				volume.Status.Phase = phase
				objects := []client.Object{volume}
				if hasVA {
					objects = append(objects, &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &volume.Name}}})
				}
				usage, err := inuse.PersistentVolumeUsage(ctx, enginetest.Builder(t, objects...).Build(), []string{"driver"}, func(p *corev1.PersistentVolume) bool { return p.Spec.CSI.VolumeAttributes["connection"] == "ours" })
				require.NoError(t, err)
				want := hasVA || phase == corev1.VolumeBound || phase == corev1.VolumeAvailable
				require.Equal(t, want, usage.InUse())
			})
		}
	}
	retained := snapshot("retained", "driver", key.Namespace, key.Name)
	retained.Object["spec"].(map[string]interface{})["deletionPolicy"] = "Retain"
	usage, err := inuse.SecretUsage(ctx, enginetest.Builder(t, retained).Build(), key, []string{"driver"})
	require.NoError(t, err)
	require.False(t, usage.InUse())
	_, err = inuse.SecretUsage(ctx, enginetest.Builder(t).Build(), key, nil)
	var configuration *inuse.ConfigurationError
	require.ErrorAs(t, err, &configuration)
}

func TestPaginatedScans(t *testing.T) {
	ctx := context.Background()
	calls := map[string]int{}
	c := enginetest.Builder(t).WithInterceptorFuncs(interceptor.Funcs{List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		options := &client.ListOptions{}
		for _, o := range opts {
			o.ApplyToList(options)
		}
		require.Equal(t, int64(500), options.Limit)
		page := 0
		if options.Continue != "" {
			require.Equal(t, "next", options.Continue)
			page = 1
		}
		kind := fmt.Sprintf("%T", list)
		calls[kind]++
		continuation := "next"
		if page == 1 {
			continuation = ""
		}
		switch l := list.(type) {
		case *corev1.PersistentVolumeList:
			volume := pv(fmt.Sprintf("pv-%d", page), source())
			volume.Spec.StorageClassName = "class"
			volume.Spec.CSI.NodeStageSecretRef = &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace}
			l.Items = []corev1.PersistentVolume{*volume}
			l.Continue = continuation
		case *storagev1.VolumeAttachmentList:
			name := fmt.Sprintf("pv-%d", page)
			l.Items = []storagev1.VolumeAttachment{{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("va-%d", page)}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &name}}}}
			l.Continue = continuation
		case *unstructured.UnstructuredList:
			l.Items = []unstructured.Unstructured{*snapshot(fmt.Sprintf("snap-%d", page), "driver", key.Namespace, key.Name)}
			l.SetContinue(continuation)
		case *corev1.PersistentVolumeClaimList:
			name := "class"
			l.Items = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pvc-%d", page), Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &name}}}
			l.Continue = continuation
		default:
			t.Fatalf("unexpected list: %T", list)
		}
		return nil
	}}).Build()
	usage, err := inuse.SecretUsage(ctx, c, key, []string{"driver"})
	require.NoError(t, err)
	require.Equal(t, 2, usage.PersistentVolumes.Count)
	require.Equal(t, 2, usage.VolumeAttachments.Count)
	require.Equal(t, 2, usage.VolumeSnapshotContents.Count)
	usage, err = inuse.StorageClassUsage(ctx, c, "class")
	require.NoError(t, err)
	require.Equal(t, 2, usage.PersistentVolumes.Count)
	require.Equal(t, 2, usage.PersistentVolumeClaims.Count)
	require.Equal(t, 4, calls["*v1.PersistentVolumeList"])
	require.Equal(t, 2, calls["*v1.VolumeAttachmentList"])
	require.Equal(t, 2, calls["*unstructured.UnstructuredList"])
	require.Equal(t, 2, calls["*v1.PersistentVolumeClaimList"])
}

func TestCachePaginationFallback(t *testing.T) {
	ctx := context.Background()
	var objects []client.Object
	const count = 501
	for i := range count {
		name := fmt.Sprintf("pv-%d", i)
		volume := pv(name, source())
		volume.Spec.StorageClassName = "class"
		volume.Spec.CSI.NodeStageSecretRef = &corev1.SecretReference{Name: key.Name, Namespace: key.Namespace}
		class := "class"
		objects = append(objects, volume,
			&storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("va-%d", i)}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &name}}},
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pvc-%d", i), Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &class}},
			snapshot(fmt.Sprintf("snap-%d", i), "driver", key.Namespace, key.Name))
	}
	for _, failFallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback-error=%t", failFallback), func(t *testing.T) {
			limited, full := 0, 0
			failure := errors.New("full cache list failed")
			c := enginetest.Builder(t, objects...).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				options := (&client.ListOptions{}).ApplyOptions(opts)
				if options.Continue != "" {
					return errors.New("cache does not support Continue")
				}
				if options.Limit == 0 {
					full++
					if failFallback {
						return failure
					}
				} else {
					limited++
					require.Equal(t, int64(500), options.Limit)
				}
				if err := c.List(ctx, list); err != nil {
					return err
				}
				accessor, err := meta.ListAccessor(list)
				require.NoError(t, err)
				accessor.SetContinue("continue-not-supported")
				if options.Limit != 0 {
					items, err := meta.ExtractList(list)
					require.NoError(t, err)
					require.NoError(t, meta.SetList(list, items[:options.Limit]))
				}
				return nil
			}}).Build()
			usage, err := inuse.SecretUsage(ctx, c, key, []string{"driver"})
			if failFallback {
				require.ErrorIs(t, err, failure)
				require.False(t, usage.InUse())
			} else {
				require.NoError(t, err)
				require.Equal(t, count, usage.PersistentVolumes.Count)
				require.Equal(t, count, usage.VolumeAttachments.Count)
				require.Equal(t, count, usage.VolumeSnapshotContents.Count)
			}
			usage, err = inuse.StorageClassUsage(ctx, c, "class")
			if failFallback {
				require.ErrorIs(t, err, failure)
				require.False(t, usage.InUse())
			} else {
				require.NoError(t, err)
				require.Equal(t, count, usage.PersistentVolumes.Count)
				require.Equal(t, count, usage.PersistentVolumeClaims.Count)
				require.Equal(t, 5, limited)
			}
			require.Equal(t, limited, full)
		})
	}
}

func TestStorageClassRetainEligibility(t *testing.T) {
	for _, phase := range []corev1.PersistentVolumePhase{"", corev1.VolumePending, corev1.VolumeAvailable, corev1.VolumeBound, corev1.VolumeReleased, corev1.VolumeFailed} {
		for _, policy := range []corev1.PersistentVolumeReclaimPolicy{corev1.PersistentVolumeReclaimDelete, corev1.PersistentVolumeReclaimRetain} {
			for _, attached := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/attached=%t", phase, policy, attached), func(t *testing.T) {
					volume := pv("volume", source())
					volume.Spec.StorageClassName = "class"
					volume.Spec.PersistentVolumeReclaimPolicy = policy
					volume.Status.Phase = phase
					objects := []client.Object{volume}
					if attached {
						objects = append(objects, &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "driver", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &volume.Name}}})
					}
					usage, err := inuse.StorageClassUsage(context.Background(), enginetest.Builder(t, objects...).Build(), "class")
					require.NoError(t, err)
					excluded := policy == corev1.PersistentVolumeReclaimRetain && (phase == corev1.VolumeReleased || phase == corev1.VolumeFailed)
					if excluded {
						require.Zero(t, usage.PersistentVolumes.Count)
						require.Empty(t, usage.PersistentVolumes.Names)
					} else {
						require.Equal(t, 1, usage.PersistentVolumes.Count)
						require.Equal(t, []string{"volume"}, usage.PersistentVolumes.Names)
					}
					require.Equal(t, !excluded, usage.InUse())
				})
			}
		}
	}
}

func TestIsInUse(t *testing.T) {
	used := &inuse.Error{Resource: "Secret ns/name", Usage: inuse.Usage{PersistentVolumes: inuse.KindUsage{Count: 1}}}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"ordinary", errors.New("read failed"), false},
		{"similar-message", errors.New(used.Error()), false},
		{"configuration", &inuse.ConfigurationError{Message: "missing drivers"}, false},
		{"direct", used, true},
		{"wrapped", fmt.Errorf("delete: %w", used), true},
		{"joined", errors.Join(errors.New("other"), fmt.Errorf("delete: %w", used)), true},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, inuse.IsInUse(tc.err)) })
	}
}
