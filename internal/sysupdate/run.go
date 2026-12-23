package sysupdate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jyablonski/arc/internal/arcerrs"
	"github.com/jyablonski/arc/internal/aurreview"
	"github.com/jyablonski/arc/internal/output"
)

// RunWithDeps runs the pacman (and optional yay / cache) update flow.
func RunWithDeps(deps Deps, opts Options) (runErr error) {
	d := mergeDeps(deps)
	if err := d.CheckPacman(); err != nil {
		return err
	}

	log := newMemoryRunLog()
	attn := newAttention(d.Stdin, d.Notify)
	// Acquire sudo before anything is drawn so the password prompt (in sudo's
	// own wording) never lands inside a section.
	if authLogStart, err := refreshSudo(d, log, attn); err != nil {
		renderer := NewRenderer(d.Out, opts.Verbose)
		return renderRunFailure(renderer, log, authLogStart, "sudo authentication failed", err)
	}

	started := d.Now()
	renderer := NewRenderer(d.Out, opts.Verbose)
	renderer.RunHeader(started)

	var footerNotes []string
	footerDone := false
	finish := func() {
		elapsed := d.Now().Sub(started)
		renderer.Footer(elapsed, footerNotes...)
		attn.finished(finishedMessage(renderer, elapsed, runErr != nil))
	}
	// Registered before the log-closing defer so it runs after it: every exit
	// past the header closes with the summary line, and that line reports a
	// failure to close the log too.
	defer func() {
		if footerDone {
			return
		}
		// An AUR failure already named itself in the notes.
		if runErr != nil && !errors.Is(runErr, arcerrs.ErrAURUpdateFailed) {
			footerNotes = append(footerNotes, renderer.style().Red("failed"))
		}
		finish()
	}()
	defer func() { runErr = closeRunLog(log, runErr) }()

	if opts.Log {
		persistentLog, err := d.NewLog(started)
		if err != nil {
			return err
		}
		log = persistentLog
	}
	log.note("arc update system started")
	reader := bufio.NewReader(attn)

	versionsBeforeKeyring, versionErr := d.InstalledVersions()
	syncStarted := d.Now()
	keyringArgs := []string{"pacman", "-Sy", "--needed", "--noconfirm", "--noprogressbar", "--color", "never", "archlinux-keyring"}
	keyringLogStart := log.command("sudo", keyringArgs...)
	stopProgress := renderer.Progress("synchronizing package databases…")
	err := d.RunLogged(log.Writer(), false, "sudo", keyringArgs...)
	stopProgress()
	if err != nil {
		renderer.Section("SYNC", "")
		return renderRunFailure(renderer, log, keyringLogStart, "keyring update failed", err)
	}
	renderer.ResetLine()
	versionsAfterKeyring, afterVersionErr := d.InstalledVersions()
	renderer.Section("SYNC", "")
	renderer.Result("databases", "synchronized", d.Now().Sub(syncStarted))
	keyring, changed := packageVersionResult("archlinux-keyring", versionsBeforeKeyring, versionsAfterKeyring, versionErr, afterVersionErr)
	if changed {
		renderer.Result("archlinux-keyring", keyring, 0)
		renderer.countUpgraded(1)
	} else {
		renderer.InfoResult("archlinux-keyring", keyring)
	}
	renderer.Blank()

	kernelPackagesBefore, err := d.KernelVersions()
	if err != nil {
		renderer.Warning(fmt.Sprintf("failed to get kernel packages before update: %v", err))
		kernelPackagesBefore = make(map[string]string)
	}

	var plan upgradePlan
	if plan.repo, err = planRepo(d, renderer, log); err != nil {
		return err
	}
	if !opts.SkipAUR {
		renderer.Blank()
		if d.CheckYayAvailable() {
			plan.aur = planAUR(d, renderer, opts.ShowDiff)
		} else {
			renderer.Section("AUR", "")
			renderer.Warning("yay is not available, skipping AUR updates")
		}
	} else if len(plan.repo) > 0 {
		renderer.Blank()
	}

	approved, err := approveUpgrade(d, renderer, log, reader, &plan, opts)
	if err != nil {
		return err
	}
	if len(plan.repo) > 0 && !approved.repo {
		renderer.Warning("repository databases were synchronized but the upgrade was declined; complete a full system upgrade before installing packages")
		renderer.LogPath(log.path)
		log.note("repository upgrade declined")
		footerNotes = append(footerNotes, "repo upgrade declined")
		return nil
	}
	if approved.note != "" {
		footerNotes = append(footerNotes, approved.note)
	}

	// Everything below runs unattended unless something leaves the plan.
	runAUR := approved.aur || (plan.aur != nil && plan.aur.run && plan.aur.result == nil)
	if approved.repo || runAUR {
		renderer.Blank()
		renderer.Section("APPLY", "")
		defer attn.keepSudo(d, sudoKeepAlive)()
	}
	if approved.repo {
		if authLogStart, err := refreshSudo(d, log, attn); err != nil {
			return renderRunFailure(renderer, log, authLogStart, "sudo authentication failed", err)
		}
		if err := applyRepo(d, renderer, log, plan.repo); err != nil {
			return err
		}
	}

	kernelPackagesAfter := kernelPackagesBefore
	if approved.repo {
		kernelPackagesAfter, err = d.KernelVersions()
		if err != nil {
			renderer.Warning(fmt.Sprintf("failed to get kernel packages after update: %v", err))
			kernelPackagesAfter = make(map[string]string)
		}
	}

	// Note a kernel change now (so the warning is timely) but defer the reboot
	// prompt to the very end: rebooting here would skip AUR updates and cache
	// cleanup. Reboot last, after all update work is done.
	rebootNeeded, rebootMsg := kernelChangeMessage(kernelPackagesBefore, kernelPackagesAfter)
	if rebootNeeded {
		renderer.Warning(rebootMsg)
	}

	// An AUR failure is reported at the end: it must not cost the cache
	// cleanup or the reboot prompt a finished repo upgrade still needs.
	var aurErr error
	switch {
	case runAUR:
		var note string
		note, aurErr = applyAUR(d, renderer, log, reader, attn, plan.aur, opts)
		if aurErr != nil {
			aurErr = fmt.Errorf("%w: %w", arcerrs.ErrAURUpdateFailed, aurErr)
			log.note(aurErr.Error())
			note = renderer.style().Red("AUR failed")
		}
		if note != "" {
			footerNotes = append(footerNotes, note)
		}
	case plan.aur != nil && !plan.aur.run:
		// Nothing to install, so there is no plan to mismatch.
		_ = commitAURResult(d, renderer, plan.aur.result, nil, nil)
	}
	if !opts.SkipCache {
		cacheStarted := d.Now()
		if cacheAuthLogStart, err := refreshSudo(d, log, attn); err != nil {
			renderer.Warning(fmt.Sprintf("package cache authentication failed: %v", err))
			renderer.FailureTail(log.tailFrom(cacheAuthLogStart))
		} else {
			cacheLogStart := log.command("sudo", "paccache", "-rv")
			stopProgress := renderer.Progress("cleaning package cache…")
			err := d.RunLogged(log.Writer(), false, "sudo", "paccache", "-rv")
			stopProgress()
			if err != nil {
				renderer.Warning(fmt.Sprintf("paccache failed: %v", err))
				renderer.FailureTail(log.tailFrom(cacheLogStart))
			} else {
				renderer.Result("cache", "old archives cleaned", d.Now().Sub(cacheStarted))
			}
		}
	}

	log.note("arc update system finished")
	renderer.LogPath(log.path)

	if rebootNeeded {
		// The summary belongs above the reboot question, which ends the run.
		runErr = aurErr
		finish()
		footerDone = true
		return errors.Join(aurErr, promptReboot(renderer, reader, d.RunInteractive))
	}
	return aurErr
}

