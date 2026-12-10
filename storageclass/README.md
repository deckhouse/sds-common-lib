# Storage resource engine

The packages `storageclass`, `snapshotclass`, `backendsecret`, `inuse` and
`nodeplacement` provide mechanics for module controllers. They do not import module
CRDs, a snapshot client or a logging implementation. The caller owns validation,
driver-specific fields, dependency ordering, conditions, events, and CR finalizers.

## Public entry points

```go
// inuse
SecretUsage(ctx context.Context, reader client.Reader, secret types.NamespacedName, drivers []string) (Usage, error)
PersistentVolumeUsage(ctx context.Context, reader client.Reader, drivers []string, match func(*corev1.PersistentVolume) bool) (Usage, error)
StorageClassUsage(ctx context.Context, reader client.Reader, name string) (Usage, error)
(Usage).InUse() bool
(Usage).String() string
IsInUse(err error) bool

// storageclass
Build(owner client.Object, spec Spec, opts BuildOptions) *storagev1.StorageClass
Reconcile(ctx context.Context, c client.Client, desired *storagev1.StorageClass, opts Options) (Outcome, error)
Delete(ctx context.Context, c client.Client, uncachedReader client.Reader, name string, opts Options) (Outcome, error)

// snapshotclass
Build(name string, spec Spec, opts Options) *unstructured.Unstructured
Reconcile(ctx context.Context, c client.Client, desired *unstructured.Unstructured, opts Options) (Outcome, error)
Delete(ctx context.Context, c client.Client, uncachedReader client.Reader, name string, opts Options) (Outcome, error)

// backendsecret
Reconcile(ctx context.Context, c client.Client, uncachedReader client.Reader, desired *corev1.Secret, opts Options) (Outcome, error)
Delete(ctx context.Context, c client.Client, uncachedReader client.Reader, key types.NamespacedName, opts Options) (Outcome, error)

// nodeplacement
NodePredicate() predicate.Predicate
Matches(node *corev1.Node, selection Selection) (bool, error)
LabelDiff(node *corev1.Node, maintained map[string]string, selected, attached bool) Diff
(*Reconciler).Apply(ctx context.Context) (Result, error)
(*Reconciler).Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error)
(*Reconciler).SetupWithManager(mgr manager.Manager, name string, triggers ...source.Source) error
```

Each resource package returns a typed `Outcome`. A non-nil error takes precedence
over the outcome. `RecreateFailed` additionally reports a completed deletion
followed by a failed creation; the next pass creates from desired state.
`AlreadyExists` is a create race with no error: requeue to read and check ownership.
`WaitingForDeletion`, `AlreadyExists` and `snapshotclass.CRDAbsent` map through
`Outcome.Reason()` to `conditions.ReasonWaitingForDependency`; successful completed
operations map to `ReasonReconciled`. `NotOwned` is returned by StorageClass, Secret
and VolumeSnapshotClass Delete when the ownership label is missing or foreign:
the object (including its finalizers) is untouched, the error is nil, and the owner
may release its own finalizer. `NotOwned.Reason()` is `ReasonReconciled`; it does
not assert that the foreign object has been deleted. Reconcile still returns
`*ForeignError` for the same object.

In-use protection returns an error, not a dedicated outcome. `*inuse.Error` carries
`Usage` and implements `Reason()` as `ReasonInUse`. Use `inuse.IsInUse(err)` to
detect it even through wrapped or joined errors and select a longer requeue;
use `errors.As` when the usage details are needed. `*ForeignError` maps to
`ReasonReconcileFailed`. Ordinary API errors retain their identity
for `apierrors.IsConflict`, RBAC handling, and controller-runtime retries.

`Usage` contains an exact `Count` and at most five sorted `Names` for each of PV,
unbound PVC, VolumeAttachment and VolumeSnapshotContent. Namespaced samples use
`namespace/name`. Its `String()` is bounded and stable across list order changes.

## Caller contract

Set `storageclass.Options.UncachedReader = mgr.GetAPIReader()` for
`storageclass.Reconcile`, and pass the same reader explicitly to `storageclass.Delete`,
`backendsecret.Reconcile/Delete` and `snapshotclass.Delete`. StorageClass Delete
requires a non-nil reader even with DeleteAlways; StorageClass Reconcile requires
one when immutable fields change and the class must be recreated, even with
DeleteAlways. Secret Delete requires one even with SkipUsageCheck. SnapshotClass
Delete requires one when the CRD is present.

