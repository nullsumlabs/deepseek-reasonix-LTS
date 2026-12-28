package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"reasonix/internal/contract/event"
	"reasonix/internal/contract/provider"
	"reasonix/internal/state/sessionstore"
)

const (
	summaryOutputMaxTokens      = 16 * 1024
	summaryRetryOutputMaxTokens = 2 * summaryOutputMaxTokens
	summaryEffort               = "low"
	summaryOutputReserve        = summaryOutputMaxTokens
	minSummarySpanTokens        = 4000
	summaryInputCeilingTokens   = 400_000
	minSummaryToolBody          = 4000
	summaryTruncateMarker       = "\n[... %d characters omitted; the original is retained in the canonical transcript ...]\n"
	summaryOmittedMessage       = "[... %d messages of this part omitted to fit the summarizer; the originals are retained in the canonical transcript ...]"
)

var (
	errSummaryOutputTruncated = errors.New("summarizer output truncated")
	errSummaryInputTooLarge   = errors.New("summary input exceeds the single-request budget")
	errNoOutputHeadroom       = errors.New("no output budget above the previous attempt")
	errSummaryNotDigest       = errors.New("summarizer did not return a briefing under the required headings")
	errSummaryTimeout         = errors.New("summarizer stalled: no output within its idle bound")
	errSummaryCeiling         = errors.New("summarizer exceeded its overall time ceiling")
	errSummaryRequestFailed   = errors.New("summarizer request failed")
)

const summaryClosingInstruction = "\n\n---\nThe transcript above is complete. Do not continue the work and do not call tools. Reply now with the briefing, under the required headings."

const summarySystemPrompt = `You are compacting the earlier part of a coding agent's conversation to save context.
The agent keeps your summary alongside the user's own turns (kept verbatim) and the recent tail; your job is to fold the assistant/tool work into a briefing it can resume from.
Write under these exact headings, omitting a heading only if it has no content:

## Standing facts & constraints
Everything the user stated that still governs the work — names, paths, IDs, versions, tokens, preferences, and hard "never do X" rules — in their own words. Be exhaustive; this is the durable contract, so prefer over- to under-including.

## Goal
The user's request and intent.

## Decisions & rationale
Key choices made so far and why — so they are not re-litigated or reversed.

## Files & code
Files read or modified, with the specific facts that matter: signatures, line locations, data shapes, and exact edits applied. Be concrete; this is what lets the agent act without re-reading everything.

## Commands & outcomes
Commands run (builds, tests, git) and their relevant results — what passed, what failed, and the error text that matters.

## Errors & fixes
Problems hit and how they were resolved (or not), so the same dead ends are not repeated.

## Pending & next step
What is still in progress or unstarted, and the single most concrete next action to take.

Rules: be terse — bullet points and fragments, not prose. Preserve identifiers, paths, and numbers exactly. Do NOT invent anything not present in the messages; if something is unknown, leave it out rather than guessing.`

// SummaryIdleTimeout is how long a summary request may produce nothing before
// it is read as stalled.
const SummaryIdleTimeout = provider.StreamIdleTimeout + time.Minute

// SummaryCeiling bounds one summary request however steadily it streams.
const SummaryCeiling = 30 * time.Minute

// SummaryLimits are the bounds one summary request runs under.
type SummaryLimits struct{ Idle, Ceiling time.Duration }

// SummaryBounds is what a summary request is held to; tests may shorten it.
var SummaryBounds = SummaryLimits{Idle: SummaryIdleTimeout, Ceiling: SummaryCeiling}

func summaryStalled(idle time.Duration) error {
	return fmt.Errorf("%w: no output for %s", errSummaryTimeout, idle)
}

func summaryCeilingHit(ceiling time.Duration) error {
	return fmt.Errorf("%w: still running after %s", errSummaryCeiling, ceiling)
}

type summaryTruncation struct {
	Cap     int
	Retried bool
}

func (e *summaryTruncation) Error() string {
	if e.Retried {
		return fmt.Sprintf("%v: provider reached the output token limit (%d tokens) after one retry with a larger budget", errSummaryOutputTruncated, e.Cap)
	}
	return fmt.Sprintf("%v: provider reached the output token limit (%d tokens)", errSummaryOutputTruncated, e.Cap)
}

func (e *summaryTruncation) Unwrap() error { return errSummaryOutputTruncated }

var summaryResetBackoff = 2 * time.Second

