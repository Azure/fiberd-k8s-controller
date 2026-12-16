# fiberd-k8s-controller

![A tenant applies a CapacityGrant once. The controller reconciles it into one Deployment and one Service, Kubernetes schedules the grant Pod, and the Pod fetches its own signed grant from the controller with a bound token. fiberd in the Pod verifies the grant, warms the zygote and joins the Service. Callers then dial each grant Pod's address over mutual TLS with that Pod's grant, verify the Service name its certificate carries, Clone a fiber from the warm zygote, get its endpoint and fence, and connect to it directly.](./docs/images/controller-hero.svg)

fiberd serves fast clones of one container template under signed capacity grants.
This controller lets a tenant ask for that capacity with a `CapacityGrant` object, and it runs the matching fiberd grant Pod.
A grant Pod is an ordinary Kubernetes Pod that runs fiberd for exactly one grant.
The [design](./docs/design/controller.md) explains how the pieces fit.
[What is settled](./docs/design/settled.md) lists the decisions that are closed.

## Install a release

A release names the controller image by digest, in its `install.yaml` and in its chart. Take a tag from the [releases](https://github.com/Azure/fiberd-k8s-controller/releases). The cluster needs cert-manager and its csi-driver first, as [Install](#install) says.

Apply the release's manifest, then create the GrantPolicy and onboard tenants as steps 2 and 3 of [Install](#install) say.

```bash
kubectl apply -f https://github.com/Azure/fiberd-k8s-controller/releases/download/<tag>/install.yaml
```

Or install its chart, where the version is the tag without its `v`. The chart creates the GrantPolicy and onboards tenants from its `grantPolicy` and `tenants` values.

```bash
helm install fiberd-k8s-controller oci://ghcr.io/azure/charts/fiberd-k8s-controller --version <version> --namespace fiberd-system --create-namespace
```

Helm does not upgrade CRDs. Before `helm upgrade`, apply the CRDs from the same chart version:

```bash
helm show crds oci://ghcr.io/azure/charts/fiberd-k8s-controller --version <version> > fiberd-crds.yaml &&
kubectl apply --server-side -f fiberd-crds.yaml
```

If the apply reports field ownership conflicts, compare the live CRDs with the release's CRDs. Retry with `--force-conflicts` only if the release should overwrite those fields. Proceed with `helm upgrade` only after the CRDs are updated.

[Releasing](./docs/releasing.md) says how to verify a release.

## Install

The cluster needs [cert-manager](https://cert-manager.io/docs/installation/) and its [csi-driver](https://cert-manager.io/docs/usage/csi-driver/) installed first. The controller and every grant Pod take their certificates from them, so neither starts without them.

1. Apply the install with `kubectl apply -k config/default`. Every object in it is a built-in kind, a CRD or a cert-manager object, so one apply is enough.
2. Edit the images in `config/samples/fiberd_v1alpha1_grantpolicy.yaml`, then create the GrantPolicy named default with `kubectl apply -f config/samples/fiberd_v1alpha1_grantpolicy.yaml`.
3. Onboard each tenant namespace with the `config/tenant` component, as its [comment](./config/tenant/kustomization.yaml) shows. [Run one namespace per tenant application](./docs/design/settled.md#tenants).

The GrantPolicy comes before the first tenant because the admission policy fails closed. Until a GrantPolicy named default exists, every create and update of a CapacityGrant is refused.
On an upgrade from a version without the policy, create default right after the apply. Until it exists, existing grants accept no update, finalizer removal included.

The GrantPolicy's `runtimes` is a ceiling no namespace passes, and the sample holds `hyperlight` alone. A namespace may use a runtime in `defaultRuntimes`, or one it carries as the label `runtimes.fiberd.io/<runtime>: "true"`, if the ceiling holds it. Whoever may update a Namespace can set that label, so a tenant must not hold that right. To run hyperlight through a device plugin, set `--hyperlight-device-resource` on the controller to the name the plugin registers. The [design](./docs/design/controller.md#the-objects) says what it needs.

Grant Pods serve mutual TLS only, and every CapacityGrant must name its caller's key in `callerThumbprint`. On an upgrade from a version that served plaintext, set it on every CapacityGrant before the apply. A `callerThumbprint` written for a fiberd from before Azure/fiberd#105 bound grants to the caller's public key is the x5t#S256 hash of the caller's certificate. Replace it with the RFC 7638 thumbprint of the certificate's public key. A grant without it reports `InvalidSpec`, accepts no spec change that leaves it unset, and its old plaintext Pods are refused their next renewal, so they stop within a lease. Its metadata can still be updated, finalizers included.

Grant Pods cannot request host port mappings. When upgrading from a version without this guard, inspect existing CapacityGrants, their Deployments, and their Pods for nonzero `hostPort` or nonempty `hostIP`. Remove those values from grant templates and fix any other `InvalidSpec` errors that block rollout. An invalid grant leaves its previous Deployment in place, even if its current template no longer requests a host port. If a rollout stalls after the grant is corrected, an administrator can delete the affected Deployment with foreground cascading deletion so the old ReplicaSets and Pods are removed. This can interrupt service. Whether the Deployment rolls out or is recreated, confirm it no longer requests host bindings and that the old Pods are gone.

Admission policies hold ClusterIssuer `fiberd-ca` to two kinds of leaf, as the [design](./docs/design/controller.md#security) says: a serving certificate for a grant Pod or the controller, and a client certificate for a caller. A caller's Certificate sets `usages: [client auth]`, no `dnsNames` and no `isCA`, and lives 2160 hours at most, which cert-manager's default of 90 days meets. Only the ServiceAccounts `cert-manager` and `cert-manager-csi-driver` in namespace `cert-manager` may create a CertificateRequest for `fiberd-ca`. Where they run under other names, install with the Helm chart and set `certManager` to them. The policies check a Certificate only when it is created or its spec changes, and cert-manager renews a stored Certificate from the CSR it builds, which no policy reads. So on an upgrade from a version without them, list the Certificates whose `issuerRef.name` is `fiberd-ca` before the apply and recreate any that break the rules. A metadata update does not check them again. The policies check a Pod only when it is created, so also delete any running Pod whose csi volume names `fiberd-ca` and breaks the rules, since its volume is not checked again and keeps renewing.

When the upgrade rolls a grant Pod, the Pod no longer gets a CPU limit its template does not set, and its CPU request is no longer raised to its limit. Unless the tenant sets a CPU limit equal to its request, the Pod is Burstable instead of Guaranteed. A namespace whose ResourceQuota covers `limits.cpu`, or whose LimitRange has any CPU rule that needs a limit (a default, a max or a maxLimitRequestRatio), needs a CPU limit in the grant's template, or its Pod is refused or limited. The CapacityGrant is still admitted, and the refusal shows only as ReplicaSet events, so on an upgrade the rolled Pods in such a namespace do not come back until the template sets one.

The controller signs the caller binding as the `cnf` `jkt` of [Azure/fiberd#105](https://github.com/Azure/fiberd/issues/105), and a grant Pod refuses a grant for another Pod's UID only since [Azure/fiberd#107](https://github.com/Azure/fiberd/pull/107). A Pod serves a caller's grant only while its own grant holds since [Azure/fiberd#121](https://github.com/Azure/fiberd/pull/121). A grant Pod's image therefore needs fiberd [v0.4.0](https://github.com/Azure/fiberd/releases/tag/v0.4.0) or later, the version go.mod pins.

A CapacityGrant's zygote is either a command in the image or an artifact fiberd pulls by digest from a registry. A cluster admin opts in to registries by listing repositories in the GrantPolicy's `registries`, and until then every registry grant is refused. Plain HTTP passes only under an entry that spells `http://`. fiberd pulls anonymously today, so only public repositories work. On runtime `hyperlight` the artifact is a sealed Hyperlight snapshot that the helper restores, so the grant needs its seal key, and one without `sealKeySecretName` is refused at admission. Such a grant also needs a helper whose `--version` advertises `template-dir`.

Either zygote may name a Secret in the grant's namespace whose `seal-key.json` key holds the tenant's seal key, which seals the grant's deltas and opens sealed artifacts. Each namespace keeps its own key. These fields replace the `-registry` and `-delta-seal-key` args, which a tenant can no longer set.

A grant may also set `spec.endpointMode: handoff` so fiberd listens on port 8485 and routes caller TLS sockets by server name (terminated in the fiber on `proc` and `runc`, or in the host helper outside guest memory on `hyperlight`, which needs a fiberd image with [Azure/fiberd#133](https://github.com/Azure/fiberd/pull/133) and a helper advertising `handoff`). fiberd stores its generated key in the Pod's state volume. The key survives container restarts, but replacement Pods have distinct TLS identities.

The effective `endpointMode` cannot change after creation. Unset and `direct` are equivalent. To switch modes, create another grant and move callers once it is ready. Parked sessions do not carry over.

On `proc` and `runc`, HANDOFF cannot be combined with registry mobility (`-delta-registry`). The restored Fiber retains its original TLS key, which would not match the key derived for a replacement Pod.

```yaml
spec:
  zygote:
    digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    registry: ghcr.io/team-a/zygotes
    sealKeySecretName: team-a-seal-key
```

What a CapacityGrant may set is [settled](./docs/design/settled.md#what-a-capacitygrant-may-set), and the admission policy refuses the rest.

A tenant's caller fetches the grants of a CapacityGrant's Pods with a client certificate from `fiberd-ca` whose key the CapacityGrant names, as the [design](./docs/design/controller.md#how-a-caller-gets-its-grants) describes.

The project is under construction. The work is tracked in the issues of this repository.
