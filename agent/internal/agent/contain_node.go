// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const (
	containStepKubelet       = "kubelet"
	containStepKubeAPIServer = "kube-apiserver"
	containStepEtcd          = "etcd"

	// kubeletUnitPath is where some node images keep the kubelet unit, as a regular
	// file. systemctl mask will not replace it, so ContainNode parks it first.
	kubeletUnitPath = "/etc/systemd/system/kubelet.service"
	// containedUnitSuffix names the parked unit. Recovery unmasks the kubelet,
	// renames the unit back and enables it again, because masking removes the boot
	// enablement.
	containedUnitSuffix = ".nvke-contained"

	// stopVerb is the stop subcommand of both systemctl and crictl.
	stopVerb = "stop"

	// containAttempts bounds how many times a step re-issues its kill and re-checks
	// before it reports the step unverified. Containment is meant to take seconds,
	// so this is a handful of short attempts rather than a long wait.
	containAttempts = 5
)

// containPollInterval is the pause between attempts. It is a variable so tests do
// not wait on it.
var containPollInterval = time.Second

// ContainNode immediately and forcibly takes this node's Kubernetes components out
// of service. See the RPC's documentation in node_agent.proto for the contract.
//
// It deliberately does not take staticPodMutationMu. That lock is held by graceful
// shutdown, etcd defragmentation and certificate renewal, any of which can run for
// minutes, and containment must not queue behind them.
//
// Every step runs even when an earlier one could not be verified: a kubelet that
// would not die is no reason to leave the apiserver alive. The result says which
// steps held, and contained is true only when all of them did.
func (s *NodeAgentServer) ContainNode(ctx context.Context, req *pb.ContainNodeRequest) (*pb.ContainNodeResponse, error) {
	defer logRPCSpan(ctx, "ContainNode")()
	if req == nil {
		err := status.Error(codes.InvalidArgument, "request is nil")
		slog.Error("failed to contain node", "err", err)
		return nil, err
	}

	role := ""
	if s.NodeStatus != nil {
		role = s.NodeStatus.Role
	}
	// Written before anything is touched, so the record exists even if the agent is
	// the next thing to go.
	slog.Warn("containing node: stopping the kubelet and the control-plane components",
		"requestedBy", req.GetRequestedBy(), "reason", req.GetReason(), "role", role)

	runner := s.Runner
	if runner == nil {
		runner = &nvkeutils.ExecRunner{}
	}

	steps := []*pb.ContainNodeStep{s.containKubelet(ctx, runner)}
	// A worker has nothing but the kubelet to stop. A node with no recorded role gets
	// the control-plane steps too: killing a container that is not there is harmless,
	// and leaving one alive because the role was missing is not.
	if !strings.EqualFold(role, WorkerRole) {
		steps = append(steps,
			containStaticPod(ctx, runner, containStepKubeAPIServer),
			containStaticPod(ctx, runner, containStepEtcd),
		)
	}

	contained := true
	for _, step := range steps {
		if !step.GetVerified() {
			contained = false
		}
	}
	if contained {
		slog.Warn("node contained", "role", role)
	} else {
		slog.Error("node not fully contained", "role", role, "steps", steps)
	}
	return &pb.ContainNodeResponse{Role: role, Contained: contained, Steps: steps}, nil
}