func sleepUnlessDone(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (a *contextWindow) summarizeOnce(ctx context.Context, fold []provider.Message, instructions string) (string, *provider.Usage, error) {
	retried, reset := false, false
	limit, above := summaryOutputMaxTokens, 0
	var total *provider.Usage
	for {
		summary, usage, err := a.summarizeAtMode(ctx, fold, instructions, limit, above)
		total = mergeSamplingUsage(total, usage)
		if ctx.Err() != nil {
			return summary, total, err
		}
		if !reset && provider.StreamInterruptReason(err) == provider.StreamInterruptConnectionReset {
			reset = true
			if !sleepUnlessDone(ctx, summaryResetBackoff) {
				return summary, total, err
			}
			a.svc.sink.Emit(event.Event{Kind: event.CompactionProgress})
			continue
		}
		var cut *summaryTruncation
		if !errors.As(err, &cut) {
			return summary, total, err
		}
		if retried {
			cut.Retried = true
			return summary, total, err
		}
		next, nextUsage, nextErr := a.summarizeAtMode(ctx, fold, instructions, summaryRetryOutputMaxTokens, cut.Cap)
		total = mergeSamplingUsage(total, nextUsage)
		if errors.Is(nextErr, errNoOutputHeadroom) {
			return summary, total, err
		}
		if ctx.Err() != nil {
			return next, total, nextErr
		}
		if nextErr != nil {
			var nextCut *summaryTruncation
			if errors.As(nextErr, &nextCut) {
				nextCut.Retried = true
			}
			return next, total, nextErr
		}
		retried = true
		limit, above = summaryRetryOutputMaxTokens, cut.Cap
		a.svc.sink.Emit(event.Event{Kind: event.CompactionProgress})
	}
}

func (a *contextWindow) summarizeAtMode(parent context.Context, region []provider.Message, instructions string, limit, above int) (summary string, usage *provider.Usage, err error) {
	bounds := SummaryBounds
	ctx, cancel := context.WithTimeoutCause(parent, bounds.Ceiling, errSummaryCeiling)
	defer cancel()
	ctx = provider.WithIndependentRequestAttemptCounter(ctx)
	defer func() {
		if err != nil && parent.Err() == nil && errors.Is(context.Cause(ctx), errSummaryCeiling) {
			err = summaryCeilingHit(bounds.Ceiling)
		}
		err = classifySummaryError(parent, err)
	}()
	defer func() {
		usage = provider.UsageWithRequestAttemptCount(ctx, usage)
		observeRootTokenUsage(ctx, usage)
		if usage != nil && usage.TotalTokens > 0 && a.svc.sink != nil {
			a.svc.sink.Emit(event.Event{Kind: event.Usage, ModelRef: a.modelRef, Usage: usage, Pricing: a.svc.pricing, UsageSource: event.UsageSourceCompaction})
		}
	}()
	maxOut := limit
	if a.maxOutputTokens > 0 && a.maxOutputTokens < maxOut {
		maxOut = a.maxOutputTokens
	}
	req := a.summaryRequest(region, instructions, maxOut)
	if budget, clipped, budgetErr := a.effectiveOutputBudget(req); budgetErr != nil {
		return "", usage, budgetErr
	} else if clipped {
		req.MaxTokens = budget
	}
	if req.MaxTokens > limit {
		req.MaxTokens = limit
	}
	if req.MaxTokens <= above {
		return "", usage, errNoOutputHeadroom
	}
	if req.MaxTokens < 256 {
		return "", usage, fmt.Errorf("summary output budget too small (%d tokens)", req.MaxTokens)
	}
	if a.svc.prov == nil {
		return "", usage, fmt.Errorf("summary unavailable")
	}
	ch, err := a.svc.prov.Stream(ctx, req)
	if err != nil {
		return "", usage, err
	}
	var b strings.Builder
	idle := time.NewTimer(bounds.Idle)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", usage, ctx.Err()
		case <-idle.C:
			return "", usage, summaryStalled(bounds.Idle)
		case chunk, ok := <-ch:
			idle.Reset(bounds.Idle)
			if !ok {
				s, err := summaryAtEOF(ctx, b.String(), usage)
				return s, usage, err
			}
			switch chunk.Type {
			case provider.ChunkText:
				b.WriteString(chunk.Text)
				if chunk.Text != "" && a.svc.sink != nil {
					a.svc.sink.Emit(event.Event{Kind: event.CompactionProgress, Text: chunk.Text})
				}
			case provider.ChunkUsage:
				usage = chunk.Usage
			case provider.ChunkError:
				return "", usage, chunk.Err
			}
		}
	}
}

