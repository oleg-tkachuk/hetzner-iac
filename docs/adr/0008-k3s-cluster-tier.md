# ADR-0008: K3s is a second cluster tier, behind the same contract

**Status:** Accepted
**Date:** 2026-12-15
**Deciders:** Oleg Tkachuk

## Context

K3s was wanted beside Talos. Reading the tree for what depends on Talos showed
the dependency is concentrated in the cluster tier — the machine
configuration, the secrets bundle, the snapshot bake, `talosctl` — while the
layers depend on it in one place: 10-node-platform pointed Cilium at KubePrism
on `localhost:7445`, a port only Talos listens on. Networks, the firewall, the
load balancers, the topology's validation, the charts and every layer above
are distribution-agnostic.

A separate repository would have needed those parts extracted into a module
of their own first ([ADR-0005](0005-internal-packages.md) keeps them
unimportable from outside), and every chart bump would then cross two
repositories.

## Decision

**K3s is `infra/cluster-k3s`, a second cluster tier in this repository.** A
topology names its `distribution` — `talos` by default, so every existing file
keeps meaning what it meant — and carries a `k3s` block in place of the
`talos` one. Each tier refuses the other's topology.

**Both tiers publish the same contract**, now v5: `distribution`,
`apiServiceHost` and `apiServicePort` say where host-network clients reach the
API, and 10-node-platform reads them instead of assuming KubePrism. A layer
runs on either tier by pointing `clusterStackRef` at it. `talosconfig` is
exported empty by the K3s tier, because the contract is total.

**K3s nodes are configured by cloud-init only**: a stock image, a K3s release
pinned in the topology and an installer pinned to that release's tag. The
CAs are generated before the cluster exists, by `task cluster-k3s:secrets`,
and kept as one secret in stack config; the first server seeds itself from
them and the kubeconfig is written from them, so nothing reaches a node over
SSH and no provider beyond the existing ones is added.

## Consequences

- Every layer, chart, policy and CI gate serves both distributions, and a
  change to one reaches the other in the same commit.
- The user data carries a join token on every node and the CA keys on the
  first server. Workers get the agent token only; the server token, which
  admits a server and decrypts the bootstrap data, stays on the control plane. It is readable from the node through the Hetzner metadata
  service, which 20-network-policy denies to every pod but the CSI node
  plugin whether or not the default deny is on, and cloud-init's copies of
  it on disk are removed once K3s has started and again on every boot.
- User data changes are ignored after a node exists. A K3s configuration
  change reaches a node only through a deliberate replacement.
- Upgrades run through system-upgrade-controller, which 10-node-platform
  installs on K3s from the release the tier publishes as `k3sVersion`
  (contract v6). Etcd snapshots (`k3s etcd-snapshot`) and replacing the first
  control-plane node of a running cluster are not built yet. Until they are,
  the Talos tier is the one to run production on.

## To revisit

If the two tiers start to diverge in the layers — a chart that needs
different values per distribution beyond where the API is — the split stops
being cheap, and extracting a shared module becomes the better trade.
