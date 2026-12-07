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

// Package inuse finds Kubernetes objects that still need a backend resource.
// Readers must cover the whole cluster, including PVCs in every namespace.
// A namespace-scoped manager cache is not sufficient. Repeat a check with an
// uncached APIReader immediately before deletion; a check is not an atomic
// barrier against new consumers, so the module must also stop new provisioning.
package inuse

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/conditions"
)

const (
	// ProvisionerSecretName is external-provisioner's PV deletion credential annotation.
	ProvisionerSecretName = "volume.kubernetes.io/provisioner-deletion-secret-name"
	// ProvisionerSecretNamespace is the namespace of the PV deletion credential.
	ProvisionerSecretNamespace = "volume.kubernetes.io/provisioner-deletion-secret-namespace"
	// SnapshotSecretName is external-snapshotter's content deletion credential annotation.
	SnapshotSecretName = "snapshot.storage.kubernetes.io/deletion-secret-name"
	// SnapshotSecretNamespace is the namespace of the snapshot deletion credential.
	SnapshotSecretNamespace = "snapshot.storage.kubernetes.io/deletion-secret-namespace"
)

// KindUsage contains an exact count and at most five sorted example names.
// Namespaced objects use namespace/name.
type KindUsage struct {
	Count int
	Names []string
}

func summarize(names []string) KindUsage {
	slices.Sort(names)
	return KindUsage{Count: len(names), Names: slices.Clone(names[:min(5, len(names))])}
}

// Usage contains the dependents found during one read of the API.
type Usage struct {
	PersistentVolumes      KindUsage
	PersistentVolumeClaims KindUsage
	VolumeAttachments      KindUsage
	VolumeSnapshotContents KindUsage
}

// InUse reports whether any dependent was found.
func (u Usage) InUse() bool {
	return u.PersistentVolumes.Count+u.PersistentVolumeClaims.Count+u.VolumeAttachments.Count+u.VolumeSnapshotContents.Count > 0
}

// String returns a stable, bounded description suitable for a condition message.
func (u Usage) String() string {
	var parts []string
	for _, k := range []struct {
		name  string
		usage KindUsage
	}{
		{"PersistentVolumes", u.PersistentVolumes}, {"PersistentVolumeClaims", u.PersistentVolumeClaims},
		{"VolumeAttachments", u.VolumeAttachments}, {"VolumeSnapshotContents", u.VolumeSnapshotContents},
	} {
		if k.usage.Count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s [%s]", k.usage.Count, k.name, strings.Join(k.usage.Names, ", ")))
		}
	}
	if len(parts) == 0 {
		return "no dependents"
	}
	return strings.Join(parts, "; ")
}

// Error blocks deletion and carries the usage for conditions.ReasonInUse.
type Error struct {
	Resource string
	Usage    Usage
}

func (e *Error) Error() string { return fmt.Sprintf("%s is in use: %s", e.Resource, e.Usage) }

// IsInUse reports whether err contains an *Error, including wrapped or joined
// errors. Callers may use it to select a longer requeue interval for dependents.
func IsInUse(err error) bool {
	var used *Error
	return errors.As(err, &used)
}

// Reason returns the shared condition reason.
func (*Error) Reason() string { return conditions.ReasonInUse }

func references(csi *corev1.CSIPersistentVolumeSource, key types.NamespacedName) bool {
	if csi == nil {
		return false
	}
	for _, ref := range []*corev1.SecretReference{csi.ControllerPublishSecretRef, csi.NodeStageSecretRef, csi.NodePublishSecretRef, csi.ControllerExpandSecretRef, csi.NodeExpandSecretRef} {
		if ref != nil && ref.Name == key.Name && ref.Namespace == key.Namespace {
			return true
		}
	}
	return false
}
func annotationsReference(a map[string]string, nameKey, nsKey string, key types.NamespacedName) bool {
	return a[nameKey] == key.Name && a[nsKey] == key.Namespace
}

// ConfigurationError identifies missing safety configuration.
type ConfigurationError struct{ Message string }

