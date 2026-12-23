// Package engine decides which release to deploy, tests it, switches to it and puts the old one back when
// something goes wrong.
package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/config"
	"github.com/inevitable-lettus/auto-deploy/internal/git"
	"github.com/inevitable-lettus/auto-deploy/internal/notify"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
	"github.com/inevitable-lettus/auto-deploy/internal/version"
)

// Engine works on one environment.
type Engine struct {
	conf   *config.Env
	dir    state.Dir
	out    io.Writer
	st     *state.State
	repo   *git.Repo
	report *notify.Reporter
	log    *os.File // the current attempt's log; nil outside an attempt
}

// Errors that say how a run ended.
var (
	// ErrRelease means that a release was rejected, or that live is not healthy.
	ErrRelease = errors.New("release failed")
	// ErrWaiting means that the run could not do its work. Nothing was rejected; the next run tries again.
	ErrWaiting = errors.New("could not run")
)

// waiting marks an error as a problem of the server or the network, not of a release.
type waiting struct{ error }

func (w waiting) Unwrap() []error { return []error{w.error, ErrWaiting} }

// New prepares an engine. Progress goes to out.
func New(conf *config.Env, out io.Writer) *Engine {
	return &Engine{
		conf: conf, dir: state.Dir{Path: conf.StateDir}, out: out,
		repo:   &git.Repo{Dir: state.Dir{Path: conf.StateDir}.Repo(), URL: conf.Repo, Branch: conf.Branch, SSHKey: conf.Git.SSHKey},
		report: &notify.Reporter{Env: conf.Name, Conf: conf.GitHub, Dir: state.Dir{Path: conf.StateDir}.Reports()},
	}
}

func (e *Engine) sayf(format string, a ...any) {
	fmt.Fprintf(e.out, "%s: %s\n", e.conf.Name, fmt.Sprintf(format, a...))
	e.logf(format, a...)
}