func summaryAtEOF(ctx context.Context, text string, usage *provider.Usage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if usage != nil && usage.FinishReason == "length" {
		return "", &summaryTruncation{Cap: usage.CompletionTokens}
	}
	s := strings.TrimSpace(text)
	if s == "" {
		return "", fmt.Errorf("summarizer returned empty output")
	}
	return s, nil
}

func (a *contextWindow) summaryRequest(region []provider.Message, instructions string, maxOut int) provider.Request {
	sys := summarySystemPrompt
	if strings.TrimSpace(instructions) != "" {
		sys += "\n\nAdditional focus for this compaction (prioritize keeping this):\n" + strings.TrimSpace(instructions)
	}
	return provider.Request{
		Messages: []provider.Message{
			{Role: provider.RoleSystem, Content: sys},
			{Role: provider.RoleUser, Content: renderTranscript(region) + summaryClosingInstruction},
		},
		MaxTokens:      maxOut,
		EffortOverride: summaryEffort,
		Temperature:    provider.OptionalTemperature(a.temperature),
	}
}

func (a *contextWindow) summaryInputBudget(instructions string) int {
	window := a.effectiveContextWindow()
	if window <= 0 {
		return 0
	}
	reserve := summaryOutputReserve
	if sharesContextWindow(a.svc.prov) && a.configuredOutputBudget(a.maxOutputTokens) > 0 {
		reserve += outputBudgetReserveFor(window)
	}
	framing := a.estimatedPromptTokens([]provider.Message{
		{Role: provider.RoleSystem, Content: summarySystemPrompt},
		{Role: provider.RoleUser, Content: instructions},
	})
	budget := window - reserve - framing - protocolReserveTokens
	if budget < minSummarySpanTokens {
		return 0
	}
	return min(budget, summaryInputCeilingTokens)
}

// foldToSummary turns one deterministically bounded input into a digest.
func (a *contextWindow) foldToSummary(ctx context.Context, fold []provider.Message, instructions string) (foldSummary, error) {
	res := foldSummary{Mode: CompactionModeSummarized, Spans: 1, FoldTokens: a.summaryInputTokens(fold)}
	input, err := a.prepareSummaryInput(fold, instructions)
	if err != nil {
		return res, err
	}
	res.FoldTokens = a.summaryInputTokens(input)
	summary, usage, err := a.summarizeOnce(ctx, input, instructions)
	if err != nil {
		return res, err
	}
	res.Text = summary
	res.Usage = usage
	return res, nil
}

func (a *contextWindow) prepareSummaryInput(fold []provider.Message, instructions string) ([]provider.Message, error) {
	budget := a.summaryInputBudget(instructions)
	if budget <= 0 {
		return fold, nil
	}
	input := fold
	if a.summaryInputTokens(input) > budget {
		input = a.shortenFoldForSummary(input)
	}
	if a.summaryInputTokens(input) > budget {
		input = a.compressFoldArgsForSummary(input)
	}
	if a.summaryInputTokens(input) > budget {
		input = a.omitLowValueForSummary(input, budget)
	}
	if a.summaryInputTokens(input) > budget {
		return nil, fmt.Errorf("%w after shortening (%d > %d)", errSummaryInputTooLarge, a.summaryInputTokens(input), budget)
	}
	return input, nil
}

func (a *contextWindow) shortenFoldForSummary(fold []provider.Message) []provider.Message {
	out := make([]provider.Message, len(fold))
	copy(out, fold)
	changed := false
	for i, m := range out {
		if m.LocalOnly || m.Role != provider.RoleTool || len(m.Content) <= minSummaryToolBody {
			continue
		}
		head := minSummaryToolBody / 2
		tail := minSummaryToolBody / 2
		marker := fmt.Sprintf(summaryTruncateMarker, len(m.Content)-head-tail)
		if tail <= 0 {
			out[i].Content = m.Content[:head] + marker
		} else {
			out[i].Content = m.Content[:head] + marker + m.Content[len(m.Content)-tail:]
		}
		out[i].RawContent = ""
		changed = true
	}
	if !changed {
		return fold
	}
	return out
}

func (a *contextWindow) compressFoldArgsForSummary(fold []provider.Message) []provider.Message {
	out := make([]provider.Message, len(fold))
	copy(out, fold)
	changed := false
	for i, m := range out {
		if m.Role != provider.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		calls := make([]provider.ToolCall, len(m.ToolCalls))
		copy(calls, m.ToolCalls)
		for j, tc := range calls {
			if len(tc.Arguments) < 512 {
				continue
			}
			calls[j].Arguments = summarizeToolArgs(tc.Arguments)
			changed = true
		}
		out[i].ToolCalls = calls
	}
	if !changed {
		return fold
	}
	return out
}

