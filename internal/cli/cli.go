// Package cli is the command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/config"
	"github.com/inevitable-lettus/auto-deploy/internal/engine"
	"github.com/inevitable-lettus/auto-deploy/internal/service"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
)

const usage = `Deploys signed git tags on this server. Nothing connects in: the server looks for new tags itself.

Set up
  NAME init                       create the user, the folders and an example config
  NAME init <env> --fresh         start an environment that has nothing deployed yet
  NAME adopt <env> <tag>          start with, or record, a version deployed by hand
  NAME check [env]                test the config, permissions, git access and tools
  NAME enable <env>               look for new releases on a timer
  NAME disable <env>              stop the timer

Every day
  NAME status [env] [--json]      what is running, and what went wrong
  NAME history <env> [--json]     past deploys
  NAME logs <env>                 the output of the last attempt
  NAME run <env> [--dry-run]      look for a new release now
  NAME pause <env>                stop deploying for a while
  NAME resume <env>               deploy again

When something is wrong
  NAME rollback <env> [--to tag]  go back to an earlier version
  NAME retry <env> <tag>          give a rejected or older version one more attempt

Other
  NAME config show <env>          the final settings and where each one came from
  NAME version

Every command takes --config <file>; without it, CONFIG is used.
`

// Version is set when a release is built.
var Version = ""

type app struct {
	out, err io.Writer
	config   string
	flags    map[string]string
	args     []string
}

// errUsage is a mistake in the command line.
type errUsage struct{ msg string }

func (e errUsage) Error() string { return e.msg }

type command struct {
	min, max int // arguments
	flags    []string
	run      func(*app, context.Context) error
}

var commands = map[string]command{
	"init":     {0, 1, []string{"--fresh"}, (*app).init},
	"adopt":    {2, 2, nil, onEngine(func(a *app, ctx context.Context, e *engine.Engine) error { return e.Adopt(ctx, a.args[1]) })},
	"check":    {0, 1, nil, (*app).check},
	"enable":   {1, 1, nil, (*app).enable},
	"disable":  {1, 1, nil, (*app).disable},
	"status":   {0, 1, []string{"--json"}, (*app).status},
	"history":  {1, 1, []string{"--json"}, (*app).history},
	"logs":     {1, 1, nil, (*app).logs},
	"run":      {1, 1, []string{"--dry-run"}, onEngine((*app).runOnce)},
	"pause":    {1, 1, nil, (*app).pause},
	"resume":   {1, 1, nil, (*app).pause},
	"rollback": {1, 1, []string{"--to="}, onEngine(func(a *app, ctx context.Context, e *engine.Engine) error { return e.Rollback(ctx, a.flags["--to"]) })},
	"retry":    {2, 2, nil, onEngine(func(a *app, ctx context.Context, e *engine.Engine) error { return e.Retry(ctx, a.args[1]) })},
	"config":   {2, 2, nil, (*app).showConfig},
	"version":  {0, 0, nil, (*app).version},
}

// Main runs one command and returns the exit code: 0 done, 1 failed, 2 wrong usage.
func Main(args []string, stdout, stderr io.Writer) int {
	help := strings.NewReplacer("NAME", brand.Name, "CONFIG", brand.ConfigFile).Replace(usage)
	if len(args) == 0 {
		fmt.Fprint(stderr, help)
		return 2
	}
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") || args[0] == "help" {
		fmt.Fprint(stdout, help)
		return 0
	}
	if args[0] == "--version" {
		args[0] = "version"
	}
	name := args[0]
	cmd, ok := commands[name]
	a := &app{out: stdout, err: stderr, config: brand.ConfigFile, flags: map[string]string{"command": name}}
	err := error(errUsage{fmt.Sprintf("there is no command %q", name)})
	if ok {
		err = a.parse(cmd, name, args[1:])
	}
	if err == nil {
		// Later signals do nothing: the project's command is already being stopped.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = cmd.run(a, ctx)
	}
	var wrong errUsage
	switch {
	case err == nil:
		return 0
	case errors.As(err, &wrong):
		fmt.Fprintf(stderr, "%s: %v\nSee: %s help\n", brand.Name, err, brand.Name)
		return 2
	case errors.Is(err, context.Canceled):
		fmt.Fprintf(stderr, "%s: stopped; the next run cleans up\n", brand.Name)
		return 1
	}
	fmt.Fprintf(stderr, "%s: %v\n", brand.Name, err)
	return 1
}