func (e *Engine) logf(format string, a ...any) {
	if e.log != nil {
		fmt.Fprintf(e.log, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
	}
}

func (e *Engine) save() error {
	if err := e.dir.Save(e.st); err != nil {
		return waiting{fmt.Errorf("could not save the state: %w", err)}
	}
	return nil
}

// open takes the lock and loads the state.
func (e *Engine) open() (func(), error) {
	if _, err := os.Stat(e.dir.Path); errors.Is(err, os.ErrNotExist) {
		return nil, e.missingState()
	}
	unlock, err := e.dir.Lock()
	if err != nil {
		return nil, err
	}
	if e.st, err = e.dir.Load(); err != nil {
		unlock()
		if errors.Is(err, state.ErrMissing) {
			return nil, e.missingState()
		}
		return nil, err
	}
	return func() {
		e.closeLog()
		unlock()
	}, nil
}

func (e *Engine) missingState() error {
	return fmt.Errorf(`%[1]s has no state yet, so it is not known what is running. Run one of these first:
  %[2]s init %[1]s --fresh     nothing is deployed yet
  %[2]s adopt %[1]s <tag>      this tag is already running`, e.conf.Name, brand.Name)
}

func (e *Engine) loadToken(ctx context.Context) error {
	if e.conf.Git.Token == nil || e.repo.Token != "" {
		return nil
	}
	token, err := e.conf.Git.Token.Read(ctx)
	if err != nil {
		return waiting{fmt.Errorf("git.token: %w", err)}
	}
	e.repo.Token = token
	return nil
}

// Run is one timer run: finish what was cut short, look for a new release, and deploy at most one.
func (e *Engine) Run(ctx context.Context) error {
	unlock, err := e.open()
	if err != nil {
		if errors.Is(err, state.ErrBusy) {
			e.sayf("%v; nothing to do", err)
			return nil
		}
		return err
	}
	defer unlock()
	for _, w := range e.conf.Warnings() {
		e.sayf("WARNING: %s", w)
	}
	e.note(notify.Heartbeats(ctx, e.conf.Heartbeat, notify.Start))
	err = e.run(ctx)
	if ctx.Err() != nil {
		return ctx.Err() // the unfinished attempt stays in the state; the next run handles it
	}
	switch {
	case errors.Is(err, ErrWaiting):
		// No ping at all: one short network failure then causes no alert, but a lasting one does,
		// because the service stops hearing from this server.
		e.setWaiting(err)
	case err != nil:
		e.clearWaiting()
		e.note(notify.Heartbeats(ctx, e.conf.Heartbeat, notify.Fail))
	default:
		e.clearWaiting()
		e.note(notify.Heartbeats(ctx, e.conf.Heartbeat, notify.Success))
	}
	e.note(e.report.Flush(ctx))
	return err
}

func (e *Engine) note(err error) {
	if err != nil {
		e.sayf("warning: %v", err)
	}
}

// reportWaitingAfter is how many runs in a row must fail before a report is sent.
const reportWaitingAfter = 3

func (e *Engine) setWaiting(err error) {
	w := e.st.Waiting
	if w == nil {
		w = &state.Problem{Since: time.Now().UTC()}
		e.st.Waiting = w
	}
	w.Reason = err.Error()
	w.Count++
	if w.Count >= reportWaitingAfter && !w.Reported {
		w.Reported = true
		e.note(e.report.Problem(notify.Waiting, "The deployer cannot do its work", fmt.Sprintf(
			"The last %d runs failed before they could deploy anything:\n\n> %s\n\n"+
				"Live has not changed and no release was rejected. Every run tries again by itself. "+
				"This issue closes when a run works.", w.Count, oneLine(w.Reason))))
	}
	e.note(e.save())
}

func (e *Engine) clearWaiting() {
	if e.st.Waiting == nil {
		return
	}
	if e.st.Waiting.Reported {
		e.note(e.report.Fixed(notify.Waiting, "Runs work again."))
	}
	e.st.Waiting = nil
	e.note(e.save())
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (e *Engine) run(ctx context.Context) error {
	if err := e.recover(ctx); err != nil {
		return err
	}
	if e.st.Down != nil && e.st.Running != nil {
		// Someone may have repaired it by hand.
		if e.probe(ctx, *e.st.Running, targetLive, actionRestore) == nil {
			if err := e.clearDown("Live passes its health check again."); err != nil {
				return err
			}
		}
	}
	pick, err := e.next(ctx, true)
	if err != nil {
		return err
	}
	if pick != nil {
		return e.deploy(ctx, *pick)
	}
	if e.st.Down != nil {
		return fmt.Errorf("%w: live is down: %s", ErrRelease, e.st.Down.Reason)
	}
	return nil
}

func (e *Engine) clearDown(why string) error {
	if e.st.Down == nil {
		return nil
	}
	e.st.Down = nil
	e.sayf("%s", why)
	e.note(e.report.Fixed(notify.Down, why))
	return e.save()
}

// pick is a release chosen for deployment.
type pick struct {
	release state.Release
	retry   bool
}

type found struct {
	tag     string
	object  string
	version version.Version
}

// next finds the release to deploy: the highest one above everything ever deployed that passes the trust
// checks. With record set, releases that fail them are rejected.
func (e *Engine) next(ctx context.Context, record bool) (*pick, error) {
	if e.dir.Paused() {
		e.sayf("paused; run \"%s resume %s\" to deploy again", brand.Name, e.conf.Name)
		return nil, nil
	}
	if err := e.loadToken(ctx); err != nil {
		return nil, err
	}
	tags, err := e.repo.RemoteTags(ctx)
	if err != nil {
		return nil, waiting{err}
	}

	var highest *version.Version
	if e.st.Highest != "" {
		v, err := version.Parse(e.st.Highest)
		if err != nil {
			return nil, waiting{err}
		}
		highest = &v
	}
	var list []found
	retry := false
	if want := e.st.Retry; want != "" {
		if v, ok := e.conf.Pattern.Match(want); ok && tags[want] != "" {
			list, retry = []found{{want, tags[want], v}}, true
		} else {
			e.sayf("%s was to be tried again, but the repository no longer has that tag", want)
			e.st.Retry = ""
			if err := e.save(); err != nil {
				return nil, err
			}
		}
	}
	if !retry {
		for tag, object := range tags {
			v, ok := e.conf.Pattern.Match(tag)
			if ok && (highest == nil || v.Compare(*highest) > 0) && e.st.Rejection(tag, object) == nil {
				list = append(list, found{tag, object, v})
			}
		}
		slices.SortFunc(list, func(a, b found) int {
			return cmp.Or(b.version.Compare(a.version), strings.Compare(a.tag, b.tag))
		})
	}
	if len(list) == 0 {
		if e.st.Running != nil {
			e.sayf("nothing new; %s is running", e.st.Running.Tag)
		} else {
			e.sayf("nothing to deploy yet; push a tag that matches %s", e.conf.Tags)
		}
		return nil, nil
	}

	if err := e.trustReady(); err != nil {
		return nil, err
	}
	names := make([]string, len(list))
	for i, f := range list {
		names[i] = f.tag
	}
	if err := e.repo.Fetch(ctx, names...); err != nil {
		return nil, waiting{err}
	}
	var refused []state.Rejection
	var chosen *pick
	for _, f := range list {
		tag, why, err := e.trusted(ctx, f.tag, retry)
		if err != nil {
			return nil, waiting{err}
		}
		if why == "" {
			chosen = &pick{retry: retry, release: state.Release{Tag: f.tag, Version: f.version.String(),
				Object: tag.Object, Commit: tag.Commit}}
			break
		}
		e.sayf("refused %s: %s", f.tag, why)
		refused = append(refused, state.Rejection{Tag: f.tag, Object: tag.Object, Stage: state.StageTrust,
			Reason: why, At: time.Now().UTC()})
		if retry {
			e.st.Retry = ""
		}
	}
	if len(refused) > 0 && record {
		if err := e.recordRefused(refused); err != nil {
			return nil, err
		}
		if chosen == nil {
			return nil, fmt.Errorf("%w: no new tag passed the trust checks", ErrRelease)
		}
	}
	return chosen, nil
}

func (e *Engine) recordRefused(refused []state.Rejection) error {
	var lines []string
	for _, r := range refused {
		e.st.Reject(r)
		e.note(e.dir.AddHistory(state.Entry{StartedAt: r.At, FinishedAt: r.At, Action: "deploy", Tag: r.Tag,
			Result: "rejected", Stage: r.Stage, Reason: r.Reason}))
		if len(lines) < 20 {
			lines = append(lines, fmt.Sprintf("- `%s`: %s", r.Tag, oneLine(r.Reason)))
		}
	}
	if err := e.save(); err != nil {
		return err
	}
	title := refused[0].Tag + " was refused"
	if n := len(refused); n > 1 {
		title = fmt.Sprintf("%d tags were refused", n)
	}
	e.note(e.report.Problem(notify.Refused, title, strings.Join(lines, "\n")+
		"\n\nLive has not changed. None of their code ran.\n\n**What to do:** fix the cause, then delete the tag and "+
		"push it again, or push a higher version. If you did not push it, find out who did."))
	return nil
}

// trustReady checks that a signature could be verified at all. Without this, a missing program would make
// every good tag look bad and reject it for ever.
func (e *Engine) trustReady() error {
	if !e.conf.Trust.SignedTags {
		return nil
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		return waiting{errors.New("ssh-keygen is not installed, so signatures cannot be checked")}
	}
	return SignersReady(e.conf.Trust.AllowedSigners)
}

// SignersReady checks the list of keys that may sign releases.
func SignersReady(path string) error {
	if err := config.CheckTrusted(path); err != nil {
		return waiting{fmt.Errorf("trust.allowed_signers: %w", err)}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return waiting{fmt.Errorf("trust.allowed_signers: %w", err)}
	}
	for line := range strings.Lines(string(b)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			return nil
		}
	}
	return waiting{fmt.Errorf("%s lists no keys, so no release can be trusted", path)}
}

// trusted returns why a fetched tag must not be deployed, or "" when it may be. An error means that the
// answer is not known.
func (e *Engine) trusted(ctx context.Context, name string, retry bool) (git.Tag, string, error) {
	t, err := e.repo.ReadTag(ctx, name)
	if err != nil {
		return t, "", err
	}
	if t.Commit == "" {
		return t, "it does not point to a commit", nil
	}
	if t.Annotated && t.InnerName != name {
		return t, fmt.Sprintf("it is really the tag %q under another name", t.InnerName), nil
	}
	if e.conf.Trust.SignedTags {
		if !t.SSHSigned {
			return t, "it is not signed with an SSH key", nil
		}
		if err := e.repo.VerifyTag(ctx, t.Object, e.conf.Trust.AllowedSigners); err != nil {
			var ge *git.Error
			if !errors.As(err, &ge) || ge.Code < 0 {
				return t, "", err
			}
			return t, "its signature is not from a key in " + filepath.Base(e.conf.Trust.AllowedSigners), nil
		}
	}
	ok, err := e.repo.OnBranch(ctx, t.Commit)
	if err != nil {
		return t, "", err
	}
	if !ok {
		return t, fmt.Sprintf("its commit is not on the branch %q", e.conf.Branch), nil
	}
	if e.st.Running != nil && !retry { // "retry" is how an older version is deployed on purpose
		ok, err := e.repo.IsAncestor(ctx, e.st.Running.Commit, t.Commit)
		if err != nil {
			return t, "", err
		}
		if !ok {
			return t, fmt.Sprintf("it does not contain the running release, %s", e.st.Running.Tag), nil
		}
	}
	return t, "", nil
}

// preflight checks what a release cannot be blamed for, before any work starts.
func (e *Engine) preflight() error {
	if e.conf.MinFreeGB > 0 {
		var fs syscall.Statfs_t
		if err := syscall.Statfs(e.dir.Path, &fs); err != nil {
			return waiting{err}
		}
		if free := fs.Bavail * uint64(fs.Bsize) >> 30; free < uint64(e.conf.MinFreeGB) {
			return waiting{fmt.Errorf("only %d GB free on the disk of %s; min_free_gb is %d", free, e.dir.Path, e.conf.MinFreeGB)}
		}
	}
	if _, err := config.ReadEnvFile(e.conf.Live.EnvFile); err != nil {
		return waiting{fmt.Errorf("live.env_file: %w", err)}
	}
	if e.conf.IsolatedCheck {
		if _, err := config.ReadEnvFile(e.conf.Candidate.EnvFile); err != nil {
			return waiting{fmt.Errorf("candidate.env_file: %w", err)}
		}
		if portInUse(e.conf.Candidate.Port) {
			return waiting{fmt.Errorf("candidate.port %d is already in use, so the isolated check could test the wrong "+
				"program", e.conf.Candidate.Port)}
		}
	}
	return nil
}

// Preview says what a run would deploy, and changes nothing.
func (e *Engine) Preview(ctx context.Context) error {
	unlock, err := e.open()
	if err != nil {
		return err
	}
	defer unlock()
	if a := e.st.Attempt; a != nil {
		e.sayf("the last run was cut short at %q with %s; the next run handles that first", a.Stage, a.Release.Tag)
	}
	p, err := e.next(ctx, false)
	if err != nil || p == nil {
		return err
	}
	e.sayf("would deploy %s (commit %.12s)", p.release.Tag, p.release.Commit)
	return nil
}

// Init records that nothing is deployed yet.
func (e *Engine) Init() error {
	if err := e.dir.Create(); err != nil {
		return err
	}
	unlock, err := e.dir.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := e.dir.Load(); !errors.Is(err, state.ErrMissing) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s already has a state; to start again, move %s away first", e.conf.Name, e.dir.Path)
	}
	return e.dir.Save(&state.State{})
}
