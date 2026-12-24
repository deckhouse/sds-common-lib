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
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/deckhouse/sds-common-lib/conversion"
)

var widget = schema.GroupKind{Group: "test.example", Kind: "Widget"}

func TestReviewBodyLimit(t *testing.T) {
	body := []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","request":{"uid":"id","desiredAPIVersion":"test.example/v1beta1","objects":[{"apiVersion":"test.example/v1alpha1","kind":"Widget","spec":{"legacy":"x"}}]}}`)
	h := widgetHandler().WithMaxBodyBytes(int64(len(body)))
	send := func(data []byte) int {
		req := httptest.NewRequest(http.MethodPost, conversion.Path, bytes.NewReader(data))
		req.ContentLength = -1
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	require.Equal(t, http.StatusOK, send(body))
	require.Equal(t, http.StatusRequestEntityTooLarge, send(append(body, ' ')))
	require.Equal(t, http.StatusRequestEntityTooLarge, send(bytes.Repeat([]byte("x"), len(body)+1)))
}

func widgetHandler() conversion.Handler {
	rename := func(from, to string) func(map[string]any) error {
		return func(fields map[string]any) error {
			spec, ok := fields["spec"].(map[string]any)
			if !ok {
				return fmt.Errorf("missing spec")
			}
			if _, found := spec[to]; found {
				return fmt.Errorf("ambiguous %s", to)
			}
			if value, found := spec[from]; found {
				spec[to] = value
				delete(spec, from)
			}
			return nil
		}
	}
	return conversion.Handler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: rename("legacy", "canonical"),
		{Kind: widget, From: "v1beta1", To: "v1alpha1"}: rename("canonical", "legacy"),
	}
}

func annotatedWidgetHandler() conversion.AnnotatedHandler {
	rename := func(from, to string) func(map[string]any, map[string]string) error {
		return func(fields map[string]any, _ map[string]string) error {
			spec, ok := fields["spec"].(map[string]any)
			if !ok {
				return fmt.Errorf("missing spec")
			}
			if _, found := spec[to]; found {
				return fmt.Errorf("ambiguous %s", to)
			}
			if value, found := spec[from]; found {
				spec[to] = value
				delete(spec, from)
			}
			return nil
		}
	}
	return conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix:  "test.example/",
			Convert: rename("legacy", "canonical"),
		},
		{Kind: widget, From: "v1beta1", To: "v1alpha1"}: {
			Prefix:  "test.example/",
			Convert: rename("canonical", "legacy"),
		},
	}
}

func TestReview(t *testing.T) {
	send := func(target string, objects ...runtime.RawExtension) *apiextensions.ConversionResponse {
		t.Helper()
		body, err := json.Marshal(apiextensions.ConversionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
			Request:  &apiextensions.ConversionRequest{UID: "review", DesiredAPIVersion: target, Objects: objects},
		})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		widgetHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/convert", bytes.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code)
		var review apiextensions.ConversionReview
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
		require.Nil(t, review.Request)
		require.NotNil(t, review.Response)
		require.Equal(t, "review", string(review.Response.UID))
		return review.Response
	}
	first := runtime.RawExtension{Raw: []byte(`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"uid":"123","labels":{"a":"b"},"resourceVersion":"9"},"spec":{"legacy":"x","size":9007199254740993},"status":{"ready":true}}`)}
	second := runtime.RawExtension{Raw: []byte(`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{"legacy":"y"}}`)}
	up := send("test.example/v1beta1", first, second)
	require.Equal(t, metav1.StatusSuccess, up.Result.Status)
	require.Len(t, up.ConvertedObjects, 2)
	require.Contains(t, string(up.ConvertedObjects[0].Raw), `"canonical":"x"`)
	require.Contains(t, string(up.ConvertedObjects[0].Raw), `9007199254740993`)
	down := send("test.example/v1alpha1", up.ConvertedObjects...)
	require.Equal(t, metav1.StatusSuccess, down.Result.Status)
	require.Len(t, down.ConvertedObjects, 2)
	require.JSONEq(t, string(first.Raw), string(down.ConvertedObjects[0].Raw))
	require.JSONEq(t, string(second.Raw), string(down.ConvertedObjects[1].Raw))

	for _, response := range []*apiextensions.ConversionResponse{
		send("other.example/v1beta1", first),
		send("test.example/v2", first),
		send("test.example/v1beta1", first, runtime.RawExtension{Raw: []byte(`{"apiVersion":"test.example/v2","kind":"Widget"}`)}),
		send("test.example/v1beta1", first, runtime.RawExtension{Raw: []byte(`{"apiVersion":"test.example/v1alpha1","kind":"Widget"}`)}),
	} {
		require.Equal(t, metav1.StatusFailure, response.Result.Status)
		require.NotEmpty(t, response.Result.Message)
		require.Empty(t, response.ConvertedObjects)
	}
	w := httptest.NewRecorder()
	widgetHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/convert", nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestAnnotatedMarkerIsNotCheckedAsSecret(t *testing.T) {
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix:         "test.example/",
			MarkerValues:   map[string]string{"test.example/marker": "legacy-ca"},
			SensitivePaths: []string{"spec.password"},
			Convert: func(_ map[string]any, annotations map[string]string) error {
				annotations["test.example/marker"] = "legacy-ca"
				return nil
			},
		},
	}
	response := annotatedResponse(t, handler, "test.example/v1beta1",
		`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"name":"x"},"spec":{"password":"legacy-ca"}}`)
	require.Equal(t, metav1.StatusSuccess, response.Result.Status)
	var converted map[string]any
	require.NoError(t, json.Unmarshal(response.ConvertedObjects[0].Raw, &converted))
	require.Equal(t, "legacy-ca", converted["metadata"].(map[string]any)["annotations"].(map[string]any)["test.example/marker"])
}