// refreshSudo renews (or re-prompts for) sudo credentials in the foreground.
// Call it after any gate that waited on the user: sudo's credential cache
// (5 minutes by default) can lapse during the wait, and the next sudo would
// otherwise prompt underneath a progress line. It returns the log position for
// failure tails.
func refreshSudo(d Deps, log *runLog, attn *attention) (int64, error) {
	start := log.command("sudo", "-v")
	return start, attn.during("sudo needs your password", func() error {
		return d.RunLogged(log.Writer(), true, "sudo", "-v")
	})
}

// applyAUR confirms the approved packages are unchanged and runs yay behind
// the stdin proxy. It returns a footer note for outcomes the summary line
// should mention, and an error when approved updates did not install.
func applyAUR(d Deps, renderer Renderer, log *runLog, reader *bufio.Reader, attn *attention, plan *aurPlan, opts Options) (string, error) {
	var approved map[string]bool
	var versions map[string]string
	if plan.result != nil {
		ok, note, err := confirmAUR(d, renderer, reader, log, plan, opts)
		if err != nil {
			renderer.Warning(fmt.Sprintf("AUR upgrade stopped: %v", err))
			return "", err
		}
		if !ok {
			return note, nil
		}
		approved = make(map[string]bool, len(plan.result.Updates))
		for _, u := range plan.result.Updates {
			approved[u.Name] = true
		}
		versions = approvedVersions(plan.result)
	}
	result := plan.result

	yayArgs := []string{
		"-Syu", "--aur",
		"--answerupgrade", "None",
		"--cleanmenu=false",
		"--editmenu=false",
	}
	if result == nil {
		// arc could not review, so yay shows its own build-file diffs.
		yayArgs = append(yayArgs, "--diffmenu", "--answerdiff", "All")
	} else {
		yayArgs = append(yayArgs, "--diffmenu=false")
	}

	// yay calls sudo itself once it has built; a credential that lapsed while
	// the gate waited must be renewed here, before yay's output is proxied.
	if authLogStart, err := refreshSudo(d, log, attn); err != nil {
		renderer.Warning(fmt.Sprintf("AUR authentication failed: %v", err))
		renderer.FailureTail(log.tailFrom(authLogStart))
		return "", fmt.Errorf("sudo authentication failed: %w", err)
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		renderer.Warning(fmt.Sprintf("yay update failed: %v", err))
		return "", err
	}
	yayLogStart := log.command("yay", yayArgs...)
	yayOutput := newAUROutput(log.Writer(), renderer, aurOutputOptions{
		diffPackages: aurPackageBases(result),
		answers:      stdinW,
		input:        reader,
		approved:     approved,
		versions:     versions,
		now:          d.Now,
	})
	err = d.RunAUR(yayOutput, stdinR, "yay", yayArgs...)
	_ = stdinW.Close()
	_ = stdinR.Close()
	yayOutput.Finish()
	renderer.ResetLine()
	// Declining one of yay's own gates makes yay fail or stop short; that is
	// the person's choice, not a failed update.
	declined := yayOutput.Declined()
	if err != nil {
		if declined {
			renderer.Info("AUR upgrade stopped at your answer")
			return "AUR declined", nil
		}
		renderer.Warning(fmt.Sprintf("yay update failed: %v", err))
		renderer.FailureTail(log.tailFrom(yayLogStart))
		return "", err
	}
	if err := commitAURResult(d, renderer, result, yayOutput.BuildTimes(), yayOutput.Accepted()); err != nil {
		if declined {
			return "AUR declined", nil
		}
		return "", err
	}
	// pacman reports the net size only once the built packages exist, so it
	// lands here rather than in the section summary or the prompt.
	if net := yayOutput.NetBytes(); net > 0 {
		renderer.InfoResult("disk", output.Bytes(net)+" net")
	}
	return "", nil
}

