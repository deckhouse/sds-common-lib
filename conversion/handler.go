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
	"strings"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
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

// AnnotatedRoute configures a conversion callback that may preserve
// non-sensitive, version-specific data in annotations.
//
// The callback receives only annotations whose keys start with Prefix. All
// other metadata is kept by the handler and is not exposed to the callback.
// SensitivePaths are dot-separated paths relative to the fields map. Values
// found at those paths must not be copied verbatim to an annotation.
type AnnotatedRoute struct {
	Prefix string
	// MarkerValues declares exact non-secret annotation key/value pairs used as
	// conversion state markers. Only an exact declared pair is exempted from
	// sensitive-value checks.
	MarkerValues   map[string]string
	SensitivePaths []string
	Convert        func(fields map[string]any, annotations map[string]string) error
}

// AnnotatedHandler serves conversion reviews for routes with annotation
// support. It is separate from Handler so existing routes keep their API and
// behavior unchanged.
type AnnotatedHandler map[Route]AnnotatedRoute

// DefaultMaxAnnotationsBytes is Kubernetes' aggregate annotation size limit.
const DefaultMaxAnnotationsBytes = 256 << 10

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

func (h AnnotatedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, DefaultMaxBodyBytes)
}

// WithMaxBodyBytes overrides the entire review size limit, not the per-object
// size. Non-positive values use DefaultMaxBodyBytes.
func (h AnnotatedHandler) WithMaxBodyBytes(limit int64) http.Handler {
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.serve(w, r, limit)
	})
}

func (h Handler) serve(w http.ResponseWriter, r *http.Request, limit int64) {
	serve(w, r, limit, func(req *apiextensions.ConversionRequest) ([]runtime.RawExtension, error) {
		return h.convert(req)
	})
}

func (h AnnotatedHandler) serve(w http.ResponseWriter, r *http.Request, limit int64) {
	serve(w, r, limit, func(req *apiextensions.ConversionRequest) ([]runtime.RawExtension, error) {
		return h.convert(req)
	})
}

func serve(w http.ResponseWriter, r *http.Request, limit int64, convert func(*apiextensions.ConversionRequest) ([]runtime.RawExtension, error)) {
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
	objects, err := convert(req)
	result := metav1.Status{Status: metav1.StatusSuccess}
	if err != nil {
		result = metav1.Status{Status: metav1.StatusFailure, Message: err.Error()}
	}
	review.Request = nil
	review.Response = &apiextensions.ConversionResponse{UID: req.UID, ConvertedObjects: objects, Result: result}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

func (h AnnotatedHandler) convert(req *apiextensions.ConversionRequest) ([]runtime.RawExtension, error) {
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
		route, ok := h[Route{Kind: gvk.GroupKind(), From: gvk.Version, To: target.Version}]
		if gvk.Group != target.Group || !ok || route.Convert == nil {
			return nil, fmt.Errorf("no annotated conversion for %s from %s to %s", objectContext(i, &obj), gvk, target)
		}
		if err := validatePrefix(route.Prefix); err != nil {
			return nil, fmt.Errorf("invalid annotation prefix for %s from %s to %s", objectContext(i, &obj), gvk, target)
		}
		context := objectContext(i, &obj)
		fields := obj.Object
		metadata, present := fields["metadata"]
		annotations, err := allowedAnnotations(metadata, route.Prefix)
		if err != nil {
			return nil, fmt.Errorf("read metadata for %s: %w", context, err)
		}
		originalAnnotations := cloneAnnotations(annotations)
		delete(fields, "metadata")
		delete(fields, "apiVersion")
		delete(fields, "kind")
		sensitiveValues := sensitiveFieldValues(fields, route.SensitivePaths)
		if err := route.Convert(fields, annotations); err != nil {
			return nil, fmt.Errorf("conversion callback failed for %s from %s to %s", context, gvk, target)
		}
		if _, found := fields["metadata"]; found {
			return nil, fmt.Errorf("conversion changed metadata for %s from %s to %s", context, gvk, target)
		}
		if err := validateAnnotations(annotations, originalAnnotations, fields, route.SensitivePaths, sensitiveValues, route.Prefix, route.MarkerValues); err != nil {
			return nil, fmt.Errorf("annotation validation failed for %s from %s to %s: %w", context, gvk, target, err)
		}
		delete(fields, "metadata")
		// kube-apiserver rejects a converted object without metadata, and it sends
		// such objects itself when it works out field ownership of server-side apply.
		if !present {
			metadata = map[string]any{}
		}
		if err := setAllowedAnnotations(metadata, annotations, route.Prefix); err != nil {
			return nil, fmt.Errorf("write metadata for %s: %w", context, err)
		}
		if err := validateMetadataAnnotations(metadata); err != nil {
			return nil, fmt.Errorf("write metadata for %s: %w", context, err)
		}
		fields["metadata"] = metadata
		obj.SetGroupVersionKind(target.WithKind(gvk.Kind))
		out[i].Raw, err = obj.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", context, err)
		}
	}
	return out, nil
}