func (a *contextWindow) omitLowValueForSummary(fold []provider.Message, budget int) []provider.Message {
	if a.summaryInputTokens(fold) <= budget {
		return fold
	}
	marker := provider.Message{Role: provider.RoleUser, Content: fmt.Sprintf(summaryOmittedMessage, 0)}
	avail := budget - a.summaryInputTokens([]provider.Message{marker})
	if avail < minSummarySpanTokens/2 {
		return fold
	}
	var head, tail []provider.Message
	acc, i, j := 0, 0, len(fold)-1
	for i <= j {
		fromHead := len(head) <= len(tail)*2
		idx := j
		if fromHead {
			idx = i
		}
		m := fold[idx]
		cost := a.summaryInputTokens(fold[idx : idx+1])
		if acc+cost > avail && !(isCompactionSummary(m) || isErrorMessage(m)) {
			if fromHead {
				i++
			} else {
				j--
			}
			continue
		}
		if acc+cost > avail {
			break
		}
		acc += cost
		if fromHead {
			head = append(head, fold[i])
			i++
			continue
		}
		tail = append([]provider.Message{fold[j]}, tail...)
		j--
	}
	dropped := len(fold) - len(head) - len(tail)
	if dropped <= 0 || len(head)+len(tail) == 0 {
		return fold
	}
	marker.Content = fmt.Sprintf(summaryOmittedMessage, dropped)
	out := make([]provider.Message, 0, len(head)+len(tail)+1)
	out = append(out, head...)
	out = append(out, marker)
	return append(out, tail...)
}

func mechanicalFoldDigest(fold []provider.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d earlier message(s) were folded here to free context, but the automatic summary was unavailable. Ask the user if you need details from before this point.", len(fold))
	var said []string
	for _, m := range fold {
		if m.Role != provider.RoleUser || m.LocalOnly || isCompactionSummary(m) {
			continue
		}
		if text := sessionstore.UserMessageText(m); text != "" {
			said = append(said, text)
		}
	}
	if len(said) == 0 {
		return b.String()
	}
	b.WriteString("\n\nWhat the user said in the folded part, shortened, oldest first:")
	for i, text := range said {
		line := shortenForDigest(text, 240)
		if i == 16 {
			fmt.Fprintf(&b, "\n- [%d more earlier messages of the user are not listed]", len(said)-i)
			break
		}
		b.WriteString("\n- " + line)
	}
	return b.String()
}

func shortenForDigest(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func (a *contextWindow) foldSummarized(ctx context.Context, trigger string, mustFree bool, fold []provider.Message, instructions string, sourceTokens int) (foldSummary, CompactionTelemetry, error) {
	res, err := a.foldToSummary(ctx, fold, instructions)
	if err == nil {
		return res, compactionTelemetryFromSummary(trigger, a.cacheState(), sourceTokens, res), nil
	}
	tele := compactionTelemetryFromSummary(trigger, a.cacheState(), sourceTokens, res)
	cause := err.Error()
	if !mustFree || errors.Is(err, context.Canceled) {
		tele.Error = cause
		return res, tele, err
	}
	if a.svc.sink != nil {
		a.svc.sink.Emit(event.Event{Kind: event.Notice, Level: event.LevelWarn,
			Text:   "Context was compacted without a generated summary.",
			Detail: fmt.Sprintf("compaction summary unavailable (%v); folded mechanically", err)})
	}
	res.Text = mechanicalFoldDigest(fold)
	res.Mode = CompactionModeDegraded
	tele = compactionTelemetryFromSummary(trigger, a.cacheState(), sourceTokens, res)
	tele.Error = cause
	return res, tele, nil
}

func (a *contextWindow) foldContent(ctx context.Context, trigger string, mustFree bool, fold []provider.Message, instructions string, sourceTokens int) (foldSummary, CompactionTelemetry, error) {
	if a.effectiveCompactMode() == CompactModeArchive {
		return a.foldArchived(ctx, trigger, fold, instructions, sourceTokens)
	}
	return a.foldSummarized(ctx, trigger, mustFree, fold, instructions, sourceTokens)
}

func classifySummaryError(parent context.Context, err error) error {
	switch {
	case err == nil, errors.Is(err, context.Canceled), parent.Err() != nil,
		errors.Is(err, errSummaryOutputTruncated), errors.Is(err, errSummaryInputTooLarge),
		errors.Is(err, errSummaryNotDigest), errors.Is(err, errSummaryTimeout), errors.Is(err, errSummaryCeiling):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", errSummaryTimeout, err)
	}
	return fmt.Errorf("%w: %w", errSummaryRequestFailed, err)
}
