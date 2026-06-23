package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/grafana/tempo/pkg/model/tracediff"
	"github.com/grafana/tempo/pkg/tempopb"
)

type experimentalTraceSummaryCmd struct {
	TraceA string `name:"trace-a" type:"path" required:"" help:"Baseline trace JSON file"`
	TraceB string `name:"trace-b" type:"path" required:"" help:"Comparison trace JSON file"`
	Format string `help:"Summary output format" default:"ranked" enum:"aggregate,ranked,grouped"`
	Top    int    `help:"Maximum entries per ranked or grouped summary section" default:"10"`
	Out    string `short:"o" type:"path" help:"File to write output to, instead of stdout" default:""`
	Pretty bool   `help:"Pretty-print JSON output"`
}

func (cmd *experimentalTraceSummaryCmd) Run(_ *globalOptions) (err error) {
	base, compare, warnings, err := cmd.loadTraces()
	if err != nil {
		return err
	}

	result, err := tracediff.Summarize(base, compare, tracediff.SummaryOptions{
		Format: tracediff.SummaryFormat(cmd.Format),
		TopN:   cmd.Top,
	})
	if err != nil {
		return err
	}
	result.Warnings = append(result.Warnings, warnings...)

	out := io.Writer(os.Stdout)
	if cmd.Out != "" {
		// Owner-only: a summary can embed sensitive span attribute values.
		file, createErr := os.OpenFile(cmd.Out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if createErr != nil {
			return fmt.Errorf("create output file: %w", createErr)
		}
		// Surface a close error (e.g. a flush failure that truncated the output)
		// via the named return, but let an encode error take precedence.
		defer func() {
			if closeErr := file.Close(); closeErr != nil && err == nil {
				err = fmt.Errorf("close output file: %w", closeErr)
			}
		}()
		out = file
	}

	enc := json.NewEncoder(out)
	if cmd.Pretty {
		enc.SetIndent("", "  ")
	}
	if err = enc.Encode(result); err != nil {
		return fmt.Errorf("encode summary: %w", err)
	}
	return nil
}

func (cmd *experimentalTraceSummaryCmd) loadTraces() (*tempopb.Trace, *tempopb.Trace, []tracediff.Warning, error) {
	if cmd.TraceA == "" || cmd.TraceB == "" {
		return nil, nil, nil, errors.New("--trace-a and --trace-b are required")
	}
	base, baseWarnings, err := readTraceForSummary(cmd.TraceA, "trace-a")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read trace-a: %w", err)
	}
	compare, compareWarnings, err := readTraceForSummary(cmd.TraceB, "trace-b")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read trace-b: %w", err)
	}
	return base, compare, append(baseWarnings, compareWarnings...), nil
}

// readTraceForSummary reads a trace JSON file, accepting both a bare Trace and a
// v2 TraceByIDResponse wrapper. Unlike readTraceJSONFile it surfaces a partial-
// trace warning for a partial wrapper, matching the API path.
func readTraceForSummary(path, label string) (*tempopb.Trace, []tracediff.Warning, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	if resp, ok := unmarshalTraceByIDResponseFull(data); ok {
		var warnings []tracediff.Warning
		if resp.GetStatus() == tempopb.PartialStatus_PARTIAL {
			warnings = append(warnings, partialTraceWarning(label, path, resp.GetMessage()))
		}
		return resp.Trace, warnings, nil
	}
	trace := &tempopb.Trace{}
	if err := tempopb.UnmarshalFromJSONV1(data, trace); err != nil {
		return nil, nil, err
	}
	return trace, nil, nil
}

// partialTraceWarning builds the warning for a partial trace. source is a trace
// file path; detail is the optional server explanation.
func partialTraceWarning(label, source, detail string) tracediff.Warning {
	message := fmt.Sprintf("%s (%s) was returned as a partial trace and may be incomplete; the summary could be inaccurate", label, source)
	if detail != "" {
		message = fmt.Sprintf("%s: %s", message, detail)
	}
	return tracediff.Warning{Code: tracediff.WarningPartialTrace, Message: message}
}
