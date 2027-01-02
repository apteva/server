package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

type coreSystemInfo struct {
	Protocol string
	Version  string
	Features []string
}

// The first argument must remain --version so older binaries exit safely.
func (im *AgentManager) systemCapabilities() coreSystemInfo {
	im.systemProbeOnce.Do(func() {
		if im.coreCmd == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var info coreSystemInfo
		cmd := exec.CommandContext(ctx, im.coreCmd, "--version", "--system-capabilities")
		cmd.Env = coreProcessBaseEnv(im.dataDir)
		if data, err := cmd.Output(); err == nil && json.Unmarshal(data, &info) == nil && info.Protocol == spec.RuntimeProtocol {
			im.systemProbe = info
		}
	})
	return im.systemProbe
}

func parallelLimit(d spec.System) int {
	if d.Policies != nil && d.Policies.Parallel != nil {
		return *d.Policies.Parallel
	}
	return 0
}
