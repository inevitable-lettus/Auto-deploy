package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/config"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
)

const (
	targetLive      = "live"
	targetCandidate = "candidate"
	actionDeploy    = "deploy"
	actionRestore   = "restore"

	// exitRefused is the exit code by which "deploy" says that it changed nothing.
	exitRefused = 10
)

// commandError is a project command that did not succeed.
type commandError struct {
	name     string
	code     int
	started  bool
	timedOut time.Duration
	cause    error
}

func (e *commandError) Error() string {
	switch {
	case !e.started:
		return fmt.Sprintf("%s could not start: %v", e.name, e.cause)
	case e.timedOut > 0:
		return fmt.Sprintf("%s was stopped after %s", e.name, e.timedOut)
	case e.code < 0:
		return fmt.Sprintf("%s was killed: %v", e.name, e.cause)
	}
	return fmt.Sprintf("%s failed with exit code %d", e.name, e.code)
}

// call is one project command and where it runs.
type call struct {
	name    string
	argv    []string
	release state.Release
	target  string // empty for build
	action  string
	timeout time.Duration
}

func (e *Engine) target(name string) config.Target {
	if name == targetCandidate {
		return e.conf.Candidate
	}
	return e.conf.Live
}

// environ is all that a project command receives. This tool's own environment is not passed on, because
// it can hold the tool's secrets.
func (e *Engine) environ(c call) ([]string, error) {
	var env []string
	for _, name := range []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "TZ", "TMPDIR", "XDG_RUNTIME_DIR"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	add := func(name, value string) { env = append(env, brand.EnvPrefix+name+"="+value) }
	if c.target != "" {
		t := e.target(c.target)
		vars, err := config.ReadEnvFile(t.EnvFile)
		if err != nil {
			return nil, err
		}
		env = append(env, vars...)
		add("TARGET", c.target)
		if t.Port != 0 {
			add("PORT", strconv.Itoa(t.Port))
		}
		if t.EnvFile != "" {
			add("ENV_FILE", t.EnvFile)
		}
	}
	add("ENV", e.conf.Name)
	add("TAG", c.release.Tag)
	add("VERSION", c.release.Version)
	add("COMMIT", c.release.Commit)
	add("ACTION", c.action)
	return env, nil
}

// exec runs one project command in the release's folder and waits for it. The output goes straight to the
// log file, so a program that the command leaves running does not keep this tool waiting.
func (e *Engine) exec(ctx context.Context, c call) error {
	if len(c.argv) == 0 {
		return nil
	}
	env, err := e.environ(c)
	if err != nil {
		return &commandError{name: c.name, cause: err}
	}
	e.logf("$ %s: %s", c.name, strings.Join(c.argv, " "))
	run, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cmd := exec.CommandContext(run, c.argv[0], c.argv[1:]...)
	cmd.Dir, cmd.Env = c.release.Dir, env
	cmd.Stdout, cmd.Stderr = e.log, e.log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		return &commandError{name: c.name, cause: err}
	}
	err = cmd.Wait()
	if run.Err() != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // whatever ignored the first signal
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	ce := &commandError{name: c.name, code: -1, started: true, cause: err}
	if run.Err() != nil {
		ce.timedOut = c.timeout
	} else if x := (*exec.ExitError)(nil); errors.As(err, &x) {
		ce.code = x.ExitCode()
	}
	e.logf("%v", ce)
	return ce
}

// healthy waits until the target passes its check several times in a row.
func (e *Engine) healthy(ctx context.Context, rel state.Release, target, action string) error {
	h := e.conf.Health
	limit, cancel := context.WithTimeout(ctx, h.Timeout.Duration)
	defer cancel()
	passes := 0
	last := errors.New("no answer")
	for {
		if err := e.probe(limit, rel, target, action); err == nil {
			passes++
			if passes >= h.PassesNeeded {
				e.logf("%s is healthy", target)
				return nil
			}
		} else if limit.Err() == nil { // an error caused by the time limit says nothing useful
			passes, last = 0, err
			e.logf("%s: %v", target, err)
		}
		select {
		case <-limit.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if passes > 0 {
				last = fmt.Errorf("passed only %d of %d checks in time", passes, h.PassesNeeded)
			}
			return fmt.Errorf("%s was not healthy within %s: %w", target, h.Timeout, last)
		case <-time.After(h.Interval.Duration):
		}
	}
}

// probe is one health check.
func (e *Engine) probe(ctx context.Context, rel state.Release, target, action string) error {
	h := e.conf.Health
	if len(h.Command) > 0 {
		return e.exec(ctx, call{name: "health", argv: h.Command, release: rel, target: target, action: action,
			timeout: h.Timeout.Duration})
	}
	addr := strings.ReplaceAll(h.URL, "{port}", strconv.Itoa(e.target(target).Port))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return err
	}
	if h.Host != "" {
		req.Host = h.Host
	}
	client := http.Client{
		Timeout: 5 * time.Second,
		// A redirect, for example to a login page, does not prove that the app works.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{DisableKeepAlives: true}, // no proxy: this is a local address
	}
	res, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("the health check answered %s", res.Status)
	}
	return nil
}

func portInUse(port int) bool {
	if port == 0 {
		return false
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