// containKubelet masks the unit first, so no reboot and no systemctl restart (the
// agent has two of its own) can start it again, and then kills it. Command exit
// statuses are logged and otherwise ignored: the unit may already be masked or
// stopped, and what counts is the state it ends in.
func (s *NodeAgentServer) containKubelet(ctx context.Context, runner nvkeutils.CommandRunner) *pb.ContainNodeStep {
	step := &pb.ContainNodeStep{Name: containStepKubelet}

	s.parkKubeletUnit(ctx)

	if out, err := runner.Run("systemctl", []string{"mask", kubeletServiceName}, nil); err != nil {
		slog.WarnContext(ctx, "systemctl mask kubelet failed", "err", err, "output", strings.TrimSpace(string(out)))
	}

	var enabledState, activeState string
	for attempt := 1; attempt <= containAttempts; attempt++ {
		if out, err := runner.Run("systemctl",
			[]string{"kill", "--kill-whom=all", "--signal=SIGKILL", kubeletServiceName}, nil); err != nil {
			slog.DebugContext(ctx, "systemctl kill kubelet failed", "err", err, "output", strings.TrimSpace(string(out)))
		}
		if out, err := runner.Run("systemctl", []string{stopVerb, kubeletServiceName}, nil); err != nil {
			slog.DebugContext(ctx, "systemctl stop kubelet failed", "err", err, "output", strings.TrimSpace(string(out)))
		}

		enabledState = systemctlState(runner, "is-enabled", kubeletServiceName)
		activeState = systemctlState(runner, "is-active", kubeletServiceName)
		if strings.HasPrefix(enabledState, "masked") && !kubeletUnitRunning(activeState) {
			step.Verified = true
			return step
		}
		if !waitContainInterval(ctx) {
			break
		}
	}
	step.Detail = fmt.Sprintf("kubelet unit is %q and %q, want masked and not running", enabledState, activeState)
	return step
}

// parkKubeletUnit renames the kubelet unit when it is a regular file in
// /etc/systemd/system, so systemctl mask can put its symlink there. systemctl mask
// --force would do the same but destroy the only copy of the unit, which recovery
// needs. A masked unit is a symlink, so a repeat call finds nothing to move.
func (s *NodeAgentServer) parkKubeletUnit(ctx context.Context) {
	path := s.resolveFilePath(kubeletUnitPath)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	if err := os.Rename(path, path+containedUnitSuffix); err != nil {
		slog.WarnContext(ctx, "could not park the kubelet unit before masking it", "path", path, "err", err)
	}
}

// kubeletUnitRunning reports whether is-active output means the unit may still be
// doing work. "deactivating" counts: the unit has not finished stopping.
func kubeletUnitRunning(state string) bool {
	switch state {
	case "active", "activating", "reloading", "deactivating":
		return true
	default:
		return false
	}
}

// systemctlState returns the trimmed stdout of a systemctl query. These queries
// exit non-zero for the states this code looks for (a masked unit, an inactive
// one), so the exit status carries no information and the output is read anyway.
func systemctlState(runner nvkeutils.CommandRunner, verb, unit string) string {
	out, _ := runner.RunSplitOutput("systemctl", []string{verb, unit}, nil)
	return strings.TrimSpace(string(out.Stdout))
}

// containStaticPod kills every running container of the named static pod through
// the CRI, with a zero timeout so the runtime sends SIGKILL at once, and then
// confirms none is left. It re-issues the kill on each attempt for whatever is
// still listed.
func containStaticPod(ctx context.Context, runner nvkeutils.CommandRunner, containerName string) *pb.ContainNodeStep {
	step := &pb.ContainNodeStep{Name: containerName}

	var lastErr error
	var remaining []string
	for attempt := 1; attempt <= containAttempts; attempt++ {
		ids, err := listStaticPodContainerIDs(runner, containerName)
		if err != nil {
			lastErr = err
			remaining = nil
		} else {
			lastErr = nil
			remaining = ids
			if len(ids) == 0 {
				step.Verified = true
				return step
			}
			for _, id := range ids {
				if out, stopErr := runner.Run("crictl", []string{stopVerb, "--timeout", "0", id}, nil); stopErr != nil {
					slog.WarnContext(ctx, "crictl stop failed", "container", containerName, "containerID", id,
						"err", stopErr, "output", strings.TrimSpace(string(out)))
				}
			}
		}
		if !waitContainInterval(ctx) {
			break
		}
	}

	// The last attempt ends in a kill and a pause, so look once more before giving up.
	if ids, err := listStaticPodContainerIDs(runner, containerName); err == nil && len(ids) == 0 {
		step.Verified = true
		return step
	}

	switch {
	case lastErr != nil:
		step.Detail = fmt.Sprintf("could not list %s containers: %v", containerName, lastErr)
	default:
		step.Detail = fmt.Sprintf("%d %s container(s) still running after %d attempts", len(remaining), containerName, containAttempts)
	}
	return step
}

// waitContainInterval pauses between attempts. It returns false when ctx ends, so a
// caller stops retrying and reports what it has.
func waitContainInterval(ctx context.Context) bool {
	timer := time.NewTimer(containPollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
