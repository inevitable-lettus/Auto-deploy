package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/notify"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
	"github.com/inevitable-lettus/auto-deploy/internal/version"
)

// begin records an attempt and opens its log.
func (e *Engine) begin(a state.Attempt) error {
	a.StartedAt = time.Now().UTC()
	a.Log = filepath.Join(e.dir.Logs(), a.StartedAt.Format("20060102T150405.000")+"-"+safeName(a.Release.Tag)+".log")
	e.st.Attempt = &a
	if err := e.openLog(a.Log); err != nil {
		return waiting{err}
	}
	return e.save()
}

func (e *Engine) openLog(path string) error {
	e.closeLog()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	e.log = f
	if err != nil {
		e.log = nil
	}
	return err
}

func (e *Engine) closeLog() {
	if e.log != nil {
		e.log.Close()
		e.log = nil
	}
}

func safeName(tag string) string { return strings.ReplaceAll(tag, "/", "_") }

// stage records where the attempt is, before the work of that stage starts.
func (e *Engine) stage(name string) error {
	e.st.Attempt.Stage = name
	e.sayf("%s: %s", e.st.Attempt.Release.Tag, name)
	return e.save()
}

// newDir names a new folder. It is never a folder that another attempt used, because that one may be live.
func (e *Engine) newDir(tag string) string {
	base := filepath.Join(e.dir.Releases(), safeName(tag)+"-"+time.Now().UTC().Format("20060102T150405"))
	for dir, n := base, 2; ; n++ {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return dir
		}
		dir = fmt.Sprintf("%s-%d", base, n)
	}
}

func (e *Engine) deploy(ctx context.Context, p pick) error {
	if err := e.preflight(); err != nil {
		return err
	}
	rel := p.release
	rel.Dir = e.newDir(rel.Tag)
	e.st.Retry = "" // its one attempt starts now
	if err := e.begin(state.Attempt{Release: rel, Retry: p.retry, Stage: state.StageBuild}); err != nil {
		return err
	}
	if err := e.stage(state.StageBuild); err != nil {
		return err
	}
	if err := e.repo.Checkout(ctx, rel.Commit, rel.Dir); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.st.Attempt = nil
		if p.retry {
			e.st.Retry = rel.Tag
		}
		os.RemoveAll(rel.Dir)
		return waiting{errors.Join(err, e.save())}
	}

	c, t := e.conf.Commands, e.conf.Timeouts
	hook := func(name string, argv []string, target string) call {
		return call{name, argv, rel, target, actionDeploy, t.Hook.Duration}
	}
	for _, step := range []call{
		hook("before_build", c.BeforeBuild, ""),
		{"build", c.Build, rel, "", actionDeploy, t.Build.Duration},
		hook("after_build", c.AfterBuild, ""),
	} {
		if err := e.exec(ctx, step); err != nil {
			return e.failBeforeSwitch(ctx, err)
		}
	}
	e.st.Attempt.Release.Built, rel.Built = true, true

	if e.conf.IsolatedCheck {
		if err := e.stage(state.StageCandidate); err != nil {
			return err
		}
		if err := e.testCandidate(ctx, rel); err != nil {
			return e.failBeforeSwitch(ctx, err)
		}
	}

	if len(c.BeforeDeploy) > 0 {
		if err := e.stage(state.StagePrepare); err != nil {
			return err
		}
		if err := e.exec(ctx, hook("before_deploy", c.BeforeDeploy, targetLive)); err != nil {
			return e.failBeforeSwitch(ctx, err)
		}
	}

	// The highest version is raised before the switch, not after it. A crash in between can then never make
	// this release look new again.
	v, err := version.Parse(rel.Version)
	if err != nil {
		return waiting{err}
	}
	if err := e.st.RaiseHighest(v); err != nil {
		return waiting{err}
	}
	if err := e.stage(state.StageSwitch); err != nil {
		return err
	}
	err = e.exec(ctx, call{"deploy", c.Deploy, rel, targetLive, actionDeploy, t.Deploy.Duration})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ce *commandError
		if errors.As(err, &ce) && (!ce.started || ce.code == exitRefused) {
			return e.failBeforeSwitch(ctx, err)
		}
		return e.restore(ctx, state.StageSwitch, err.Error())
	}
	return e.liveCheck(ctx)
}

