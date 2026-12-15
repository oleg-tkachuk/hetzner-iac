# Architecture Decision Records

Numbered records of the decisions this repository is built on: what was
decided, what it gives, and the consequences accepted. They describe the
current state and are the starting point for whatever changes it.

| ADR | Decision | Status |
|-----|----------|--------|
| [0001](0001-provisioning-tool.md) | Provisioning with the Pulumi Go SDK | Accepted |
| [0002](0002-workload-runtime.md) | Talos Linux, with Kubernetes pinned in the topology | Accepted |
| [0003](0003-state-and-secrets.md) | Pulumi Cloud state; Pulumi's own encryption for secrets, SOPS + age when one lands outside it | Accepted |
| [0004](0004-repository-structure.md) | A Pulumi project per concern; an environment is a stack, and `stack=` has no default | Accepted |
| [0005](0005-internal-packages.md) | The implementation is `internal/pkg/`; the tags are tree releases, not module versions | Accepted |
| [0006](0006-volume-backup.md) | Backing up volume data is the platform user's responsibility | Accepted |
| [0007](0007-backup-project.md) | The backup destination lives in a Hetzner project of its own | Accepted |
| [0008](0008-k3s-cluster-tier.md) | K3s is a second cluster tier, behind the same contract | Accepted |
| [0009](0009-k3s-secret-delivery.md) | K3s secrets reach a node through a one-shot fetch, not user data | Proposed |