func (a *app) parse(cmd command, name string, args []string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			a.args = append(a.args, arg)
			continue
		}
		flag, value, hasValue := strings.Cut(arg, "=")
		takesValue := flag == "--config" || slices.Contains(cmd.flags, flag+"=")
		switch {
		case takesValue && !hasValue:
			if i++; i >= len(args) {
				return errUsage{flag + " needs a value"}
			}
			value = args[i]
		case !takesValue && (hasValue || !slices.Contains(cmd.flags, flag)):
			return errUsage{fmt.Sprintf("%s does not take %s", name, arg)}
		}
		if takesValue && value == "" {
			return errUsage{flag + " needs a value"}
		}
		if flag == "--config" {
			a.config = value
		} else {
			a.flags[flag] = value
		}
	}
	if len(a.args) < cmd.min || len(a.args) > cmd.max {
		return errUsage{fmt.Sprintf("wrong number of arguments for %s", name)}
	}
	return nil
}

func (a *app) has(flag string) bool { _, ok := a.flags[flag]; return ok }

func (a *app) say(format string, v ...any) { fmt.Fprintf(a.out, format+"\n", v...) }

// load reads the config and becomes the user that runs releases, so that no command leaves behind files
// that the timer cannot change.
func (a *app) load() (*config.File, error) {
	f, err := config.Load(a.config)
	if err != nil {
		return nil, err
	}
	return f, become(f.User)
}

func (a *app) loadEnv() (*config.Env, error) {
	f, err := a.load()
	if err != nil {
		return nil, err
	}
	return f.Env(a.args[0])
}