func (e *Engine) testCandidate(ctx context.Context, rel state.Release) error {
	c, t := e.conf.Commands, e.conf.Timeouts
	step := func(name string, argv []string, limit time.Duration) error {
		return e.exec(ctx, call{name, argv, rel, targetCandidate, actionDeploy, limit})
	}
	err := func() error {
		if err := step("before_candidate", c.BeforeCandidate, t.Hook.Duration); err != nil {
			return err
		}
		if err := step("candidate_start", c.CandidateStart, t.Candidate.Duration); err != nil {
			return err
		}
		if err := e.healthy(ctx, rel, targetCandidate, actionDeploy); err != nil {
			return err
		}
		return step("after_candidate", c.AfterCandidate, t.Hook.Duration)
	}()
	if ctx.Err() != nil {
		return ctx.Err() // the next run stops the candidate
	}
	if stop := step("candidate_stop", c.CandidateStop, t.Candidate.Duration); stop != nil {
		e.sayf("warning: %v; the candidate may still be running", stop)
	}
	return err
}

// liveCheck decides whether the release that was just switched live stays.
func (e *Engine) liveCheck(ctx context.Context) error {
	if err := e.stage(state.StageLiveCheck); err != nil {
		return err
	}
	a := *e.st.Attempt
	if err := e.healthy(ctx, a.Release, targetLive, actionDeploy); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return e.restore(ctx, state.StageLiveCheck, err.Error())
	}

	a.Release.LiveAt = time.Now().UTC()
	if old := e.st.Running; old != nil {
		e.st.Previous = append([]state.Release{*old}, e.st.Previous...)
	}
	e.st.Running = &a.Release
	e.st.CutShort = ""
	e.st.Unreject(a.Release.Tag, a.Release.Object)
	e.sayf("%s is live", a.Release.Tag)
	e.finish(state.Entry{Action: "deploy", Result: "live", LiveChanged: true})
	wasDown := e.st.Down != nil
	e.st.Down = nil
	if err := e.save(); err != nil {
		return err
	}
	e.note(e.report.Fixed(notify.Release, "`"+a.Release.Tag+"` is live and healthy."))
	if wasDown {
		e.note(e.report.Fixed(notify.Down, "`"+a.Release.Tag+"` is live and healthy."))
	}
	if err := e.exec(ctx, call{"after_deploy", e.conf.Commands.AfterDeploy, a.Release, targetLive, actionDeploy,
		e.conf.Timeouts.Hook.Duration}); err != nil {
		e.sayf("warning: %v; %s is live and stays live", err, a.Release.Tag)
	}
	e.prune()
	return nil
}

// failBeforeSwitch rejects a release that never touched live.
func (e *Engine) failBeforeSwitch(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	stage := e.st.Attempt.Stage
	e.rejectAttempt(stage, cause.Error())
	return e.failed("rejected", stage, cause.Error(), false,
		"Live has not changed.", "Fix the cause and push a higher version.")
}

func (e *Engine) rejectAttempt(stage, reason string) {
	r := e.st.Attempt.Release
	e.st.CutShort = ""
	e.st.Reject(state.Rejection{Tag: r.Tag, Object: r.Object, Stage: stage, Reason: reason, At: time.Now().UTC()})
}

