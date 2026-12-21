#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Break-glass containment for one node: the same thing the node agent's
# ContainNode RPC does, for when the NVKE controller cannot reach the agent.
#
# It forcibly takes the node's Kubernetes components out of service, for a leaked
# cluster CA key. Availability is sacrificed on purpose: there is no drain, no
# graceful shutdown and no readiness gate.
#
#   1. Mask the kubelet, so a reboot or any restart of the unit cannot bring it
#      back, then kill it. A unit that is a regular file in /etc/systemd/system
#      cannot be masked in place, so it is first renamed to kubelet.service.nvke-contained.
#      Recovery is `systemctl unmask kubelet`, renaming the unit back, and
#      `systemctl enable --now kubelet`: masking also removes the boot enablement.
#   2. Kill the kube-apiserver and etcd containers through the CRI with a zero
#      timeout, which sends SIGKILL at once. The kubelet goes first so nothing
#      restarts them.
#
# Every node gets all of it, worker or control plane: a worker has no such
# containers, and killing none is harmless. Leaving one alive because the role
# could not be read is not.
#
# Each step is judged by the state it leaves, so it is safe to run again.
#
# Run as root, normally piped to a shell so nothing has to be installed first:
#
#   sudo sh -s < nvke-contain-node.sh
#
# Exit status: 0 when every step was verified, 1 when any was not. The node may
# still be serving after a 1; treat it as not contained. Any other status comes
# from whatever ran the script (the transport) and means it did not run to the
# end.
#
# nvke-contain-fanout.sh runs this on many nodes at once.
#
# Environment (for tests):
#   NVKE_CONTAIN_ATTEMPTS  how many times a step retries before it gives up (5)
#   NVKE_CONTAIN_INTERVAL  seconds between attempts (1)

set -u

attempts=${NVKE_CONTAIN_ATTEMPTS:-5}
interval=${NVKE_CONTAIN_INTERVAL:-1}
kubelet_unit=kubelet
kubelet_unit_file=${NVKE_CONTAIN_KUBELET_UNIT_FILE:-/etc/systemd/system/kubelet.service}

contained=true

# report records one step's outcome: name, "verified" or "FAILED", and a detail.
report() {
	if [ "$2" = verified ]; then
		printf '%s\t%s\n' "$1" "$2"
	else
		printf '%s\t%s\t%s\n' "$1" "$2" "$3"
		contained=false
	fi
}

contain_kubelet() {
	# systemctl mask refuses to replace a regular file in /etc/systemd/system, which
	# is where some node images put the kubelet unit, and --force would destroy the
	# only copy. Park it instead. A masked unit is a symlink to /dev/null, so a second
	# run finds no regular file and does nothing here.
	if [ -f "$kubelet_unit_file" ] && [ ! -L "$kubelet_unit_file" ]; then
		mv "$kubelet_unit_file" "$kubelet_unit_file.nvke-contained" >/dev/null 2>&1 || true
	fi
	systemctl mask "$kubelet_unit" >/dev/null 2>&1 || true

	enabled=
	active=
	i=1
	while [ "$i" -le "$attempts" ]; do
		# Exit statuses are ignored: the unit may already be stopped, and what counts
		# is the state it ends in.
		systemctl kill --kill-whom=all --signal=SIGKILL "$kubelet_unit" >/dev/null 2>&1 || true
		systemctl stop "$kubelet_unit" >/dev/null 2>&1 || true

		# These exit non-zero for the very states being looked for (masked, inactive),
		# so only their output is read.
		enabled=$(systemctl is-enabled "$kubelet_unit" 2>/dev/null)
		active=$(systemctl is-active "$kubelet_unit" 2>/dev/null)
		case $enabled in
		masked*)
			case $active in
			active | activating | reloading | deactivating) ;;
			*)
				report kubelet verified
				return
				;;
			esac
			;;
		esac
		i=$((i + 1))
		sleep "$interval"
	done
	report kubelet FAILED "unit is '$enabled' and '$active', want masked and not running"
}

# contain_container kills every running container with the given name and checks
# none is left.
contain_container() {
	name=$1
	if ! command -v crictl >/dev/null 2>&1; then
		report "$name" FAILED "crictl is not installed, so the container cannot be listed"
		return
	fi

	ids=
	listed=false
	i=1
	while [ "$i" -le "$attempts" ]; do
		# A failed listing is not an empty one: an unreachable runtime must not read as
		# "nothing running".
		if ! ids=$(crictl ps --label "io.kubernetes.container.name=$name" -q 2>/dev/null); then
			ids=
			listed=false
		else
			listed=true
			if [ -z "$ids" ]; then
				report "$name" verified
				return
			fi
			for id in $ids; do
				crictl stop --timeout 0 "$id" >/dev/null 2>&1 || true
			done
		fi
		i=$((i + 1))
		sleep "$interval"
	done

	# The last attempt ends in a kill and a pause, so look once more before giving up.
	if ids=$(crictl ps --label "io.kubernetes.container.name=$name" -q 2>/dev/null) && [ -z "$ids" ]; then
		report "$name" verified
		return
	fi
	if [ "$listed" = false ]; then
		report "$name" FAILED "could not list $name containers; is containerd running?"
	else
		report "$name" FAILED "$name container(s) still running after $attempts attempts"
	fi
}

contain_kubelet
contain_container kube-apiserver
contain_container etcd

printf 'contained=%s\n' "$contained"
if [ "$contained" = true ]; then
	exit 0
fi
exit 1
