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

// Package conversion serves CRD conversion reviews and manages the transition
// between storage versions for a module's own resources.
package conversion

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Route identifies a directed conversion. From and To are versions without the group.
type Route struct {
	Kind     schema.GroupKind
	From, To string
}

// Handler serves apiextensions.k8s.io/v1 ConversionReviews. Register both
// directions before serving; callbacks must be safe for concurrent calls.
// Each callback edits one object's fields in place, excluding type and object
// metadata. A missing route fails the entire review.
type Handler map[Route]func(fields map[string]any) error

// DefaultMaxBodyBytes allows batched reviews while bounding each request.
const DefaultMaxBodyBytes int64 = 32 << 20

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, DefaultMaxBodyBytes)
}

// WithMaxBodyBytes overrides the entire review size limit, not the per-object
// size. Non-positive values use DefaultMaxBodyBytes.
func (h Handler) WithMaxBodyBytes(limit int64) http.Handler {
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.serve(w, r, limit)
	})
}

func (h Handler) serve(w http.ResponseWriter, r *http.Request, limit int64) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "expected POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "conversion review too large", http.StatusRequestEntityTooLarge)
		return
	}
	var review apiextensions.ConversionReview
	if err != nil || json.Unmarshal(body, &review) != nil ||
		review.APIVersion != apiextensions.SchemeGroupVersion.String() || review.Kind != "ConversionReview" ||
		review.Request == nil || review.Request.UID == "" {
		http.Error(w, "invalid v1 ConversionReview", http.StatusBadRequest)
		return
	}
	req := review.Request
	objects, err := h.convert(req)
	result := metav1.Status{Status: metav1.StatusSuccess}
	if err != nil {
		result = metav1.Status{Status: metav1.StatusFailure, Message: err.Error()}
	}
	review.Request = nil
	review.Response = &apiextensions.ConversionResponse{UID: req.UID, ConvertedObjects: objects, Result: result}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

func (h Handler) convert(req *apiextensions.ConversionRequest) ([]runtime.RawExtension, error) {
	target, err := schema.ParseGroupVersion(req.DesiredAPIVersion)
	if err != nil || target.Group == "" || target.Version == "" || len(req.Objects) == 0 {
		return nil, fmt.Errorf("invalid desired API version or empty object list")
	}
	out := make([]runtime.RawExtension, len(req.Objects))
	for i, raw := range req.Objects {
		var obj unstructured.Unstructured
		if err := obj.UnmarshalJSON(raw.Raw); err != nil {
			return nil, fmt.Errorf("decode object %d: %w", i, err)
		}
		gvk := obj.GroupVersionKind()
		fn := h[Route{Kind: gvk.GroupKind(), From: gvk.Version, To: target.Version}]
		if gvk.Group != target.Group || fn == nil {
			return nil, fmt.Errorf("no conversion from %s to %s", gvk, target)
		}
		fields := obj.Object
		metadata, present := fields["metadata"]
		delete(fields, "metadata")
		delete(fields, "apiVersion")
		delete(fields, "kind")
		if err := fn(fields); err != nil {
			return nil, fmt.Errorf("convert object %d from %s to %s: %w", i, gvk, target, err)
		}
		delete(fields, "metadata")
		if present {
			fields["metadata"] = metadata
		}
		obj.SetGroupVersionKind(target.WithKind(gvk.Kind))
		out[i].Raw, err = obj.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("encode object %d: %w", i, err)
		}
	}
	return out, nil
}
