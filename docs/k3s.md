# K3s

A K3s cluster on the same Hetzner foundation as the Talos one:
[infra/cluster-k3s](../infra/cluster-k3s) builds it, and every layer under
`layers/` runs on it unchanged. Why it is a second tier rather than a second
repository is [ADR-0008](adr/0008-k3s-cluster-tier.md).

## Bring-up

```bash
cp infra/cluster-k3s/cluster.example.yaml infra/cluster-k3s/cluster.dev.yaml   # edit adminCIDRs
task cluster-k3s:token stack=dev          # the Hetzner token, encrypted
task cluster-k3s:secrets stack=dev        # the cluster's CAs, once — back them up
task cluster-k3s:apply stack=dev
task cluster-k3s:kubeconfig stack=dev
```

Then point the layers at it and apply them as for Talos:

```bash
task platform:init stack=dev tier=cluster-k3s
task platform:apply stack=dev layer=all
```

`task up`, `task plan` and `task destroy` take the same `tier=cluster-k3s`.
`task destroy` does not look for leftovers on K3s: `cluster:orphans` reads the
Talos tier only. A layer has one stack per name, so a Talos and a K3s cluster
that run at once need different stack names.

K3s installs on first boot, so the API
answers a few minutes after the apply returns. The install retries for about
ten minutes; a node that still has no K3s logs
`k3s install failed` to `/var/log/cloud-init-output.log`, and only
`pulumi up --replace` re-runs it, since user data is ignored after creation.

Joining nodes carry their token in K3s's secure form, `K10<CA hash>::…`, so a
node refuses any server that does not present the cluster's own server CA.

## The topology

The same file as for Talos, with `distribution: k3s` and a `k3s` block in
place of `talos`:

| Field | Is |
|-------|-----|
| `k3s.version` | the K3s release, e.g. `v1.37.1+k3s1`; it fixes `kubernetes.version`, which may only repeat it. Changing it upgrades running nodes: see [Upgrades](#upgrades) |
| `k3s.architecture` | `x86` or `arm`, which picks the default server types |
| `k3s.image` | the Hetzner OS image; default `debian-13` |

`network.publicIPv4` must stay on: a node downloads its release at first boot
and has no other route out.

## What differs from Talos

| | Talos | K3s |
|-|-------|-----|
| Node image | a snapshot baked by `cluster:image:bake` | a stock image, configured by cloud-init |
| Root of trust | a secrets bundle in Pulumi state | a CA bundle in stack config (`k3sSecrets`) |
| Cilium reaches the API at | KubePrism, `localhost:7445` | the API load balancer, or the only server, on 6443 |
| Firewall | 6443 and 50000 from `adminCIDRs` | 6443 only |
| CoreDNS forwards to | the resolver Talos runs on the node | Hetzner's resolvers, allowed by address in 20-network-policy |
| Disabled in the distribution | kube-proxy | kube-proxy, flannel, Traefik, servicelb, local-storage, metrics-server, the cloud controller |

Not built yet: etcd snapshots, and replacing the first control-plane node of
a running multi-node cluster — its user data forms a new cluster. A
configuration change other than the release reaches a node only when it is
replaced: user data changes are ignored once the server exists.

## Upgrades

On K3s, 10-node-platform installs
[system-upgrade-controller](https://github.com/rancher/system-upgrade-controller)
(vendored, v0.21.1) and two Plans for the release the cluster tier publishes
as `k3sVersion`. To move the cluster to a new release:

```bash
# set k3s.version in infra/cluster-k3s/cluster.dev.yaml, e.g. v1.37.2+k3s1
task cluster-k3s:apply stack=dev         # republishes k3sVersion; nodes untouched
task platform:apply stack=dev layer=10-node-platform
kubectl -n system-upgrade get plans,jobs -w
```

| Plan | Nodes | How |
|------|-------|-----|
| `k3s-server` | `node-role.kubernetes.io/control-plane=true` | one at a time, cordoned, not drained |
| `k3s-agent` | every other node | one at a time, drained, only after `k3s-server` is complete |

Each Job runs `rancher/k3s-upgrade` at the release's tag, `+` spelled `-`,
which swaps the binary and restarts K3s on its node. A node created later
installs the same release from its user data, so the topology stays the one
place the release is written. Kubernetes moves one minor version at a time:
step through each minor rather than skipping one.

Cordon and drain run with `rancher/kubectl:v1.36.2` rather than upstream's
v1.30.3, which is outside kubectl's one-minor skew; bump `UpgradeKubectlImage`
in `layers/10-node-platform/upgrade.go` when the release moves past it. A
worker's drain gives up after 10 minutes, inside the Job's 15-minute deadline,
so a PodDisruptionBudget that refuses eviction shows in the drain's log. The
Job retries and the worker stays cordoned until the eviction goes through.

The Plans only move forward: `k3s-upgrade` refuses a release older than the
node's and fails the Job, which is retried, and a server stays cordoned while
it does. K3s does not support downgrading a datastore in place. To go back:

1. Set the old release in the topology and run `task cluster-k3s:apply`.
   Do not apply 10-node-platform yet.
2. Replace every node, so each installs the old release from its user data.
3. Apply 10-node-platform; the Plans now match every node and do nothing.

If 10-node-platform was applied first, set the release the nodes run back in
the topology and apply both again: the Jobs then find the binary already in
place, succeed, and uncordon their nodes. Continue from step 1.

The admin certificate in the kubeconfig is valid for a year. Renew it with
the same CAs:

```bash
pulumi -C infra/cluster-k3s -s dev config get k3sSecrets \
  | go run ./tools/k3ssecrets renew-admin \
  | pulumi -C infra/cluster-k3s -s dev config set --secret k3sSecrets
task cluster-k3s:apply stack=dev
```
