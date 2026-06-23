package tracediff

import (
	"fmt"
	"math"
	"sort"

	"github.com/grafana/tempo/pkg/tempopb"
	tracev1 "github.com/grafana/tempo/pkg/tempopb/trace/v1"
)

const VersionTraceSummaryV0 = "trace-summary-v0"

// SummaryFormat selects how per-span detail is rendered in a SummaryResult.
type SummaryFormat string

const (
	// SummaryFormatAggregate emits only the top-level stats with no per-span lists.
	SummaryFormatAggregate SummaryFormat = "aggregate"
	// SummaryFormatRanked emits the most significant per-span changes (TopChanges).
	SummaryFormatRanked SummaryFormat = "ranked"
	// SummaryFormatGrouped emits per-service change rollups (Groups).
	SummaryFormatGrouped SummaryFormat = "grouped"

	// DefaultSummaryTopN bounds the ranked and grouped sections when TopN is unset.
	DefaultSummaryTopN = 10
)

// WarningPartialTrace flags that one of the compared traces was only partially
// retrieved (for example, a partial response from the Tempo API), so the
// summary may be inaccurate.
const WarningPartialTrace = "partial_trace"

// SummaryOptions configures a Summarize call.
type SummaryOptions struct {
	// Format selects the output representation; an empty value defaults to ranked.
	Format SummaryFormat
	// TopN bounds the ranked/grouped sections; a value <= 0 defaults to DefaultSummaryTopN.
	TopN int
}

// SummaryResult is the trace-summary-v0 document: a side-by-side comparison of two
// traces plus a headline verdict, trust signals, aggregate stats, and (depending
// on the requested format) ranked or grouped per-span detail.
type SummaryResult struct {
	Version string        `json:"version"`
	Format  SummaryFormat `json:"format"`
	Base    TraceSummary  `json:"base"`
	Compare TraceSummary  `json:"compare"`
	// Verdict is the headline: "regression", "improvement", "mixed", "changed", or "unchanged".
	Verdict    string       `json:"verdict"`
	Trust      TrustSummary `json:"trust"`
	Stats      SummaryStats `json:"stats"`
	TopChanges *TopChanges  `json:"topChanges,omitempty"`
	Groups     []Group      `json:"groups,omitempty"`
	Warnings   []Warning    `json:"warnings,omitempty"`
}

// TraceSummary describes one side of the comparison.
type TraceSummary struct {
	TraceID        string `json:"traceId"`
	RootService    string `json:"rootService,omitempty"`
	RootName       string `json:"rootName,omitempty"`
	SpanCount      int    `json:"spanCount"`
	ErrorSpanCount int    `json:"errorSpanCount"`
	// DurationMs is the trace wall-clock envelope: the latest span end minus the
	// earliest (non-zero) span start. It is a proxy for end-to-end latency and is
	// 0 when no span carries a usable start time.
	DurationMs int64 `json:"durationMs"`
	// SpanWorkMs is the sum of every span's individual duration, which can exceed
	// DurationMs when spans run concurrently.
	SpanWorkMs int64 `json:"spanWorkMs"`
}

// TrustSummary reports how confidently the two traces could be aligned; low values
// mean the diff matched few spans and the comparison should be read with caution.
type TrustSummary struct {
	// MatchedSpanRatio is matched spans over the larger trace's span count, so it
	// falls when either side has many unmatched spans.
	MatchedSpanRatio float64 `json:"matchedSpanRatio"`
	// StructureOverlap is matched spans over the smaller trace's span count. It is
	// a containment ratio (1.0 when the smaller trace is fully contained in the
	// larger), not a symmetric overlap, so read it together with MatchedSpanRatio.
	StructureOverlap float64 `json:"structureOverlap"`
}

// SummaryStats holds the aggregate, factual deltas between the two traces.
type SummaryStats struct {
	// TraceLatencyDeltaMs is the difference in the wall-clock envelope (see
	// TraceSummary.DurationMs), not the difference in any single root span.
	TraceLatencyDeltaMs int64 `json:"traceLatencyDeltaMs"`
	SpanWorkDeltaMs     int64 `json:"spanWorkDeltaMs"`
	SpanCountDelta      int   `json:"spanCountDelta"`
	ErrorSpanDelta      int   `json:"errorSpanDelta"`
	MatchedSpans        int   `json:"matchedSpans"`
	ModifiedSpans       int   `json:"modifiedSpans"`
	AddedSpans          int   `json:"addedSpans"`
	RemovedSpans        int   `json:"removedSpans"`
	FieldChanges        int   `json:"fieldChanges"`
	AttributeChanges    int   `json:"attributeChanges"`
}

