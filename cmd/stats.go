package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/jyablonski/arc/internal/arcerrs"
	"github.com/jyablonski/arc/internal/output"
	"github.com/jyablonski/arc/internal/shell"
	"github.com/jyablonski/arc/internal/stats"
	"github.com/spf13/cobra"
)

var statsSince string

var statsCmd = &cobra.Command{
	Use:   "stats",
	Short: "Show arc command usage statistics",
	Long: `Show how often each arc command has been run on this machine.

Every invocation appends one record — command path, outcome, failure category,
and timings — to a local log file. Arguments, flag values, and error text are
never stored, and nothing leaves the machine.

Median and p90 describe a typical and a slow run. "waiting" is the part of the
total spent on a prompt nobody had answered yet; only arc update system
measures it, so other commands show a dash.

Set ` + stats.NoTrackEnvVar + `=1 to disable tracking.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		entries, err := stats.ReadAll()
		if err != nil {
			return err
		}
		if statsSince != "" {
			start, err := parseStatsSince(statsSince)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			entries = stats.Since(entries, start)
		}
		report := stats.Aggregate(entries)

		jsonOut, _ := cmd.Flags().GetBool("json")
		if jsonOut {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(report)
		}

		style := output.StyleFor(os.Stdout)
		sc := &output.Screen{W: os.Stdout, Style: style, Title: "arc stats", Meta: output.Timestamp(time.Now())}
		if report.Total == 0 {
			empty := " no invocations recorded yet"
			if statsSince != "" {
				empty = " no invocations recorded since " + statsSince
			}
			sc.Flush(style.Glyph(output.GlyphInfo) + empty)
			return nil
		}

		grid := output.Grid{Columns: []output.Column{
			{Header: "command"},
			{Header: "count", Align: output.AlignRight},
			{Header: "failures", Align: output.AlignRight},
			{Header: "last used"},
			{Header: "median", Align: output.AlignRight},
			{Header: "p90", Align: output.AlignRight},
			{Header: "waiting", Align: output.AlignRight},
			{Header: "total time", Align: output.AlignRight},
		}}
		failures := 0
		for _, cs := range report.Commands {
			failures += cs.Failures
			waiting := style.Dash()
			if cs.WaitMS > 0 {
				waiting = msDuration(cs.WaitMS)
			}
			grid.Rows = append(grid.Rows, []string{
				cs.Command,
				fmt.Sprintf("%d", cs.Count),
				fmt.Sprintf("%d", cs.Failures),
				cs.LastUsed.Local().Format(time.DateOnly),
				msDuration(cs.MedianMS),
				msDuration(cs.P90MS),
				waiting,
				msDuration(cs.TotalMS),
			})
		}
		sc.Grid(grid)
		if trend, ok := statsTrend(report, style); ok {
			sc.Blank()
			sc.Line(style.Faint("runs by month"))
			sc.Grid(trend)
		}
		if failures > 0 {
			sc.Blank()
			sc.Line(style.Faint("failures by kind"))
			sc.Grid(statsFailures(report))
		}
		sc.Flush(style.Faint(strings.Join([]string{
			output.Count(len(report.Commands), "command", "commands"),
			output.Count(report.Total, "invocation", "invocations"),
			output.Count(failures, "failure", "failures"),
		}, style.Sep())))
		return nil
	},
}

const (
	trendCommands = 5
	trendMonths   = 6
)

// statsTrend is the monthly run count of the most-used commands. A single
// month has no trend to show.
func statsTrend(report stats.Report, style output.Style) (output.Grid, bool) {
	seen := map[string]bool{}
	for _, cs := range report.Commands {
		for month := range cs.Months {
			seen[month] = true
		}
	}
	months := monthsThrough(slices.Sorted(maps.Keys(seen)))
	if len(months) < 2 {
		return output.Grid{}, false
	}
	months = months[max(0, len(months)-trendMonths):]

	grid := output.Grid{Columns: []output.Column{{Header: "command"}}}
	for _, month := range months {
		grid.Columns = append(grid.Columns, output.Column{Header: month, Align: output.AlignRight})
	}
	for _, cs := range report.Commands[:min(trendCommands, len(report.Commands))] {
		row := []string{cs.Command}
		for _, month := range months {
			if n := cs.Months[month]; n > 0 {
				row = append(row, fmt.Sprintf("%d", n))
			} else {
				row = append(row, style.Dash())
			}
		}
		grid.Rows = append(grid.Rows, row)
	}
	return grid, true
}

// monthsThrough lists every month from the first to the last of sorted, so
// a month without any runs still shows as a gap.
func monthsThrough(sorted []string) []string {
	if len(sorted) == 0 {
		return nil
	}
	month, err := time.Parse(stats.MonthFormat, sorted[0])
	if err != nil {
		return sorted
	}
	var months []string
	for last := sorted[len(sorted)-1]; month.Format(stats.MonthFormat) <= last; month = month.AddDate(0, 1, 0) {
		months = append(months, month.Format(stats.MonthFormat))
	}
	return months
}

func statsFailures(report stats.Report) output.Grid {
	grid := output.Grid{Columns: []output.Column{
		{Header: "command"},
		{Header: "kind"},
		{Header: "count", Align: output.AlignRight},
	}}
	for _, cs := range report.Commands {
		for _, kind := range slices.Sorted(maps.Keys(cs.FailureKinds)) {
			grid.Rows = append(grid.Rows, []string{cs.Command, kind, fmt.Sprintf("%d", cs.FailureKinds[kind])})
		}
	}
	return grid
}

func msDuration(ms int64) string {
	return output.Duration(time.Duration(ms) * time.Millisecond)
}

// parseStatsSince reads a plain date as local midnight, matching the local
// times and months the report prints.
func parseStatsSince(raw string) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02", raw, time.Local); err == nil {
		return t, nil
	}
	return parseHistoryDateFlag(raw)
}

// recordInvocation appends the executed command to the local stats log. It is
// best-effort by design: any failure is swallowed so tracking can never break
// or fail the command the user actually ran.
func recordInvocation(c *cobra.Command, err error, elapsed time.Duration) {
	if c == nil || !stats.Enabled() {
		return
	}
	name := commandRelPath(c)
	if !trackable(name) {
		return
	}
	_ = stats.Append(stats.Entry{
		Timestamp:  time.Now().UTC(),
		Command:    name,
		OK:         err == nil,
		DurationMS: elapsed.Milliseconds(),
		WaitMS:     stats.Waited().Milliseconds(),
		Kind:       failureKind(c, err),
	})
}

// failureKind sorts an error into a coarse category that is safe to store.
func failureKind(c *cobra.Command, err error) string {
	var missing *shell.ErrToolNotAvailable
	var exit *exec.ExitError
	switch {
	case err == nil:
		return ""
	case !c.SilenceUsage:
		// PersistentPreRun sets it, so the command never started running.
		return "usage"
	case errors.Is(err, arcerrs.ErrAURUpdateFailed):
		return "aur"
	case errors.Is(err, arcerrs.ErrValidationFailed), errors.Is(err, arcerrs.ErrHealthCheckFailed):
		return "check failed"
	case errors.As(err, &missing):
		return "missing tool"
	case isFileError(err):
		return "file"
	case isNetworkError(err):
		return "network"
	case errors.As(err, &exit):
		return "subprocess"
	default:
		return "other"
	}
}

func isFileError(err error) bool {
	var path *fs.PathError
	var link *os.LinkError
	return errors.As(err, &path) || errors.As(err, &link)
}

// isNetworkError names concrete types because net.Error also matches
// syscall.Errno, which every file and process error wraps.
func isNetworkError(err error) bool {
	var request *url.Error
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &request) || errors.As(err, &op) || errors.As(err, &dns)
}

// commandRelPath returns the command path without the root name, e.g.
// "update system"; empty for the root command itself.
func commandRelPath(c *cobra.Command) string {
	path := strings.TrimPrefix(c.CommandPath(), c.Root().Name())
	return strings.TrimSpace(path)
}

// trackable excludes the root command (bare `arc` just prints help), shell
// completion machinery, help, and stats itself from tracking.
func trackable(name string) bool {
	if name == "" {
		return false
	}
	switch strings.Fields(name)[0] {
	case "help", "completion", "__complete", "__completeNoDesc", "stats":
		return false
	}
	return true
}

func init() {
	statsCmd.Flags().StringVar(&statsSince, "since", "", "Only invocations on or after this date (YYYY-MM-DD or RFC3339)")
	rootCmd.AddCommand(statsCmd)
}