// Error describes the configuration problem.
func (e *ConfigurationError) Error() string { return e.Message }

// Reason maps a configuration error to the shared condition vocabulary.
func (*ConfigurationError) Reason() string { return conditions.ReasonReconcileFailed }

// ValidateDrivers rejects an empty driver list or empty driver names.
func ValidateDrivers(drivers []string) error {
	if len(drivers) == 0 || slices.Contains(drivers, "") {
		return &ConfigurationError{Message: "nonempty CSI Drivers are required"}
	}
	return nil
}

const pageSize int64 = 500

func pages(ctx context.Context, reader client.Reader, list client.ObjectList, visit func() error) error {
	token := ""
	for {
		if err := reader.List(ctx, list, client.Limit(pageSize), client.Continue(token)); err != nil {
			return err
		}
		accessor, err := meta.ListAccessor(list)
		if err != nil {
			return err
		}
		next := accessor.GetContinue()
		// controller-runtime's cache truncates limited lists and returns this
		// unexported sentinel instead of a usable continuation token.
		if next == "continue-not-supported" {
			if err := reader.List(ctx, list); err != nil {
				return err
			}
			return visit()
		}
		if err := visit(); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		if next == token {
			return fmt.Errorf("list returned a repeated continuation token")
		}
		token = next
	}
}

// PersistentVolumeUsage scans CSI PVs and VolumeAttachments using a module's
// predicate (for example matching volumeAttributes or aggregate configuration).
// The predicate also receives synthetic PVs for inline attachment sources.
// A Released/Failed Retain PV without an attachment needs no further CSI calls;
// Bound/Available PVs still count, matching csi-ceph's needsSecrets rule.
// Attachments count regardless of status.attached. Reads are paginated and must
// cover the cluster. Drivers and match are required; the predicate must not mutate PVs.
func PersistentVolumeUsage(ctx context.Context, reader client.Reader, drivers []string, match func(*corev1.PersistentVolume) bool) (Usage, error) {
	var u Usage
	if err := ValidateDrivers(drivers); err != nil {
		return u, err
	}
	if reader == nil || match == nil {
		return u, &ConfigurationError{Message: "reader and PV predicate are required"}
	}
	vas := &storagev1.VolumeAttachmentList{}
	attached := map[string]bool{}
	attachments := map[string][]string{}
	var vaNames []string
	err := pages(ctx, reader, vas, func() error {
		for _, va := range vas.Items {
			src := va.Spec.Source
			// Any attachment keeps the PV's credentials, even if its attacher differs.
			if src.PersistentVolumeName != nil {
				attached[*src.PersistentVolumeName] = true
			}
			if !slices.Contains(drivers, va.Spec.Attacher) {
				continue
			}
			if src.PersistentVolumeName != nil {
				attachments[*src.PersistentVolumeName] = append(attachments[*src.PersistentVolumeName], va.Name)
			}
			if src.InlineVolumeSpec != nil && src.InlineVolumeSpec.CSI != nil && slices.Contains(drivers, src.InlineVolumeSpec.CSI.Driver) {
				pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: va.Name}, Spec: *src.InlineVolumeSpec.DeepCopy()}
				if match(pv) {
					vaNames = append(vaNames, va.Name)
				}
			}
		}
		return nil
	})
	if err != nil {
		return u, fmt.Errorf("list VolumeAttachments: %w", err)
	}
	pvs := &corev1.PersistentVolumeList{}
	var pvNames []string
	err = pages(ctx, reader, pvs, func() error {
		for i := range pvs.Items {
			pv := &pvs.Items[i]
			if pv.Spec.CSI == nil || !slices.Contains(drivers, pv.Spec.CSI.Driver) || !match(pv) {
				continue
			}
			terminal := pv.Status.Phase == corev1.VolumeReleased || pv.Status.Phase == corev1.VolumeFailed
			if terminal && pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimRetain && !attached[pv.Name] {
				continue
			}
			pvNames = append(pvNames, pv.Name)
			vaNames = append(vaNames, attachments[pv.Name]...)
		}
		return nil
	})
	if err != nil {
		return u, fmt.Errorf("list PersistentVolumes: %w", err)
	}
	slices.Sort(vaNames)
	vaNames = slices.Compact(vaNames)
	u.PersistentVolumes = summarize(pvNames)
	u.VolumeAttachments = summarize(vaNames)
	return u, nil
}

