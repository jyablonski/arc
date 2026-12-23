package sysupdate

import (
	"bufio"
	"fmt"
	"strings"
	"time"

	"github.com/jyablonski/arc/internal/aurreview"
	"github.com/jyablonski/arc/internal/output"
)

// upgradePlan is everything a run would change, shown before the one gate.
type upgradePlan struct {
	repo []PackageChange
	aur  *aurPlan // nil when AUR updates are skipped or yay is missing
}

// aurPlan is the reviewed AUR half of the plan.
type aurPlan struct {
	installed map[string]string
	ignored   []ignoredPackage
	// result is nil when arc could not review, in which case yay shows its
	// own diffs and every one of its gates goes to the person.
	result *aurreview.Result
	run    bool
}

func (p *aurPlan) needsApproval() bool { return p != nil && p.run && p.result != nil }

// approval is the person's answer to the gate.
type approval struct {
	repo, aur bool
	// note is what the closing summary should say about AUR packages.
	note string
}

// approveUpgrade is the single gate of a run. An approval can sit unanswered
// for hours, so what was approved is resolved again afterwards and anything
// that moved is shown and asked about once more. plan is updated to what was
// finally approved.
func approveUpgrade(d Deps, renderer Renderer, log *runLog, reader *bufio.Reader, plan *upgradePlan, opts Options) (approval, error) {
	var ok approval
	askAUR := plan.aur.needsApproval()
	for attempt := 1; ; attempt++ {
		if len(plan.repo) == 0 && !plan.aur.needsApproval() {
			return ok, nil
		}
		approvalLogStart := log.position()
		if opts.AssumeYes {
			ok.repo = len(plan.repo) > 0
			if ok.repo {
				renderer.Info("repository approval bypassed by --yes")
			}
			if askAUR {
				ok.aur, ok.note = approveAUROnly(renderer, reader, log, plan.aur)
			}
		} else {
			var err error
			if ok, err = askUpgrade(renderer, reader, log, plan); err != nil {
				return ok, renderRunFailure(renderer, log, approvalLogStart, "repository approval failed", err)
			}
		}
		if !ok.repo {
			// AUR-only approvals are rechecked right before yay runs.
			return ok, nil
		}

		confirmedLogStart := log.command("pacman", "-Sup", "--print-format", pacmanPlanFormat)
		confirmed, err := d.RepoPlan()
		if err != nil {
			return ok, renderRunFailure(renderer, log, confirmedLogStart, "repository plan revalidation failed", err)
		}
		confirmed = normalizedPlan(confirmed)
		logRepoPlan(log, confirmed)
		repoChanged := false
		switch {
		case len(confirmed) == 0:
			renderer.Warning("repository plan changed while awaiting approval; no updates remain")
			plan.repo, ok.repo = nil, false
		case !samePackagePlan(plan.repo, confirmed):
			if attempt == maxPlanChanges {
				return ok, renderRunFailure(renderer, log, confirmedLogStart, "repository plan remained unstable",
					fmt.Errorf("plan changed %d times; rerun the update when mirrors and package state are stable", maxPlanChanges))
			}
			repoChanged = true
		}

		// A failed or still-moving review is left to applyAUR, which repeats
		// this check and refuses to build anything it cannot confirm.
		var fresh *aurreview.Result
		if ok.aur && attempt < maxPlanChanges {
			if r, err := reviewAUR(d, renderer, plan.aur.installed, "rechecking AUR packages…"); err == nil && !plan.aur.result.SameReview(r) {
				fresh = r
			}
		}
		if !repoChanged && fresh == nil {
			return ok, nil
		}

		if repoChanged {
			renderer.Warning("repository plan changed while awaiting approval; review the updated transaction")
			renderer.Blank()
			plan.repo = confirmed
			renderRepoPlan(renderer, plan.repo)
			renderer.Blank()
		}
		askAUR = false
		if fresh != nil {
			ok.aur = false
			askAUR = showChangedAUR(d, renderer, plan.aur, fresh, opts)
		}
	}
}

// showChangedAUR replaces the reviewed plan with fresh and prints it. It
// reports whether there is still something to approve.
func showChangedAUR(d Deps, renderer Renderer, plan *aurPlan, fresh *aurreview.Result, opts Options) bool {
	plan.result = fresh
	plan.run = len(fresh.Updates) > 0
	if !plan.run {
		renderer.Warning("AUR packages changed after approval; no updates remain")
		return false
	}
	renderer.Warning("AUR packages changed after approval; review the updated plan")
	renderer.Blank()
	printAURReview(renderer, fresh, plan.ignored, d.Now(), opts.ShowDiff)
	return true
}