// TopChanges holds the most significant per-span changes, each section already
// sorted and truncated to TopN.
type TopChanges struct {
	Regressions  []ChangeSummary          `json:"regressions,omitempty"`
	Improvements []ChangeSummary          `json:"improvements,omitempty"`
	Structural   []ChangeSummary          `json:"structural,omitempty"`
	Status       []ChangeSummary          `json:"status,omitempty"`
	Attributes   []AttributeChangeSummary `json:"attributes,omitempty"`
}

// ChangeSummary describes a single span's change. State is one of "modified",
// "added", or "removed"; the status fields are populated for status transitions
// and for added/removed error spans.
type ChangeSummary struct {
	Span                 SpanRef `json:"span"`
	State                string  `json:"state"`
	DurationDeltaMs      int64   `json:"durationDeltaMs,omitempty"`
	StatusBefore         string  `json:"statusBefore,omitempty"`
	StatusAfter          string  `json:"statusAfter,omitempty"`
	AttributeChangeCount int     `json:"attributeChangeCount,omitempty"`
}

// AttributeChangeSummary describes a single span attribute that was added,
// removed, or modified.
type AttributeChangeSummary struct {
	Span   SpanRef   `json:"span"`
	Key    string    `json:"key"`
	Op     Operation `json:"op"`
	Before any       `json:"before,omitempty"`
	After  any       `json:"after,omitempty"`
}

// Group rolls up the changes for a single service. StatusChanges counts modified
// spans whose status changed in either direction.
type Group struct {
	ServiceName           string `json:"serviceName"`
	SpanWorkDeltaMs       int64  `json:"spanWorkDeltaMs"`
	AddedSpans            int    `json:"addedSpans"`
	RemovedSpans          int    `json:"removedSpans"`
	ModifiedSpans         int    `json:"modifiedSpans"`
	StatusChanges         int    `json:"statusChanges"`
	AttributeChangedSpans int    `json:"attributeChangedSpans"`
}

// Summarize compares base and compare and returns a higher-level, human-oriented
// summary built on top of the trace-patch-v0 diff. The Format option selects how
// per-span detail is presented (aggregate counts only, a ranked list of the most
// significant changes, or per-service groups); TopN bounds the number of entries
// in the ranked and grouped sections. An unknown Format is rejected before any
// diffing work is done.
func Summarize(base, compare *tempopb.Trace, options SummaryOptions) (*SummaryResult, error) {
	format := options.Format
	if format == "" {
		format = SummaryFormatRanked
	}
	// Validate the format up front so an invalid request fails fast instead of
	// silently discarding a completed diff.
	switch format {
	case SummaryFormatAggregate, SummaryFormatRanked, SummaryFormatGrouped:
	default:
		return nil, fmt.Errorf("unknown summary format %q", format)
	}
	topN := options.TopN
	if topN <= 0 {
		topN = DefaultSummaryTopN
	}

	patch, err := Diff(base, compare, FormatTracePatchV0)
	if err != nil {
		return nil, err
	}

	baseSummary := summarizeTrace(base)
	compareSummary := summarizeTrace(compare)
	baseSummary.TraceID = patch.Base.TraceID
	compareSummary.TraceID = patch.Compare.TraceID

	result := &SummaryResult{
		Version: VersionTraceSummaryV0,
		Format:  format,
		Base:    baseSummary,
		Compare: compareSummary,
		Verdict: summaryVerdict(baseSummary, compareSummary, patch),
		Trust: TrustSummary{
			MatchedSpanRatio: matchedSpanRatio(patch.Stats.SpanCountA, patch.Stats.SpanCountB, patch.Stats.MatchedSpans),
			StructureOverlap: structureOverlap(patch.Stats.SpanCountA, patch.Stats.SpanCountB, patch.Stats.MatchedSpans),
		},
		Stats: SummaryStats{
			TraceLatencyDeltaMs: compareSummary.DurationMs - baseSummary.DurationMs,
			SpanWorkDeltaMs:     compareSummary.SpanWorkMs - baseSummary.SpanWorkMs,
			SpanCountDelta:      patch.Stats.SpanCountB - patch.Stats.SpanCountA,
			ErrorSpanDelta:      compareSummary.ErrorSpanCount - baseSummary.ErrorSpanCount,
			MatchedSpans:        patch.Stats.MatchedSpans,
			ModifiedSpans:       patch.Stats.ModifiedSpans,
			AddedSpans:          patch.Stats.AddedSpans,
			RemovedSpans:        patch.Stats.RemovedSpans,
			FieldChanges:        patch.Stats.FieldChanges,
			AttributeChanges:    patch.Stats.AttributeChanges,
		},
		Warnings: patch.Warnings,
	}

	switch format {
	case SummaryFormatRanked:
		result.TopChanges = buildTopChanges(patch, topN)
	case SummaryFormatGrouped:
		result.Groups = buildGroups(patch, topN)
	case SummaryFormatAggregate:
		// Aggregate output carries only the top-level stats already populated above.
	}
	return result, nil
}