// failed ends the attempt, saves, and reports it.
func (e *Engine) failed(result, stage, reason string, changed bool, live, todo string) error {
	tag := e.st.Attempt.Release.Tag
	e.sayf("%s failed at %q: %s. %s", tag, stage, reason, live)
	e.finish(state.Entry{Action: "deploy", Result: result, Stage: stage, Reason: reason, LiveChanged: changed})
	if err := e.save(); err != nil {
		return err
	}
	e.note(e.report.Problem(notify.Release, fmt.Sprintf("%s failed at %s", tag, stage), fmt.Sprintf(
		"**Stage:** %s\n**Reason:** %s\n**Live:** %s\n\n**What to do:** %s\n\nThe log is on the server: `%s logs %s`.",
		stage, oneLine(reason), live, todo, brand.Name, e.conf.Name)))
	e.prune()
	return fmt.Errorf("%w: %s failed at %q: %s", ErrRelease, tag, stage, reason)
}

// finish writes the history and clears the attempt. The caller saves the state.
func (e *Engine) finish(h state.Entry) {
	a := e.st.Attempt
	h.StartedAt, h.FinishedAt = a.StartedAt, time.Now().UTC()
	h.Tag, h.Commit, h.Log = a.Release.Tag, a.Release.Commit, a.Log
	e.note(e.dir.AddHistory(h))
	e.st.Attempt = nil
}

// restore rejects the release in the current attempt and puts the running one back.
func (e *Engine) restore(ctx context.Context, stage, reason string) error {
	if e.st.Attempt.Stage != state.StageRestore { // not when resuming a restore that was cut short
		e.rejectAttempt(stage, reason)
	}
	e.st.Attempt.Reason = reason
	bad := e.st.Attempt.Release.Tag
	if err := e.stage(state.StageRestore); err != nil {
		return err
	}
	old := e.st.Running
	if old == nil {
		return e.down(bad, stage, reason, "there is no earlier release to restore")
	}
	e.sayf("%s failed (%s); restoring %s", bad, reason, old.Tag)
	if err := e.putBack(ctx, old, false); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return e.down(bad, stage, reason, fmt.Sprintf("restoring %s failed too: %v", old.Tag, err))
	}
	if e.st.Down != nil { // it was down before this release, and the restore repaired it
		if err := e.clearDown(old.Tag + " is live and healthy again."); err != nil {
			return err
		}
	}
	return e.failed("restored", stage, reason, true,
		fmt.Sprintf("%s was restored and is healthy.", old.Tag), "Fix the cause and push a higher version. Database "+
			"changes made by the failed release were not undone.")
}

func (e *Engine) down(bad, stage, reason, why string) error {
	e.st.Down = &state.Problem{Reason: fmt.Sprintf("%s failed, and %s", bad, why), Since: time.Now().UTC(), Reported: true}
	e.note(e.report.Problem(notify.Down, "LIVE IS DOWN after "+bad, fmt.Sprintf(
		"`%s` failed at %s (%s), and %s.\n\n**What to do:** push a higher version with a fix, or repair the server. "+
			"This issue closes when live is healthy.", bad, stage, oneLine(reason), oneLine(why))))
	return e.failed("down", stage, reason, true, "LIVE IS DOWN: "+why+".",
		"Push a higher version with a fix, or repair the server.")
}

// putBack makes an earlier release live again and checks it. strict is for a rollback by hand, where a
// failed before_rollback stops everything; after a failed release, putting live back matters more.
func (e *Engine) putBack(ctx context.Context, r *state.Release, strict bool) error {
	c, t := e.conf.Commands, e.conf.Timeouts
	hook := func(name string, argv []string) error {
		return e.exec(ctx, call{name, argv, *r, targetLive, actionRestore, t.Hook.Duration})
	}
	if err := hook("before_rollback", c.BeforeRollback); err != nil {
		if strict || ctx.Err() != nil {
			return &untouched{err}
		}
		e.sayf("warning: %v", err)
	}
	if !r.Built {
		e.sayf("%s was never built here; building it", r.Tag)
		if err := e.exec(ctx, call{"build", c.Build, *r, "", actionRestore, t.Build.Duration}); err != nil {
			return &untouched{err}
		}
		r.Built = true
	}
	if err := e.exec(ctx, call{"deploy", c.Deploy, *r, targetLive, actionRestore, t.Deploy.Duration}); err != nil {
		var ce *commandError
		if errors.As(err, &ce) && (!ce.started || ce.code == exitRefused) {
			return &untouched{err}
		}
		return err
	}
	if err := e.healthy(ctx, *r, targetLive, actionRestore); err != nil {
		return err
	}
	if err := hook("after_rollback", c.AfterRollback); err != nil {
		e.sayf("warning: %v", err)
	}
	return nil
}

