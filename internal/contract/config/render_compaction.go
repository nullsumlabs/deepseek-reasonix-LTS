package config

import (
	"fmt"
	"strings"
)

// renderCompactionSettings writes the [agent] compaction scaffold and retention hints.
func renderCompactionSettings(b *strings.Builder, c *Config) {
	fmt.Fprintf(b, "compact_ratio       = %s   # fold at this share of the model window (default 0.90)\n", formatFloat(c.Agent.CompactRatio))
	if mode := NormalizeCompactMode(c.Agent.CompactMode); mode != CompactModeSummarize {
		fmt.Fprintf(b, "compact_mode        = %q   # summarize (default) or archive the folded span to a file\n", mode)
	} else {
		b.WriteString("# compact_mode        = \"archive\"   # summarize (default) or archive the folded span to a file\n")
	}
	if c.Agent.RecentKeep > 0 {
		fmt.Fprintf(b, "recent_keep         = %d   # minimum recent messages kept verbatim in summarize mode\n", c.Agent.RecentKeep)
	} else {
		b.WriteString("# recent_keep         = 2   # minimum recent messages kept verbatim in summarize mode\n")
	}
	if c.Agent.UserTurnKeepTokens > 0 {
		fmt.Fprintf(b, "user_turn_keep_tokens = %d   # your own turns kept verbatim through a summarize fold\n", c.Agent.UserTurnKeepTokens)
	} else {
		b.WriteString("# user_turn_keep_tokens = 8192   # your own turns kept verbatim; unset = 5% of the window\n")
	}
	if c.Agent.FirstTurnPinTokens > 0 {
		fmt.Fprintf(b, "first_turn_pin_tokens = %d   # first turn pinned verbatim into the cached prefix\n", c.Agent.FirstTurnPinTokens)
	} else {
		b.WriteString("# first_turn_pin_tokens = 1500   # first turn pinned verbatim; unset = 1500 tokens\n")
	}
	if c.Agent.Keep != nil {
		fmt.Fprintf(b, "keep                = %s   # summarize-mode retention: errors, user_marked\n", renderStringArray(c.Agent.Keep))
	} else {
		b.WriteString("# keep                = [\"errors\", \"user_marked\"]   # summarize-mode retention policy\n")
	}
	if c.Agent.CheckpointCeilingRatio > 0 {
		fmt.Fprintf(b, "checkpoint_ceiling_ratio = %s   # how small a fold's result must be to be accepted\n", formatFloat(c.Agent.CheckpointCeilingRatio))
	} else {
		b.WriteString("# checkpoint_ceiling_ratio = 0.50   # how small a fold's result must be to be accepted\n")
	}
}