func summarizeTrace(trace *tempopb.Trace) TraceSummary {
	if trace == nil {
		return TraceSummary{}
	}

	spans, meta := flattenSpans(trace)
	summary := TraceSummary{TraceID: meta.TraceID, SpanCount: meta.SpanCount}
	var firstStart uint64
	var lastEnd uint64
	var haveStart bool
	for _, span := range spans {
		// A start time of 0 is unset (OTLP start times are required and non-zero);
		// including it would collapse firstStart to the epoch and report a trace
		// duration of tens of thousands of years. Skip unset starts so a single
		// span with buggy instrumentation cannot poison the whole envelope.
		if start := span.span.GetStartTimeUnixNano(); start > 0 && (!haveStart || start < firstStart) {
			firstStart = start
			haveStart = true
		}
		if span.span.GetEndTimeUnixNano() > lastEnd {
			lastEnd = span.span.GetEndTimeUnixNano()
		}
		// durationMs returns 0 for unset starts, so they add no fabricated work.
		summary.SpanWorkMs += durationMs(span.span)
		if span.span.GetStatus().GetCode() == tracev1.Status_STATUS_CODE_ERROR {
			summary.ErrorSpanCount++
		}
	}
	if haveStart && lastEnd >= firstStart {
		summary.DurationMs = int64((lastEnd - firstStart) / 1_000_000)
	}
	if root, ok := firstRootSpan(spans); ok {
		summary.RootService = root.service
		summary.RootName = root.name
	}
	return summary
}

// firstRootSpan returns the logical key of the trace's primary root span using
// the same root definition as normalizeTrace: a span whose parent is absent or
// points to a span that is not present in the trace (for example, a partial
// trace whose true root's parent was not returned). Candidates are ordered by
// start time then span ID, matching sortSpans, so this selects the same span
// normalizeTrace places first and keeps the summary consistent with the diff.
//
// When every span's parent is present the trace has no structural root (it is one
// or more cycles); normalizeTrace breaks that tie by promoting spans to extra
// roots, so this mirrors that by falling back to the full span set and reporting
// the earliest span as the root rather than leaving the root fields empty.
func firstRootSpan(spans []spanWithResource) (spanLogicalKey, bool) {
	if len(spans) == 0 {
		return spanLogicalKey{}, false
	}
	present := make(map[string]struct{}, len(spans))
	for _, span := range spans {
		present[spanIDKey(span.span.GetSpanId())] = struct{}{}
	}
	roots := make([]spanWithResource, 0)
	for _, span := range spans {
		parentID := spanIDKey(span.span.GetParentSpanId())
		if _, ok := present[parentID]; parentID == "" || !ok {
			roots = append(roots, span)
		}
	}
	if len(roots) == 0 {
		roots = append(roots, spans...)
	}
	sortSpans(roots)
	return logicalKey(roots[0]), true
}

