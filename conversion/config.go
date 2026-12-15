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
	"encoding/json"
	"fmt"
	"reflect"

	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	typed "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

// Path is the conversion endpoint on the module's webhook server.
const Path = "/convert"

// Webhook identifies a module Service and the current PEM trust bundle.
// Port defaults to 443.
type Webhook struct {
	Namespace, Name string
	Port            int32
	CABundle        []byte
}

func (w Webhook) desired() *v1.CustomResourceConversion {
	if w.Port == 0 {
		w.Port = 443
	}
	path := Path
	return &v1.CustomResourceConversion{
		Strategy: v1.WebhookConverter,
		Webhook: &v1.WebhookConversion{
			ConversionReviewVersions: []string{"v1"},
			ClientConfig: &v1.WebhookClientConfig{CABundle: w.CABundle, Service: &v1.ServiceReference{
				Namespace: w.Namespace, Name: w.Name, Port: &w.Port, Path: &path,
			}},
		},
	}
}

// Configured checks the persisted configuration, not endpoint availability.
func (w Webhook) Configured(crd *v1.CustomResourceDefinition) bool {
	return crd != nil && w.valid() && reflect.DeepEqual(crd.Spec.Conversion, w.desired())
}

func (w Webhook) valid() bool {
	return w.Namespace != "" && w.Name != "" && w.Port >= 0 && w.Port <= 65535 && len(w.CABundle) > 0
}

// EnsureConversion owns spec.conversion only on the named CRDs. Call at startup
// and on CA rotation. A failure can leave earlier CRDs configured; retry the list.
func EnsureConversion(ctx context.Context, crds typed.CustomResourceDefinitionInterface, names []string, w Webhook) error {
	if !w.valid() || len(names) == 0 {
		return fmt.Errorf("conversion requires CRD names, service and CA bundle")
	}
	for _, name := range names {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			crd, err := crds.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if w.Configured(crd) {
				return nil
			}
			// A typed CRD round trip drops Deckhouse schema extensions such
			// as x-kubernetes-sensitive-data. Never send spec.versions back.
			desired := w.desired()
			patch, err := json.Marshal(map[string]any{
				"metadata": map[string]string{"resourceVersion": crd.ResourceVersion},
				"spec": map[string]any{"conversion": map[string]any{
					"strategy": desired.Strategy,
					"webhook": map[string]any{
						"conversionReviewVersions": desired.Webhook.ConversionReviewVersions,
						"clientConfig": map[string]any{
							"url":      nil, // Mutually exclusive with service.
							"service":  desired.Webhook.ClientConfig.Service,
							"caBundle": w.CABundle,
						},
					},
				}},
			})
			if err != nil {
				return err
			}
			_, err = crds.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
			return err
		})
		if err != nil {
			return fmt.Errorf("configure conversion for %q: %w", name, err)
		}
	}
	return nil
}
