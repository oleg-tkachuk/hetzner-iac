# ADR-0009: K3s secrets reach a node through a one-shot fetch, not user data

**Status:** Proposed
**Date:** 2026-12-15
**Deciders:** Oleg Tkachuk

## Context

[ADR-0008](0008-k3s-cluster-tier.md) put the K3s secrets in cloud-init user
data: the join token on every node, the agent token on every server, and the
CA keys (`server-ca`, `client-ca`, `request-header-ca`, both etcd CAs and the
service-account key) on the first server.

User data is not a one-time channel. The Hetzner metadata service serves it
at `http://169.254.169.254/hetzner/v1/userdata` for the server's whole life,
to anything on the node that can open a socket: a `hostNetwork` pod, a
compromised daemon, a container that escaped. It also stays in Pulumi state
and in the provider's inputs, and `userData` is in `IgnoreChanges`, so it is
never rewritten.

Closing the metadata service to pods (the Cilium egress deny) and cleaning
the on-disk copies narrow who can read it. They do not change what is there:
whoever reaches the address once, at any time, has the cluster's root of
trust. On a server the CA keys are not even the whole problem: the server
token alone fetches them from `/v1-k3s/server-bootstrap` on 6443, so a design
that drops the keys but keeps the server token in user data has moved nothing.