// summaryVerdict reduces the independent quality signals (error count,
// end-to-end latency, and total span work) to a single headline. Each signal is
// evaluated on its own so that, for example, a trace with fewer errors but much
// higher latency is reported as "mixed" rather than a clean "improvement", and a
// per-span work regression with unchanged end-to-end duration is still surfaced.
//
// Each signal is compared on its aggregate, so improvements and regressions that
// cancel within a single signal (one span slower, another equally faster) net to
// no change for that signal; the ranked and grouped views still expose the
// underlying per-span movement.
func summaryVerdict(base, compare TraceSummary, patch *Result) string {
	signals := []int{
		qualitySignal(int64(base.ErrorSpanCount), int64(compare.ErrorSpanCount)),
		qualitySignal(base.DurationMs, compare.DurationMs),
		qualitySignal(base.SpanWorkMs, compare.SpanWorkMs),
	}
	var regression, improvement bool
	for _, signal := range signals {
		switch {
		case signal > 0:
			regression = true
		case signal < 0:
			improvement = true
		}
	}
	switch {
	case regression && improvement:
		return "mixed"
	case regression:
		return "regression"
	case improvement:
		return "improvement"
	}
	if patch.Stats.AddedSpans == 0 && patch.Stats.RemovedSpans == 0 && patch.Stats.ModifiedSpans == 0 {
		return "unchanged"
	}
	return "changed"
}

// qualitySignal returns +1 when compareVal is worse (higher) than baseVal, -1
// when it is better (lower), and 0 when they are equal, for "higher is worse"
// metrics such as error counts, latency, and span work.
func qualitySignal(baseVal, compareVal int64) int {
	switch {
	case compareVal > baseVal:
		return 1
	case compareVal < baseVal:
		return -1
	default:
		return 0
	}
}

func buildTopChanges(patch *Result, topN int) *TopChanges {
	changes := &TopChanges{}
	for _, modified := range patch.Modified {
		spanChange := summarizeModifiedSpan(modified)
		if spanChange.DurationDeltaMs > 0 {
			changes.Regressions = append(changes.Regressions, spanChange)
		}
		if spanChange.DurationDeltaMs < 0 {
			changes.Improvements = append(changes.Improvements, spanChange)
		}
		if spanChange.StatusBefore != "" || spanChange.StatusAfter != "" {
			changes.Status = append(changes.Status, spanChange)
		}
		for _, change := range modified.Changes {
			if change.Target.Type != TargetAttribute {
				continue
			}
			changes.Attributes = append(changes.Attributes, AttributeChangeSummary{
				Span:   modified.Span,
				Key:    change.Target.Key,
				Op:     change.Op,
				Before: sanitizeJSONValue(change.Before),
				After:  sanitizeJSONValue(change.After),
			})
		}
	}
	for _, added := range patch.Added {
		change := ChangeSummary{Span: spanRefFromSnapshot(added.Span), State: "added", DurationDeltaMs: added.Span.DurationMs}
		// Surface a newly added error span so its severity is visible alongside the
		// structural change; a non-error status would only add noise here.
		if isErrorStatus(added.Span.Status) {
			change.StatusAfter = added.Span.Status
		}
		changes.Structural = append(changes.Structural, change)
	}
	for _, removed := range patch.Removed {
		change := ChangeSummary{Span: spanRefFromSnapshot(removed.Span), State: "removed", DurationDeltaMs: -removed.Span.DurationMs}
		if isErrorStatus(removed.Span.Status) {
			change.StatusBefore = removed.Span.Status
		}
		changes.Structural = append(changes.Structural, change)
	}

	sortChangeSummaries(changes.Regressions, false)
	sortChangeSummaries(changes.Improvements, true)
	sortChangeSummariesByAbsDuration(changes.Structural)
	sortStatusChanges(changes.Status)
	sortAttributeChanges(changes.Attributes)

	changes.Regressions = limitChangeSummaries(changes.Regressions, topN)
	changes.Improvements = limitChangeSummaries(changes.Improvements, topN)
	changes.Structural = limitChangeSummaries(changes.Structural, topN)
	changes.Status = limitChangeSummaries(changes.Status, topN)
	changes.Attributes = limitAttributeChanges(changes.Attributes, topN)
	return changes
}

func summarizeModifiedSpan(modified ModifiedSpan) ChangeSummary {
	summary := ChangeSummary{Span: modified.Span, State: "modified"}
	for _, change := range modified.Changes {
		switch {
		case change.Target.Type == TargetField && change.Target.Name == FieldDurationMs:
			summary.DurationDeltaMs = int64Value(change.After) - int64Value(change.Before)
		case change.Target.Type == TargetField && change.Target.Name == FieldStatus:
			summary.StatusBefore = stringValue(change.Before)
			summary.StatusAfter = stringValue(change.After)
		case change.Target.Type == TargetAttribute:
			summary.AttributeChangeCount++
		}
	}
	return summary
}

