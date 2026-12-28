package boot

import (
	"reasonix/internal/contract/config"
	"reasonix/internal/runtime/agent"
	"strings"
)

// compactionBudgets carries the user's fold bounds to every agent the boot
// assembles, parent and sub-agent alike, so a setting does not silently stop
// applying one delegation down.
func compactionBudgets(cfg *config.Config) agent.CompactionBudgets {
	if cfg == nil {
		return agent.CompactionBudgets{Mode: config.CompactModeSummarize}
	}
	return agent.CompactionBudgets{
		Mode:                   cfg.EffectiveCompactMode(),
		RecentKeep:             cfg.Agent.RecentKeep,
		UserTurnKeepTokens:     cfg.Agent.UserTurnKeepTokens,
		FirstTurnPinTokens:     cfg.Agent.FirstTurnPinTokens,
		KeepPolicy:             agentKeepPolicy(cfg.Agent.Keep),
		CheckpointCeilingRatio: cfg.Agent.CheckpointCeilingRatio,
	}
}

func agentKeepPolicy(keep []string) agent.KeepPolicy {
	if keep == nil {
		return agent.KeepErrors | agent.KeepUserMarked
	}
	var p agent.KeepPolicy
	for _, k := range keep {
		switch strings.TrimSpace(k) {
		case "errors":
			p |= agent.KeepErrors
		case "user_marked":
			p |= agent.KeepUserMarked
		}
	}
	return p
}
