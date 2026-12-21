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
	// file that systemctl mask will not replace. ContainNode renames it to
	// kubeletUnitPath+containedUnitSuffix first. Recovery unmasks the kubelet,
	// renames the unit back and enables it again, because masking removes the boot
	// enablement.
	kubeletUnitPath     = "/etc/systemd/system/kubelet.service"
	containedUnitSuffix = ".nvke-contained"

	// stopVerb is the stop subcommand of both systemctl and crictl.
	stopVerb = "stop"

	// containAttempts bounds how often a step re-kills and re-checks before it
	// reports itself unverified. Containment takes seconds, so this is a few short
	// attempts, not a long wait.
	containAttempts = 5
)

// containPollInterval is the pause between attempts; a variable so tests skip it.
var containPollInterval = time.Second

// ContainNode forcibly takes this node's Kubernetes components out of service; the
// contract is in node_agent.proto.
//
// It does not take staticPodMutationMu, which graceful shutdown, defragmentation and
// renewal hold for minutes: containment must not queue behind them. Every step runs
// even when an earlier one could not be verified, since a kubelet that will not die
// is no reason to leave the apiserver alive.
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
	// Logged before anything is touched, so the record exists even if the agent is
	// the next thing to go.
	slog.Warn("containing node", "requestedBy", req.GetRequestedBy(), "reason", req.GetReason(), "role", role)

	runner := s.Runner
	if runner == nil {
		runner = &nvkeutils.ExecRunner{}
	}

	steps := []*pb.ContainNodeStep{s.containKubelet(ctx, runner)}
	// A worker has only the kubelet. A node with no recorded role gets the
	// control-plane steps too: killing a container that is not there is harmless,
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
	if !contained {
		slog.Error("node not fully contained", "role", role)
	}
	return &pb.ContainNodeResponse{Contained: contained, Steps: steps}, nil
}

// containKubelet masks the unit first, so no reboot and no systemctl restart (the
// agent has two of its own) can start it again, and then kills it. Exit statuses are
// ignored: the unit may already be masked or stopped, and the state it ends in is
// what counts.
func (s *NodeAgentServer) containKubelet(ctx context.Context, runner nvkeutils.CommandRunner) *pb.ContainNodeStep {
	step := &pb.ContainNodeStep{Name: containStepKubelet}

	s.parkKubeletUnit(ctx)
	bestEffort(ctx, runner, "systemctl", "mask", kubeletServiceName)

	var enabledState, activeState string
	for attempt := 1; attempt <= containAttempts; attempt++ {
		bestEffort(ctx, runner, "systemctl", "kill", "--kill-whom=all", "--signal=SIGKILL", kubeletServiceName)
		bestEffort(ctx, runner, "systemctl", stopVerb, kubeletServiceName)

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

// bestEffort runs a command whose exit status does not matter, logging a failure.
func bestEffort(ctx context.Context, runner nvkeutils.CommandRunner, name string, args ...string) {
	if out, err := runner.Run(name, args, nil); err != nil {
		slog.WarnContext(ctx, "containment command failed", "command", name, "args", args,
			"err", err, "output", strings.TrimSpace(string(out)))
	}
}

// parkKubeletUnit renames the kubelet unit when it is a regular file, so systemctl
// mask can put its symlink there. mask --force would destroy the only copy, which
// recovery needs. A masked unit is a symlink, so a repeat call moves nothing.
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
// working. "deactivating" counts: it has not finished stopping.
func kubeletUnitRunning(state string) bool {
	switch state {
	case "active", "activating", "reloading", "deactivating":
		return true
	default:
		return false
	}
}

// systemctlState returns the trimmed stdout of a systemctl query. These exit
// non-zero for the very states looked for (masked, inactive), so only the output
// is read.
func systemctlState(runner nvkeutils.CommandRunner, verb, unit string) string {
	out, _ := runner.RunSplitOutput("systemctl", []string{verb, unit}, nil)
	return strings.TrimSpace(string(out.Stdout))
}

// containStaticPod kills every running container of the named static pod through
// the CRI, with a zero timeout so the runtime sends SIGKILL at once, and confirms
// none is left. A failed listing is not an empty one: an unreachable runtime must
// not read as "nothing running".
func containStaticPod(ctx context.Context, runner nvkeutils.CommandRunner, containerName string) *pb.ContainNodeStep {
	step := &pb.ContainNodeStep{Name: containerName}

	var ids []string
	var err error
	for attempt := 1; attempt <= containAttempts; attempt++ {
		if ids, err = listStaticPodContainerIDs(runner, containerName); err == nil {
			if len(ids) == 0 {
				step.Verified = true
				return step
			}
			for _, id := range ids {
				bestEffort(ctx, runner, "crictl", stopVerb, "--timeout", "0", id)
			}
		}
		if !waitContainInterval(ctx) {
			break
		}
	}

	// The last attempt ends in a kill and a pause, so look once more before giving up.
	if ids, err = listStaticPodContainerIDs(runner, containerName); err == nil && len(ids) == 0 {
		step.Verified = true
		return step
	}
	if err != nil {
		step.Detail = fmt.Sprintf("could not list %s containers: %v", containerName, err)
	} else {
		step.Detail = fmt.Sprintf("%d %s container(s) still running after %d attempts", len(ids), containerName, containAttempts)
	}
	return step
}

// waitContainInterval pauses between attempts and returns false when ctx ends.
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