func buildGroups(patch *Result, topN int) []Group {
	groupsByService := map[string]*Group{}
	for _, modified := range patch.Modified {
		group := groupForService(groupsByService, modified.Span.Service)
		group.ModifiedSpans++
		changeSummary := summarizeModifiedSpan(modified)
		group.SpanWorkDeltaMs += changeSummary.DurationDeltaMs
		if changeSummary.StatusBefore != "" || changeSummary.StatusAfter != "" {
			group.StatusChanges++
		}
		if changeSummary.AttributeChangeCount > 0 {
			group.AttributeChangedSpans++
		}
	}
	for _, added := range patch.Added {
		group := groupForService(groupsByService, added.Span.Service)
		group.AddedSpans++
		group.SpanWorkDeltaMs += added.Span.DurationMs
	}
	for _, removed := range patch.Removed {
		group := groupForService(groupsByService, removed.Span.Service)
		group.RemovedSpans++
		group.SpanWorkDeltaMs -= removed.Span.DurationMs
	}

	groups := make([]Group, 0, len(groupsByService))
	for _, group := range groupsByService {
		groups = append(groups, *group)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if absInt64(a.SpanWorkDeltaMs) != absInt64(b.SpanWorkDeltaMs) {
			return absInt64(a.SpanWorkDeltaMs) > absInt64(b.SpanWorkDeltaMs)
		}
		// Break span-work ties by significance so a service whose only change is a
		// status regression (zero duration delta) is not truncated below services
		// that merely sort earlier alphabetically. Status changes rank first, then
		// overall change volume, then the service name for deterministic output.
		if a.StatusChanges != b.StatusChanges {
			return a.StatusChanges > b.StatusChanges
		}
		if ca, cb := groupChangeCount(a), groupChangeCount(b); ca != cb {
			return ca > cb
		}
		return a.ServiceName < b.ServiceName
	})
	if len(groups) > topN {
		return groups[:topN]
	}
	return groups
}

// groupChangeCount totals the structural and field-level changes attributed to a
// service group, used as a tie-breaker when ranking groups for top-N truncation.
func groupChangeCount(g Group) int {
	return g.AddedSpans + g.RemovedSpans + g.ModifiedSpans + g.AttributeChangedSpans
}

// unknownServiceName labels spans with no resolvable service.name. The angle
// brackets keep it from colliding with a real service literally named "unknown".
const unknownServiceName = "<unknown>"

func groupForService(groups map[string]*Group, service string) *Group {
	if service == "" {
		service = unknownServiceName
	}
	group := groups[service]
	if group == nil {
		group = &Group{ServiceName: service}
		groups[service] = group
	}
	return group
}

func spanRefFromSnapshot(snapshot SpanSnapshot) SpanRef {
	return SpanRef{Path: snapshot.Path, Service: snapshot.Service, Name: snapshot.Name, Kind: snapshot.Kind}
}

// matchedSpanRatio divides matched spans by the larger span count, so it stays
// low whenever either trace has many unmatched spans.
func matchedSpanRatio(a, b, matched int) float64 {
	if a == 0 && b == 0 {
		return 1
	}
	denominator := maxInt(a, b)
	if denominator == 0 {
		return 0
	}
	return roundFloat(float64(matched) / float64(denominator))
}

// structureOverlap divides matched spans by the smaller span count. This is a
// containment ratio: it reaches 1.0 when the smaller trace is fully contained in
// the larger one even if the larger trace has many extra spans. Pair it with
// matchedSpanRatio (which uses the larger count) to detect that asymmetry.
func structureOverlap(a, b, matched int) float64 {
	if a == 0 && b == 0 {
		return 1
	}
	denominator := minInt(a, b)
	if denominator == 0 {
		return 0
	}
	return roundFloat(float64(matched) / float64(denominator))
}

