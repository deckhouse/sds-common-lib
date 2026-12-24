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

package conversion

import (
	"context"
	"fmt"
	"slices"

	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
)

func storageVersion(crd *v1.CustomResourceDefinition) (string, error) {
	for _, v := range crd.Spec.Versions {
		if v.Storage && v.Served && slices.Contains(crd.Status.StoredVersions, v.Name) {
			return v.Name, nil
		}
	}
	return "", fmt.Errorf("%s: no served storage version confirmed by status.storedVersions", crd.Name)
}

// CheckVersionRemoval checks a fresh CRD before changing spec.versions. It
// cannot establish that a migration ran: the installer can prune status itself.
func CheckVersionRemoval(crd *v1.CustomResourceDefinition, old string) error {
	if _, err := storageVersion(crd); err != nil {
		return err
	}
	for _, v := range crd.Spec.Versions {
		if v.Name == old {
			if v.Storage || slices.Contains(crd.Status.StoredVersions, old) {
				return fmt.Errorf("%s: %s is still a storage or stored version", crd.Name, old)
			}
			return nil
		}
	}
	return fmt.Errorf("%s: %q is already absent from spec.versions", crd.Name, old)
}

// RewriteStorage lists across all namespaces and submits unchanged objects in
// the current storage version. Pass a fresh CRD and the expected webhook.
// Call only after all API servers have switched, with unmasked read access.
// On failure retry the entire pass. This does not edit status.storedVersions.
func RewriteStorage(ctx context.Context, client dynamic.Interface, crd *v1.CustomResourceDefinition, w Webhook) error {
	if !w.Configured(crd) {
		return fmt.Errorf("refusing storage rewrite without the expected conversion webhook")
	}
	version, err := storageVersion(crd)
	if err != nil {
		return err
	}
	resource := client.Resource(schema.GroupVersionResource{Group: crd.Spec.Group, Version: version, Resource: crd.Spec.Names.Plural})
	objects, err := listStored(ctx, resource)
	if err != nil {
		return fmt.Errorf("list %s: %w", crd.Name, err)
	}
	for i := range objects {
		obj := &objects[i]
		if err := rewrite(ctx, resource.Namespace(obj.GetNamespace()), obj); err != nil {
			return fmt.Errorf("rewrite %s %s/%s: %w", crd.Name, obj.GetNamespace(), obj.GetName(), err)
		}
	}
	return nil
}

// listStored returns every stored object or an error. In Kubernetes 1.31.0-1.31.7
// and 1.32.0-1.32.3 the watch cache silently and permanently misses an object
// written while its conversion failed, and it serves a LIST without a resource
// version. These versions read a LIST at an exact revision from etcd, so the
// first request only learns the current revision.
func listStored(ctx context.Context, resource dynamic.ResourceInterface) ([]unstructured.Unstructured, error) {
	var objects []unstructured.Unstructured
	err := retry.OnError(retry.DefaultRetry, apierrors.IsResourceExpired, func() error {
		objects = nil
		current, err := resource.List(ctx, metav1.ListOptions{Limit: 1})
		if err != nil {
			return err
		}
		opts := metav1.ListOptions{
			Limit: 500, ResourceVersion: current.GetResourceVersion(), ResourceVersionMatch: metav1.ResourceVersionMatchExact,
		}
		for {
			page, err := resource.List(ctx, opts)
			if err != nil {
				return err
			}
			objects = append(objects, page.Items...)
			if page.GetContinue() == "" {
				return nil
			}
			// The token carries the revision; the API rejects both together.
			opts = metav1.ListOptions{Limit: 500, Continue: page.GetContinue()}
		}
	})
	return objects, err
}

func rewrite(ctx context.Context, resource dynamic.ResourceInterface, obj *unstructured.Unstructured) error {
	name, uid := obj.GetName(), obj.GetUID()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if obj == nil {
			current, err := resource.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			// A replacement was created in the new version.
			if current.GetUID() != uid {
				return nil
			}
			obj = current
		}
		_, err := resource.Update(ctx, obj, metav1.UpdateOptions{})
		obj = nil // A retry must read the concurrent writer's changes.
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}