// untouched is a failed restore that did not change live.
type untouched struct{ error }

func (u *untouched) Unwrap() error { return u.error }

// recover finishes an attempt that the last run left behind.
func (e *Engine) recover(ctx context.Context) error {
	a := e.st.Attempt
	if a == nil {
		return nil
	}
	if err := e.openLog(a.Log); err != nil {
		return waiting{err}
	}
	e.sayf("the last run was cut short at %q with %s", a.Stage, a.Release.Tag)
	if a.Rollback {
		return e.finishRollback(ctx, true)
	}
	switch a.Stage {
	case state.StageSwitch:
		return e.restore(ctx, a.Stage, "the run was cut short during the switch")
	case state.StageLiveCheck:
		return e.liveCheck(ctx)
	case state.StageRestore:
		return e.restore(ctx, a.Stage, a.Reason)
	}

	if e.conf.IsolatedCheck && a.Stage == state.StageCandidate {
		err := e.exec(ctx, call{"candidate_stop", e.conf.Commands.CandidateStop, a.Release, targetCandidate,
			actionDeploy, e.conf.Timeouts.Candidate.Duration})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.note(err)
	}
	if e.st.CutShort == a.Release.Object {
		return e.failBeforeSwitch(ctx, fmt.Errorf("the run was cut short twice at this release; the last time during %q", a.Stage))
	}
	e.st.CutShort = a.Release.Object
	if a.Retry {
		e.st.Retry = a.Release.Tag
	}
	e.st.Attempt = nil
	e.closeLog()
	if err := e.save(); err != nil {
		return err
	}
	e.prune()
	return nil
}

// Rollback puts an earlier release back by hand and rejects the running one.
func (e *Engine) Rollback(ctx context.Context, to string) error {
	unlock, err := e.open()
	if err != nil {
		return err
	}
	defer unlock()
	if a := e.st.Attempt; a != nil {
		return fmt.Errorf("the last run was cut short at %q with %s; run \"%s run %s\" first to clean up",
			a.Stage, a.Release.Tag, brand.Name, e.conf.Name)
	}
	if e.st.Running == nil {
		return fmt.Errorf("%s has no running release", e.conf.Name)
	}
	var names []string
	target := -1
	for i, r := range e.st.Previous {
		names = append(names, r.Tag)
		if target < 0 && (to == "" || r.Tag == to) {
			target = i
		}
	}
	if target < 0 {
		if len(names) == 0 {
			return fmt.Errorf("%s has no earlier release to go back to", e.conf.Name)
		}
		return fmt.Errorf("%s is not kept on this server; choose one of: %s", to, strings.Join(names, ", "))
	}
	if err := e.begin(state.Attempt{Release: e.st.Previous[target], Rollback: true, Stage: state.StageRestore}); err != nil {
		return err
	}
	err = e.finishRollback(ctx, false)
	if ctx.Err() == nil {
		e.note(e.report.Flush(ctx))
	}
	return err
}