func sortChangeSummaries(changes []ChangeSummary, ascending bool) {
	sort.SliceStable(changes, func(i, j int) bool {
		if changes[i].DurationDeltaMs != changes[j].DurationDeltaMs {
			if ascending {
				return changes[i].DurationDeltaMs < changes[j].DurationDeltaMs
			}
			return changes[i].DurationDeltaMs > changes[j].DurationDeltaMs
		}
		return spanRefLess(changes[i].Span, changes[j].Span)
	})
}

func sortChangeSummariesByAbsDuration(changes []ChangeSummary) {
	sort.SliceStable(changes, func(i, j int) bool {
		if absInt64(changes[i].DurationDeltaMs) != absInt64(changes[j].DurationDeltaMs) {
			return absInt64(changes[i].DurationDeltaMs) > absInt64(changes[j].DurationDeltaMs)
		}
		return spanRefLess(changes[i].Span, changes[j].Span)
	})
}

// sortStatusChanges orders status transitions by severity first so the most
// important transitions (spans that became errors) survive top-N truncation,
// then by absolute duration delta and span ref for deterministic output.
func sortStatusChanges(changes []ChangeSummary) {
	sort.SliceStable(changes, func(i, j int) bool {
		si, sj := statusChangeSeverity(changes[i]), statusChangeSeverity(changes[j])
		if si != sj {
			return si > sj
		}
		if absInt64(changes[i].DurationDeltaMs) != absInt64(changes[j].DurationDeltaMs) {
			return absInt64(changes[i].DurationDeltaMs) > absInt64(changes[j].DurationDeltaMs)
		}
		return spanRefLess(changes[i].Span, changes[j].Span)
	})
}

// statusChangeSeverity ranks a status transition: becoming an error is the most
// important (a regression), recovering from an error is next, and transitions
// that involve neither error state are least important.
func statusChangeSeverity(change ChangeSummary) int {
	switch {
	case isErrorStatus(change.StatusAfter) && !isErrorStatus(change.StatusBefore):
		return 2
	case isErrorStatus(change.StatusBefore) && !isErrorStatus(change.StatusAfter):
		return 1
	default:
		return 0
	}
}

func isErrorStatus(status string) bool {
	return status == "error"
}

func sortAttributeChanges(changes []AttributeChangeSummary) {
	sort.SliceStable(changes, func(i, j int) bool {
		if spanRefLess(changes[i].Span, changes[j].Span) {
			return true
		}
		if spanRefLess(changes[j].Span, changes[i].Span) {
			return false
		}
		return changes[i].Key < changes[j].Key
	})
}

// spanRefLess orders span refs by service, name, kind, then path. Comparing the
// fields directly avoids allocating a formatted key on every comparison.
func spanRefLess(a, b SpanRef) bool {
	if a.Service != b.Service {
		return a.Service < b.Service
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return pathLess(a.Path, b.Path)
}

// pathLess compares two sibling-index paths element by element; a shorter path
// that is a prefix of a longer one sorts first.
func pathLess(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// sanitizeJSONValue replaces non-finite float64 values (NaN, +Inf, -Inf) with
// string placeholders so the summary can be encoded with encoding/json, which
// rejects non-finite floats. Arrays and key/value maps are sanitized
// recursively; all other values are returned unchanged.
func sanitizeJSONValue(value any) any {
	switch v := value.(type) {
	case float64:
		switch {
		case math.IsNaN(v):
			return "NaN"
		case math.IsInf(v, 1):
			return "+Inf"
		case math.IsInf(v, -1):
			return "-Inf"
		default:
			return v
		}
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeJSONValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = sanitizeJSONValue(item)
		}
		return out
	default:
		return v
	}
}

func limitChangeSummaries(changes []ChangeSummary, limit int) []ChangeSummary {
	if len(changes) > limit {
		return changes[:limit]
	}
	return changes
}

func limitAttributeChanges(changes []AttributeChangeSummary, limit int) []AttributeChangeSummary {
	if len(changes) > limit {
		return changes[:limit]
	}
	return changes
}

func int64Value(value any) int64 {
	switch v := value.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	if v, ok := value.(string); ok {
		return v
	}
	return fmt.Sprint(value)
}

// roundFloat rounds a ratio to four decimal places to keep trust metrics stable
// and free of long binary-fraction tails when encoded to JSON.
func roundFloat(value float64) float64 {
	return math.Round(value*10000) / 10000
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}
