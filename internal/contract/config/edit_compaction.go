// edit_compaction.go — the two bounds that decide when a session folds. They
// are set independently and only the lower one fires, so they are edited in one
// place rather than beside unrelated settings.
package config

import (
	"errors"
	"fmt"
	"strings"
)

const (
	CompactRatioMin      = 0.0
	CompactRatioMax      = 1.0
	CompactModeSummarize = "summarize"
	CompactModeArchive   = "archive"
)

var ErrCompactRatioRange = errors.New("compact ratio outside the open window fraction range")

// NormalizeCompactMode maps an unknown or empty mode to summarize.
func NormalizeCompactMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case CompactModeArchive:
		return CompactModeArchive
	default:
		return CompactModeSummarize
	}
}

// EffectiveCompactMode is the compaction mode this config runs.
func (c *Config) EffectiveCompactMode() string {
	if c == nil {
		return CompactModeSummarize
	}
	return NormalizeCompactMode(c.Agent.CompactMode)
}

func ValidateCompactRatio(ratio float64) error {
	if !(ratio > CompactRatioMin && ratio < CompactRatioMax) {
		return fmt.Errorf("%w: %v must be above %g and below %g", ErrCompactRatioRange, ratio, CompactRatioMin, CompactRatioMax)
	}
	return nil
}

// SetCompactRatio updates the sole automatic compaction threshold. Presets are
// 0.70 / 0.80 / 0.90; any fraction of the window is allowed.
func (c *Config) SetCompactRatio(ratio float64) error {
	if err := ValidateCompactRatio(ratio); err != nil {
		return err
	}
	c.Agent.CompactRatio = ratio
	return nil
}

// normalizeCompactMode fills the default and canonicalizes an explicit mode.
func normalizeCompactMode(c *Config) bool {
	if c == nil {
		return false
	}
	want := NormalizeCompactMode(c.Agent.CompactMode)
	if c.Agent.CompactMode == want {
		return false
	}
	c.Agent.CompactMode = want
	return true
}