The two obvious channels were already declined in ADR-0008: SSH (an open 22,
host-key trust, the operator's machine reaching every node) and the Pulumi
Command provider (SSH again, plus a provider). Whatever replaces user data
has to keep both constraints: no SSH, no new dependency.

## Decision

**User data carries no secret that is still valid once the node has booted.**
It holds a short-lived pointer and a key; the secrets themselves sit, encrypted,
in Object Storage, and the node fetches and then deletes them on first boot.

### What moves where

| Secret | Today | After |
|--------|-------|-------|
| CA keys, service-account key | user data of cp-0 | the payload of cp-0 |
| server token | user data of every server | the payload of every server |
| agent token | user data of every node | the payload of every node |
| server CA *certificate*, its hash in the token | user data | user data (public) |
| K3s config, audit policy, install script | user data | user data (not secret) |
| per-node payload key, presigned URLs | — | user data, useless after the fetch |

Workers get the same treatment as servers, so the rule is one sentence a test
can check: no PEM private key and no `K10…` token in any rendered user data.

### The flow

1. **`pulumi up` builds, does not upload.** For every K3s node the program
   renders the node's payload — a tar of the files K3s reads, with tokens in
   `/etc/rancher/k3s/token` and `agent-token` and K3s pointed at them through
   `token-file` / `agent-token-file` — and encrypts it with a fresh 256-bit
   key. The user data gets the key, the SHA-256 of the ciphertext, and two
   presigned URLs for `<bucket>/<stack>/<hostname>/<random>`: a `GET` and a
   `DELETE`, both valid for 60 minutes. The ciphertexts are a secret stack
   output, `k3sPayloads`, keyed by hostname and object path.

   Signing a URL is computation, not a request: AWS SigV4 over the query
   string, `crypto/hmac` and `crypto/sha256` from the standard library, in
   `internal/pkg/objectstore`. Nothing is sent from the program, so preview
   and a failed `up` have no side effects to undo.

2. **`task cluster-k3s:apply` uploads after `up`.** A new step,
   `go run ./tools/k3ssecrets deliver`, reads `k3sPayloads` and `PUT`s each
   object, signed with the same standard-library code.

   Payloads are rebuilt on every `up`, for nodes that exist too. That is
   harmless: `userData` is in `IgnoreChanges`, so an existing node never
   receives the new key, and its new ciphertext is unreadable to anyone but
   the stack. Only a node created in this `up` holds the key to its object.

3. **The node fetches, verifies, deletes.** A `runcmd` step that runs before
   the K3s install polls the `GET` URL until it answers or expires, checks
   the SHA-256 pinned in user data, decrypts with `openssl enc -d
   -aes-256-ctr` (integrity comes from the pinned hash, so CTR is enough and
   needs nothing beyond the stock `openssl`), unpacks the tar into place with
   `0600`, and calls the `DELETE` URL. `curl`, `openssl` and `tar` are on the
   stock Debian image already. A failed fetch logs
   `k3s secrets fetch failed` to `cloud-init-output.log` and stops, the same
   way a failed install does today.

4. **Leftovers are removed three times over.** The node deletes its own
   object. `deliver` waits for every new node to register (or for the URLs
   to expire) and deletes whatever is left under `<stack>/`. A bucket
   lifecycle rule expires anything older than one day, for the case where
   neither ran.

### The bucket

Hetzner Object Storage has no Cloud API and no Pulumi resource; buckets are
created in the Console or over S3. So, as for the backup project in
[ADR-0007](0007-backup-project.md), there is one manual step: create a private
bucket in the cluster's location and an S3 credential, then
a new `bucket` task in the cluster-k3s taskfile stores the endpoint, bucket, access key and
secret key as `k3sDelivery:*` in stack config (secrets) and applies the
lifecycle rule and a private policy over S3.

The credential stays with the operator. Nodes see only presigned URLs scoped
to one object and one verb, valid for an hour.

## What this buys, and what it does not

| Reader | Today | After |
|--------|-------|-------|
| Anything on a node reading metadata, at any time after boot | CA keys + server token | a key for an object that no longer exists, and expired URLs |
| Same, during the first-boot window (≤ 60 min, usually < 2) | everything | the payload, if it wins the race before the node deletes it |
| Someone with read access to the bucket | — | ciphertext without the key |
| Someone with the stack (config + state) | everything | everything, unchanged: the stack is the root of trust by design |
| Root on a running server | CA keys on disk | CA keys on disk, unchanged: K3s needs them |

The last row is why this does not replace the cleanup of on-disk copies, and
the first-boot window is why it does not replace the metadata egress deny.
The three together cover each other's gap.

## Considered and declined

- **SSH from the task, with the system `ssh`.** No Go dependency, but opens
  22 to `adminCIDRs`, needs the node's host key pinned before first contact
  (which brings a host key back into user data), and makes every apply
  depend on the operator's machine reaching every node. Declined in ADR-0008
  for those reasons; nothing has changed them.
- **Pulumi Command provider (`remote.Command`).** All of the above, plus a
  provider. Declined.
- **Uploading from inside the Pulumi program.** One step fewer, but an HTTP
  side effect in a program runs on preview unless guarded, is not undone
  when `up` fails, and has no state of its own. A task step after `up` is
  simpler to reason about.
- **Letting K3s generate its CAs on cp-0.** The keys would never leave the
  node, which is stronger. But the stack could no longer write the kubeconfig
  or pin the server CA hash in join tokens without a way back from the node:
  a presigned `PUT`, a second apply phase for the joiners, and the CA backup
  would live only in etcd snapshots. It is the next step if the stack itself
  ever stops being an acceptable place for the root of trust.
- **Blocking 169.254.169.254 in the node's own nftables after boot.** Cheap
  and worth adding beside the Cilium deny, but root on the host undoes it,
  and it leaves the secrets where they are. A complement, not this decision.

## Consequences

- One more manual step per environment (the bucket), one more credential in
  stack config, and one more dependency at boot: a new node cannot form or
  join without Object Storage answering within the hour.
- `pulumi up` on its own no longer yields a working new node; the upload is
  in `task cluster-k3s:apply`. Running `up` by hand means running `deliver`
  after it within 60 minutes.
- `k3sSecrets` keeps its format; the payload is built from it and from the
  `random` tokens as today, so no stack migrates its config.
- An existing cluster keeps its old user data, CA keys included, until each
  node is replaced. Workers and joining servers can be replaced today;
  cp-0 cannot until replacing the first control-plane node is built, so a
  running cluster is clean only once it is rebuilt.
- CI gains a gate in `internal/pkg/clusterspec`: rendered user data for every
  role contains no `PRIVATE KEY` block and no `K10` token, and the SigV4
  signer is tested against the AWS test vectors.

## To revisit

If Hetzner ships a Cloud API or provider resource for Object Storage, the
bucket step becomes a resource and the manual step goes away. If K3s's own
CA generation is wanted instead (above), the same bucket and signer carry
the reverse direction.
