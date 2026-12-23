package sysupdate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jyablonski/arc/internal/arcerrs"
	"github.com/jyablonski/arc/internal/aurreview"
	"github.com/stretchr/testify/require"
)

type upgradeRun struct {
	deps  Deps
	out   bytes.Buffer
	calls []string
	// reviews are served in order; the last one repeats.
	reviews []*aurreview.Result
	served  int
}

// newUpgradeRun has one repo package (bar) and one AUR package (foo) pending.
func newUpgradeRun(t *testing.T, typed string) *upgradeRun {
	t.Helper()
	u := &upgradeRun{deps: testDepsKernelStable(t), reviews: []*aurreview.Result{testPendingAURResult()}}
	u.deps.Out = &u.out
	u.deps.Stdin = stdinWith(t, typed)
	u.deps.RepoPlan = func() ([]PackageChange, error) {
		return []PackageChange{{Name: "bar", FromVersion: "1", ToVersion: "2"}}, nil
	}
	u.deps.InstalledVersions = func() (map[string]string, error) {
		return map[string]string{"archlinux-keyring": "1", "bar": "2"}, nil
	}
	u.deps.CheckYayAvailable = func() bool { return true }
	u.deps.ForeignPackages = testForeignPackageUpgrade()
	u.deps.ReviewAUR = func(context.Context, map[string]string) (*aurreview.Result, error) {
		r := u.reviews[min(u.served, len(u.reviews)-1)]
		u.served++
		u.calls = append(u.calls, "review")
		return r, nil
	}
	u.deps.CommitAUR = func(*aurreview.Result) error { return nil }
	u.deps.RunLogged = func(_ io.Writer, _ bool, name string, args ...string) error {
		u.calls = append(u.calls, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	u.deps.RunAUR = func(io.Writer, *os.File, string, ...string) error {
		u.calls = append(u.calls, "yay")
		return nil
	}
	return u
}

func (u *upgradeRun) upgradedRepo() bool {
	return slices.ContainsFunc(u.calls, func(c string) bool { return strings.HasPrefix(c, "sudo pacman -Su") })
}

func pushedAgain() *aurreview.Result {
	r := testPendingAURResult()
	r.Updates[0].LastModified = 99
	return r
}

func TestUpgradeGate_answers(t *testing.T) {
	tests := []struct {
		name, typed string
		high        bool
		repo, aur   bool
	}{
		{name: "enter takes everything", typed: "\n", repo: true, aur: true},
		{name: "r takes only the repo", typed: "r\n", repo: true},
		{name: "n takes nothing", typed: "n\n"},
		{name: "d asks again", typed: "d\ny\n", repo: true, aur: true},
		{name: "enter declines a high finding", typed: "\n", high: true},
		{name: "r works around a high finding", typed: "r\n", high: true, repo: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := newUpgradeRun(t, tt.typed)
			if tt.high {
				u.reviews[0].Findings = []aurreview.Finding{{Pkg: "foo", Severity: aurreview.High, Message: "pipe-to-shell"}}
			}
			require.NoError(t, RunWithDeps(u.deps, Options{SkipCache: true}))
			require.Equal(t, tt.repo, u.upgradedRepo())
			require.Equal(t, tt.aur, slices.Contains(u.calls, "yay"))
		})
	}
}

func TestUpgradeGate_assumeYesStillAsksAboutTheAURFirst(t *testing.T) {
	u := newUpgradeRun(t, "n\n")
	require.NoError(t, RunWithDeps(u.deps, Options{SkipCache: true, AssumeYes: true}))
	require.True(t, u.upgradedRepo())
	require.NotContains(t, u.calls, "yay")
	require.Contains(t, u.out.String(), "AUR declined")
}

func TestAURRecheck_changeWhileThePromptWaited(t *testing.T) {
	u := newUpgradeRun(t, "y\ny\n")
	u.reviews = append(u.reviews, pushedAgain())
	require.NoError(t, RunWithDeps(u.deps, Options{SkipCache: true}))
	require.Equal(t, 2, strings.Count(u.out.String(), "Upgrade 1 repo and 1 AUR package?"), "asked again before anything is installed")
	require.Contains(t, u.calls, "yay")
}

func TestAURRecheck_changeDuringTheRepoUpgrade(t *testing.T) {
	for _, tt := range []struct {
		typed  string
		ranYay bool
	}{{"y\nn\n", false}, {"y\ny\n", true}} {
		u := newUpgradeRun(t, tt.typed)
		u.reviews = append(u.reviews, testPendingAURResult(), pushedAgain())
		require.NoError(t, RunWithDeps(u.deps, Options{SkipCache: true}))
		require.True(t, u.upgradedRepo())
		require.Equal(t, tt.ranYay, slices.Contains(u.calls, "yay"))
		require.Contains(t, u.out.String(), "AUR packages changed after approval")
		if tt.ranYay {
			before := u.calls[:slices.Index(u.calls, "yay")]
			require.Equal(t, []string{"review", "sudo -v"}, before[len(before)-2:], "the last check sits right before yay")
		}
	}
}

func TestAURRecheck_unconfirmedPackagesAreNotBuilt(t *testing.T) {
	u := newUpgradeRun(t, "y\n")
	review := u.deps.ReviewAUR
	u.deps.ReviewAUR = func(ctx context.Context, installed map[string]string) (*aurreview.Result, error) {
		if u.served > 0 {
			return nil, errors.New("AUR is down")
		}
		return review(ctx, installed)
	}
	require.ErrorIs(t, RunWithDeps(u.deps, Options{SkipCache: true}), arcerrs.ErrAURUpdateFailed)
	require.True(t, u.upgradedRepo(), "the repo half does not depend on the AUR")
	require.NotContains(t, u.calls, "yay")
	require.Contains(t, u.out.String(), "AUR failed")
}

func TestAURRecheck_givesUpOnPackagesThatKeepChanging(t *testing.T) {
	u := newUpgradeRun(t, "y\ny\ny\ny\ny\ny\n")
	review := u.deps.ReviewAUR
	u.deps.ReviewAUR = func(ctx context.Context, installed map[string]string) (*aurreview.Result, error) {
		_, _ = review(ctx, installed)
		r := testPendingAURResult()
		r.Updates[0].LastModified = int64(u.served)
		return r, nil
	}
	require.ErrorIs(t, RunWithDeps(u.deps, Options{SkipCache: true}), arcerrs.ErrAURUpdateFailed)
	require.NotContains(t, u.calls, "yay")
}

func TestDecliningPacmansGateIsNotAFailure(t *testing.T) {
	u := newUpgradeRun(t, "y\nn\n")
	u.deps.ForeignPackages = func() (map[string]string, error) { return map[string]string{"foo": "1.0"}, nil }
	u.deps.RunAUR = func(out io.Writer, _ *os.File, _ string, _ ...string) error {
		_, err := io.WriteString(out, "Packages (1) surprise-1.0-1\n\n:: Proceed with installation? [Y/n] ")
		require.NoError(t, err)
		return errors.New("exit status 1")
	}
	require.NoError(t, RunWithDeps(u.deps, Options{SkipCache: true}))
	require.Contains(t, u.out.String(), "AUR declined")
}

func TestAcceptingAnUnreviewedVersionSucceedsWithoutTrustingIt(t *testing.T) {
	for _, tt := range []struct {
		installed string
		wantErr   error
	}{{"3.0-1", nil}, {"1.0", arcerrs.ErrAURUpdateFailed}} {
		u := newUpgradeRun(t, "y\ny\n")
		committed, queries := false, 0
		u.deps.CommitAUR = func(*aurreview.Result) error { committed = true; return nil }
		u.deps.ForeignPackages = func() (map[string]string, error) {
			queries++
			if queries > 1 {
				return map[string]string{"foo": tt.installed}, nil
			}
			return map[string]string{"foo": "1.0"}, nil
		}
		u.deps.RunAUR = func(out io.Writer, _ *os.File, _ string, _ ...string) error {
			_, err := io.WriteString(out, "Packages (1) foo-3.0-1\n\n:: Proceed with installation? [Y/n] ")
			return err
		}
		require.ErrorIs(t, RunWithDeps(u.deps, Options{SkipCache: true}), tt.wantErr)
		require.False(t, committed, "an unreviewed version must stay flagged")
		if tt.wantErr == nil {
			require.Contains(t, u.out.String(), "2 upgraded")
		}
	}
}

func TestYayFailureIsNotBlamedOnTheAnswer(t *testing.T) {
	tests := []struct {
		name, typed, output string
	}{
		{"nobody answered", "y\n", ":: Proceed with install? [Y/n] "},
		{"a build also failed", "y\nn\n", "==> ERROR: A failure occurred in build().\n:: Proceed with install? [Y/n] "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := newUpgradeRun(t, tt.typed)
			u.deps.ReviewAUR = func(context.Context, map[string]string) (*aurreview.Result, error) {
				return nil, errors.New("AUR is down") // every yay gate goes to the person
			}
			u.deps.RunAUR = func(out io.Writer, _ *os.File, _ string, _ ...string) error {
				_, _ = io.WriteString(out, tt.output)
				return errors.New("exit status 1")
			}
			require.ErrorIs(t, RunWithDeps(u.deps, Options{SkipCache: true}), arcerrs.ErrAURUpdateFailed)
		})
	}
}
