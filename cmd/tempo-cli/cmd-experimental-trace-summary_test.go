package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/gogo/protobuf/jsonpb"

	"github.com/grafana/tempo/pkg/model/tracediff"
	"github.com/grafana/tempo/pkg/tempopb"
	commonv1 "github.com/grafana/tempo/pkg/tempopb/common/v1"
	resourcev1 "github.com/grafana/tempo/pkg/tempopb/resource/v1"
	tracev1 "github.com/grafana/tempo/pkg/tempopb/trace/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExperimentalTraceSummaryWritesOutput(t *testing.T) {
	dir := t.TempDir()
	traceAFile := filepath.Join(dir, "trace-a.json")
	traceBFile := filepath.Join(dir, "trace-b.json")
	outFile := filepath.Join(dir, "summary.json")

	writeSummaryTraceFile(t, traceAFile, summaryCLITrace(1, 100_000_000))
	writeSummaryTraceFile(t, traceBFile, summaryCLITrace(2, 150_000_000))

	cmd := experimentalTraceSummaryCmd{
		TraceA: traceAFile,
		TraceB: traceBFile,
		Format: string(tracediff.SummaryFormatAggregate),
		Out:    outFile,
	}
	require.NoError(t, cmd.Run(&globalOptions{}))

	data, err := os.ReadFile(outFile)
	require.NoError(t, err)

	var got tracediff.SummaryResult
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, tracediff.VersionTraceSummaryV0, got.Version)
	require.Equal(t, tracediff.SummaryFormatAggregate, got.Format)
	require.Equal(t, "regression", got.Verdict)
	require.Equal(t, int64(50), got.Stats.TraceLatencyDeltaMs)
	require.Equal(t, "checkout", got.Base.RootService)
	require.Equal(t, "GET /checkout", got.Base.RootName)
	require.Equal(t, int64(100), got.Base.DurationMs)
	require.Equal(t, int64(150), got.Compare.DurationMs)
}

func TestExperimentalTraceSummaryWarnsOnPartialTraceFile(t *testing.T) {
	dir := t.TempDir()
	traceAFile := filepath.Join(dir, "trace-a.json")
	traceBFile := filepath.Join(dir, "trace-b.json")
	outFile := filepath.Join(dir, "summary.json")

	writeSummaryTraceFile(t, traceAFile, summaryCLITrace(1, 100_000_000))
	// trace-b is a saved partial wrapper (e.g. a partial v2 API response piped to
	// a file); the summary must warn rather than silently trust it.
	writeSummaryResponseFile(t, traceBFile, &tempopb.TraceByIDResponse{
		Trace:   summaryCLITrace(2, 150_000_000),
		Status:  tempopb.PartialStatus_PARTIAL,
		Message: "deadline exceeded",
	})

	cmd := experimentalTraceSummaryCmd{
		TraceA: traceAFile,
		TraceB: traceBFile,
		Format: string(tracediff.SummaryFormatAggregate),
		Out:    outFile,
	}
	require.NoError(t, cmd.Run(&globalOptions{}))

	data, err := os.ReadFile(outFile)
	require.NoError(t, err)

	var got tracediff.SummaryResult
	require.NoError(t, json.Unmarshal(data, &got))
	require.Len(t, got.Warnings, 1)
	assert.Equal(t, tracediff.WarningPartialTrace, got.Warnings[0].Code)
	assert.Contains(t, got.Warnings[0].Message, "trace-b")
	assert.Contains(t, got.Warnings[0].Message, traceBFile)
	assert.Contains(t, got.Warnings[0].Message, "deadline exceeded")
}

func TestExperimentalTraceSummaryRequiresBothFileInputs(t *testing.T) {
	cmd := experimentalTraceSummaryCmd{
		TraceA: "trace-a.json",
		// TraceB intentionally omitted.
	}

	err := cmd.Run(&globalOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "--trace-a and --trace-b")
}

func TestExperimentalTraceSummaryReportsFileReadError(t *testing.T) {
	dir := t.TempDir()
	cmd := experimentalTraceSummaryCmd{
		TraceA: filepath.Join(dir, "missing-a.json"),
		TraceB: filepath.Join(dir, "missing-b.json"),
	}

	err := cmd.Run(&globalOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "read trace-a")
}

func writeSummaryTraceFile(t *testing.T, path string, trace *tempopb.Trace) {
	t.Helper()
	data, err := tempopb.MarshalToJSONV1(trace)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// writeSummaryResponseFile saves a v2 TraceByIDResponse wrapper as JSON, matching
// what a user would capture by piping a partial API response to a file.
func writeSummaryResponseFile(t *testing.T, path string, resp *tempopb.TraceByIDResponse) {
	t.Helper()
	data, err := (&jsonpb.Marshaler{}).MarshalToString(resp)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
}

// summaryCLITrace builds a single-span trace lasting durationNanos. The span
// starts at a realistic (non-zero) wall-clock time so the trace-envelope duration
// is computed from a usable start rather than being treated as unset.
func summaryCLITrace(traceID byte, durationNanos uint64) *tempopb.Trace {
	const startNanos = uint64(1_700_000_000_000_000_000)
	return &tempopb.Trace{
		ResourceSpans: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{
					Attributes: []*commonv1.KeyValue{summaryCLIStringKV("service.name", "checkout")},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{Spans: []*tracev1.Span{
						{
							TraceId:           summaryCLITraceID(traceID),
							SpanId:            []byte{traceID},
							Name:              "GET /checkout",
							Kind:              tracev1.Span_SPAN_KIND_SERVER,
							StartTimeUnixNano: startNanos,
							EndTimeUnixNano:   startNanos + durationNanos,
						},
					}},
				},
			},
		},
	}
}

func summaryCLITraceID(id byte) []byte {
	traceID := make([]byte, 16)
	traceID[15] = id
	return traceID
}

func summaryCLIStringKV(key, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{
		Key: key,
		Value: &commonv1.AnyValue{
			Value: &commonv1.AnyValue_StringValue{StringValue: value},
		},
	}
}
