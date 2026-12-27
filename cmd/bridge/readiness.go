package main

import (
	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

// readinessWithNilOrchestrator implements /readyz when the orchestrator was never started
// (e.g. init failure): not-ready if any camera is enabled, since nothing is being scheduled.
func readinessWithNilOrchestrator(hasEnabledCameras bool) (bool, string) {
	if hasEnabledCameras {
		return false, "orchestrator not initialized"
	}
	return true, ""
}

// evalProcessReadiness implements /readyz as process-level readiness: the app is ready when
// the scheduler is running. Camera and weather source health is per-source status in /api/status
// and the console, not a global readiness gate. A down source self-heals through the workers'
// retry loop, so it must not mark the whole bridge not-ready or trigger a container restart.
func evalProcessReadiness(orch scheduler.OrchestratorStatus) (bool, string) {
	if !orch.Running {
		return false, "orchestrator not running"
	}
	return true, ""
}
