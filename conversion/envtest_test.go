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
	"encoding/pem"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	typed "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

func TestConversionRoundTrip(t *testing.T) {
	ctx := t.Context()
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{"testdata/widgets.yaml"}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	api, err := typed.NewForConfig(env.Config)
	require.NoError(t, err)
	crds := api.CustomResourceDefinitions()
	client, err := dynamic.NewForConfig(env.Config)
	require.NoError(t, err)
	const name = "widgets.test.example"
	get := func() *v1.CustomResourceDefinition {
		t.Helper()
		crd, err := crds.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		return crd
	}
	update := func(crd *v1.CustomResourceDefinition) {
		t.Helper()
		_, err := crds.Update(ctx, crd, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	server := httptest.NewTLSServer(annotatedWidgetHandler())
	t.Cleanup(server.Close)
	w := conversion.Webhook{Namespace: "default", Name: "converter", CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	require.False(t, w.Configured(get()))
	require.NoError(t, conversion.EnsureConversion(ctx, crds, []string{name}, w))
	crd := get()
	require.True(t, w.Configured(crd))
	require.NoError(t, conversion.EnsureConversion(ctx, crds, []string{name}, w))
	require.Equal(t, crd.ResourceVersion, get().ResourceVersion)
	// envtest has no Service routing. Keep the trust bundle and use loopback.
	cfg := crd.Spec.Conversion.Webhook.ClientConfig
	service := cfg.Service
	url := server.URL + conversion.Path
	cfg.Service = nil
	cfg.URL = &url
	update(crd)
	resource := func(version string) dynamic.ResourceInterface {
		return client.Resource(schema.GroupVersionResource{Group: widget.Group, Version: version, Resource: "widgets"}).Namespace("default")
	}
	alpha, beta := resource("v1alpha1"), resource("v1beta1")
	original, err := alpha.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "test.example/v1alpha1", "kind": "Widget", "metadata": map[string]any{"name": "example"}, "spec": map[string]any{"legacy": "value"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	read := func(r dynamic.ResourceInterface, field string) *unstructured.Unstructured {
		t.Helper()
		var obj *unstructured.Unstructured
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			obj, err = r.Get(ctx, "example", metav1.GetOptions{})
			require.NoError(c, err)
			require.Equal(c, original.GetUID(), obj.GetUID())
			require.Equal(c, map[string]any{field: "value"}, obj.Object["spec"])
		}, 15*time.Second, 100*time.Millisecond)
		return obj
	}
	converted := read(beta, "canonical")
	_, err = beta.Update(ctx, converted, metav1.UpdateOptions{})
	require.NoError(t, err)
	read(alpha, "legacy")
	crd = get()
	crd.Spec.Versions[0].Storage = false
	crd.Spec.Versions[1].Storage = true
	update(crd)
	crd = get()
	require.Error(t, conversion.CheckVersionRemoval(crd, "v1alpha1"))
	// Undo only the envtest loopback substitution in the controller's view.
	cfg = crd.Spec.Conversion.Webhook.ClientConfig
	require.Equal(t, url, *cfg.URL)
	cfg.Service, cfg.URL = service, nil
	require.NoError(t, conversion.RewriteStorage(ctx, client, crd, w))
	read(alpha, "legacy")
	// Force a new storage reader without conversion: a stale alpha body would
	// have no canonical field, even though a webhook-assisted GET would pass.
	crd = get()
	crd.Spec.Conversion = &v1.CustomResourceConversion{Strategy: v1.NoneConverter}
	update(crd)
	server.Close()
	read(beta, "canonical")
}
