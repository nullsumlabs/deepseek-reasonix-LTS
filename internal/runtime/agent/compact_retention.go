package agent

import (
	"fmt"
	"slices"
	"strings"

	"reasonix/internal/contract/event"
	"reasonix/internal/contract/provider"
)

const (
	CompactModeSummarize = "summarize"
	CompactModeArchive   = "archive"
)

// KeepPolicy selects which failures survive a summarize fold verbatim.
type KeepPolicy int

const (
	KeepErrors KeepPolicy = 1 << iota
	KeepUserMarked
)

const (
	recentTailBudgetRatio        = 0.10
	minRecentTailTokens          = 32 * 1024
	maxRecentTailTokens          = 96 * 1024
	minRecentKeep                = 2
	defaultPinnedFirstUserTokens = 1500
	pinnedFirstUserWindowFrac    = 0.15
	keptUserTurnsWindowFrac      = 0.05
	keptUserTurnsFloorTokens     = 1024
	keptUserTurnsTriggerFrac     = 0.10
	keptFailuresWindowFrac       = 0.05
	keptFailuresTriggerFrac      = 0.10
	keptMarkedWindowFrac         = 0.15
	keptMarkedTriggerFrac        = 0.20
)

// effectiveCompactMode resolves the configured fold mode. An unset mode keeps
// archive for direct low-level callers; boot always passes the configured mode.
func (a *contextWindow) effectiveCompactMode() string {
	if a == nil || strings.TrimSpace(a.compactMode) == "" {
		return CompactModeArchive
	}
	if strings.EqualFold(strings.TrimSpace(a.compactMode), CompactModeArchive) {
		return CompactModeArchive
	}
	return CompactModeSummarize
}

func (a *contextWindow) summarizeMode() bool { return a.effectiveCompactMode() != CompactModeArchive }

// retentionBudget bounds one kind of verbatim retention in a summarize fold.
func (a *contextWindow) retentionBudget(windowFrac, triggerFrac float64) int {
	window := a.effectiveContextWindow()
	if window <= 0 {
		return keptUserTurnsFloorTokens
	}
	budget := int(float64(window) * windowFrac)
	if trigger := a.compactTrigger(); trigger > 0 {
		budget = min(budget, int(float64(trigger)*triggerFrac))
	}
	return max(1, budget)
}

func (a *contextWindow) recentTailBudget() int {
	window := a.effectiveContextWindow()
	if window <= 0 {
		return minRecentTailTokens
	}
	n := int(float64(window) * recentTailBudgetRatio)
	if window >= minRecentTailTokens*2 {
		if n < minRecentTailTokens {
			n = minRecentTailTokens
		}
	}
	if n > maxRecentTailTokens {
		n = maxRecentTailTokens
	}
	if max := window / 2; max > 0 && n > max {
		n = max
	}
	if trigger := a.compactTrigger(); trigger > 0 && n > trigger/2 {
		n = trigger / 2
	}
	return max(1, n)
}

func (a *contextWindow) tailFloor() int {
	if a.recentKeep > minRecentKeep {
		return a.recentKeep
	}
	return minRecentKeep
}

// tailStart walks newest→oldest, growing the verbatim tail to budgetTokens.
func tailStart(msgs []provider.Message, head, budgetTokens int, tokPerChar float64, minKeep int) int {
	start := len(msgs)
	acc := 0
	for i := len(msgs) - 1; i > head; i-- {
		c := int(float64(msgChars(msgs[i])) * tokPerChar)
		if len(msgs)-i > minKeep && acc+c > budgetTokens {
			break
		}
		acc += c
		start = i
	}
	for start > head && start < len(msgs) && msgs[start].Role == provider.RoleTool {
		start--
	}
	return start
}

func (a *contextWindow) remeasuredTailStart(msgs []provider.Message, start, floor, budget int) int {
	policy := sharedWindowInputPolicyOf(a.svc.prov)
	tail := requestCalibrationShape{}
	for i := len(msgs) - 1; i >= start; i-- {
		tail = tail.plus(projectedMessageCalibrationShape(msgs[i], policy))
	}
	drop := func() {
		tail = subtractCalibrationShape(tail, projectedMessageCalibrationShape(msgs[start], policy))
		start++
	}
	for start < floor && a.estimatedShapeTokens(tail) > budget {
		drop()
		for start < floor && start < len(msgs) && msgs[start].Role == provider.RoleTool {
			drop()
		}
	}
	return start
}

func subtractCalibrationShape(a, b requestCalibrationShape) requestCalibrationShape {
	return requestCalibrationShape{
		requestChars: a.requestChars - b.requestChars,
		compactChars: a.compactChars - b.compactChars,
		cjkRunes:     a.cjkRunes - b.cjkRunes,
		cjkBytes:     a.cjkBytes - b.cjkBytes,
		imageTokens:  a.imageTokens - b.imageTokens,
	}
}

