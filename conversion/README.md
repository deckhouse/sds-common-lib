# CRD conversion in a CSI module

Serve `apiextensions.k8s.io/v1` on the module's own HTTPS webhook server.
Register **both** directions for each kind and version pair before startup;
there is no implicit hub or fallback. A callback receives the object's fields
without `apiVersion`, `kind` and `metadata`. Edit only fields that differ,
including status if necessary, and return an error on ambiguous input. Never
include credentials in errors: the API server forwards failures to callers.
Test round trips with real schemas (see `envtest_test.go`).

```go
// Module startup. up and down are module functions of type func(map[string]any) error.
kind := schema.GroupKind{Group: "storage.deckhouse.io", Kind: "YadroTatlinUnifiedStorageClass"}
handlers[conversion.Path] = conversion.Handler{
    {Kind: kind, From: "v1alpha1", To: "v1beta1"}: up,
    {Kind: kind, From: "v1beta1", To: "v1alpha1"}: down,
}
enabled, err := webhookserver.AddFromEnv(mgr, handlers)
if err != nil { return err }
if !enabled { return fmt.Errorf("conversion requires WEBHOOKS_BIND_ADDRESS") }
```

Expose `/convert` through a Service (example: `controller-webhook`, port 443).
Set `WEBHOOKS_BIND_ADDRESS` and `WEBHOOKS_CERT_DIR`, mount the serving key and
certificate with the Service DNS name, and provide its CA bundle separately.
Run two serving replicas with a PodDisruptionBudget (`minAvailable: 1`);
serve on both, not just on the elected leader. Use one reconciler for writes.
Restrict ingress to the webhook port to API servers (NetworkPolicy or equivalent
control-plane firewall rules); do not publish the endpoint externally. The
handler limits the entire batched review to 32 MiB by default and returns
HTTP 413 above it. Use `routes.WithMaxBodyBytes(limit)` on a `conversion.Handler`
before registration to tune for expected batch sizes and available memory.

```go
// Reconcile at startup and on CA rotation. crds is the client returned by
// apiextensions clientset.ApiextensionsV1().CustomResourceDefinitions().
names := []string{"yadrotatlinunifiedstorageclasses.storage.deckhouse.io"}
w := conversion.Webhook{Namespace: "d8-csi-yadro-tatlin-unified",
    Name: "controller-webhook", CABundle: caPEM}
if err := conversion.EnsureConversion(ctx, crds, names, w); err != nil { return err }
// In the readiness check, use a fresh GET and the latest CA for each CRD.
for _, name := range names {
    crd, err := crds.Get(ctx, name, metav1.GetOptions{})
    if err != nil { return err }
    if !w.Configured(crd) { return fmt.Errorf("conversion not configured for %s", name) }
}
```

Keep the server's own readiness check too. During CA rollover trust both CAs
until all replicas use the new certificate. Extend the allowlist and routes
together, only for the module's own multi-version CRDs. Example ClusterRole rule:

```yaml
- apiGroups: [apiextensions.k8s.io]
  resources: [customresourcedefinitions]
  resourceNames: [yadrotatlinunifiedstorageclasses.storage.deckhouse.io]
  verbs: [get, update, patch]
```

## Storage transition

1. Serve the new version without making it storage. Until configuration and
   endpoint readiness are confirmed, clients must write the old version:
   strategy `None` changes the version without renaming fields. A readiness
   check alone does not block such writes.
2. Switch storage to the version preferred by kubectl. After propagation to all
   API servers, immediately run `conversion.RewriteStorage(ctx, dynamicClient, crd, w)`
   with a fresh CRD and `list/get/update` on the custom resources in all namespaces.
   Keep the CRD and conversion stable throughout. On any failure repeat the pass.
   Verify the migration before disabling the module: the Service will disappear.
3. Kubernetes does not automatically remove old entries from `status.storedVersions`.
   Only after a verified complete pass, have a separately authorized migration
   step remove the retired entry via `customresourcedefinitions/status` with a
   resourceVersion precondition. The library never clears this evidence itself.
4. Check `conversion.CheckVersionRemoval(freshCRD, "v1alpha1")` **before**
   applying a manifest without the version: the installer can prune status
   without migrating data. Block removal on error. Keep the old API served for
   at least two module minor releases and alert on old-format resources.

### Sensitive fields during migration

Run the migration only with access to **unmasked** data. On Deckhouse, for
resources with `x-kubernetes-sensitive-data`, grant the migration identity
`list/get/update` on `<resource>/sensitive` as well as the main resource.
Without that access a LIST or GET may return `<omitted>`; submitting it back
can replace real credentials. Verify the permissions before starting, without
logging the objects. Example ClusterRole rule for the migration identity:

```yaml
- apiGroups: [storage.deckhouse.io]
  resources:
    - yadrotatlinunifiedstorageconnections
    - yadrotatlinunifiedstorageconnections/sensitive
  verbs: [list, get, update]
```
