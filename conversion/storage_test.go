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

package conversion_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"

	"github.com/deckhouse/sds-common-lib/conversion"
)

func storageFixture(t *testing.T) (*v1.CustomResourceDefinition, conversion.Webhook) {
	t.Helper()
	crd := &v1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.test.example", ResourceVersion: "1"},
		Spec: v1.CustomResourceDefinitionSpec{
			Group: widget.Group,
			Names: v1.CustomResourceDefinitionNames{Plural: "widgets"},
			Versions: []v1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: true},
				{Name: "v1beta1", Served: true, Storage: true},
			},
		},
		Status: v1.CustomResourceDefinitionStatus{StoredVersions: []string{"v1alpha1", "v1beta1"}},
	}
	w := conversion.Webhook{Namespace: "module", Name: "webhook", CABundle: []byte("ca")}
	crds := crdfake.NewSimpleClientset(crd).ApiextensionsV1().CustomResourceDefinitions()
	require.NoError(t, conversion.EnsureConversion(t.Context(), crds, []string{crd.Name}, w))
	current, err := crds.Get(t.Context(), crd.Name, metav1.GetOptions{})
	require.NoError(t, err)
	return current, w
}

func TestRewriteRejectsUnconfiguredWebhookBeforeList(t *testing.T) {
	crd, w := storageFixture(t)
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	crd.Spec.Conversion.Webhook.ClientConfig.CABundle = []byte("stale")
	for _, cfg := range []*v1.CustomResourceConversion{crd.Spec.Conversion, nil, {Strategy: v1.NoneConverter}} {
		crd.Spec.Conversion = cfg
		require.Error(t, conversion.RewriteStorage(t.Context(), client, crd, w))
		require.Empty(t, client.Actions())
	}
}

func TestStorage(t *testing.T) {
	crd, w := storageFixture(t)
	crd.Status.StoredVersions = nil
	require.Error(t, conversion.CheckVersionRemoval(crd, "v1alpha1"))
	crd.Status.StoredVersions = []string{"v1alpha1", "v1beta1"}
	require.Error(t, conversion.CheckVersionRemoval(crd, "v1alpha1"))
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(widget.WithVersion("v1beta1"))
	obj.SetName("one")
	obj.SetResourceVersion("1")
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	attempts := 0
	client.PrependReactor("update", "widgets", func(a ktesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			obj.SetResourceVersion("2")
			require.NoError(t, client.Tracker().Update(a.GetResource(), obj, ""))
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), "one", nil)
		}
		require.Equal(t, "2", a.(ktesting.UpdateAction).GetObject().(*unstructured.Unstructured).GetResourceVersion())
		return false, nil, nil
	})
	require.NoError(t, conversion.RewriteStorage(t.Context(), client, crd, w))
	require.Equal(t, 2, attempts)
	crd.Status.StoredVersions = []string{"v1beta1"}
	require.NoError(t, conversion.CheckVersionRemoval(crd, "v1alpha1"))
	require.Error(t, conversion.CheckVersionRemoval(crd, "v1beta1"))
	require.Error(t, conversion.CheckVersionRemoval(crd, "unknown"))
}

func TestRewriteContinuesPastDeletedAndRecreatedObjects(t *testing.T) {
	crd, w := storageFixture(t)
	const path = "/apis/test.example/v1beta1/widgets"
	// client-go's fake root list action discards the continue token.
	requests := make(chan string, 10)
	expired := false
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		query := r.URL.Query()
		key := r.Method + " " + r.URL.Path + "?" + query.Get("continue")
		if match := query.Get("resourceVersionMatch"); match != "" {
			key += match + "=" + query.Get("resourceVersion")
		}
		select {
		case requests <- key:
		default:
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		switch key {
		case "GET " + path + "?":
			// The watch cache can miss objects, so its content must not matter.
			_, _ = io.WriteString(rw, `{"kind":"WidgetList","apiVersion":"test.example/v1beta1","metadata":{"resourceVersion":"42"},"items":[]}`)
		case "GET " + path + "?Exact=42":
			_, _ = io.WriteString(rw, `{"kind":"WidgetList","apiVersion":"test.example/v1beta1","metadata":{"resourceVersion":"42","continue":"next"},"items":[{"metadata":{"name":"deleted"}},{"metadata":{"name":"recreated","uid":"old"}}]}`)
		case "PUT " + path + "/deleted?":
			rw.WriteHeader(http.StatusNotFound)
		case "PUT " + path + "/recreated?":
			rw.WriteHeader(http.StatusConflict)
		case "GET " + path + "/recreated?":
			_, _ = io.WriteString(rw, `{"kind":"Widget","apiVersion":"test.example/v1beta1","metadata":{"name":"recreated","uid":"new"}}`)
		case "GET " + path + "?next":
			if !expired {
				expired = true
				rw.WriteHeader(http.StatusGone)
				_, _ = io.WriteString(rw, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}`)
				return
			}
			_, _ = io.WriteString(rw, `{"kind":"WidgetList","apiVersion":"test.example/v1beta1","items":[{"metadata":{"name":"last"}}]}`)
		case "PUT " + path + "/last?":
			_, _ = io.WriteString(rw, `{"kind":"Widget","apiVersion":"test.example/v1beta1","metadata":{"name":"last"}}`)
		default:
			rw.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	require.NoError(t, conversion.RewriteStorage(t.Context(), client, crd, w))
	close(requests)
	var got []string
	for req := range requests {
		got = append(got, req)
	}
	require.Equal(t, []string{
		"GET " + path + "?", "GET " + path + "?Exact=42", "GET " + path + "?next",
		"GET " + path + "?", "GET " + path + "?Exact=42", "GET " + path + "?next",
		"PUT " + path + "/deleted?", "PUT " + path + "/recreated?", "GET " + path + "/recreated?", "PUT " + path + "/last?",
	}, got)
}