func objectContext(index int, obj *unstructured.Unstructured) string {
	return fmt.Sprintf("object %d %s/%s", index, obj.GetNamespace(), obj.GetName())
}

func allowedAnnotations(metadata any, prefix string) (map[string]string, error) {
	result := map[string]string{}
	if metadata == nil {
		return result, nil
	}
	md, ok := metadata.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("metadata is not an object")
	}
	raw, ok := md["annotations"]
	if !ok {
		return result, nil
	}
	annotations, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("metadata.annotations is not an object")
	}
	for key, value := range annotations {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("annotation %q is not a string", key)
		}
		result[key] = text
	}
	return result, nil
}

func setAllowedAnnotations(metadata any, allowed map[string]string, prefix string) error {
	for key := range allowed {
		if !strings.HasPrefix(key, prefix) || !validAnnotationKey(key) {
			return fmt.Errorf("conversion returned an invalid annotation")
		}
	}
	md, ok := metadata.(map[string]any)
	if !ok {
		return fmt.Errorf("metadata is not an object")
	}
	raw, ok := md["annotations"]
	if !ok {
		raw = map[string]any{}
		md["annotations"] = raw
	}
	annotations, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("metadata.annotations is not an object")
	}
	for key := range annotations {
		if strings.HasPrefix(key, prefix) {
			delete(annotations, key)
		}
	}
	for key, value := range allowed {
		annotations[key] = value
	}
	if len(annotations) == 0 {
		delete(md, "annotations")
	}
	return nil
}

func validateAnnotations(annotations, original map[string]string, fields map[string]any, sensitivePaths []string, previous []string, prefix string, markerValues map[string]string) error {
	values := append(append([]string(nil), previous...), sensitiveFieldValues(fields, sensitivePaths)...)
	for key := range annotations {
		if !validAnnotationKey(key) {
			return fmt.Errorf("conversion returned an invalid annotation")
		}
	}
	for key, annotation := range annotations {
		if old, unchanged := original[key]; unchanged && old == annotation {
			continue
		}
		if expected, marker := markerValues[key]; marker && annotation == expected {
			continue
		}
		suffix := strings.TrimPrefix(key, prefix)
		for _, value := range values {
			if sensitiveMatch(annotation, value) || sensitiveMatch(suffix, value) {
				return fmt.Errorf("conversion returned a sensitive value in an annotation")
			}
		}
	}
	return nil
}

const MinSensitiveSubstringLen = 8

func sensitiveMatch(candidate, sensitive string) bool {
	if sensitive == "" {
		return false
	}
	if candidate == sensitive {
		return true
	}
	return len(sensitive) >= MinSensitiveSubstringLen && strings.Contains(candidate, sensitive)
}

func cloneAnnotations(annotations map[string]string) map[string]string {
	clone := make(map[string]string, len(annotations))
	for key, value := range annotations {
		clone[key] = value
	}
	return clone
}

func validatePrefix(prefix string) error {
	if !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("annotation prefix must end with slash")
	}
	if errs := validation.IsDNS1123Subdomain(strings.TrimSuffix(prefix, "/")); len(errs) != 0 {
		return fmt.Errorf("annotation prefix is not a DNS subdomain")
	}
	return nil
}

func validAnnotationKey(key string) bool {
	return len(validation.IsQualifiedName(key)) == 0
}

func sensitiveFieldValues(fields map[string]any, paths []string) []string {
	var result []string
	for _, path := range paths {
		value, ok := fieldPath(fields, path)
		if !ok {
			continue
		}
		text, ok := value.(string)
		if ok && text != "" {
			result = append(result, text)
		}
	}
	return result
}

func validateMetadataAnnotations(metadata any) error {
	md, ok := metadata.(map[string]any)
	if !ok {
		return fmt.Errorf("metadata is not an object")
	}
	raw, ok := md["annotations"]
	if !ok {
		return nil
	}
	annotations, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("metadata.annotations is not an object")
	}
	var total int
	for key, value := range annotations {
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("annotation %q is not a string", key)
		}
		total += len(key) + len(text)
	}
	if total > DefaultMaxAnnotationsBytes {
		return fmt.Errorf("annotations exceed %d bytes", DefaultMaxAnnotationsBytes)
	}
	return nil
}

func fieldPath(fields map[string]any, path string) (any, bool) {
	var current any = fields
	for _, part := range strings.Split(path, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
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
		if !present {
			metadata = map[string]any{}
		}
		fields["metadata"] = metadata
		obj.SetGroupVersionKind(target.WithKind(gvk.Kind))
		out[i].Raw, err = obj.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("encode object %d: %w", i, err)
		}
	}
	return out, nil
}