// commitAURResult advances the trusted baseline once the installed versions
// match the plan. Only a mismatch is an error: failing to verify or save the
// baseline leaves the packages flagged for next time but installed. accepted
// holds unreviewed versions the person chose to install; they count as
// upgraded but never become trusted.
func commitAURResult(d Deps, renderer Renderer, result *aurreview.Result, builds map[string]time.Duration, accepted map[string]string) error {
	if result == nil || d.CommitAUR == nil {
		return nil
	}
	installed := map[string]string{}
	trusted := true
	if len(result.Updates) > 0 {
		var err error
		installed, err = d.ForeignPackages()
		if err != nil {
			renderer.Warning(fmt.Sprintf("AUR result could not be verified; provenance baseline not saved: %v", err))
			return nil
		}
		if mismatches := aurResultMismatches(result, installed); len(mismatches) > 0 {
			renderer.Warning("AUR result did not match the approved plan; provenance baseline not saved: " + strings.Join(mismatches, "; "))
			if len(aurResultMismatches(withAccepted(result, accepted), installed)) > 0 {
				return errors.New("installed packages do not match the approved plan")
			}
			trusted = false
		}
	}
	if trusted {
		if err := d.CommitAUR(result); err != nil {
			renderer.Warning(fmt.Sprintf("AUR provenance baseline not saved: %v", err))
			return nil
		}
	}
	for _, update := range result.Updates {
		renderer.PackageResult(PackageChange{Name: update.Name, FromVersion: update.InstalledVersion, ToVersion: installed[update.Name]}, builds[packageBase(update)])
	}
	renderer.countUpgraded(len(result.Updates))
	return nil
}

// withAccepted is the plan with the versions the person accepted in place of
// the reviewed ones.
func withAccepted(result *aurreview.Result, accepted map[string]string) *aurreview.Result {
	updates := slices.Clone(result.Updates)
	for i, u := range updates {
		if version := accepted[u.Name]; version != "" {
			updates[i].TargetVersion = version
		}
	}
	return &aurreview.Result{Updates: updates}
}