// askUpgrade asks once for everything pending. Enter means yes unless the
// review found a high-signal problem. An error means the repository half got
// no answer; an unanswered AUR-only gate just skips the AUR.
func askUpgrade(renderer Renderer, reader *bufio.Reader, log *runLog, plan *upgradePlan) (approval, error) {
	if len(plan.repo) == 0 {
		ok, note := approveAUROnly(renderer, reader, log, plan.aur)
		return approval{aur: ok, note: note}, nil
	}
	if !plan.aur.needsApproval() {
		answer, err := askGate(renderer, reader, repoPrompt(plan.repo), true, false, nil)
		if err == nil && answer != answerAll {
			renderer.Info("repository upgrade skipped")
		}
		return approval{repo: answer == answerAll}, err
	}

	aurCount := len(plan.aur.result.Updates)
	label := fmt.Sprintf("Upgrade %d repo and %d AUR %s", len(plan.repo), aurCount, plural(aurCount, "package", "packages"))
	answer, err := askGate(renderer, reader, withDownloadSize(label, plan.repo)+"?", !hasHighFinding(plan.aur.result), true, plan.aur.result)
	if err != nil {
		return approval{}, err
	}
	switch answer {
	case answerAll:
		return approval{repo: true, aur: true}, nil
	case answerRepo:
		return approval{repo: true, note: noteAURDeclined(renderer, log)}, nil
	default:
		renderer.Info("upgrade skipped")
		return approval{}, nil
	}
}

func approveAUROnly(renderer Renderer, reader *bufio.Reader, log *runLog, plan *aurPlan) (bool, string) {
	n := len(plan.result.Updates)
	label := fmt.Sprintf("Upgrade %d AUR %s?", n, plural(n, "package", "packages"))
	answer, err := askGate(renderer, reader, label, !hasHighFinding(plan.result), false, plan.result)
	if err != nil {
		renderer.Warning(fmt.Sprintf("AUR approval failed: %v", err))
		return false, "AUR skipped"
	}
	if answer != answerAll {
		return false, noteAURDeclined(renderer, log)
	}
	return true, ""
}

// noteAURDeclined reports a declined AUR upgrade and returns its footer note.
func noteAURDeclined(renderer Renderer, log *runLog) string {
	renderer.Info("AUR upgrade skipped")
	log.note("AUR upgrade declined")
	return "AUR declined"
}

type gateAnswer int

const (
	answerNone gateAnswer = iota
	answerRepo
	answerAll
)

// askGate reads one answer. "r" is offered only when both halves are pending;
// "d" prints every AUR diff and asks again.
func askGate(renderer Renderer, reader *bufio.Reader, label string, defaultYes, offerRepo bool, result *aurreview.Result) (gateAnswer, error) {
	choices := "[Y/n]"
	switch {
	case offerRepo && defaultYes:
		choices = "[Y/n/r]"
	case offerRepo:
		choices = "[y/N/r]"
	case !defaultYes:
		choices = "[y/N]"
	}
	if offerRepo {
		renderer.Info("r upgrades the repo packages only")
	}
	for {
		renderer.PromptChoices(label, choices)
		response, err := reader.ReadString('\n')
		renderer.EndPrompt()
		if err != nil && response == "" {
			return answerNone, err
		}
		switch response = strings.ToLower(strings.TrimSpace(response)); {
		case response == "" && defaultYes, response == "y", response == "yes":
			return answerAll, nil
		case offerRepo && (response == "r" || response == "repo"):
			return answerRepo, nil
		case result != nil && (response == "d" || response == "diff"):
			if !printAURDiffs(renderer, result, func(aurreview.Change) bool { return true }) {
				renderer.Info("no build-file diffs available; arc has no trusted snapshot to compare against")
			}
			renderer.Blank()
		default:
			return answerNone, nil
		}
	}
}

func hasHighFinding(result *aurreview.Result) bool {
	for _, f := range result.Findings {
		if f.Severity == aurreview.High {
			return true
		}
	}
	return false
}

// confirmAUR checks, immediately before yay fetches anything, that the AUR
// still serves what was approved. yay always builds the latest push, so
// without this an update pushed after the review would build unread.
func confirmAUR(d Deps, renderer Renderer, reader *bufio.Reader, log *runLog, plan *aurPlan, opts Options) (ok bool, note string, err error) {
	for attempt := 1; ; attempt++ {
		fresh, err := reviewAUR(d, renderer, plan.installed, "rechecking AUR packages…")
		if err != nil {
			return false, "", fmt.Errorf("could not confirm the approved packages are unchanged: %w", err)
		}
		if plan.result.SameReview(fresh) {
			return true, "", nil
		}
		if attempt == maxPlanChanges {
			return false, "", fmt.Errorf("packages changed %d times while awaiting approval", maxPlanChanges)
		}
		log.note("AUR packages changed after approval")
		if !showChangedAUR(d, renderer, plan, fresh, opts) {
			return false, "", nil
		}
		if ok, note := approveAUROnly(renderer, reader, log, plan); !ok {
			return false, note, nil
		}
	}
}

// approvedVersions maps each approved package to the version pacman may
// install. VCS packages compute theirs at build time, so any version passes.
func approvedVersions(result *aurreview.Result) map[string]string {
	versions := make(map[string]string, len(result.Updates))
	for _, u := range result.Updates {
		if !isVCSPackage(u.Name) {
			versions[u.Name] = u.TargetVersion
		}
	}
	return versions
}

func finishedMessage(renderer Renderer, elapsed time.Duration, failed bool) string {
	state := "finished"
	if failed {
		state = "failed"
	}
	upgraded := 0
	if renderer.tally != nil {
		upgraded = renderer.tally.upgraded
	}
	return fmt.Sprintf("%s: %d upgraded in %s", state, upgraded, output.Duration(elapsed))
}
