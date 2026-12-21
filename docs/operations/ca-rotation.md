# CA rotation

This page describes how to rotate a workload cluster's certificate authorities (CAs) in an emergency and on a plan.

## Emergency rotation

> **Warning:** Step 1 takes the cluster down on purpose, with no drain and no graceful shutdown.

### Step 1: contain the nodes

Stop the kubelet, `kube-apiserver` and etcd on the nodes of a managed cluster, control plane and workers:

```bash
nvkectl cluster contain --name <CLUSTER_NAME>
```

For control-plane nodes the NVKE controller cannot reach, and for worker nodes NVKE does not manage, run the script from `agent/scripts`:

```bash
./nvke-contain-remote.sh ssh --login <LOGIN> <NODE> [<NODE> ...]
```

### Step 2 and later

TBD

## Planned rotation

TBD