func TestAnnotatedReviewPreservesMetadataAndRoundTripsAnnotations(t *testing.T) {
	const prefix = "example.storage.deckhouse.io/"
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: prefix,
			Convert: func(fields map[string]any, annotations map[string]string) error {
				spec := fields["spec"].(map[string]any)
				spec["canonical"] = spec["legacy"]
				delete(spec, "legacy")
				annotations[prefix+"legacy-field"] = "legacy"
				return nil
			},
		},
		{Kind: widget, From: "v1beta1", To: "v1alpha1"}: {
			Prefix: prefix,
			Convert: func(fields map[string]any, annotations map[string]string) error {
				spec := fields["spec"].(map[string]any)
				spec["legacy"] = spec["canonical"]
				delete(spec, "canonical")
				require.Equal(t, "legacy", annotations[prefix+"legacy-field"])
				delete(annotations, prefix+"legacy-field")
				return nil
			},
		},
	}
	send := func(target string, object string) map[string]any {
		body, err := json.Marshal(apiextensions.ConversionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
			Request: &apiextensions.ConversionRequest{
				UID: "review", DesiredAPIVersion: target,
				Objects: []runtime.RawExtension{{Raw: []byte(object)}},
			},
		})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, conversion.Path, bytes.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code)
		var review apiextensions.ConversionReview
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
		require.Equal(t, metav1.StatusSuccess, review.Response.Result.Status)
		var result map[string]any
		require.NoError(t, json.Unmarshal(review.Response.ConvertedObjects[0].Raw, &result))
		return result
	}

	first := `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"name":"n","namespace":"ns","uid":"u","resourceVersion":"9","labels":{"keep":"yes"},"ownerReferences":[{"name":"owner"}],"annotations":{"example.storage.deckhouse.io/old":"value","other":"keep"}},"spec":{"legacy":"x"}}`
	up := send("test.example/v1beta1", first)
	require.Equal(t, "value", up["metadata"].(map[string]any)["annotations"].(map[string]any)[prefix+"old"])
	require.Equal(t, "keep", up["metadata"].(map[string]any)["annotations"].(map[string]any)["other"])
	down := send("test.example/v1alpha1", string(mustJSON(t, up)))
	require.Equal(t, "keep", down["metadata"].(map[string]any)["annotations"].(map[string]any)["other"])
	require.NotContains(t, down["metadata"].(map[string]any)["annotations"], prefix+"legacy-field")
	require.JSONEq(t, first, string(mustJSON(t, down)))
}

