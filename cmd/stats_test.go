package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jyablonski/arc/internal/arcerrs"
	"github.com/jyablonski/arc/internal/shell"
	"github.com/jyablonski/arc/internal/stats"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestStatsCmd_emptyLog(t *testing.T) {
	resetJSONFlag(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	defer func() { rootCmd.SetArgs(nil) }()

	out := captureStdout(t, func() {
		rootCmd.SetArgs([]string{"stats"})
		require.NoError(t, rootCmd.Execute())
	})
	require.Contains(t, out, "arc stats")
	require.Contains(t, out, "no invocations recorded yet")
	require.NotContains(t, out, "command")
}

func TestStatsCmd_printsTable(t *testing.T) {
	resetJSONFlag(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, stats.Append(stats.Entry{Timestamp: ts, Command: "update system", OK: true, DurationMS: 2000}))
	require.NoError(t, stats.Append(stats.Entry{Timestamp: ts, Command: "update system", OK: false, DurationMS: 1000}))
	require.NoError(t, stats.Append(stats.Entry{Timestamp: ts, Command: "clean", OK: true, DurationMS: 100}))
	defer func() { rootCmd.SetArgs(nil) }()

	out := captureStdout(t, func() {
		rootCmd.SetArgs([]string{"stats"})
		require.NoError(t, rootCmd.Execute())
	})
	require.Contains(t, out, "command")
	require.Contains(t, out, "failures")
	require.Contains(t, out, "update system")
	require.Contains(t, out, "clean")
	require.Contains(t, out, "3.0s")
	require.Contains(t, out, "0.1s")
	require.Contains(t, out, "2 commands")
	require.Contains(t, out, "3 invocations")
	require.Contains(t, out, "1 failure")
}

func TestStatsCmd_json(t *testing.T) {
	resetJSONFlag(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, stats.Append(stats.Entry{Timestamp: ts, Command: "packages", OK: true, DurationMS: 42}))
	defer func() { rootCmd.SetArgs(nil) }()

	out := captureStdout(t, func() {
		rootCmd.SetArgs([]string{"stats", "-j"})
		require.NoError(t, rootCmd.Execute())
	})

	var report stats.Report
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Equal(t, 1, report.Total)
	require.Len(t, report.Commands, 1)
	require.Equal(t, "packages", report.Commands[0].Command)
	require.Equal(t, int64(42), report.Commands[0].TotalMS)
}

func TestRecordInvocation_writesTrackedCommand(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	c, _, err := rootCmd.Find([]string{"update", "system"})
	require.NoError(t, err)
	c.SilenceUsage = true // as PersistentPreRun leaves it once a command runs
	recordInvocation(c, fmt.Errorf("%w: boom at /home/me", arcerrs.ErrAURUpdateFailed), 1500*time.Millisecond)

	entries, err := stats.ReadAll()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "update system", entries[0].Command)
	require.False(t, entries[0].OK)
	require.Equal(t, int64(1500), entries[0].DurationMS)
	require.Equal(t, "aur", entries[0].Kind)
}

func TestRecordInvocation_skipsExcludedAndDisabled(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// Root, help, and stats itself are never tracked.
	recordInvocation(rootCmd, nil, time.Second)
	recordInvocation(statsCmd, nil, time.Second)
	// cobra adds "help" lazily on the first Execute.
	rootCmd.InitDefaultHelpCmd()
	helpCmd, _, err := rootCmd.Find([]string{"help"})
	require.NoError(t, err)
	recordInvocation(helpCmd, nil, time.Second)

	// ARC_NO_TRACK disables tracking of an otherwise tracked command.
	t.Setenv(stats.NoTrackEnvVar, "1")
	c, _, err := rootCmd.Find([]string{"clean"})
	require.NoError(t, err)
	recordInvocation(c, nil, time.Second)

	entries, err := stats.ReadAll()
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestTrackable(t *testing.T) {
	require.True(t, trackable("update system"))
	require.True(t, trackable("clean"))
	require.False(t, trackable(""))
	require.False(t, trackable("help"))
	require.False(t, trackable("completion bash"))
	require.False(t, trackable("__complete"))
	require.False(t, trackable("stats"))
}

func TestStatsCmd_sinceTrendAndFailureKinds(t *testing.T) {
	resetJSONFlag(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(func() { statsSince = ""; rootCmd.SetArgs(nil) })
	for _, e := range []stats.Entry{
		{Timestamp: time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC), Command: "clean", OK: true, DurationMS: 100},
		{Timestamp: time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC), Command: "update system", OK: true, DurationMS: 60000, WaitMS: 45000},
		{Timestamp: time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), Command: "update system", Kind: "aur", DurationMS: 1000},
	} {
		require.NoError(t, stats.Append(e))
	}
	runStats := func(args ...string) (string, error) {
		var err error
		out := captureStdout(t, func() {
			rootCmd.SetArgs(append([]string{"stats"}, args...))
			err = rootCmd.Execute()
		})
		return out, err
	}

	out, err := runStats("--since", "2026-07-01")
	require.NoError(t, err)
	require.NotContains(t, out, "clean")
	require.NotContains(t, out, "2026-06")
	require.Contains(t, out, "45.0s", "time spent waiting is its own column")
	require.Contains(t, out, "runs by month")
	require.Contains(t, out, "2026-07  2026-08")
	require.Regexp(t, `update system\s+aur\s+1`, out)

	out, err = runStats("--since", "2027-01-01")
	require.NoError(t, err)
	require.Contains(t, out, "no invocations recorded since 2027-01-01")

	_, err = runStats("--since", "yesterday")
	require.ErrorContains(t, err, "--since: expected YYYY-MM-DD")
}

func TestFailureKind(t *testing.T) {
	ran := &cobra.Command{SilenceUsage: true}
	exitErr := exec.Command("false").Run()
	require.Error(t, exitErr)

	require.Empty(t, failureKind(ran, nil))
	require.Equal(t, "usage", failureKind(&cobra.Command{}, errors.New("unknown flag")))
	require.Equal(t, "aur", failureKind(ran, fmt.Errorf("%w: %w", arcerrs.ErrAURUpdateFailed, exitErr)))
	require.Equal(t, "missing tool", failureKind(ran, shell.NewErrToolNotAvailable("yay")))
	require.Equal(t, "subprocess", failureKind(ran, fmt.Errorf("pacman update failed: %w", exitErr)))
	require.Equal(t, "check failed", failureKind(ran, arcerrs.ErrValidationFailed))
	require.Equal(t, "other", failureKind(ran, errors.New("boom")))

	_, readErr := os.ReadFile(filepath.Join(t.TempDir(), "missing"))
	require.Equal(t, "file", failureKind(ran, fmt.Errorf("read config: %w", readErr)))
	refused := &url.Error{Op: "Get", URL: "https://example.com", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
	require.Equal(t, "network", failureKind(ran, refused))
}

func TestMonthsThrough_keepsQuietMonths(t *testing.T) {
	require.Equal(t, []string{"2026-11", "2026-12", "2027-01", "2027-02"}, monthsThrough([]string{"2026-11", "2027-02"}))
	require.Empty(t, monthsThrough(nil))
}
