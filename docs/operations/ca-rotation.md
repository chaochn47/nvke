# CA rotation

This page describes what to do about a workload cluster's certificate authorities (CAs) in an emergency, when a CA private key has leaked, and in a planned replacement.

## Emergency rotation

> **Warning:** Step 1 takes the cluster down on purpose. It kills the kubelet, `kube-apiserver` and etcd on every node you target, with no drain and no graceful shutdown.

Use this when a CA key leaked through an API or an RPC and the nodes themselves are still trusted. If someone had root on a control-plane node, they also hold the service-account signing key, the etcd encryption keys and the bootstrap tokens, which this does not rotate. Rebuild that node instead.

### Step 1: contain the nodes

Stop the kubelet, `kube-apiserver` and etcd on every node, so that nothing the leaked key signs is accepted. The scripts run over SSH, so they work when the NVKE management plane cannot reach the nodes.

You need SSH access to every node as a user with passwordless `sudo`, without a password prompt, and `agent/scripts/nvke-contain-remote.sh` and `agent/scripts/nvke-contain-node.sh` from the `dsx-ai-factory/nvke` repository in the same directory.

1. Run the remote script. It runs the node script on every host at the same time.

   ```bash
   ./nvke-contain-remote.sh ssh --login <LOGIN> --jump <JUMP_HOST> <NODE> [<NODE> ...]
   ```

   Replace `<LOGIN>` with the SSH user, `<JUMP_HOST>` with a jump host, and each `<NODE>` with a hostname or IP address. Omit `--login` or `--jump` if you do not need them. On each node, the script masks and kills the kubelet, then kills the `kube-apiserver` and `etcd` containers. Running it again is safe.

2. Read the result. It exits with status 0 and `all N node(s) contained` when every node is contained. Otherwise it exits with status 1 and names each node that is not:

   ```text
   cp-3       UNREACHABLE (exit 255)
   worker-2   NOT CONTAINED
       kubelet	FAILED	unit is 'enabled' and 'failed', want masked and not running
   ```

   An `UNREACHABLE` node may still be serving. Reach it by console, power it off, or quarantine it at the network. For a `NOT CONTAINED` node, run the script again.

3. Verify on a node.

   ```bash
   ssh <NODE> 'systemctl is-enabled kubelet; sudo crictl ps --label io.kubernetes.container.name=kube-apiserver -q; sudo crictl ps --label io.kubernetes.container.name=etcd -q'
   ```

   The first line is `masked`, and the two `crictl` commands print nothing.

To contain one node you are logged in on, run `sudo sh nvke-contain-node.sh` there.

### Reverse containment on a node

The scripts do not issue a new CA, and NVKE has no procedure that replaces a cluster CA. Reverse containment only after a false alarm: the components that start again still trust the CA on the node.

```bash
sudo systemctl unmask kubelet
[ -e /etc/systemd/system/kubelet.service.nvke-contained ] && sudo mv /etc/systemd/system/kubelet.service.nvke-contained /etc/systemd/system/kubelet.service
sudo systemctl daemon-reload
sudo systemctl enable --now kubelet
```

The second line puts back the kubelet unit file that the script renamed, if it did. Masking removes the boot enablement, so `enable` is required.

## Planned rotation

NVKE does not rotate cluster CAs in place. It renews leaf certificates and leaves the existing CAs unchanged. See [OSS alpha credential operations](credential-lifecycle.md).
