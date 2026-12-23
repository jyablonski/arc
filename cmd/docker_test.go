package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jyablonski/arc/internal/arcerrs"
	"github.com/jyablonski/arc/internal/boundary"
	"github.com/jyablonski/arc/internal/shell"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDockerCmd(t *testing.T) {
	tests := []struct {
		name        string
		mockRun     func(name string, args ...string) (string, error)
		mockCmdExst func(name string) bool
		expectError bool
		wantToolErr bool
	}{
		{
			name: "docker not available",
			mockCmdExst: func(name string) bool {
				return false
			},
			expectError: true,
			wantToolErr: true,
		},
		{
			name: "successful cleanup",
			mockCmdExst: func(name string) bool {
				return name == "docker"
			},
			mockRun: func(name string, args ...string) (string, error) {
				return "", nil
			},
			expectError: false,
		},
		{
			name: "image prune fails but continues",
			mockCmdExst: func(name string) bool {
				return name == "docker"
			},
			mockRun: func(name string, args ...string) (string, error) {
				if len(args) >= 2 && args[0] == "docker" && args[1] == "image" {
					return "", fmt.Errorf("image prune failed")
				}
				return "", nil
			},
			// docker command continues on individual prune failures (uses Warning, not return)
			expectError: false,
		},
		{
			name: "all prune operations fail but command succeeds",
			mockCmdExst: func(name string) bool {
				return name == "docker"
			},
			mockRun: func(name string, args ...string) (string, error) {
				return "", fmt.Errorf("prune failed")
			},
			// All operations use Warning on failure, no hard error returned
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &boundary.ShellRunnerMock{
				RunFunc:           tt.mockRun,
				CommandExistsFunc: tt.mockCmdExst,
			}
			setRunner(t, mock)

			dockerCleanYes = true
			t.Cleanup(func() { dockerCleanYes = false })
			err := dockerCleanCmd.RunE(dockerCleanCmd, []string{})

			if tt.expectError {
				assert.Error(t, err)
				if tt.wantToolErr {
					var toolErr *shell.ErrToolNotAvailable
					assert.True(t, errors.As(err, &toolErr))
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDockerClean_asksBeforePruning(t *testing.T) {
	tests := []struct {
		name, typed string
		prunes      int
		wantErr     error
	}{
		{"yes", "y\n", 3, nil},
		{"enter declines", "\n", 0, nil},
		{"no", "n\n", 0, nil},
		{"nobody to ask", "", 0, arcerrs.ErrDockerCleanUnconfirmed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := okRunner("", nil)
			setRunner(t, mock)
			dockerCleanCmd.SetIn(strings.NewReader(tt.typed))
			t.Cleanup(func() { dockerCleanCmd.SetIn(nil) })

			var err error
			out := captureStdout(t, func() { err = dockerCleanCmd.RunE(dockerCleanCmd, nil) })
			require.ErrorIs(t, err, tt.wantErr)
			require.Len(t, mock.RunCalls(), tt.prunes)
			require.Contains(t, out, "removes all unused images")
		})
	}
}

// "arc docker" and "arc git" used to be the cleanup itself and swallow any
// argument, so a stray "arc docker ps" pruned everything.
func TestCleanupParents_runNothing(t *testing.T) {
	t.Cleanup(func() { rootCmd.SetArgs(nil) })
	for _, args := range [][]string{{"docker"}, {"docker", "ps"}, {"git"}, {"git", "status"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			mock := okRunner("", nil)
			setRunner(t, mock)
			require.False(t, dockerCmd.Runnable())
			require.False(t, gitCmd.Runnable())
			captureStdout(t, func() {
				rootCmd.SetArgs(args)
				_ = rootCmd.Execute()
			})
			require.Empty(t, mock.RunCalls())
		})
	}
	require.Error(t, dockerCleanCmd.Args(dockerCleanCmd, []string{"extra"}))
	require.Error(t, gitCleanupCmd.Args(gitCleanupCmd, []string{"extra"}))
}
