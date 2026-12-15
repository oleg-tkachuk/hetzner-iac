# k3ssecrets

Writes a K3s cluster's root of trust as JSON on stdout.

```bash
task cluster-k3s:secrets stack=dev                       # generate and store, once
go run ./tools/k3ssecrets generate <cluster name>
go run ./tools/k3ssecrets renew-admin < bundle.json      # new admin certificate, same CAs
```

The bundle holds the CAs K3s would otherwise generate on its first start —
server, client, request-header, etcd peer and etcd server — the service
account signing key, and an admin client certificate in `system:masters`.
Generating them before the cluster exists is what lets
[infra/cluster-k3s](../../infra/cluster-k3s) write the kubeconfig without
reaching a node, the way the Talos tier reads its own from the Talos API.

The CAs are valid for ten years and K3s never rotates a CA it was given. The
admin certificate is valid for one year: `renew-admin` issues a new one from
the same client CA, so the cluster does not change.

stdout only, and it **refuses a terminal**, as [secrets](../secrets) does: a
certificate authority in scrollback outlives the session.