All three Delete paths confirm a cached NotFound through the uncached reader.
If it finds the object, deletion continues with that copy, including ownership
and applicable usage checks. Uncached read errors are returned; only a confirmed
NotFound completes teardown without a deletion request. After a successful Delete
request, the uncached reader also verifies absence so a cache miss cannot hide an
object retained by another finalizer. VolumeSnapshotClass needs this explicit
reader because controller-runtime can cache unstructured objects when
`client.CacheOptions.Unstructured` is true.

HPE's manager cache only includes its controller namespace;
using that cache for PVC discovery would miss users elsewhere. `inuse` readers
must be cluster-wide. The default StorageClass deletion policy is
`DeleteWhenUnused`: both deletion and recreation reject a class used by PVs or
unbound PVCs before deleting the existing object. `DeleteAlways` opts out of both
usage checks, but recreation still needs the uncached reader to verify deletion.
`IgnoredLabelPrefixes` belongs only to `storageclass.BuildOptions`.

An empty Drivers list is a configuration error in the usage scanners, Secret
Reconcile/Delete, and node placement. `SkipUsageCheck` (Secret) and `SkipAttachmentCheck`
(nodes) are explicit opt-outs. Secret Reconcile validates drivers
and the uncached reader before any API access, unless SkipUsageCheck is set. Ordinary Secret updates do
not scan dependents.

The checks fail closed on API errors, including forbidden snapshot reads. Only a
missing snapshot kind/resource is treated as empty. Usage rules are:

| Scanner | Released/Failed PV with Retain | Bound/Available PV | Other users |
| --- | --- | --- | --- |
| `StorageClassUsage` | Excluded regardless of attachments | Counts when storageClassName matches | Unbound PVCs with the class count; bound PVCs are represented by their PV |
| `SecretUsage` | Excluded only without any attachment, following csi-ceph's `needsSecrets` | Counts when driver and Secret reference match | Matching attachments count regardless of status.attached; Delete-policy snapshot contents with a matching driver and deletion Secret count, Retain contents do not |

Other PV phases and reclaim policies remain protected by both scanners when
their respective matching criteria hold.
The node removal guard likewise retains nodes while a matching attachment exists,
including pending attach/detach, as the Huawei removal path does.

All usage lists use Limit/Continue pagination. If a controller-runtime cache
returns `continue-not-supported`, the truncated page is discarded and List is
repeated once without Limit/Continue to obtain the complete cached result.
Snapshot contents remain
unstructured because both spec.driver and spec.deletionPolicy are required:
PartialObjectMetadata cannot answer that question, and metadata List followed by
individual Get calls would add requests and a race between the two reads.
`PersistentVolumeUsage` accepts a predicate over PVs, including synthetic PVs for
inline attachments, so a module can match volumeAttributes or aggregate config.
It returns PV and attachment usage, without assuming any particular Secret keys.

There is no cross-resource transaction between listing dependents and deleting a
resource. A module must prevent new provisioning during teardown, keep its own CR
finalizer until all dependent teardown steps finish, and enforce dependencies that
are not encoded as CSI SecretRefs or the sidecars' deletion-secret annotations.
The engine does not discover credentials hidden in TridentBackendConfig or in an
aggregate driver configuration, nor does it protect individual entries removed
from an aggregate Secret by an update.

Deletion releases only the configured finalizer and uses UID/resourceVersion
preconditions. A foreign finalizer yields `WaitingForDeletion`, without an
immediate create attempt. Recreation is delete/create, not atomic; retry after
errors or waits. Annotations from the old object (including is-default-class) merge underneath
desired annotations during immediate recreation. Only our finalizer is installed
on the replacement; foreign finalizers are left for their controllers on the old
object. A failed Create returns RecreateFailed plus its API error; retry creates
from desired. Foreign annotations are lost when recreation spans passes, whether
due to foreign finalizers or RecreateFailed, unless the caller persists them in
desired state. When an owned StorageClass is already terminating while its owner
is alive, Reconcile releases our finalizer and returns WaitingForDeletion. The
next pass after deletion recreates it from desired state.

All generated resources require a nonempty `ManagedBy` option. The Options of
storageclass, backendsecret and snapshotclass also accept `LegacyManagedBy []string`.
An existing label equal to ManagedBy or an explicitly listed legacy value counts
as ours. Reconcile replaces a legacy label with ManagedBy; Delete accepts it
without requiring an adoption pass first and still applies usage protection.
Entries must be nonempty and differ from ManagedBy; invalid options fail before
API reads. Duplicate legacy entries are harmless. Builders always emit ManagedBy.
For the HPE migration, set ManagedBy to `csi-hpe` and LegacyManagedBy to
`[]string{"d8-hpe-storage-class-controller"}`.

