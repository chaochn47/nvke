#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Run nvke-contain-node.sh on many nodes at once, for a leaked cluster CA key when
# the NVKE controller cannot reach the node agents, and on worker nodes the
# controller does not manage. Every node is contained in parallel, with no batching
# and no health gate: speed is the point.
#
# The node script is piped to a root shell over the transport, so nothing has to be
# installed on the nodes first.
#
# Usage:
#   nvke-contain-fanout.sh ssh    [--login USER] [--jump HOST] HOST [HOST...]
#   nvke-contain-fanout.sh docker CONTAINER [CONTAINER...]
#
#   ssh     HOST is anything ssh accepts; --jump is passed to ssh -J. The login must be
#           able to run sudo without a password.
#   docker  CONTAINER is a container name; used for CAPD nodes in CI.
#
# Exit status:
#   0  every node reported itself contained
#   1  at least one node did not, was not reachable, or no node was selected
#   2  usage error
#
# A node that could not be reached is reported by name, never skipped silently: it
# may still be serving. Deal with it by hand (console, power off, network
# quarantine) before treating the cluster as contained.

set -u

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
node_script=${NVKE_CONTAIN_NODE_SCRIPT:-$script_dir/nvke-contain-node.sh}

usage() {
	cat >&2 <<'EOF'
usage:
  nvke-contain-fanout.sh ssh    [--login USER] [--jump HOST] HOST [HOST...]
  nvke-contain-fanout.sh docker CONTAINER [CONTAINER...]
EOF
	exit 2
}

[ $# -ge 1 ] || usage
transport=$1
shift

login=
jump=
while [ $# -gt 0 ]; do
	case $1 in
	--login)
		[ $# -ge 2 ] || usage
		login=$2
		shift 2
		;;
	--jump)
		[ $# -ge 2 ] || usage
		jump=$2
		shift 2
		;;
	--)
		shift
		break
		;;
	-*) usage ;;
	*) break ;;
	esac
done

[ -r "$node_script" ] || {
	echo "error: cannot read $node_script" >&2
	exit 2
}

targets=()
case $transport in
ssh | docker)
	[ $# -ge 1 ] || usage
	targets=("$@")
	;;
*) usage ;;
esac

if [ ${#targets[@]} -eq 0 ]; then
	echo "error: no nodes selected" >&2
	exit 1
fi

# run_one pipes the node script to a root shell on one target. Its exit status is
# the node script's, or the transport's when the script never ran.
run_one() {
	local target=$1
	case $transport in
	ssh)
		local dest=$target
		[ -n "$login" ] && dest=$login@$target
		local jump_args=()
		[ -n "$jump" ] && jump_args=(-J "$jump")
		# The "+" form keeps an empty array from tripping set -u on bash 3.2 (macOS).
		ssh -o BatchMode=yes -o ConnectTimeout=10 ${jump_args[@]+"${jump_args[@]}"} "$dest" sudo sh -s <"$node_script"
		;;
	docker)
		docker exec -i "$target" sh -s <"$node_script"
		;;
	esac
}

results=$(mktemp -d)
trap 'rm -rf "$results"' EXIT

pids=()
for i in "${!targets[@]}"; do
	(
		run_one "${targets[$i]}" >"$results/$i.out" 2>&1
		echo $? >"$results/$i.rc"
	) &
	pids+=($!)
done
wait "${pids[@]}"

failed=0
for i in "${!targets[@]}"; do
	rc=$(cat "$results/$i.rc" 2>/dev/null || echo "?")
	case $rc in
	0) state="contained" ;;
	1) state="NOT CONTAINED" ;;
	*) state="UNREACHABLE (exit $rc)" ;;
	esac
	[ "$rc" = 0 ] || failed=$((failed + 1))
	printf '%-40s %s\n' "${targets[$i]}" "$state"
	# Show what the node said for anything that is not clean.
	if [ "$rc" != 0 ]; then
		sed 's/^/    /' "$results/$i.out"
	fi
done

if [ "$failed" -ne 0 ]; then
	echo "$failed of ${#targets[@]} node(s) are NOT confirmed contained" >&2
	exit 1
fi
echo "all ${#targets[@]} node(s) contained"