func packageBase(u aurreview.Update) string {
	if u.PackageBase != "" {
		return u.PackageBase
	}
	return u.Name
}

// packageVersionResult describes a package after sync and whether it changed.
func packageVersionResult(name string, before, after map[string]string, beforeErr, afterErr error) (string, bool) {
	if beforeErr != nil || afterErr != nil || after[name] == "" {
		return "status unavailable", false
	}
	if before[name] == after[name] {
		return after[name] + "  current", false
	}
	if before[name] == "" {
		return after[name] + "  installed", true
	}
	return before[name] + " → " + after[name], true
}

func renderRunFailure(renderer Renderer, log *runLog, logStart int64, message string, err error) error {
	log.note(message + ": " + err.Error())
	renderer.Error(message)
	renderer.FailureTail(log.tailFrom(logStart))
	renderer.LogPath(log.path)
	return fmt.Errorf("%s: %w", message, err)
}

// reviewAUR runs the review behind a progress line.
func reviewAUR(d Deps, renderer Renderer, installed map[string]string, progress string) (*aurreview.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	defer renderer.Progress(progress)()
	return d.ReviewAUR(ctx, installed)
}

// planAUR fetches AUR metadata and prints the AUR section: the plan with
// each package's change classification, held packages, and the review verdict.
// It never blocks the update: a failed review falls back to yay's own diffs.
// The plan's result carries the baseline to commit after verification.
func planAUR(d Deps, renderer Renderer, showDiff bool) *aurPlan {
	if d.ForeignPackages == nil || d.ReviewAUR == nil {
		renderer.Section("AUR", "")
		return &aurPlan{run: true}
	}
	installed, err := d.ForeignPackages()
	if err != nil {
		renderer.Section("AUR", "")
		renderer.Warning(fmt.Sprintf("AUR review unavailable: %v", err))
		return &aurPlan{run: true}
	}
	installed, ignored, ignoreErr := excludeIgnored(d, installed)
	renderer.countIgnored(len(ignored))
	if len(installed) == 0 {
		renderer.Section("AUR", aurSummary(0, len(ignored), renderer.style().Sep()))
		renderer.Plan(nil, ignored...)
		if ignoreErr != nil {
			renderer.Warning(ignoreErr.Error())
		}
		if len(ignored) == 0 {
			renderer.InfoResult("packages", "no foreign packages")
		} else {
			renderer.InfoResult("review", "no eligible updates")
		}
		return &aurPlan{}
	}

	result, err := reviewAUR(d, renderer, installed, "reviewing AUR packages…")
	if err != nil {
		renderer.Section("AUR", aurSummary(0, len(ignored), renderer.style().Sep()))
		renderer.Plan(nil, ignored...)
		renderer.Warning(fmt.Sprintf("AUR review unavailable, yay will show its own diffs: %v", err))
		return &aurPlan{run: true}
	}
	if ignoreErr != nil {
		renderer.Warning(ignoreErr.Error())
	}
	printAURReview(renderer, result, ignored, d.Now(), showDiff)
	return &aurPlan{installed: installed, ignored: ignored, result: result, run: len(result.Updates) > 0}
}

// excludeIgnored drops packages matched by pacman.conf IgnorePkg (exact or
// glob) so arc doesn't triage updates yay won't apply. Read failures are
// reported and treated as "nothing ignored" rather than blocking the review.
type ignoredPackage struct {
	Name    string
	Version string
}

func excludeIgnored(d Deps, installed map[string]string) (map[string]string, []ignoredPackage, error) {
	if d.IgnoredPackages == nil {
		return installed, nil, nil
	}
	patterns, err := d.IgnoredPackages()
	if err != nil {
		return installed, nil, fmt.Errorf("could not read ignored packages: %w", err)
	}
	if len(patterns) == 0 {
		return installed, nil, nil
	}
	out := make(map[string]string, len(installed))
	var ignored []ignoredPackage
	for name, ver := range installed {
		if !matchesAnyPattern(name, patterns) {
			out[name] = ver
		} else {
			ignored = append(ignored, ignoredPackage{Name: name, Version: ver})
		}
	}
	sort.Slice(ignored, func(i, j int) bool { return ignored[i].Name < ignored[j].Name })
	return out, ignored, nil
}

func matchesAnyPattern(name string, patterns []string) bool {
	for _, p := range patterns {
		if p == name {
			return true
		}
		if ok, err := filepath.Match(p, name); err == nil && ok {
			return true
		}
	}
	return false
}