// finishRollback does the work of a rollback. When resumed, the run that was cut short may already have
// changed live, so nothing may stop it half way and "nothing changed" is no longer known to be true.
func (e *Engine) finishRollback(ctx context.Context, resumed bool) error {
	target := e.st.Attempt.Release
	bad := *e.st.Running
	// Rejected before anything changes, so that a crash cannot leave it looking good.
	e.st.Reject(state.Rejection{Tag: bad.Tag, Object: bad.Object, Stage: "rollback", Reason: "rolled back by hand",
		At: time.Now().UTC()})
	if err := e.stage(state.StageRestore); err != nil {
		return err
	}
	err := e.putBack(ctx, &target, !resumed)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var same *untouched
	if !resumed && errors.As(err, &same) {
		e.st.Unreject(bad.Tag, bad.Object)
		e.finish(state.Entry{Action: "rollback", Result: "failed", Stage: state.StageRestore, Reason: err.Error()})
		if serr := e.save(); serr != nil {
			return serr
		}
		return fmt.Errorf("%w: %s is still live, because the rollback stopped before changing anything: %w", ErrRelease, bad.Tag, err)
	}

	// The switch was made, healthy or not, so the target is what is live now.
	target.LiveAt = time.Now().UTC()
	at := slices.IndexFunc(e.st.Previous, func(r state.Release) bool { return r.Dir == target.Dir })
	e.st.Previous = slices.Clone(e.st.Previous[at+1:])
	e.st.Running = &target
	if err != nil {
		e.st.Down = &state.Problem{Reason: fmt.Sprintf("the rollback to %s failed: %v", target.Tag, err),
			Since: time.Now().UTC(), Reported: true}
		e.finish(state.Entry{Action: "rollback", Result: "down", Stage: state.StageRestore, Reason: err.Error(), LiveChanged: true})
		if serr := e.save(); serr != nil {
			return serr
		}
		e.note(e.report.Problem(notify.Down, "LIVE IS DOWN after a rollback to "+target.Tag, fmt.Sprintf(
			"The rollback from `%s` to `%s` failed: %s.\n\n**What to do:** push a higher version with a fix, or repair the server.",
			bad.Tag, target.Tag, oneLine(err.Error()))))
		return fmt.Errorf("%w: LIVE IS DOWN: the rollback to %s failed: %w", ErrRelease, target.Tag, err)
	}
	e.finish(state.Entry{Action: "rollback", Result: "live", Reason: "from " + bad.Tag, LiveChanged: true})
	wasDown := e.st.Down != nil
	e.st.Down = nil
	if err := e.save(); err != nil {
		return err
	}
	if wasDown {
		e.note(e.report.Fixed(notify.Down, "`"+target.Tag+"` was restored by hand and is healthy."))
	}
	e.sayf("%s is live again. %s will not be deployed again; the next higher version will be", target.Tag, bad.Tag)
	e.prune()
	return nil
}

// Retry allows one more attempt at a tag that was rejected or is older than the running one.
func (e *Engine) Retry(ctx context.Context, tag string) error {
	unlock, err := e.open()
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok := e.conf.Pattern.Match(tag); !ok {
		return fmt.Errorf("%s does not match this environment's tags, %s", tag, e.conf.Tags)
	}
	if err := e.loadToken(ctx); err != nil {
		return err
	}
	tags, err := e.repo.RemoteTags(ctx)
	if err != nil {
		return err
	}
	if tags[tag] == "" {
		return fmt.Errorf("the repository has no tag %s", tag)
	}
	if r := e.st.Running; r != nil && r.Tag == tag && r.Object == tags[tag] && e.st.Down == nil {
		return fmt.Errorf("%s is already running", tag)
	}
	e.st.Retry = tag
	e.st.CutShort = ""
	e.st.Unreject(tag, "")
	if err := e.save(); err != nil {
		return err
	}
	e.sayf("%s gets one more attempt on the next run. To start it now: %s run %s", tag, brand.Name, e.conf.Name)
	return nil
}

