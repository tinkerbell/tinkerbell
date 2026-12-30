# Tinkerbell Helm Chart

This Helm chart deploys Tinkerbell, the bare metal provisioning engine that supports network and ISO booting, BMC interactions, metadata service, and a workflow engine.

## Prerequisites

- Kubernetes 1.35+ for the default CaptainOS OSIE, which needs the `ImageVolume` feature.
  Older clusters can enable the feature gate or use HookOS instead. See [CaptainOS](#captainos).
- Helm 3.2.0+
- [cert-manager](https://cert-manager.io), which issues the certificate of the CRD conversion webhook.
  See [CRDs and the conversion webhook](#crds-and-the-conversion-webhook).

## Installation

### Quick Start

```bash
# Get the pod CIDRs to set as trusted proxies
TRUSTED_PROXIES=$(kubectl get nodes -o jsonpath='{.items[*].spec.podCIDR}' | tr ' ' ',')

# Set the IPv4 LoadBalancer IP for Tinkerbell services
LB_IPV4=192.168.2.116
# For IPv6-only services, set publicIPv6 instead of publicIP.
# LB_IPV6=2001:db8:100::116

# Set the artifacts file server URL for the OSIE (CaptainOS or HookOS)
ARTIFACTS_FILE_SERVER=http://192.168.2.117:7173

# Set the IPv6 artifacts file server URL for the OSIE when needed
# ARTIFACTS_FILE_SERVER_V6=http://[2001:db8:100::102]:7173

helm upgrade --install tinkerbell . \
  --create-namespace \
  --namespace tinkerbell \
  --wait \
  --set "trustedProxies={${TRUSTED_PROXIES}}" \
  --set "publicIP=$LB_IPV4" \
  --set "artifactsFileServer=$ARTIFACTS_FILE_SERVER" \
  --set "artifactsFileServerV6=$ARTIFACTS_FILE_SERVER_V6" \
  --set "deployment.agentImageTag=latest" \
  --set "deployment.imageTag=latest"
```

For IPv6-only installs, use `publicIPv6` and `artifactsFileServerV6` instead of
their IPv4 counterparts. Configure the [Service IP families](#service-ip-families)
and [bind addresses](#bind-address-behavior) for IPv6 reachability.

> [!NOTE]  
> The `--set "deployment.agentImageTag=latest"` and `--set "deployment.imageTag=latest"` are only needed when doing a `helm install` from the file location.

### Production Installation

For a production setup, configure the necessary parameters:

```bash
# Get the pod CIDRs to set as trusted proxies
TRUSTED_PROXIES=$(kubectl get nodes -o jsonpath='{.items[*].spec.podCIDR}' | tr ' ' ',')

# Set the IPv4 LoadBalancer IP for Tinkerbell services
LB_IPV4=192.168.2.116
# For IPv6-only services, set publicIPv6 instead of publicIP.
# LB_IPV6=2001:db8:100::116

# Set the artifacts file server URL for the OSIE (CaptainOS or HookOS)
ARTIFACTS_FILE_SERVER=http://192.168.2.117:7173

# Set the IPv6 artifacts file server URL for the OSIE when needed
# ARTIFACTS_FILE_SERVER_V6=http://[2001:db8:100::102]:7173

# Specify the Tinkerbell Helm chart version, here we use the latest release.
TINKERBELL_CHART_VERSION=$(basename $(curl -Ls -o /dev/null -w %{url_effective} https://github.com/tinkerbell/tinkerbell/releases/latest))

helm install tinkerbell oci://ghcr.io/tinkerbell/charts/tinkerbell \
  --version $TINKERBELL_CHART_VERSION \
  --create-namespace \
  --namespace tinkerbell \
  --wait \
  --set "trustedProxies={${TRUSTED_PROXIES}}" \
  --set "publicIP=$LB_IPV4" \
  --set "artifactsFileServer=$ARTIFACTS_FILE_SERVER" \
  --set "artifactsFileServerV6=$ARTIFACTS_FILE_SERVER_V6"
```

For IPv6-only installs, use `publicIPv6` and `artifactsFileServerV6` instead of
their IPv4 counterparts. Configure the [Service IP families](#service-ip-families)
and [bind addresses](#bind-address-behavior) for IPv6 reachability.

### Optional Components

#### CaptainOS

[CaptainOS](https://github.com/tinkerbell/captain) is the default OSIE. Its artifacts are
mounted from an OCI image with an image volume, so the cluster needs the `ImageVolume`
feature (enabled by default in Kubernetes 1.35+).

```yaml
optional:
  captainos:
    enabled: true
    image: ghcr.io/tinkerbell/captain/artifacts:v0.1.0
    flavor: trixie-full  # must match the image: vX.Y.Z is trixie-full, vX.Y.Z-slim is trixie-slim
```

Smee boots `vmlinuz-<flavor>-<arch>` and `initramfs-<flavor>-<arch>` unless
`deployment.envs.smee.ipxeHttpScriptKernelName` and `ipxeHttpScriptInitrdName` are set.
See [CaptainOS](../../docs/technical/CAPTAINOS.md) for details.

#### HookOS

The HookOS section provides downloading and file serving of HookOS artifacts. It is
disabled by default. To use HookOS instead of CaptainOS:

```yaml
optional:
  captainos:
    enabled: false
  hookos:
    enabled: true
    kernelVersion: both  # 5.10, 6.6, both
    arch: both  # x86_64, aarch64, both
    downloadURL: https://github.com/tinkerbell/hook/releases/download/v0.11.1
```

#### Kube-vip

The Kube-vip section provides a Kubernetes LoadBalancer implementation. A LoadBalancer IP is required for Tinkerbell services.

```yaml
optional:
  kubevip:
    enabled: true
    image: ghcr.io/kube-vip/kube-vip:v0.9.1
```

For both the main and OSIE Services, when the Service type is `LoadBalancer`
and one or more load balancer IPs are configured, the chart automatically emits
the `kube-vip.io/loadbalancerIPs` annotation for kube-vip. This applies to
IPv4-only, IPv6-only, and dual-stack configurations. To override a generated
value, set the annotation explicitly in `service.annotations` or
`optional.osie.service.annotations`:

```yaml
service:
  annotations:
    kube-vip.io/loadbalancerIPs: "192.0.2.10,2001:db8::10"
```

## Service IP Families

The main Tinkerbell Service and the OSIE artifact Service have independent
IP-family settings. Configure both when boot clients need to reach Tinkerbell
and download kernel/initramfs artifacts over the same families. OSIE does not
inherit the main Service's settings.

| Value | Main Service | OSIE artifact Service |
|-------|--------------|-----------------------|
| Family policy | `service.ipFamilyPolicy` | `optional.osie.service.ipFamilyPolicy` |
| Family selection and order | `service.ipFamilies` | `optional.osie.service.ipFamilies` |

The defaults are `ipFamilyPolicy: ""` and `ipFamilies: []`. Helm omits both
fields, preserving Kubernetes' default behavior for new Services:

| Kubernetes cluster | Service created with the defaults |
|--------------------|-----------------------------------|
| IPv4-only | Single-stack IPv4 |
| IPv6-only | Single-stack IPv6 |
| Dual-stack | Single-stack, using the cluster's primary Service IP family |

**A dual-stack cluster does not make these Services dual-stack automatically.**
Setting both `publicIP` and `publicIPv6`, both artifact URLs, or two addresses
in the kube-vip annotation does not change the Service's family policy.

### Adapt to the cluster

To use both families where the cluster supports them and fall back to one on
single-stack clusters, set `PreferDualStack` on both Services. Leave
`ipFamilies` unset so Kubernetes selects the available families and their order:

```yaml
service:
  ipFamilyPolicy: PreferDualStack
optional:
  osie:
    service:
      ipFamilyPolicy: PreferDualStack
```

### Require dual-stack

Use `RequireDualStack` when both families are mandatory. Kubernetes rejects
the Service if the cluster does not support dual-stack. This example selects
IPv4 as the primary family; omit `ipFamilies` to keep the cluster's order:

```yaml
service:
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
optional:
  osie:
    service:
      ipFamilyPolicy: RequireDualStack
      ipFamilies: [IPv4, IPv6]
```

### Select IPv6 only

On an IPv6-only cluster, the empty defaults already select IPv6. To explicitly
select IPv6 on a dual-stack cluster, including one whose primary family is
IPv4, configure both Services as follows:

```yaml
service:
  ipFamilyPolicy: SingleStack
  ipFamilies: [IPv6]
optional:
  osie:
    service:
      ipFamilyPolicy: SingleStack
      ipFamilies: [IPv6]
```

Use `[IPv4]` instead to explicitly select IPv4. The selected family must be
supported by the cluster. When upgrading an existing Service, retain its
primary family: Kubernetes allows adding or removing a secondary family but
does not allow changing the primary family in place. See the
[Kubernetes dual-stack Service documentation](https://kubernetes.io/docs/concepts/services-networking/dual-stack/#services).

These examples configure Service IP allocation. Also configure the matching
public addresses and artifact URLs in [Required Values](#required-values),
the families the pod listens on as described in [Listener Families](#listener-families),
the port values described in [Per-Family Ports](#per-family-ports),
and cluster networking and a load balancer that support the requested families.
Service family settings do not reach Smee; whether DHCPv6 runs is decided by
`deployment.envs.globals.listenerFamilies` and
`deployment.envs.smee.dhcpv6Enabled`. Those two settings also decide whether the
DHCP and DHCPv6 Service ports are published at all, so the Service never
advertises a port the pod is not listening on. The OSIE Service settings
apply only when the chart creates that Service; no OSIE Service is created
when its artifact server uses host networking.

## Service NodePorts

The main Tinkerbell Service and the OSIE artifact Service are of type
`LoadBalancer` by default, and Kubernetes then allocates a NodePort for each
of their ports and opens it on every node. Only load balancers that forward
traffic to the nodes' NodePorts use them. Load balancers that send it to the
load balancer IP itself, such as kube-vip and MetalLB, do not. To have
Kubernetes allocate no NodePorts, set `allocateLoadBalancerNodePorts` to
`false` on each Service:

```yaml
service:
  allocateLoadBalancerNodePorts: false
optional:
  osie:
    service:
      allocateLoadBalancerNodePorts: false
```

The default, `null`, omits the field, so Kubernetes applies its own default,
`true`. The chart renders the field only for a Service of type `LoadBalancer`,
the only type Kubernetes accepts it on; Kubernetes honors it from 1.22 on.
Both Services use `externalTrafficPolicy: Local`, so Kubernetes still
allocates their `healthCheckNodePort`; this setting does not change that.

Setting `false` on an existing Service does not release the NodePorts it
already has, and a Helm upgrade does not remove them. Once the field is
`false`, remove `nodePort` from the Service's ports to free them. See the
[Kubernetes documentation](https://kubernetes.io/docs/concepts/services-networking/service/#load-balancer-nodeport-allocation).

## Required Values

| Parameter | Description | Default |
|-----------|-------------|---------|
| `publicIP` | IPv4 address advertised to IPv4 boot clients | `""` |
| `publicIPv6` | IPv6 address advertised to IPv6 boot clients | `""` |
| `trustedProxies` | List of trusted proxy CIDRs | `[]` |
| `artifactsFileServer` | URL for the OSIE artifacts server | `""` |
| `artifactsFileServerV6` | IPv6 URL for the OSIE artifacts server | `""` |

For IPv6 boot flows, set the IPv6-specific values such as `publicIPv6`,
`artifactsFileServerV6`, and `deployment.envs.smee.ipxeScriptTinkServerAddrPortV6`
as needed. Do not rely on a dual-stack DNS name in the IPv4/common values to
make IPv6 clients work; the IPv6 iPXE path uses the IPv6-specific values.
`publicIP` and `publicIPv6` must contain addresses of their named family;
IPv4-mapped IPv6 values such as `::ffff:192.0.2.10` are IPv4 and are not valid
for `publicIPv6`.

`deployment.envs.smee.ipxeScriptSyslogFqdnV6` sets the syslog hostname or IPv6
address for DHCPv6 boot scripts (`auto6.ipxe`). When empty, it uses
`deployment.envs.smee.dhcpv6SyslogIP`. IPv4 scripts continue to use
`ipxeScriptSyslogFqdn`, falling back to `dhcpSyslogIP`. iPXE resolves the selected
hostname on the booting client each time the script runs, so DNS changes take
effect without regenerating the script. Resolution failures emit a warning and
do not prevent booting.

Use an A-only hostname for IPv4 and an AAAA-only hostname for IPv6. The bundled
iPXE resolver prefers AAAA when IPv6 DNS is configured and cannot explicitly
request an address family. An answer from the wrong family is rejected without
changing syslog settings.

For DHCPv6, `deployment.envs.smee.dhcpv6ServerDUID` can be set to a stable
server DUID encoded as raw hex bytes with optional `:` or `-` separators. For
example, a DUID-UUID starts with `00:04` followed by the 16 UUID bytes. When the
value is empty, Tinkerbell uses its automatic fallback DUID behavior. In
production Kubernetes deployments, keep this value stable across Pod restarts
and upgrades, for example by sourcing it from a Secret.

## Listener Families

`deployment.envs.globals.listenerFamilies` selects the IP address families every
listener serves.

| Value | Listeners |
|-------|-----------|
| `ipv4` (default) | IPv4 only |
| `ipv6` | IPv6 only |
| `dual` | both |

**Values for a family that is not served are ignored, not rejected.** One values
file can therefore configure both families, and switching between IPv4-only,
IPv6-only, and dual-stack is a one-line change. Tinkerbell logs the ignored
settings at startup, for example:

```text
"msg":"ignoring flags for address families not being served",
"listenerFamilies":"ipv4","ignoredFlags":["bind-address-v6","public-ip-v6"]
```

This governs the *family* of every listener, including DHCP. It does not turn
services on: each service keeps its own enable value, and the two combine. DHCP
is enabled for both families by default, so `dual` answers DHCPv4 and DHCPv6,
while `ipv6` answers only DHCPv6. Set `deployment.envs.smee.dhcpv6Enabled:
false` to serve IPv6 HTTP, TFTP, syslog, gRPC, and SSH without running a DHCPv6
server, for example where the network already provides one.

Public address auto-detection follows the same rule: a family that is not served
is never detected and never advertised.

This is independent of `service.ipFamilies`, which controls the families
Kubernetes assigns to the Service. Set both; see
[Service IP Families](#service-ip-families).

For the underlying flags and how to verify the result, see
[IP Family Configuration](../../docs/technical/IP_FAMILY_CONFIGURATION.md).

## Bind Address Behavior

Within the families being served, shared services bind one socket per family.
The IPv6 socket is always `IPV6_V6ONLY`, so an IPv6 wildcard never accepts IPv4
traffic and the two families can share a port number.

`deployment.envs.globals.bindAddr` sets the IPv4 bind address and
`deployment.envs.globals.bindAddrV6` sets the IPv6 one. A service-specific bind
address, where available, takes precedence. When a served family has no
configured address, Tinkerbell selects a default:

| Family | Detected address | Default bind address |
|--------|------------------|----------------------|
| IPv4 | yes | the detected IPv4 address |
| IPv4 | no | `0.0.0.0` |
| IPv6 | either | `::` |

The configured public IPv4 and IPv6 values are advertised addresses, possibly
belonging to a load balancer, and do not change these defaults. DHCPv6 uses its
own bind setting, `deployment.envs.smee.dhcpv6BindAddr`, and defaults to `::`.

Setting `dhcpv6BindAddr` alone only changes the DHCPv6 listener; use
`listenerFamilies` to expose the shared services over IPv6.

## Per-Family Ports

Each bind port has an IPv6 counterpart. Leave the IPv6 value empty and it
inherits the IPv4 value, which is the recommended setting:

| IPv4 value | IPv6 value |
|------------|------------|
| `deployment.envs.globals.httpPort` | `deployment.envs.globals.httpPortV6` |
| `deployment.envs.globals.httpsPort` | `deployment.envs.globals.httpsPortV6` |
| `deployment.envs.tinkServer.bindPort` | `deployment.envs.tinkServer.bindPortV6` |
| `deployment.envs.secondstar.bindPort` | `deployment.envs.secondstar.bindPortV6` |
| `deployment.envs.smee.tftpServerBindPort` | `deployment.envs.smee.tftpServerBindPortV6` |
| `deployment.envs.smee.syslogBindPort` | `deployment.envs.smee.syslogBindPortV6` |

**A Service port entry has a single `targetPort` that both families share.**
Kubernetes provides no way to route IPv4 and IPv6 to different container ports
through one Service, so when `listenerFamilies` is `dual` and `service.enabled`
is `true`, each IPv6 value must equal its IPv4 counterpart. The chart fails at
render time rather than creating a listener the Service cannot reach:

```text
deployment.envs.smee.tftpServerBindPortV6 (6969) must equal
deployment.envs.smee.tftpServerBindPort (69): a Service port has a single
targetPort shared by both IP families.
```

Only one family is served in the `ipv4` and `ipv6` modes, so there is no shared
`targetPort` to reconcile and the values may differ. The values belonging to a
family that is not served are ignored, exactly as Tinkerbell ignores them, and
the container ports the pod declares follow whichever family is served.

To bind a different port per family while serving both, set
`service.enabled: false` and reach the pod directly, for example with
`deployment.hostNetwork: true`. Note that `hostNetwork` alone is not enough:
traffic arriving through a Service still lands on `targetPort`.

DHCP and DHCPv6 are unaffected: they have separate Service entries, so
`dhcpBindPort` and `dhcpv6BindPort` may differ. Each declares the container port
it binds, and each entry is published only when its family is served.

## Namespace Scope

`rbac.type` selects one of two profiles, and with `Role`, `rbac.namespaces` selects the namespaces Tinkerbell manages. Every other namespace setting follows from them: the chart derives Tinkerbell's backend namespaces (`TINKERBELL_BACKEND_KUBE_NAMESPACE`) from the same values, so permissions and the watched namespaces cannot drift apart.

```yaml
rbac:
  type: Role
  namespaces: [tink-a, tink-b] # the release namespace is always added
```

| Setting | `ClusterRole` (default) | `Role` |
| --- | --- | --- |
| Backend namespaces | empty: all namespaces | the release namespace plus `rbac.namespaces` |
| RBAC | `ClusterRole` and `ClusterRoleBinding`, including CRDs | a `Role` and `RoleBinding` in each backend namespace, without CRDs |
| CRD migrations (`deployment.envs.globals.enableCRDMigrations`) | off while the chart installs the CRDs (`crds.enabled`), on otherwise | off |
| Cleanup of `v1alpha1` (`deployment.envs.globals.enableV1alpha1Cleanup`) | on | off |
| Leader-election Leases and their `Role` | the release namespace | the release namespace |
| Auto-discovered Hardware | the release namespace | the release namespace |

The chart installs the cluster-scoped CRDs with either profile. Set `crds.enabled` to `false` when the release must not create them. See [CRDs and the conversion webhook](#crds-and-the-conversion-webhook).

`rbac.namespaces` must be empty with `ClusterRole`, which already grants every namespace; rendering fails otherwise. The Role and RoleBinding subjects stay the release service account.

When backend namespaces are set, every part of Tinkerbell reads and writes only in them: Smee, Tootles, Tink Server (including auto-discovery and auto-enrollment), the Tink Controller, Rufio, Second Star, UI auto-login, Hardware references and leader election. Each type is watched once per namespace, because Kubernetes authorizes a cluster-wide watch only against cluster-wide permissions; for the same reason, UI auto-login's "All" view lists each backend namespace in turn. Settings that take a single namespace (auto-discovered Hardware and leader-election Leases) use the backend namespace when there is exactly one, and the release namespace otherwise. The exceptions are the explicit values below, and CRD migrations and the migration of stored objects, which are cluster-scoped. UI user login is not affected; it uses the user's own credentials.

### CRDs and the conversion webhook

The Hardware, Workflow and Job CRDs serve `v1alpha1` and `v1alpha2` and store `v1alpha2`. The API server converts between the two with Tinkerbell's conversion webhook. See the [v1alpha2 migration](../../docs/technical/v1alpha2/MIGRATION.md).

- `crds.enabled` (default `true`): the chart installs the CRDs. It builds those that serve both versions from the per-version CRDs in `crd/bases` and points them at the webhook. The CRDs are kept when the release is uninstalled, because deleting a CRD deletes its objects.
- `crds.v1alpha1` (default `false`): the chart installs the deprecated version, which is the CRDs of the kinds only `v1alpha1` has (Template, WorkflowRuleSet, bmc Machine and bmc Task) and `v1alpha1` of Hardware, Workflow and Job. Without it the chart leaves those four CRDs out and installs the other three with `v1alpha1` listed and not served, so a new cluster has the `v1alpha2` API alone. A cluster that has `v1alpha1` keeps it: the four CRDs are not part of the release and stay until Tinkerbell deletes them, and the chart goes on serving `v1alpha1` of the other three while the cluster does. It reads that from the cluster, so set this to `true` when the chart is rendered without one (`helm template`) for a cluster that still uses `v1alpha1`.
- `crds.storageVersionMigration` (default `true`): the chart creates a `StorageVersionMigration` for Hardware, Workflow and Job, with which the cluster rewrites the objects that are still stored as `v1alpha1`. It is left out in a cluster without the `storagemigration.k8s.io/v1` API. Whoever installs the release needs permission to create these cluster-scoped objects.
- `webhook.enabled` (default `true`): Tinkerbell serves the webhook, and the [validation](#validation) of its objects, on `webhook.port`, behind the `<name>-webhook` Service. A cert-manager `Issuer` and `Certificate` provide its certificate, and cert-manager injects the CA into the CRDs.

Tinkerbell takes `v1alpha1` out of the cluster once nothing of it is left (`deployment.envs.globals.enableV1alpha1Cleanup`): it deletes the four CRDs when none of their kinds has an object, which is when it has replaced every such object with its `v1alpha2` form, and then stops serving `v1alpha1` of Hardware, Workflow and Job. It restarts itself, in place, when those CRDs go. Set `enableV1alpha1Cleanup` to `false` while anything still uses `v1alpha1`. With `crds.v1alpha1: true` and the cleanup on, each upgrade of the release installs `v1alpha1` again, and Tinkerbell takes it out again. See [The cleanup](../../docs/technical/v1alpha2/MIGRATION.md#the-cleanup).

To install the CRDs yourself, apply them as the chart renders them for the release's name, namespace and values, and install the release with `crds.enabled` set to `false`:

```bash
helm template <release> <chart> --namespace <namespace> --values <values file> --set crds.enabled=true --show-only templates/crds.yaml | kubectl apply -f -
```

`helm template` reads no cluster: add `--set crds.v1alpha1=true` for a cluster that still uses `v1alpha1`, and `--api-versions storagemigration.k8s.io/v1` to have the `StorageVersionMigration` objects rendered.

Keep `webhook.enabled`: those CRDs call the same webhook.

With both set to `false`, Tinkerbell installs the CRDs itself when `enableCRDMigrations` is on. It then serves `v1alpha2` only.

Escape hatches:

- **A `ClusterRole` limited to one namespace:** set `deployment.envs.globals.backendKubeNamespace`. CRD migrations stay on.
- **Cleanup of `v1alpha1`:** set `enableV1alpha1Cleanup` to `true` or `false` to override the profile. With `rbac.type: Role`, enabling it also requires separately granting the release service account cluster-scoped permissions to read, update and delete CRDs and to list the four kinds in every namespace.
- **CRD migrations:** set `enableCRDMigrations` to `true` or `false` to override the profile. With `rbac.type: Role`, enabling migrations also requires separately granting the release service account cluster-scoped permissions to manage CRDs.

`deployment.envs.globals.backendKubeNamespace` is deprecated. With `Role` it is one more entry in `rbac.namespaces`; with `ClusterRole` it limits Tinkerbell to that one namespace, as before.

Explicit `autoDiscoveryNamespace` and `leaderElectionNamespace` values are used as given and are not checked against the other settings. By default the Tink Controller and Rufio run in one controller manager, which elects one leader with one Lease: when both have `enableLeaderElection`, their `leaderElectionNamespace` values must be the same, or Tinkerbell does not start. The Lease is `tink-controller.tinkerbell.org`, or `e74dec1a.bmc.tinkerbell.org` when only Rufio elects a leader. The controllers of the one that has `enableLeaderElection: false` run in every replica. With `deployment.envs.globals.enableSharedManager: false` the Tink Controller and Rufio each have a controller manager of their own, with their own cache, client rate limit and Lease (the two named above), so one replica can lead the Tink Controller while another leads Rufio, and their `leaderElectionNamespace` values may differ. The chart grants Lease access only in the namespace described above, so a `leaderElectionNamespace` elsewhere needs its own `Role`. When backend namespaces are set, Tinkerbell only sees Hardware in them, so an `autoDiscoveryNamespace` elsewhere creates Hardware that Tinkerbell then cannot find.

> [!IMPORTANT]
> When `backendKubeNamespace` is set to a namespace other than the release namespace, the leader-election Leases are in that namespace with `ClusterRole`, and in the release namespace with `Role`, which also adds the release namespace to the backend namespaces and puts newly auto-discovered Hardware there. If an upgrade changes the Lease namespace, the old and new pods can both lead during a rolling update until the old pod stops, and Rufio could run a BMC Task twice. Upgrade once with `--set deployment.strategy.type=Recreate`, or scale the Deployment to zero first.

### Validation

With `webhook.validation.enabled` (default `true`) the chart installs a `ValidatingWebhookConfiguration`, and the API server asks Tinkerbell about a `v1alpha2` Hardware, Workflow, Task or Policy before it stores it. An object written through `v1alpha1` is converted first. Tinkerbell rejects what it would fail on once it used the object, and what a CRD schema cannot express:

| Kind | Rejected |
| --- | --- |
| Hardware | A MAC address that another Hardware has, in any namespace Tinkerbell reads. Tinkerbell finds the Hardware of a machine by its MAC address, and finds none when two have it. |
| Workflow | A template in the spec that does not parse, and templates that refer to each other in a cycle. A Workflow created through `v1alpha1` is rendered from its Template and is not checked. |
| Task | A template in the spec that does not parse, and templates that refer to each other in a cycle. |
| Policy | A Quamina pattern that does not compile, and a label selector that is not one. |

Whether a template renders is not checked: that depends on the Hardware and the references of the Workflow that runs. On an update only what the update changes is checked, so an object that was stored before it was validated can still be written. Writes of the status of an object are not validated. Nothing is defaulted.

- `webhook.validation.failurePolicy` (default `Fail`): what the API server does with a write when it cannot reach Tinkerbell. `Fail` rejects the write, so Hardware, Workflows, Tasks and Policies cannot be created or changed while no Tinkerbell pod answers, which includes the moment of an upgrade from a version that has no validation. `Ignore` stores the object unvalidated.
- With backend namespaces set, only objects in those namespaces are validated.
- The Hardware check reads a cache, so two Hardware created at the same moment with one MAC address can both be stored.

Where Tinkerbell installs the CRDs itself, nothing is validated: there is no webhook configuration. The objects it would have rejected fail when they are used, as they did before.

The configuration is generated from the `+kubebuilder:webhook` markers of `pkg/webhooks` by `make manifests`, into `files/webhooks`.

## Hardware Rendering

`deployment.envs.globals.backendKubeRenderingEnabled: true` renders templates in Hardware
specs; see [Hardware templating](../../docs/technical/HARDWARE_TEMPLATING.md). Tinkerbell
then watches every resource type declared in `spec.references`, even references the
policy denies, so it needs `list` and `watch` on them; `get` is needed only for allowed
references. Grant types other than Secrets with `rbac.additionalRoleRules`. With several
backend namespaces, a referenced type is watched in every one of them, so it needs `list`
and `watch` in each; `rbac.additionalRoleRules` are added to the Role in every namespace,
so the chart already grants that. In a namespace without these permissions, the watch
logs `forbidden` errors.

## Additional RBAC Rules

The `rbac.additionalRoleRules` field allows appending custom RBAC policy rules to the Tinkerbell role. Each entry follows the Kubernetes [PolicyRule](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#role-and-clusterrole) schema. There are two mutually exclusive rule types:

**Resource-based rules** (for Kubernetes API resources like configmaps, pods, etc.):

- Required: `apiGroups`, `resources`, `verbs` (all must be arrays of strings)
- Optional: `resourceNames`

**Non-resource URL rules** (for non-resource endpoints like /healthz, /metrics):

- Required: `nonResourceURLs`, `verbs` (both must be arrays of strings)
- `apiGroups`, `resources`, and `resourceNames` must **not** be specified

Resource-based rule:

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set-json 'rbac.additionalRoleRules=[{"apiGroups":[""],"resources":["configmaps"],"verbs":["get","list"]}]'
```

Using `resourceNames` to restrict access to specific resources:

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set-json 'rbac.additionalRoleRules=[{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["my-config"],"verbs":["get"]}]'
```

Non-resource URL rule:

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set-json 'rbac.additionalRoleRules=[{"nonResourceURLs":["/healthz","/metrics"],"verbs":["get"]}]'
```

> [!CAUTION]
> When `rbac.type` is `ClusterRole` (the default), additional rules grant **cluster-wide** access, not just within the release namespace.
> No content-level validation is performed on rule values. Users are responsible for following the principle of least privilege.
> Avoid wildcards (`*`) and privileged verbs (`escalate`, `bind`, `impersonate`) unless absolutely necessary.

## Examples

### Disabling specific services

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.globals.enableSmee=false \
  --set deployment.envs.globals.enableTinkServer=false \
  --set deployment.envs.globals.enableTinkController=false
```

### Enable Auto-Enrollment

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.tinkServer.autoEnrollmentEnabled=true
```

### Configure DHCP Mode

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.smee.dhcpMode=auto-proxy
```

### Configure DHCPv6 Mode

DHCPv6 runs only when the listener families include IPv6.

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.globals.listenerFamilies=dual \
  --set deployment.envs.smee.dhcpv6Mode=reservation
```

### Configure Derived DHCPv6 Mode

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.globals.listenerFamilies=dual \
  --set deployment.envs.smee.dhcpv6Mode=derived \
  --set deployment.envs.smee.dhcpv6DerivedDirectAddressPool=2001:db8:10::/64 \
  --set deployment.envs.smee.dhcpv6DerivedRelayAddressPrefix=64
```

### Serve IPv6 Without Running DHCPv6

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.globals.listenerFamilies=dual \
  --set deployment.envs.smee.dhcpv6Enabled=false
```

### Disable DHCPv6 Netboot Options

```bash
helm install tinkerbell . \
  --namespace tinkerbell \
  --set deployment.envs.smee.dhcpv6EnableNetbootOptions=false
```

## Upgrading from Helm chart version 0.6.2

> [!IMPORTANT]
> Before upgrading ensure there are no actively running `workflows.tinkerbell.org` or `jobs.bmc.tinkerbell.org`.
> Once confirmed, changing the replica count to 0 for all Tinkerbell components will ensure no further reconciliation or processing occurs during the upgrade.

The CRDs from v0.6.2 have been updated in v0.19.x. There is no action required for users upgrading from v0.6.2 to v0.19.x.

- **No breaking changes** in the Custom Resource Definitions (CRDs)
- Additional status fields have been added to the Workflow CRD
- CRDs will be automatically updated when deploying the v0.19.x Helm chart

> [!Note]
> To disable automatic CRD migrations, use the flag `--set "deployment.envs.globals.enableCRDMigrations=false"` during deployment. If disabled, you must manually update CRDs (not covered in this guide).

For help migrating your `values.yaml` from 0.6.2 to 0.19.x, please refer to the [migration guide](../../docs/technical/HELM_VALUES_MIGRATION.md).

## Testing the Chart

Unit tests for the chart's rendered output are in [tests/](./tests), written for the [helm-unittest](https://github.com/helm-unittest/helm-unittest) plugin. Run them from the repository root with `make helm-test`, which installs the pinned plugin version into `out/helm-plugins` on first use. It needs Helm v3.18.0 or newer.

## Additional Resources

- [Tinkerbell Documentation](https://tinkerbell.org)
- [GitHub Repository](https://github.com/tinkerbell/tinkerbell)
- [Community Slack](https://cloud-native.slack.com/archives/C01SRB41GMT)

## License

This project is licensed under the Apache License 2.0 - see the [`LICENSE`](../../LICENSE ) file for details.