Missing labels are never accepted as legacy ownership. A different StorageClass
provisioner or snapshot class driver remains a `ForeignError` in Reconcile, even
with an accepted label. Delete checks ownership labels only; it has no desired
provisioner/driver argument. Adoption of unlabelled resources remains a separate
migration decision. Builders do not add
owner references, so garbage collection cannot bypass the module's usage checks.

StorageClass labels are authoritative: exactly the desired Build labels, including
managed-by, replace the old set. Removing a CR label therefore removes it from the
StorageClass. Annotations stay merged; RemoveAnnotationKeys removes obsolete owned
keys. Secret and VolumeSnapshotClass metadata retain merge semantics, with
RemoveLabelKeys and RemoveAnnotationKeys available. Desired keys win over removal
lists when both specify the same key. Empty ignored label prefixes are ignored.

Secret Data is authoritative. StringData folds into Data with StringData taking
precedence. Type changes and data changes on an existing Immutable=true Secret
return a typed `backendsecret.MutationError`, without exposing credentials. A
terminating Secret still receives data, labels and annotations updates. Its own
finalizer is then released only after an uncached usage check reports no users;
when users exist, Reconcile returns WaitingForDeletion and an inuse.Error. No new
finalizer is added during termination. NotFound or Conflict when updating a
terminating Secret returns WaitingForDeletion without error; the caller requeues.
Reconcile again after deletion to recreate.

Every create path clears resourceVersion, UID, timestamps, generation,
managedFields, deletion grace period and selfLink on a copy of the desired object.
The caller's desired object remains unchanged. No credential values are logged.

StorageClass parameters, reclaimPolicy and volumeBindingMode trigger recreation;
expansion, mountOptions, allowedTopologies and metadata update in place.
Provisioner changes are rejected. Nil reclaimPolicy/binding mode are normalized
to Delete/Immediate. The envtest test checks this field matrix against the actual
API and verifies changed UIDs on recreation and stable UIDs on mutable updates.

## Node selection and registration

`Selection.Selectors` is a union supporting both MatchLabels and MatchExpressions.
An empty slice selects no nodes; one empty LabelSelector selects every node.
`ReadySchedulableOnly` further filters that union. This makes NetApp's policy:

```go
selection := nodeplacement.Selection{
    Selectors: []metav1.LabelSelector{{}},
    ReadySchedulableOnly: true,
}
```

The selector callback reads the config Secret or connection CRs. It must return an
error when configuration cannot be read, rather than interpreting that failure as
an empty selection. It may return partial selection plus an error. Valid selectors
still add labels, but any source/selector error disables all removals for the pass. A node with a matching attachment outside the selection retains, and recovers
missing, maintained labels even when the selection is invalid; its name appears in `Result.KeptNodes`. Label keys are
explicitly owned by the configured instance. Yadro control/data-plane instances
must have disjoint label sets to avoid double processing the `-node` label.

`SetupWithManager` watches Nodes and VolumeAttachments and accepts selector-change
sources. For example, a caller can pass `source.Kind(mgr.GetCache(),
&corev1.Secret{}, &handler.TypedEnqueueRequestForObject[*corev1.Secret]{})` with
appropriate predicates. Each event runs the full selection pass, serialized with
one worker. Nodes and attachments are read from the manager cache. Only nodes
about to lose managed labels trigger an additional uncached attachment scan.
This scan runs lazily once per pass, and its result (including an error) is reused
for every remaining node; API pagination or cache fallback can require several
List requests within that single scan.
NodePredicate ignores heartbeat-only changes and watches create/delete, labels,
spec.unschedulable and Ready status transitions. Patches contain only changed
owned label keys, without resourceVersion or optimistic locking. Failed patches
are collected in Result.FailedNodes and an aggregate error; other nodes continue.
NotFound on patch is ignored because the node has already disappeared. The default periodic retry is one minute. `Observe` exposes successful
or partial results without requiring a logger. RBAC must permit cluster-wide
Node and VolumeAttachment list/watch and Node patch.

## Module migration map

The references below were read from each module's `origin/main`, not its working
copy. This change does not migrate any module.

