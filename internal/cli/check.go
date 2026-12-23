package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/config"
	"github.com/inevitable-lettus/auto-deploy/internal/engine"
	"github.com/inevitable-lettus/auto-deploy/internal/git"
	"github.com/inevitable-lettus/auto-deploy/internal/notify"
	"github.com/inevitable-lettus/auto-deploy/internal/service"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
)

// checker prints one line per check and counts the failures.
type checker struct {
	*app
	failed int
}

func (c *checker) result(err error, ok string, v ...any) {
	if err != nil {
		c.failed++
		c.say("  FAIL  %v", err)
		return
	}
	c.say("  ok    "+ok, v...)
}

func (c *checker) warning(format string, v ...any) { c.say("  WARN  "+format, v...) }

// sharedPort returns a port that both environments use, or 0.
func sharedPort(a, b *config.Env) int {
	for _, x := range []int{a.Live.Port, a.Candidate.Port} {
		if x != 0 && (x == b.Live.Port || x == b.Candidate.Port) {
			return x
		}
	}
	return 0
}

func (a *app) check(ctx context.Context) error {
	f, err := a.load()
	if err != nil {
		return err
	}
	names, err := a.names(f)
	if err != nil {
		return err
	}
	c := &checker{app: a}
	c.say("server")
	c.result(nil, "%s has no mistakes", f.Path)
	if !config.OwnedByRoot(f.Path) {
		c.warning("%s does not belong to root, so a release could change it; run: sudo chown root %s", f.Path, f.Path)
	}
	c.tools(slices.ContainsFunc(names, func(n string) bool { e, _ := f.Env(n); return e.Trust.SignedTags }))

	// An address used twice would hide one environment going silent, whichever servers they are on.
	owner := map[string]string{}
	shared := map[string]string{}
	for _, n := range f.Names() {
		e, _ := f.Env(n)
		for _, h := range e.Heartbeat {
			addr, err := notify.Address(ctx, h, notify.Success)
			if err != nil {
				continue // reported below, for the environments being checked
			}
			if first, ok := owner[addr]; ok && first != n {
				shared[n], shared[first] = first, n
			}
			owner[addr] = n
		}
	}
	for _, n := range names {
		e, _ := f.Env(n)
		c.say("%s", n)
		if other, ok := shared[n]; ok {
			c.result(fmt.Errorf("the same heartbeat address is used by %s, which would hide one of them going silent", other), "")
		}
		for _, o := range f.Names() {
			if o == n {
				continue
			}
			oe, _ := f.Env(o)
			if p := sharedPort(e, oe); p != 0 {
				if service.Enabled(o) {
					c.result(fmt.Errorf("port %d is also used by %s on this server", p, o), "")
				} else {
					c.warning("port %d is also used by %s; that only works on separate servers", p, o)
				}
			}
		}
		c.environment(ctx, e)
	}
	if c.failed > 0 {
		return fmt.Errorf("%d checks failed", c.failed)
	}
	c.say("Everything works.")
	return nil
}

func (c *checker) tools(signed bool) {
	out, err := exec.Command("git", "version").Output()
	if err != nil {
		c.result(errors.New("git is not installed"), "")
	} else {
		m := regexp.MustCompile(`(\d+)\.(\d+)`).FindStringSubmatch(string(out))
		if m != nil {
			major, _ := strconv.Atoi(m[1])
			minor, _ := strconv.Atoi(m[2])
			if major < 2 || (major == 2 && minor < 34) {
				err = fmt.Errorf("git %s is too old; 2.34 or later is needed", m[0])
			}
		}
		c.result(err, "%s", strings.TrimSpace(string(out)))
	}
	if !signed {
		return
	}
	_, err = exec.LookPath("ssh-keygen")
	if err != nil {
		err = errors.New("ssh-keygen is not installed; it checks the signatures of releases")
	}
	c.result(err, "ssh-keygen is installed")
	if v, _ := exec.Command("ssh", "-V").CombinedOutput(); strings.Contains(string(v), "OpenSSH_8.7") {
		c.warning("OpenSSH 8.7 has a bug in checking signatures; update it")
	}
}

func (c *checker) environment(ctx context.Context, e *config.Env) {
	if e.Trust.SignedTags {
		c.result(engine.SignersReady(e.Trust.AllowedSigners), "%s lists at least one key", e.Trust.AllowedSigners)
		if _, err := os.Stat(e.Trust.AllowedSigners); err == nil && !config.OwnedByRoot(e.Trust.AllowedSigners) {
			c.warning("%s does not belong to root, so a release could add its own key", e.Trust.AllowedSigners)
		}
	}
	for name, path := range map[string]string{"live.env_file": e.Live.EnvFile, "candidate.env_file": e.Candidate.EnvFile} {
		if path == "" {
			continue
		}
		if name == "candidate.env_file" && !e.IsolatedCheck {
			continue
		}
		vars, err := config.ReadEnvFile(path)
		if err != nil {
			err = fmt.Errorf("%s: %w", name, err)
		}
		c.result(err, "%s has %d variables", path, len(vars))
	}

	repo := &git.Repo{URL: e.Repo, Branch: e.Branch, SSHKey: e.Git.SSHKey}
	var err error
	if e.Git.Token != nil {
		repo.Token, err = e.Git.Token.Read(ctx)
	}
	if err != nil {
		c.result(fmt.Errorf("git.token: %w", err), "")
	} else {
		tags, err := repo.RemoteTags(ctx)
		n := 0
		for t := range tags {
			if _, ok := e.Pattern.Match(t); ok {
				n++
			}
		}
		c.result(err, "the repository can be read; %d of its %d tags match %s", n, len(tags), e.Tags)
	}

	if len(e.Heartbeat) == 0 {
		c.warning("no heartbeat is set, so nobody is told if this server goes silent")
	}
	for i, h := range e.Heartbeat {
		for _, s := range []notify.Signal{notify.Start, notify.Success, notify.Fail} {
			if _, err := notify.Address(ctx, h, s); err != nil {
				c.result(fmt.Errorf("heartbeat %d (%s): %w", i+1, h.Service, err), "")
				break
			} else if s == notify.Fail {
				c.result(nil, "heartbeat %d (%s) has an address", i+1, h.Service)
			}
		}
	}
	if e.GitHub.Issues {
		err := (&notify.Reporter{Env: e.Name, Conf: e.GitHub}).Test(ctx)
		if err != nil {
			err = fmt.Errorf("github: %w", err)
		}
		c.result(err, "GitHub issues of %s can be read", e.GitHub.Repo)
	}

	if _, err := os.Stat(filepath.Join(e.StateDir, "state.json")); err != nil {
		c.warning("not set up on this server yet; run \"%[1]s init %[2]s --fresh\" or \"%[1]s adopt %[2]s <tag>\"", brand.Name, e.Name)
	} else {
		_, err := state.Dir{Path: e.StateDir}.Load()
		c.result(err, "the state can be read")
	}
	for _, w := range e.Warnings() {
		c.warning("%s", w)
	}
}