func ids(name string) (u *user.User, uid, gid int, groups []int, err error) {
	if u, err = user.Lookup(name); err != nil {
		return nil, 0, 0, nil, fmt.Errorf("%w; run \"sudo %s init\" first", err, brand.Name)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	list, err3 := u.GroupIds()
	for _, g := range list {
		n, err := strconv.Atoi(g)
		if err != nil {
			return nil, 0, 0, nil, err
		}
		groups = append(groups, n)
	}
	return u, uid, gid, groups, errors.Join(err1, err2, err3)
}

func become(name string) error {
	u, uid, gid, groups, err := ids(name)
	if err != nil {
		return err
	}
	if os.Geteuid() == uid {
		return nil
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("run this with sudo; it then continues as the user %s", name)
	}
	if err := syscall.Setgroups(groups); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	if err := syscall.Setuid(uid); err != nil {
		return err
	}
	for k, v := range map[string]string{"HOME": u.HomeDir, "USER": name, "LOGNAME": name} {
		os.Setenv(k, v)
	}
	os.Unsetenv("XDG_RUNTIME_DIR") // root's
	return os.Chdir("/")
}

func onEngine(do func(*app, context.Context, *engine.Engine) error) func(*app, context.Context) error {
	return func(a *app, ctx context.Context) error {
		conf, err := a.loadEnv()
		if err != nil {
			return err
		}
		return do(a, ctx, engine.New(conf, a.out))
	}
}

func (a *app) runOnce(ctx context.Context, e *engine.Engine) error {
	if a.has("--dry-run") {
		return e.Preview(ctx)
	}
	return e.Run(ctx)
}

func (a *app) init(context.Context) error {
	if len(a.args) == 1 {
		if !a.has("--fresh") {
			return errUsage{fmt.Sprintf("use \"%[1]s init %[2]s --fresh\" if nothing is deployed yet, or \"%[1]s adopt %[2]s <tag>\" "+
				"if something is", brand.Name, a.args[0])}
		}
		conf, err := a.loadEnv()
		if err != nil {
			return err
		}
		if err := engine.New(conf, a.out).Init(); err != nil {
			return err
		}
		a.say("%s is ready. The next run deploys the highest tag that matches %s.", conf.Name, conf.Tags)
		a.warn(conf)
		return nil
	}
	if a.has("--fresh") {
		return errUsage{"--fresh needs an environment, such as: " + brand.Name + " init prod --fresh"}
	}
	if os.Geteuid() != 0 {
		return errors.New("run this with sudo")
	}
	if a.config != brand.ConfigFile {
		return errUsage{"init always creates " + brand.ConfigFile}
	}
	if err := service.Setup(a.say); err != nil {
		return err
	}
	a.say(`
Next:
  1. Edit %[2]s
  2. Put your public signing key in %[3]s/allowed_signers
  3. sudo %[1]s check
  4. sudo %[1]s init prod --fresh     (or: %[1]s adopt prod <tag>, if it is already running)
  5. sudo %[1]s enable prod`, brand.Name, brand.ConfigFile, brand.ConfigDir)
	return nil
}

func (a *app) warn(e *config.Env) {
	for _, w := range e.Warnings() {
		a.say("WARNING %s: %s", e.Name, w)
	}
}

func (a *app) enable(ctx context.Context) error {
	f, err := config.Load(a.config)
	if err != nil {
		return err
	}
	e, err := f.Env(a.args[0])
	if err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("run this with sudo")
	}
	if _, err := (state.Dir{Path: e.StateDir}).Load(); err != nil {
		if errors.Is(err, state.ErrMissing) {
			return fmt.Errorf("it is not known what is running in %[1]s; first run \"%[2]s init %[1]s --fresh\" or \"%[2]s adopt %[1]s <tag>\"",
				e.Name, brand.Name)
		}
		return err
	}
	for _, other := range f.Names() {
		if o, _ := f.Env(other); other != e.Name && service.Enabled(other) {
			if p := sharedPort(e, o); p != 0 {
				return fmt.Errorf("port %d is also used by %s, which is enabled on this server", p, other)
			}
		}
	}
	// In a process of its own, because the check must run as the user that runs releases.
	program, err := os.Executable()
	if err != nil {
		return err
	}
	check := exec.CommandContext(ctx, program, "check", e.Name, "--config", f.Path)
	check.Stdout, check.Stderr = a.out, a.err
	if check.Run() != nil {
		return errors.New("not enabled, because the check failed")
	}
	if err := service.Enable(f, e); err != nil {
		return err
	}
	a.say("%s is enabled. It looks for new releases every %s.", e.Name, e.PollEvery)
	return nil
}

func (a *app) disable(context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("run this with sudo")
	}
	if err := service.Disable(a.args[0]); err != nil {
		return err
	}
	a.say("%s is disabled. What is running stays running.", a.args[0])
	return nil
}

func (a *app) pause(context.Context) error {
	conf, err := a.loadEnv()
	if err != nil {
		return err
	}
	dir := state.Dir{Path: conf.StateDir}
	if _, err := os.Stat(dir.Path); err != nil {
		return fmt.Errorf("%s is not set up on this server", conf.Name)
	}
	if a.flags["command"] == "resume" {
		if err := dir.Resume(); err != nil {
			return err
		}
		a.say("%s deploys again.", conf.Name)
		return nil
	}
	if err := dir.Pause(); err != nil {
		return err
	}
	a.say("%s is paused. A deploy that already started finishes.", conf.Name)
	return nil
}

func (a *app) names(f *config.File) ([]string, error) {
	if len(a.args) == 0 {
		return f.Names(), nil
	}
	_, err := f.Env(a.args[0])
	return a.args[:1], err
}

func when(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }

func (a *app) json(v any) error {
	enc := json.NewEncoder(a.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *app) status(context.Context) error {
	f, err := a.load()
	if err != nil {
		return err
	}
	names, err := a.names(f)
	if err != nil {
		return err
	}
	all := []engine.Status{}
	for _, n := range names {
		conf, _ := f.Env(n)
		s, err := engine.ReadStatus(conf)
		if err != nil {
			return err
		}
		s.Enabled = service.Enabled(n)
		if service.Outdated(f, conf) {
			s.Warnings = append(s.Warnings, fmt.Sprintf("the settings changed; run \"%s enable %s\" again to use them", brand.Name, n))
		}
		all = append(all, s)
	}
	if a.has("--json") {
		return a.json(all)
	}
	for i, s := range all {
		if i > 0 {
			a.say("")
		}
		a.printStatus(f, s)
	}
	return nil
}

func (a *app) printStatus(f *config.File, s engine.Status) {
	a.say("%s", s.Environment)
	line := func(name, format string, v ...any) { a.say("  %-12s %s", name, fmt.Sprintf(format, v...)) }
	if !s.SetUp {
		line("state", "not set up on this server")
		return
	}
	if s.Down != nil {
		line("LIVE", "DOWN since %s: %s", when(s.Down.Since), s.Down.Reason)
	}
	if r := s.Running; r != nil {
		line("running", "%s (commit %.10s, since %s)", r.Tag, r.Commit, when(r.LiveAt))
	} else {
		line("running", "nothing yet")
	}
	if at := s.Attempt; at != nil {
		line("working on", "%s: %s, started %s", at.Release.Tag, at.Stage, when(at.StartedAt))
	}
	var prev []string
	for _, r := range s.Previous {
		prev = append(prev, r.Tag)
	}
	if len(prev) > 0 {
		line("can restore", "%s", strings.Join(prev, ", "))
	}
	if s.Highest != "" {
		line("highest", "%s (only higher versions deploy by themselves)", s.Highest)
	}
	switch conf, _ := f.Env(s.Environment); {
	case s.Paused:
		line("timer", "PAUSED; run \"%s resume %s\"", brand.Name, s.Environment)
	case s.Enabled:
		line("timer", "every %s", conf.PollEvery)
	default:
		line("timer", "off; run \"%s enable %s\"", brand.Name, s.Environment)
	}
	if s.Retry != "" {
		line("retry", "%s on the next run", s.Retry)
	}
	if s.Waiting != nil {
		line("PROBLEM", "%s (since %s)", s.Waiting.Reason, when(s.Waiting.Since))
	}
	rejected := slices.Clone(s.Rejected)
	slices.Reverse(rejected)
	for i, r := range rejected {
		if i == 5 {
			line("", "and %d more; see --json", len(rejected)-i)
			break
		}
		line("rejected", "%s at %s: %s", r.Tag, r.Stage, r.Reason)
	}
	for _, w := range s.Warnings {
		line("WARNING", "%s", w)
	}
}

func (a *app) history(context.Context) error {
	conf, err := a.loadEnv()
	if err != nil {
		return err
	}
	list, err := state.Dir{Path: conf.StateDir}.History()
	if err != nil {
		return err
	}
	if a.has("--json") {
		if list == nil {
			list = []state.Entry{}
		}
		return a.json(list)
	}
	if len(list) == 0 {
		a.say("nothing yet")
		return nil
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WHEN\tWHAT\tTAG\tRESULT\tTOOK\tWHY")
	for _, h := range list[:min(len(list), 30)] {
		why := h.Reason
		if h.Stage != "" {
			why = h.Stage + ": " + why
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", when(h.StartedAt), h.Action, h.Tag, h.Result,
			h.FinishedAt.Sub(h.StartedAt).Round(time.Second), why)
	}
	return w.Flush()
}

func (a *app) logs(context.Context) error {
	conf, err := a.loadEnv()
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(state.Dir{Path: conf.StateDir}.Logs(), "*.log"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("%s has no logs yet", conf.Name)
	}
	f, err := os.Open(slices.Max(files)) // the names start with the time
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(a.out, f)
	return err
}

func (a *app) showConfig(context.Context) error {
	if a.args[0] != "show" {
		return errUsage{"use: " + brand.Name + " config show <env>"}
	}
	f, err := config.Load(a.config)
	if err != nil {
		return err
	}
	e, err := f.Env(a.args[1])
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	for _, k := range slices.Sorted(maps.Keys(e.Values)) {
		v, err := json.Marshal(e.Values[k])
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%s\t%s\t# %s\n", k, v, e.Origin[k])
	}
	return w.Flush()
}

func (a *app) version(context.Context) error {
	v := Version
	if v == "" {
		v = "unknown"
		if b, ok := debug.ReadBuildInfo(); ok {
			v = b.Main.Version
		}
	}
	a.say("%s %s", brand.Name, v)
	return nil
}