func TestAnnotatedReviewRejectsSensitiveAndOversizedAnnotations(t *testing.T) {
	const prefix = "example.storage.deckhouse.io/"
	newReview := func(handler conversion.AnnotatedHandler, object string) *apiextensions.ConversionResponse {
		body, err := json.Marshal(apiextensions.ConversionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
			Request: &apiextensions.ConversionRequest{
				UID: "review", DesiredAPIVersion: "test.example/v1beta1",
				Objects: []runtime.RawExtension{{Raw: []byte(object)}},
			},
		})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, conversion.Path, bytes.NewReader(body)))
		var review apiextensions.ConversionReview
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
		return review.Response
	}
	sensitive := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: prefix, SensitivePaths: []string{"spec.password"},
			Convert: func(fields map[string]any, annotations map[string]string) error {
				annotations[prefix+"secret"] = fields["spec"].(map[string]any)["password"].(string)
				return nil
			},
		},
	}
	response := newReview(sensitive, `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{"password":"secret"}}`)
	require.Equal(t, metav1.StatusFailure, response.Result.Status)
	require.Contains(t, response.Result.Message, "sensitive")

	large := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: prefix,
			Convert: func(_ map[string]any, annotations map[string]string) error {
				annotations[prefix+"large"] = string(bytes.Repeat([]byte("x"), conversion.DefaultMaxAnnotationsBytes))
				return nil
			},
		},
	}
	response = newReview(large, `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{}}`)
	require.Equal(t, metav1.StatusFailure, response.Result.Status)
	require.Contains(t, response.Result.Message, "262144")
}

func TestAnnotatedReviewRejectsMetadataAndForeignAnnotationChanges(t *testing.T) {
	tests := []struct {
		name    string
		convert func(map[string]any, map[string]string) error
		secret  string
	}{
		{
			name: "metadata",
			convert: func(fields map[string]any, _ map[string]string) error {
				fields["metadata"] = map[string]any{"name": "changed", "leak": "do-not-report"}
				return nil
			},
			secret: "do-not-report",
		},
		{
			name: "foreign annotation",
			convert: func(_ map[string]any, annotations map[string]string) error {
				annotations["kubectl.kubernetes.io/last-applied-configuration"] = "do-not-report"
				return nil
			},
			secret: "do-not-report",
		},
		{
			name: "invalid qualified name",
			convert: func(_ map[string]any, annotations map[string]string) error {
				annotations["example.storage.deckhouse.io/bad key"] = "do-not-report"
				return nil
			},
			secret: "do-not-report",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const prefix = "example.storage.deckhouse.io/"
			handler := conversion.AnnotatedHandler{
				{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
					Prefix: prefix, Convert: tt.convert,
				},
			}
			response := annotatedResponse(t, handler, "test.example/v1beta1",
				`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"keep","other.example/key":"keep"}},"spec":{}}`)
			require.Equal(t, metav1.StatusFailure, response.Result.Status)
			require.Empty(t, response.ConvertedObjects)
			require.NotContains(t, response.Result.Message, tt.secret)
		})
	}
}

func TestAnnotatedReviewValidatesPrefixesAndPreservesOverlappingDomains(t *testing.T) {
	invalid := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix:  "example.com",
			Convert: func(map[string]any, map[string]string) error { return nil },
		},
	}
	response := annotatedResponse(t, invalid, "test.example/v1beta1",
		`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{}}`)
	require.Equal(t, metav1.StatusFailure, response.Result.Status)

	const prefix = "example.com/"
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: prefix,
			Convert: func(_ map[string]any, annotations map[string]string) error {
				require.NotContains(t, annotations, "example.com.evil/key")
				delete(annotations, "foreign.example/key")
				return nil
			},
		},
	}
	object := `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"annotations":{"example.com.evil/key":"keep","foreign.example/key":"keep"}},"spec":{}}`
	response = annotatedResponse(t, handler, "test.example/v1beta1", object)
	require.Equal(t, metav1.StatusSuccess, response.Result.Status)
	var converted map[string]any
	require.NoError(t, json.Unmarshal(response.ConvertedObjects[0].Raw, &converted))
	require.Equal(t, "keep", converted["metadata"].(map[string]any)["annotations"].(map[string]any)["example.com.evil/key"])
	require.Equal(t, "keep", converted["metadata"].(map[string]any)["annotations"].(map[string]any)["foreign.example/key"])
}

