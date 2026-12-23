package sysupdate

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jyablonski/arc/internal/output"
)

const maxPlanChanges = 3

func planRepo(d Deps, renderer Renderer, log *runLog) ([]PackageChange, error) {
	planLogStart := log.command("pacman", "-Sup", "--print-format", pacmanPlanFormat)
	plan, err := d.RepoPlan()
	if err != nil {
		return nil, renderRunFailure(renderer, log, planLogStart, "repository plan failed", err)
	}
	plan = normalizedPlan(plan)
	logRepoPlan(log, plan)
	renderRepoPlan(renderer, plan)
	return plan, nil
}

func renderRepoPlan(renderer Renderer, plan []PackageChange) {
	if len(plan) == 0 {
		renderer.Section("REPO", "up to date")
		return
	}
	renderer.Section("REPO", repoSummary(plan, renderer.style().Sep()))
	renderer.Plan(plan)
}

func applyRepo(d Deps, renderer Renderer, log *runLog, plan []PackageChange) error {
	started := d.Now()
	args := []string{"pacman", "-Su", "--noconfirm", "--noprogressbar", "--color", "never"}
	updateLogStart := log.command("sudo", args...)
	stopProgress := renderer.Progress(fmt.Sprintf("updating %d %s…", len(plan), plural(len(plan), "package", "packages")))
	err := d.RunLogged(log.Writer(), false, "sudo", args...)
	stopProgress()
	if err != nil {
		return renderRunFailure(renderer, log, updateLogStart, "pacman update failed", err)
	}

	installed, err := d.InstalledVersions()
	if err != nil {
		return renderRunFailure(renderer, log, updateLogStart, "verify installed package versions failed", err)
	}
	for _, change := range plan {
		if installed[change.Name] != change.ToVersion {
			return renderRunFailure(renderer, log, updateLogStart, "pacman result verification failed",
				fmt.Errorf("%s: planned %s, installed %s", change.Name, change.ToVersion, displayVersion(installed[change.Name])))
		}
		for _, replaced := range strings.Split(change.Replaces, ",") {
			if replaced != "" && installed[replaced] != "" {
				return renderRunFailure(renderer, log, updateLogStart, "pacman result verification failed",
					fmt.Errorf("%s was meant to replace %s, but %s remains installed", change.Name, replaced, replaced))
			}
		}
	}

	// Rows print only after every installed version was verified against the
	// approved plan, so a ✓ here means "installed as approved".
	for _, change := range plan {
		renderer.PackageResult(change, 0)
	}
	renderer.Result("hooks", "post-transaction complete", d.Now().Sub(started))
	renderer.countUpgraded(len(plan))
	return nil
}

func repoSummary(plan []PackageChange, sep string) string {
	summary := fmt.Sprintf("%d %s", len(plan), plural(len(plan), "update", "updates"))
	if size := totalDownloadSize(plan); size > 0 {
		summary += sep + output.Bytes(size)
	}
	return summary
}

func repoPrompt(plan []PackageChange) string {
	label := fmt.Sprintf("Upgrade %d repo %s", len(plan), plural(len(plan), "package", "packages"))
	return withDownloadSize(label, plan) + "?"
}

func withDownloadSize(label string, plan []PackageChange) string {
	if size := totalDownloadSize(plan); size > 0 {
		label += ", " + output.Bytes(size)
	}
	return label
}

func logRepoPlan(log *runLog, plan []PackageChange) {
	if len(plan) == 0 {
		log.note("repository plan: no updates")
		return
	}
	for _, change := range normalizedPlan(plan) {
		log.note(fmt.Sprintf("repository plan: %s %s -> %s (%d bytes, replaces %s)", change.Name, displayVersion(change.FromVersion), change.ToVersion, change.SizeBytes, displayVersion(change.Replaces)))
	}
}

func normalizedPlan(plan []PackageChange) []PackageChange {
	plan = append([]PackageChange(nil), plan...)
	sort.Slice(plan, func(i, j int) bool { return plan[i].Name < plan[j].Name })
	return plan
}

func plural(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