// SecretUsage finds PVs, attachments and Delete-policy snapshot contents needing
// the Secret. Released/Failed Retain PVs without any attachment are excluded;
// Bound/Available PVs still count. Retain snapshot contents are excluded.
// Unlike StorageClassUsage, attachments keep credentials in use even for terminal
// Retain PVs. Drivers must be nonempty; callers deliberately skipping protection
// must skip this call explicitly. Missing snapshot APIs count as no snapshots.
// Snapshot contents use paginated unstructured reads, not metadata-only reads:
// driver and deletionPolicy are required to decide whether credentials are needed.
func SecretUsage(ctx context.Context, reader client.Reader, secret types.NamespacedName, drivers []string) (Usage, error) {
	if secret.Name == "" || secret.Namespace == "" {
		return Usage{}, &ConfigurationError{Message: "secret namespace and name are required"}
	}
	u, err := PersistentVolumeUsage(ctx, reader, drivers, func(pv *corev1.PersistentVolume) bool {
		return references(pv.Spec.CSI, secret) || annotationsReference(pv.Annotations, ProvisionerSecretName, ProvisionerSecretNamespace, secret)
	})
	if err != nil {
		return u, err
	}
	contents := &unstructured.UnstructuredList{}
	contents.SetGroupVersionKind(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContentList"})
	var names []string
	err = pages(ctx, reader, contents, func() error {
		for _, v := range contents.Items {
			driver, _, err := unstructured.NestedString(v.Object, "spec", "driver")
			if err != nil {
				return err
			}
			policy, _, err := unstructured.NestedString(v.Object, "spec", "deletionPolicy")
			if err != nil {
				return err
			}
			if policy == "Delete" && slices.Contains(drivers, driver) && annotationsReference(v.GetAnnotations(), SnapshotSecretName, SnapshotSecretNamespace, secret) {
				names = append(names, v.GetName())
			}
		}
		return nil
	})
	if err != nil && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return u, fmt.Errorf("list VolumeSnapshotContents: %w", err)
	}
	u.VolumeSnapshotContents = summarize(names)
	return u, nil
}

// StorageClassUsage finds PVs of name and PVCs not yet bound to a PV.
// Released/Failed Retain PVs are excluded regardless of attachments; unlike
// SecretUsage, they no longer need the class. Bound/Available PVs still count.
// Bound claims are represented by their PV. Reads are paginated across namespaces.
func StorageClassUsage(ctx context.Context, reader client.Reader, name string) (Usage, error) {
	var u Usage
	if name == "" || reader == nil {
		return u, &ConfigurationError{Message: "reader and storage class name are required"}
	}
	pvs := &corev1.PersistentVolumeList{}
	var names []string
	err := pages(ctx, reader, pvs, func() error {
		for _, pv := range pvs.Items {
			terminal := pv.Status.Phase == corev1.VolumeReleased || pv.Status.Phase == corev1.VolumeFailed
			if terminal && pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimRetain {
				continue
			}
			if pv.Spec.StorageClassName == name {
				names = append(names, pv.Name)
			}
		}
		return nil
	})
	if err != nil {
		return u, fmt.Errorf("list PersistentVolumes: %w", err)
	}
	u.PersistentVolumes = summarize(names)
	pvcs := &corev1.PersistentVolumeClaimList{}
	names = nil
	err = pages(ctx, reader, pvcs, func() error {
		for _, pvc := range pvcs.Items {
			if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName == name && pvc.Status.Phase != corev1.ClaimBound {
				names = append(names, pvc.Namespace+"/"+pvc.Name)
			}
		}
		return nil
	})
	if err != nil {
		return u, fmt.Errorf("list PersistentVolumeClaims: %w", err)
	}
	u.PersistentVolumeClaims = summarize(names)
	return u, nil
}