func TestAnnotatedReviewChecksSensitiveValuesBeforeAndAfterConversion(t *testing.T) {
	const prefix = "example.com/"
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: prefix, SensitivePaths: []string{"spec.password"},
			Convert: func(fields map[string]any, annotations map[string]string) error {
				annotations[prefix+"password"] = fields["spec"].(map[string]any)["password"].(string) + "-suffix"
				delete(fields["spec"].(map[string]any), "password")
				return nil
			},
		},
		{Kind: widget, From: "v1beta1", To: "v1alpha1"}: {
			Prefix: prefix, SensitivePaths: []string{"spec.password"},
			Convert: func(fields map[string]any, annotations map[string]string) error {
				annotations[prefix+"password"] = fields["spec"].(map[string]any)["password"].(string)
				delete(fields["spec"].(map[string]any), "password")
				return nil
			},
		},
	}
	for _, object := range []struct {
		version string
		body    string
	}{
		{"test.example/v1alpha1", `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{"password":"plain-secret"}}`},
		{"test.example/v1beta1", fmt.Sprintf(`{"apiVersion":"test.example/v1beta1","kind":"Widget","metadata":{},"spec":{"password":%q}}`, base64.StdEncoding.EncodeToString([]byte("plain-secret")))},
	} {
		response := annotatedResponse(t, handler, map[string]string{
			"test.example/v1alpha1": "test.example/v1beta1",
			"test.example/v1beta1":  "test.example/v1alpha1",
		}[object.version], object.body)
		require.Equal(t, metav1.StatusFailure, response.Result.Status)
		require.Empty(t, response.ConvertedObjects)
		require.NotContains(t, response.Result.Message, "secret")
	}
}

func TestAnnotatedReviewSensitiveShortValuesAndKeys(t *testing.T) {
	const prefix = "example.com/"
	successHandler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: prefix, SensitivePaths: []string{"spec.password"},
			Convert: func(_ map[string]any, annotations map[string]string) error {
				annotations[prefix+"legacy-ca"] = "true"
				return nil
			},
		},
	}
	object := `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"annotations":{"example.com/legacy-ca":"true"}},"spec":{"password":"t"}}`
	response := annotatedResponse(t, successHandler, "test.example/v1beta1", object)
	require.Equal(t, metav1.StatusSuccess, response.Result.Status)
	var converted map[string]any
	require.NoError(t, json.Unmarshal(response.ConvertedObjects[0].Raw, &converted))
	require.Equal(t, "true", converted["metadata"].(map[string]any)["annotations"].(map[string]any)[prefix+"legacy-ca"])

	for name, callback := range map[string]func(map[string]any, map[string]string) error{
		"exact value": func(_ map[string]any, annotations map[string]string) error {
			annotations[prefix+"marker"] = "t"
			return nil
		},
		"key suffix": func(_ map[string]any, annotations map[string]string) error {
			annotations[prefix+"t"] = "marker"
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			handler := conversion.AnnotatedHandler{
				{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
					Prefix: prefix, SensitivePaths: []string{"spec.password"}, Convert: callback,
				},
			}
			response := annotatedResponse(t, handler, "test.example/v1beta1",
				`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"namespace":"ns","name":"short"},"spec":{"password":"t"}}`)
			require.Equal(t, metav1.StatusFailure, response.Result.Status)
			require.Empty(t, response.ConvertedObjects)
			require.Contains(t, response.Result.Message, "ns/short")
			require.NotContains(t, response.Result.Message, "password")
		})
	}
}

func TestAnnotatedReviewDoesNotForwardCallbackError(t *testing.T) {
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: "example.com/",
			Convert: func(map[string]any, map[string]string) error {
				return fmt.Errorf("password=%s", "do-not-forward")
			},
		},
	}
	response := annotatedResponse(t, handler, "test.example/v1beta1",
		`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{}}`)
	require.Equal(t, metav1.StatusFailure, response.Result.Status)
	require.NotContains(t, response.Result.Message, "do-not-forward")
	require.NotContains(t, response.Result.Message, "password=")
}

