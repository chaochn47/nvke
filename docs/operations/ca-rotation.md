# CA rotation

This page describes what to do about a workload cluster's certificate authorities (CAs) in two scenarios: an emergency, where a CA private key has leaked, and a planned replacement.

| Scenario | When | What NVKE provides |
|---|---|---|
| [Emergency rotation](#emergency-rotation) | A cluster CA private key leaked, and you must cut off whoever holds it now. | Scripts that stop the kubelet, `kube-apiserver` and etcd on the nodes. |
| [Planned rotation](#planned-rotation) | You want to replace a CA on a schedule, with no key compromise. | No rotation. |

## Emergency rotation

> **Warning:** Containment takes the cluster down on purpose. It kills the kubelet, the `kube-apiserver` container and the `etcd` container on every node you target, with no drain and no graceful shutdown. The cluster API is unavailable until you restore the nodes.

> **Note:** Use this when a CA key leaked through an API or an RPC and the nodes themselves are still trusted. If someone had root on a control-plane node, they also hold the service-account signing key, the etcd encryption keys and the bootstrap tokens, which containment does not rotate. Rebuild that node instead.

The first step of an emergency is to contain the cluster: stop the kubelet, `kube-apiserver` and etcd on every node, so that nothing the leaked key signs is accepted. The scripts run over SSH, so they work when the NVKE management plane cannot reach the nodes, and on worker nodes it does not manage.

### Step 1: contain the nodes

#### Before you begin

- You can SSH to every node of the cluster as a user with passwordless `sudo`. Authentication must work without a prompt, because the script runs `ssh` in batch mode. If the nodes are behind a jump host, you can reach it too.
- You have the node hostnames or IP addresses. Include every control-plane node and every worker node you want to stop.
- You have a local copy of `agent/scripts/nvke-contain-remote.sh` and `agent/scripts/nvke-contain-node.sh` from the `dsx-ai-factory/nvke` repository, in the same directory, and `bash` and `ssh` on your machine.

#### What the scripts do

`nvke-contain-node.sh` runs on one node, as root. It does two things:

1. It masks the kubelet unit, so a reboot or a `systemctl restart` cannot start it again, and then kills it. If the unit is a regular file in `/etc/systemd/system`, which `systemctl mask` does not replace, the script first renames it to `kubelet.service.nvke-contained`.
2. It kills the `kube-apiserver` and `etcd` containers through the container runtime with no grace period. The kubelet goes first, so nothing restarts them.

Every node gets both steps, whether it is a control-plane node or a worker. On a worker there are no such containers, and killing none is harmless. The script judges each step by the state it leaves, so it is safe to run again.

`nvke-contain-remote.sh` runs on your machine. It copies the node script to each host you list, runs them all at the same time, and reports one result per host. There is no batching and no health check between nodes.

#### Contain the nodes

1. Run the remote script with the hosts to contain.

   ```bash
   ./nvke-contain-remote.sh ssh --login <LOGIN> --jump <JUMP_HOST> <NODE> [<NODE> ...]
   ```

   Replace `<LOGIN>` with the SSH user, `<JUMP_HOST>` with the jump host, and each `<NODE>` with a node hostname or IP address. Omit `--login` or `--jump` if you do not need them.

   When every node is contained, the output is one line per node:

   ```text
   cp-1       contained
   cp-2       contained
   worker-1   contained
   all 3 node(s) contained
   ```

   The script exits with status 0.

2. If the script exits with status 1, read the lines for the nodes that are not listed as `contained`.

   ```text
   cp-3       UNREACHABLE (exit 255)
       ssh: connect to host cp-3 port 22: No route to host
   worker-2   NOT CONTAINED
       kubelet	FAILED	unit is 'enabled' and 'failed', want masked and not running
       kube-apiserver	verified
       etcd	verified
   2 of 3 node(s) are NOT confirmed contained
   ```

   - `UNREACHABLE` means the script could not run on that node. The node may still be serving. Reach it by console, power it off, or quarantine it at the network.
   - `NOT CONTAINED` means the script ran and a step did not hold. The lines under the node say which step failed. Run the script again for that node.

   The script exits with status 2 when its arguments are wrong, including when you list no nodes.

To contain a single node when you are already logged in on it, run the node script directly:

```bash
sudo sh nvke-contain-node.sh
```

From your machine, the same script runs without copying it first:

```bash
ssh <NODE> 'sudo sh -s' < nvke-contain-node.sh
```

The node script prints one line per step and exits with status 0 only when every step is `verified`:

```text
kubelet	verified
kube-apiserver	verified
etcd	verified
contained=true
```

#### Verify containment

On any contained node, confirm that the kubelet is masked and stopped, and that no `kube-apiserver` or `etcd` container is running:

```bash
ssh <NODE> 'systemctl is-enabled kubelet; systemctl is-active kubelet; sudo crictl ps --label io.kubernetes.container.name=kube-apiserver -q; sudo crictl ps --label io.kubernetes.container.name=etcd -q'
```

The first line is `masked`. The second is `failed` or `inactive`. The two `crictl` commands print nothing. From outside the cluster, a connection to the API server endpoint fails:

```bash
curl -k --max-time 5 https://<API_ENDPOINT>/readyz
```

Replace `<API_ENDPOINT>` with the cluster's API server address and port.

### After containment

The scripts stop the cluster. They do not issue a new CA or restore access, and NVKE has no procedure that replaces a cluster CA. The cluster stays contained until you reverse containment on each node.

#### Reverse containment on a node

Reverse containment only after a false alarm. The components that start again still trust the CA on the node, so reversing on a cluster whose CA is still compromised reopens access for the key holder.

1. Unmask the kubelet.

   ```bash
   sudo systemctl unmask kubelet
   ```

2. If the script renamed the unit file, put it back. This command does nothing when the file does not exist.

   ```bash
   [ -e /etc/systemd/system/kubelet.service.nvke-contained ] && sudo mv /etc/systemd/system/kubelet.service.nvke-contained /etc/systemd/system/kubelet.service
   ```

3. Reload systemd, then enable and start the kubelet. Masking removes the boot enablement, so `enable` is required for the kubelet to start after a reboot.

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now kubelet
   ```

The kubelet starts the control-plane static pods again from their manifests.

## Planned rotation

NVKE does not rotate cluster CAs in place. It renews leaf certificates and leaves the existing kubernetes, front-proxy and etcd CAs unchanged. See [OSS alpha credential operations](credential-lifecycle.md) for what NVKE supports for each credential.
