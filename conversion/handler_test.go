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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	second := runtime.RawExtension{Raw: []byte(`{"apiVersion":"test.example/v1alpha1","kind":"Widget","spec":{"legacy":"y"}}`)}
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