| Module | Mechanical functions replaced | Vendor code retained |
| --- | --- | --- |
| HPE | SC `IdentifyReconcileFuncForStorageClass`, `GetSCDiff`, `reconcileStorageClass{Create,Update,Delete}Func`, `recreateStorageClass`; Secret `ensureConnectionSecret`, `IdentifyReconcileFuncForSecret`, `reconcileSecret{Update,Delete}Func`; VSC `createVolumeSnapshotClass`, `updateVolumeSnapshotClass`, `reconcileVolumeSnapshotClass`, `reconcileVolumeSnapshotClassDelete`, `VolumeSnapshotClassCRDExists`; nodes `reconcileNodeSelector`, add/remove/diff helpers | `ConfigureStorageClass` parameter construction, fsreserve, reserved-parameter validation, `resolveCSPService`, credential fields, connection readiness, config parsing and ignored-prefix loading |
| Hitachi | Same SC lifecycle helpers; `IdentifyReconcileFuncForSecret`, `areSecretsEqual`, `reconcileSecret{Create,Update,Delete}Func`; mechanics of `configureVolumeSnapshotClass`, `reconcileVolumeSnapshotClass`, `reconcileVolumeSnapshotClassDeleteFunc`; `reconcileNodeSelector` and label helpers | serialNumber/poolID/ports/protocol, hostModeOptions and Secret key construction, per-class snapshot parameters, validation and dependency conditions |
| Huawei | SC lifecycle/diff helpers; `IdentifyReconcileFuncForSecret`, `areSecretsEqual`, `reconcileSecret{Create,Update,Delete}Func`; `reconcileNodeSelector` and label/attachment helpers | backend/pool/protocol parameters, config Secret data, source selectors, validation/dependencies; current VSC is Helm-managed (`templates/volumesnapshotclass.yaml`), not a controller function to replace |
| Yadro | SC lifecycle/diff helpers; mechanical compare/write in `secretIsUpToDate`, `reconcileSecretUpdateFunc`, `reconcileSecretDeleteFunc`; node `ReconcileNodeLabels`, `GetNodesBySelectorList`, add/remove/diff/attachment helpers | aggregate `configureClusterConfig`/`marshalClusterConfig`, preserving other connections while removing one entry, certificates, array API probes, capacity, data/control-plane selector extraction; current VSC remains Helm-managed |
| NetApp | SC/VSC/Secret CRUD branches inside `NetappStorageClassReconciler.reconcile/reconcileDelete` and `NetappStorageConnectionReconciler.reconcileNormal/reconcileDelete`; metadata mechanics in `builder.BuildStorageClass` / `BuildVolumeSnapshotClass`; `nodes.EnsureNodeLabels` | `builder.BuildBackendSecret`, CHAP, TridentBackendConfig, backend status and readiness, driver/pool parameters, resource naming and ordering; existing backend Secrets require explicit ownership migration |

`inuse` supplies the missing PV/PVC/attachment/snapshot guard in these teardown
paths; it does not replace vendor connection-to-class dependency checks.

## Verification

Use the existing module cache with no downloads:

```sh
export GOCACHE="$PWD/.cache-r1/go"
export GOTMPDIR="$PWD/.cache-r1/gotmp"
export TMPDIR="$PWD/.cache-r1/tmp"
export GOLANGCI_LINT_CACHE="$PWD/.cache-r1/lint"
export GOFLAGS=-mod=mod GOPROXY=off
export KUBEBUILDER_ASSETS=
mkdir -p "$GOCACHE" "$GOTMPDIR" "$TMPDIR" "$GOLANGCI_LINT_CACHE"
go build ./...
go vet ./...
go test -race ./inuse ./storageclass ./backendsecret ./snapshotclass ./nodeplacement ./internal/managed ./internal/enginetest
~/go/bin/golangci-lint run ./inuse/... ./storageclass/... ./backendsecret/... ./snapshotclass/... ./nodeplacement/... ./internal/...
KUBEBUILDER_ASSETS=/home/duckhawk/.local/share/kubebuilder-envtest/k8s/1.33.0-linux-amd64 go test ./storageclass -run TestAPIServerStorageClassFields -v
```

The StorageClass envtest skips when `KUBEBUILDER_ASSETS` is unset. With it set,
startup failures fail the test. Envtest and the repository's HTTP-server tests
require a process sandbox that permits loopback sockets. Unit tests for the engine
use controller-runtime's fake client and do not need sockets.