func (a *contextWindow) fixedPinnableUserTurn(m provider.Message) bool {
	budget := defaultPinnedFirstUserTokens
	if a.budgets.FirstTurnPinTokens > 0 {
		budget = a.budgets.FirstTurnPinTokens
	}
	if window := a.effectiveContextWindow(); window > 0 {
		if f := int(float64(window) * pinnedFirstUserWindowFrac); f < budget {
			budget = f
		}
	}
	return fixedTokenEstimate(m) <= budget
}

func isUserMarked(m provider.Message) bool {
	if m.Role != provider.RoleUser {
		return false
	}
	content := strings.ToLower(strings.TrimSpace(m.Content))
	return strings.HasPrefix(content, "[[keep]]") ||
		strings.HasPrefix(content, "[keep]") ||
		strings.HasPrefix(content, "<keep>") ||
		strings.HasPrefix(content, "<!-- keep -->")
}

type userTurnRetention struct {
	Kept                int
	Dropped             int
	DroppedTokens       int
	MarkedDropped       int
	MarkedDroppedTokens int
}

func shouldKeepMessage(m provider.Message, policy KeepPolicy) bool {
	if policy&KeepErrors != 0 && isErrorMessage(m) {
		return true
	}
	if policy&KeepUserMarked != 0 && isUserMarked(m) {
		return true
	}
	return false
}

func (a *contextWindow) keptFailuresBudget() int {
	return a.retentionBudget(keptFailuresWindowFrac, keptFailuresTriggerFrac)
}

func (a *contextWindow) keepFailuresWithinBudget(region []provider.Message, keep []bool, failures []int) {
	budget := a.keptFailuresBudget()
	for _, i := range slices.Backward(failures) {
		cost := fixedTokenEstimate(region[i])
		if cost > budget {
			continue
		}
		keep[i] = true
		budget -= cost
	}
}

func (a *contextWindow) keptMarkedBudget() int {
	return a.retentionBudget(keptMarkedWindowFrac, keptMarkedTriggerFrac)
}

func (a *contextWindow) keepMarkedWithinBudget(region []provider.Message, keep []bool, marked []int) (dropped, droppedTokens int) {
	budget := a.keptMarkedBudget()
	for _, i := range slices.Backward(marked) {
		cost := fixedTokenEstimate(region[i])
		if cost > budget {
			dropped++
			droppedTokens += cost
			continue
		}
		keep[i] = true
		budget -= cost
	}
	return dropped, droppedTokens
}

func (a *contextWindow) keptUserTurnsBudget() int {
	if a.budgets.UserTurnKeepTokens > 0 {
		return a.budgets.UserTurnKeepTokens
	}
	return a.retentionBudget(keptUserTurnsWindowFrac, keptUserTurnsTriggerFrac)
}

func (a *contextWindow) keepUserTurns(region []provider.Message, keep []bool) userTurnRetention {
	budget := a.keptUserTurnsBudget()
	var ret userTurnRetention
	for i, m := range region {
		if m.Role != provider.RoleUser || m.LocalOnly || isCompactionSummary(m) {
			continue
		}
		if keep[i] {
			ret.Kept++
			continue
		}
		cost := fixedTokenEstimate(m)
		if cost > budget {
			ret.Dropped++
			ret.DroppedTokens += cost
			continue
		}
		keep[i] = true
		budget -= cost
		ret.Kept++
	}
	return ret
}

func (a *contextWindow) noticeDroppedUserTurns(ret userTurnRetention) {
	if a.svc.sink == nil {
		return
	}
	if ret.MarkedDropped > 0 {
		a.svc.sink.Emit(event.Event{Kind: event.Notice, Level: event.LevelWarn, Code: event.NoticeCodeKeptTurnsFolded,
			Text:   fmt.Sprintf("%s you marked [[keep]] %s past the room [[keep]] has, so the oldest now survive only through the summary.", pluralTurns(ret.MarkedDropped), wereOrWas(ret.MarkedDropped)),
			Detail: event.TurnsDropped{Count: ret.MarkedDropped, Tokens: ret.MarkedDroppedTokens, Budget: a.keptMarkedBudget()}.Encode()})
	}
	if ret.Dropped == 0 {
		return
	}
	a.svc.sink.Emit(event.Event{Kind: event.Notice, Level: event.LevelWarn, Code: event.NoticeCodeUserTurnsDropped,
		Text:   fmt.Sprintf("%s of yours %s too large to keep whole and now survive only through the summary. Prefix a turn with [[keep]] to hold it verbatim.", pluralTurns(ret.Dropped), wereOrWas(ret.Dropped)),
		Detail: event.TurnsDropped{Count: ret.Dropped, Tokens: ret.DroppedTokens, Budget: a.keptUserTurnsBudget()}.Encode()})
}

func pluralTurns(n int) string {
	if n == 1 {
		return "1 earlier message"
	}
	return fmt.Sprintf("%d earlier messages", n)
}

func wereOrWas(n int) string {
	if n == 1 {
		return "was"
	}
	return "were"
}