func printAURReview(renderer Renderer, result *aurreview.Result, ignored []ignoredPackage, now time.Time, showDiff bool) {
	changes := make([]PackageChange, 0, len(result.Updates))
	for _, update := range result.Updates {
		c := PackageChange{
			Name:        update.Name,
			FromVersion: update.InstalledVersion,
			ToVersion:   update.TargetVersion,
			Note:        publishedAgo(now, update.LastModified),
		}
		change, ok := result.Changes[packageBase(update)]
		switch {
		case ok:
			c.Change = change.Summary
			c.Attention = !change.Routine
		default:
			c.Change = "unchanged since last review"
		}
		changes = append(changes, c)
	}
	renderer.Section("AUR", aurSummary(len(changes), len(ignored), renderer.style().Sep()))
	renderer.Plan(changes, ignored...)
	if len(changes) == 0 {
		detail := "no updates pending"
		if len(ignored) > 0 {
			detail = "no eligible updates"
		}
		renderer.InfoResult("review", detail)
		return
	}

	// Diffs for build-logic changes expand by default; routine bumps stay
	// behind "d" at the prompt or --diff. So does a package with no trusted
	// snapshot: its "diff" is every file in full, which reads as noise. The
	// static scan still covers those files.
	expand := func(c aurreview.Change) bool { return showDiff || (!c.Routine && c.Baseline) }
	shownDiffs := printAURDiffs(renderer, result, expand)

	renderer.Blank()
	changed, uncompared := 0, 0
	for _, update := range result.Updates {
		switch c, ok := result.Changes[packageBase(update)]; {
		case !ok || c.Routine:
		case c.Baseline:
			changed++
		default:
			uncompared++
		}
	}
	actionable := make([]aurreview.Finding, 0, len(result.Findings))
	for _, finding := range result.Findings {
		if finding.Severity >= aurreview.Warn {
			actionable = append(actionable, finding)
		}
	}
	hint := renderer.style().Faint("d to diff")
	switch {
	case len(actionable) > 0:
		renderer.Warning(fmt.Sprintf("%d suspicious %s detected", len(actionable), plural(len(actionable), "change", "changes")))
		for _, f := range actionable {
			line := fmt.Sprintf("%s: %s", f.Pkg, f.Message)
			if f.Location != "" {
				line += " (" + f.Location + ")"
			}
			if f.Severity == aurreview.High {
				renderer.Error(line)
			} else {
				renderer.Warning(line)
			}
		}
	case changed > 0 || uncompared > 0:
		if changed > 0 {
			detail := fmt.Sprintf("%s changed build logic", output.Count(changed, "package", "packages"))
			if shownDiffs {
				detail += ", diff above"
			}
			renderer.writeStatusHint(output.GlyphWarn, "review", detail, hint)
		}
		if uncompared > 0 {
			renderer.writeStatusHint(output.GlyphWarn, "review", fmt.Sprintf("%s could not be compared", output.Count(uncompared, "package", "packages")), hint)
		}
	default:
		renderer.writeStatusHint(output.GlyphOK, "review", "no build logic changed", hint)
	}
}

// printAURDiffs renders arc's own diffs (against the last trusted snapshot)
// for every reviewed package base whose change passes include. It reports
// whether anything was printed.
func printAURDiffs(renderer Renderer, result *aurreview.Result, include func(aurreview.Change) bool) bool {
	printed := false
	for _, base := range slices.Sorted(maps.Keys(result.Changes)) {
		change := result.Changes[base]
		if len(change.Files) == 0 || !include(change) {
			continue
		}
		printed = true
		renderer.DiffPackage(base, change.Summary)
		for _, f := range change.Files {
			renderer.DiffFile(f.Name)
			for _, line := range f.Lines {
				renderer.DiffLine(line)
			}
		}
	}
	return printed
}

func aurPackageBases(result *aurreview.Result) []string {
	if result == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(result.Updates))
	for _, update := range result.Updates {
		base := update.PackageBase
		if base == "" {
			base = update.Name
		}
		seen[base] = struct{}{}
	}
	bases := make([]string, 0, len(seen))
	for base := range seen {
		bases = append(bases, base)
	}
	sort.Strings(bases)
	return bases
}

func aurSummary(updates, ignored int, sep string) string {
	var parts []string
	if updates > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", updates, plural(updates, "update", "updates")))
	}
	if ignored > 0 {
		parts = append(parts, fmt.Sprintf("%d ignored", ignored))
	}
	if len(parts) == 0 {
		return "up to date"
	}
	return strings.Join(parts, sep)
}
