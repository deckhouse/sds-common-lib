package modulehooks

import (
	"context"
	"errors"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRemoveOnDeletePreservesOtherFinalizersAndProvisioners(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, storagev1.AddToScheme, admissionv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	gvk := schema.GroupVersionKind{Group: "storage.deckhouse.io", Version: "v1alpha1", Kind: "VendorClass"}
	scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind("VendorClassList"), &unstructured.UnstructuredList{})
	managed := []string{"module.example/finalizer", "other.example/keep"}
	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(gvk)
	cr.SetName("vendor")
	cr.SetFinalizers(managed)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "module", Finalizers: managed}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "another", Finalizers: managed}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "module", Finalizers: managed}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "own", Finalizers: managed}, Provisioner: "module.example/driver"},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Finalizers: managed}, Provisioner: "another.example/driver"},
		&admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "obsolete"}},
		cr,
	).Build()
	err := RemoveOnDelete(ctx, cl, DeleteOptions{
		Namespace:             "module",
		Finalizers:            []string{"module.example/finalizer"},
		Provisioners:          []string{"module.example/driver"},
		CustomResources:       []CustomResource{{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind}},
		WebhookConfigurations: []string{"obsolete"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		object client.Object
		name   string
		want   int
	}{
		{&corev1.Secret{}, "module/secret", 1},
		{&corev1.Secret{}, "another/other", 2},
		{&corev1.ConfigMap{}, "module/config", 1},
		{&storagev1.StorageClass{}, "own", 1},
		{&storagev1.StorageClass{}, "foreign", 2},
		{func() client.Object { o := &unstructured.Unstructured{}; o.SetGroupVersionKind(gvk); return o }(), "vendor", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := client.ObjectKey{Name: tc.name}
			if slash := strings.IndexByte(tc.name, '/'); slash >= 0 {
				key = client.ObjectKey{Namespace: tc.name[:slash], Name: tc.name[slash+1:]}
			}
			if err := cl.Get(ctx, key, tc.object); err != nil {
				t.Fatal(err)
			}
			if got := len(tc.object.GetFinalizers()); got != tc.want {
				t.Errorf("finalizers = %v, want %d", tc.object.GetFinalizers(), tc.want)
			}
		})
	}
	if err := cl.Get(ctx, client.ObjectKey{Name: "obsolete"}, &admissionv1.ValidatingWebhookConfiguration{}); err == nil {
		t.Fatal("obsolete webhook configuration still exists")
	}
}

func TestRemoveOnDeleteRequiresOwnership(t *testing.T) {
	err := RemoveOnDelete(context.Background(), nil, DeleteOptions{Namespace: "module"})
	if err == nil || !strings.Contains(err.Error(), "finalizer") {
		t.Fatalf("want missing finalizer error, got %v", err)
	}
}

func TestRemoveOnDeletePropagatesListError(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := failingSecretsClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	err := RemoveOnDelete(ctx, cl, DeleteOptions{
		Namespace: "module", Finalizers: []string{"module.example/finalizer"},
	})
	if !errors.Is(err, errListSecrets) {
		t.Fatalf("want Secret list error, got %v", err)
	}
}

var errListSecrets = errors.New("list secrets failed")

type failingSecretsClient struct{ client.Client }

func (c failingSecretsClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.SecretList); ok {
		return errListSecrets
	}
	return c.Client.List(ctx, list, opts...)
}

func TestRemoveOnDeleteRetriesConcurrentFinalizerAddition(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "module", Finalizers: []string{"module.example/finalizer"}},
	}).Build()
	cl := &concurrentFinalizerClient{Client: base}
	if err := RemoveOnDelete(ctx, cl, DeleteOptions{
		Namespace: "module", Finalizers: []string{"module.example/finalizer"},
	}); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Secret{}
	if err := base.Get(ctx, client.ObjectKey{Namespace: "module", Name: "secret"}, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) != 1 || got.Finalizers[0] != "other.example/keep" {
		t.Fatalf("concurrent finalizer was lost: %v", got.Finalizers)
	}
	if cl.patches < 2 {
		t.Fatalf("expected a conflict retry, got %d patches", cl.patches)
	}
}

type concurrentFinalizerClient struct {
	client.Client
	patches int
}

func (c *concurrentFinalizerClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.patches++
	if c.patches == 1 {
		latest := &corev1.Secret{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		latest.Finalizers = append(latest.Finalizers, "other.example/keep")
		if err := c.Client.Update(ctx, latest); err != nil {
			return err
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestRemoveOnDeleteIgnoresMissingCustomResourceAPI(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := missingCRClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	if err := RemoveOnDelete(ctx, cl, DeleteOptions{
		Namespace: "module", Finalizers: []string{"module.example/finalizer"},
		CustomResources: []CustomResource{{Group: "missing.example", Version: "v1", Kind: "Missing"}},
	}); err != nil {
		t.Fatal(err)
	}
}

type missingCRClient struct{ client.Client }

func (c missingCRClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*unstructured.UnstructuredList); ok {
		return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "missing.example", Kind: "Missing"}}
	}
	return c.Client.List(ctx, list, opts...)
}
