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

// Package modulehooks contains reusable Kubernetes operations for module lifecycle hooks.
package modulehooks

import (
	"context"
	"errors"
	"fmt"
	"slices"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CustomResource identifies a resource whose finalizers must be released when
// the module is removed. Namespaced resources are listed only in Namespace.
type CustomResource struct {
	Group      string
	Version    string
	Kind       string
	Namespaced bool
}

// DeleteOptions identifies the module-owned resources and finalizers. Only
// finalizers listed in Finalizers are removed; unrelated finalizers stay intact.
type DeleteOptions struct {
	Namespace             string
	Provisioners          []string
	CustomResources       []CustomResource
	WebhookConfigurations []string
	Finalizers            []string
}

// RemoveOnDelete releases the module's finalizers from resources it manages
// and removes named legacy webhook configurations. The caller must provide a
// client with schemes for core/v1, storage/v1 and admissionregistration/v1.
// Errors are combined so that one failed resource does not hide others.
func RemoveOnDelete(ctx context.Context, cl client.Client, opts DeleteOptions) error {
	if opts.Namespace == "" || len(opts.Finalizers) == 0 {
		return fmt.Errorf("namespace and at least one owned finalizer are required")
	}

	var result error
	secrets := &corev1.SecretList{}
	if err := cl.List(ctx, secrets, client.InNamespace(opts.Namespace)); err != nil {
		result = errors.Join(result, fmt.Errorf("list Secrets: %w", err))
	} else {
		for i := range secrets.Items {
			result = errors.Join(result, stripFinalizers(ctx, cl, &secrets.Items[i], opts.Finalizers))
		}
	}

	configMaps := &corev1.ConfigMapList{}
	if err := cl.List(ctx, configMaps, client.InNamespace(opts.Namespace)); err != nil {
		result = errors.Join(result, fmt.Errorf("list ConfigMaps: %w", err))
	} else {
		for i := range configMaps.Items {
			result = errors.Join(result, stripFinalizers(ctx, cl, &configMaps.Items[i], opts.Finalizers))
		}
	}

	if len(opts.Provisioners) != 0 {
		classes := &storagev1.StorageClassList{}
		if err := cl.List(ctx, classes); err != nil {
			result = errors.Join(result, fmt.Errorf("list StorageClasses: %w", err))
		} else {
			for i := range classes.Items {
				if slices.Contains(opts.Provisioners, classes.Items[i].Provisioner) {
					result = errors.Join(result, stripFinalizers(ctx, cl, &classes.Items[i], opts.Finalizers))
				}
			}
		}
	}

	for _, resource := range opts.CustomResources {
		gvk := schema.GroupVersionKind{Group: resource.Group, Version: resource.Version, Kind: resource.Kind}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		listOpts := []client.ListOption{}
		if resource.Namespaced {
			listOpts = append(listOpts, client.InNamespace(opts.Namespace))
		}
		if err := cl.List(ctx, list, listOpts...); err != nil {
			if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
				result = errors.Join(result, fmt.Errorf("list %s: %w", gvk, err))
			}
			continue
		}
		for i := range list.Items {
			result = errors.Join(result, stripFinalizers(ctx, cl, &list.Items[i], opts.Finalizers))
		}
	}

	for _, name := range opts.WebhookConfigurations {
		webhook := &admissionv1.ValidatingWebhookConfiguration{}
		err := cl.Get(ctx, client.ObjectKey{Name: name}, webhook)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("get ValidatingWebhookConfiguration %s: %w", name, err))
			continue
		}
		if err := cl.Delete(ctx, webhook); err != nil && !apierrors.IsNotFound(err) {
			result = errors.Join(result, fmt.Errorf("delete ValidatingWebhookConfiguration %s: %w", name, err))
		}
	}
	return result
}

func stripFinalizers(ctx context.Context, cl client.Client, obj client.Object, owned []string) error {
	if !hasOwnedFinalizer(obj.GetFinalizers(), owned) {
		return nil
	}
	key := client.ObjectKeyFromObject(obj)
	gvk := obj.GetObjectKind().GroupVersionKind()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := obj.DeepCopyObject().(client.Object)
		if err := cl.Get(ctx, key, current); err != nil {
			return client.IgnoreNotFound(err)
		}
		remaining := slices.DeleteFunc(slices.Clone(current.GetFinalizers()), func(name string) bool {
			return slices.Contains(owned, name)
		})
		if len(remaining) == len(current.GetFinalizers()) {
			return nil
		}
		before := current.DeepCopyObject().(client.Object)
		current.SetFinalizers(remaining)
		return cl.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		return fmt.Errorf("remove finalizers from %s %s: %w", gvk.Kind, key, err)
	}
	return nil
}

func hasOwnedFinalizer(current, owned []string) bool {
	for _, finalizer := range current {
		if slices.Contains(owned, finalizer) {
			return true
		}
	}
	return false
}