func TestAnnotatedReviewAnnotationLimitIncludesForeignAnnotations(t *testing.T) {
	const prefix = "example.com/"
	const foreign = "foreign.example/key"
	const allowed = prefix + "marker"
	makeHandler := func() conversion.AnnotatedHandler {
		return conversion.AnnotatedHandler{
			{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
				Prefix: prefix,
				Convert: func(_ map[string]any, annotations map[string]string) error {
					annotations[allowed] = "x"
					return nil
				},
			},
		}
	}
	valueLength := conversion.DefaultMaxAnnotationsBytes - len(foreign) - len(allowed) - 1
	object := func(n int) string {
		return `{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"annotations":{"` + foreign + `":"` + strings.Repeat("x", n) + `"}},"spec":{}}`
	}
	require.Equal(t, metav1.StatusSuccess, annotatedResponse(t, makeHandler(), "test.example/v1beta1", object(valueLength)).Result.Status)
	require.Equal(t, metav1.StatusFailure, annotatedResponse(t, makeHandler(), "test.example/v1beta1", object(valueLength+1)).Result.Status)
}

func TestAnnotatedReviewBatchFailureHasNoPartialResult(t *testing.T) {
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: "example.com/",
			Convert: func(fields map[string]any, _ map[string]string) error {
				if fields["spec"].(map[string]any)["fail"] == true {
					return fmt.Errorf("conversion failed")
				}
				return nil
			},
		},
	}
	response := annotatedResponse(t, handler, "test.example/v1beta1",
		`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{}}`,
		`{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{},"spec":{"fail":true}}`)
	require.Equal(t, metav1.StatusFailure, response.Result.Status)
	require.Empty(t, response.ConvertedObjects)
}

func annotatedResponse(t *testing.T, handler conversion.AnnotatedHandler, target string, objects ...string) *apiextensions.ConversionResponse {
	t.Helper()
	raw := make([]runtime.RawExtension, len(objects))
	for i, object := range objects {
		raw[i] = runtime.RawExtension{Raw: []byte(object)}
	}
	body, err := json.Marshal(apiextensions.ConversionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
		Request:  &apiextensions.ConversionRequest{UID: "review", DesiredAPIVersion: target, Objects: raw},
	})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, conversion.Path, bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, w.Code)
	var review apiextensions.ConversionReview
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
	return review.Response
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	result, err := json.Marshal(value)
	require.NoError(t, err)
	return result
}

func TestAnnotatedMarkerWrongValueIsChecked(t *testing.T) {
	handler := conversion.AnnotatedHandler{
		{Kind: widget, From: "v1alpha1", To: "v1beta1"}: {
			Prefix: "test.example/", MarkerValues: map[string]string{"test.example/legacy-ca": "1"},
			SensitivePaths: []string{"spec.password"},
			Convert: func(_ map[string]any, annotations map[string]string) error {
				annotations["test.example/legacy-ca"] = "legacy-ca"
				return nil
			},
		},
	}
	body := []byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","request":{"uid":"marker-wrong","desiredAPIVersion":"test.example/v1beta1","objects":[{"apiVersion":"test.example/v1alpha1","kind":"Widget","metadata":{"name":"x"},"spec":{"password":"legacy-ca"}}]}}`)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/convert", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), "Failure")
}

func TestReviewReturnsMetadataForAnObjectWithoutIt(t *testing.T) {
	route := conversion.Route{Kind: schema.GroupKind{Group: "example.io", Kind: "Widget"}, From: "v1", To: "v2"}
	body := `{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","request":{"uid":"review","desiredAPIVersion":"example.io/v2",
		"objects":[{"apiVersion":"example.io/v1","kind":"Widget","status":{"observedGeneration":1}}]}}`
	for name, handler := range map[string]http.Handler{
		"plain": conversion.Handler{route: func(map[string]any) error { return nil }},
		"annotated": conversion.AnnotatedHandler{route: {
			Prefix:  "example.io/",
			Convert: func(map[string]any, map[string]string) error { return nil },
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, conversion.Path, strings.NewReader(body)))
			var review apiextensions.ConversionReview
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
			require.Equal(t, metav1.StatusSuccess, review.Response.Result.Status, review.Response.Result.Message)
			require.JSONEq(t, `{"apiVersion":"example.io/v2","kind":"Widget","metadata":{},"status":{"observedGeneration":1}}`,
				string(review.Response.ConvertedObjects[0].Raw))
		})
	}
}
