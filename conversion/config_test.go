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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/deckhouse/sds-common-lib/conversion"
)

func TestEnsureConversion(t *testing.T) {
	ctx := t.Context()
	c := fake.NewSimpleClientset(&v1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "mine"}}, &v1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "other"}})
	crds := c.ApiextensionsV1().CustomResourceDefinitions()
	w := conversion.Webhook{Namespace: "module", Name: "webhook", CABundle: []byte("ca")}
	ensure := func() { t.Helper(); require.NoError(t, conversion.EnsureConversion(ctx, crds, []string{"mine"}, w)) }
	get := func(name string) *v1.CustomResourceDefinition {
		t.Helper()
		crd, err := crds.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		return crd
	}
	require.False(t, w.Configured(get("mine")))
	ensure()
	crd := get("mine")
	require.True(t, w.Configured(crd))
	require.Equal(t, v1.WebhookConverter, crd.Spec.Conversion.Strategy)
	svc := crd.Spec.Conversion.Webhook.ClientConfig.Service
	require.Equal(t, "/convert", *svc.Path)
	require.Equal(t, int32(443), *svc.Port)
	c.ClearActions()
	ensure()
	require.Len(t, c.Actions(), 1)
	require.Equal(t, "get", c.Actions()[0].GetVerb())
	w.CABundle = []byte("rotated")
	require.False(t, w.Configured(crd))
	ensure()
	require.True(t, w.Configured(get("mine")))
	require.Nil(t, get("other").Spec.Conversion)
	w.CABundle = nil
	require.Error(t, conversion.EnsureConversion(ctx, crds, []string{"mine"}, w))
}

func TestPatchPreservesSensitiveSchema(t *testing.T) {
	ctx := t.Context()
	raw := []byte(`{
  "apiVersion":"apiextensions.k8s.io/v1", "kind":"CustomResourceDefinition",
  "metadata":{"name":"widgets.test.example","resourceVersion":"1"},
  "spec":{
   "versions":[{"name":"v1","schema":{"openAPIV3Schema":{"type":"object","properties":{"password":{"type":"string","x-kubernetes-sensitive-data":true}}}}}],
   "conversion":{"strategy":"Webhook","webhook":{"clientConfig":{"url":"https://old.example"}}}
  }
 }`)
	var typed v1.CustomResourceDefinition
	require.NoError(t, json.Unmarshal(raw, &typed))
	c := fake.NewSimpleClientset(&typed)
	crds := c.ApiextensionsV1().CustomResourceDefinitions()
	w := conversion.Webhook{Namespace: "module", Name: "webhook", CABundle: []byte("ca")}
	var patches [][]byte
	c.PrependReactor("patch", "customresourcedefinitions", func(a ktesting.Action) (bool, runtime.Object, error) {
		p := a.(ktesting.PatchAction)
		require.Equal(t, types.MergePatchType, p.GetPatchType())
		patches = append(patches, p.GetPatch())
		if len(patches) == 1 {
			typed.ResourceVersion = "2"
			require.NoError(t, c.Tracker().Update(a.GetResource(), &typed, ""))
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), typed.Name, nil)
		}
		return false, nil, nil
	})
	for range 2 {
		require.NoError(t, conversion.EnsureConversion(ctx, crds, []string{typed.Name}, w))
	}
	require.Len(t, patches, 2)
	for i, rv := range []string{"1", "2"} {
		require.JSONEq(t, `{"metadata":{"resourceVersion":"`+rv+`"},"spec":{"conversion":{
  "strategy":"Webhook","webhook":{"conversionReviewVersions":["v1"],"clientConfig":{
   "url":null,"caBundle":"Y2E=","service":{"namespace":"module","name":"webhook","path":"/convert","port":443}
  }}
 }}}`, string(patches[i]))
	}
	// Replay the actual request against the untyped document, not the lossy typed fake.
	var obj unstructured.Unstructured
	require.NoError(t, obj.UnmarshalJSON(raw))
	obj.SetResourceVersion("2")
	api := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), &obj)
	updated, err := api.Resource(v1.SchemeGroupVersion.WithResource("customresourcedefinitions")).Patch(ctx, typed.Name, types.MergePatchType, patches[1], metav1.PatchOptions{})
	require.NoError(t, err)
	before, found, err := unstructured.NestedSlice(obj.Object, "spec", "versions")
	require.NoError(t, err)
	require.True(t, found)
	after, _, err := unstructured.NestedSlice(updated.Object, "spec", "versions")
	require.NoError(t, err)
	require.Equal(t, before, after)
}