// Adopt records a release that was made live without this tool.
func (e *Engine) Adopt(ctx context.Context, tag string) error {
	v, ok := e.conf.Pattern.Match(tag)
	if !ok {
		return fmt.Errorf("%s does not match this environment's tags, %s", tag, e.conf.Tags)
	}
	if err := e.dir.Create(); err != nil {
		return err
	}
	unlock, err := e.dir.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	if e.st, err = e.dir.Load(); errors.Is(err, state.ErrMissing) {
		e.st = &state.State{}
	} else if err != nil {
		return err
	}
	if err := e.loadToken(ctx); err != nil {
		return err
	}
	if err := e.repo.Fetch(ctx, tag); err != nil {
		return err
	}
	t, err := e.repo.ReadTag(ctx, tag)
	if err != nil {
		return err
	}
	if t.Commit == "" {
		return fmt.Errorf("%s does not point to a commit", tag)
	}
	if e.conf.Trust.SignedTags && (!t.SSHSigned || e.repo.VerifyTag(ctx, t.Object, e.conf.Trust.AllowedSigners) != nil) {
		e.sayf("WARNING: %s is not signed with a trusted key. It is recorded because you asked for it, and its code runs "+
			"if it ever has to be restored", tag)
	}
	if r := e.st.Running; r != nil && r.Object == t.Object && r.Tag == tag && e.st.Attempt == nil {
		return fmt.Errorf("%s is already recorded as running", tag)
	}

	now := time.Now().UTC()
	rel := state.Release{Tag: tag, Version: v.String(), Object: t.Object, Commit: t.Commit, LiveAt: now}
	known := func(r state.Release) bool { return r.Tag == tag && r.Object == t.Object }
	if i := slices.IndexFunc(e.st.Previous, known); i >= 0 { // it was rolled back to by hand
		rel = e.st.Previous[i]
		rel.LiveAt = now
		e.st.Previous = slices.Delete(e.st.Previous, i, i+1)
	} else {
		rel.Dir = e.newDir(tag)
		if err := e.repo.Checkout(ctx, rel.Commit, rel.Dir); err != nil {
			os.RemoveAll(rel.Dir)
			return err
		}
	}
	if old := e.st.Running; old != nil {
		o, err := version.Parse(old.Version)
		if err != nil {
			return err
		}
		if o.Compare(v) <= 0 { // a newer one was rolled back by hand and is not something to restore
			e.st.Previous = append([]state.Release{*old}, e.st.Previous...)
		}
	}
	if err := e.st.RaiseHighest(v); err != nil {
		return err
	}
	e.st.Running, e.st.Attempt, e.st.Retry, e.st.CutShort, e.st.Down = &rel, nil, "", "", nil
	e.note(e.dir.AddHistory(state.Entry{StartedAt: now, FinishedAt: now, Action: "adopt", Tag: tag, Commit: rel.Commit,
		Result: "live"}))
	if err := e.save(); err != nil {
		return err
	}
	e.sayf("recorded %s as running", tag)
	e.prune()
	return nil
}

const keepLogs = 50

// prune deletes the folders of releases that can no longer be restored, and old logs.
func (e *Engine) prune() {
	if n := e.conf.KeepReleases - 1; len(e.st.Previous) > n {
		e.st.Previous = slices.Clone(e.st.Previous[:n])
		if err := e.save(); err != nil { // never delete a folder that the saved state still names
			e.note(err)
			return
		}
	}
	keep := map[string]bool{}
	for _, r := range e.st.Previous {
		keep[r.Dir] = true
	}
	if e.st.Running != nil {
		keep[e.st.Running.Dir] = true
	}
	if e.st.Attempt != nil {
		keep[e.st.Attempt.Release.Dir] = true
	}
	dirs, err := os.ReadDir(e.dir.Releases())
	e.note(err)
	for _, d := range dirs {
		if path := filepath.Join(e.dir.Releases(), d.Name()); !keep[path] {
			if err := removeAll(path); err != nil {
				e.sayf("warning: could not delete an old release: %v", err)
			}
		}
	}
	logs, err := os.ReadDir(e.dir.Logs()) // sorted by name, which starts with the time
	e.note(err)
	for i := 0; i < len(logs)-keepLogs; i++ {
		e.note(os.Remove(filepath.Join(e.dir.Logs(), logs[i].Name())))
	}
}

// removeAll also deletes read-only folders, which some build tools leave behind.
func removeAll(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
