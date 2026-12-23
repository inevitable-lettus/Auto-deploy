package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/engine"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
)

// These tests run the real program against a real git repository with really signed tags. Only the
// project's own commands are fakes: ops/run.sh records each call and "deploys" by writing the tag to a file.

func TestMain(m *testing.M) {
	if os.Getenv("RUN_AS_PROGRAM") == "1" { // the test binary doubles as the program
		os.Exit(Main(os.Args[1:], os.Stdout, os.Stderr))
	}
	syscall.Umask(0o022) // the tool refuses files that a group can change
	os.Exit(m.Run())
}

const script = `#!/bin/sh
# usage: run.sh <step> <folder>
echo "$1 $DEPLOYER_TAG ${DEPLOYER_TARGET:-none} $DEPLOYER_ACTION ${WHO:-nobody}" >> "$2/calls"
if [ -f "ops/on-$1" ]; then . "./ops/on-$1"; fi
case "$1" in
  deploy) echo "$DEPLOYER_TAG" > "$2/live" ;;
  candidate_start) echo "$DEPLOYER_TAG" > "$2/candidate" ;;
  candidate_stop) rm -f "$2/candidate" ;;
  health) test "$(cat "$2/$DEPLOYER_TARGET")" = "$DEPLOYER_TAG" ;;
esac
`

// killOnce kills the deployer itself, the first time it is reached. No handler can run.
const killOnce = `if [ ! -f "$2/killed" ]; then touch "$2/killed"; kill -9 $PPID; exit 1; fi`

type world struct {
	n                           int // commits made
	t                           *testing.T
	dir, work, key, other, conf string
}

func (w *world) cmd(dir, name string, args ...string) string {
	w.t.Helper()
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := c.CombinedOutput()
	if err != nil {
		w.t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *world) git(args ...string) string { w.t.Helper(); return w.cmd(w.work, "git", args...) }

func (w *world) write(path, text string, mode os.FileMode) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		w.t.Fatal(err)
	}
}

func newWorld(t *testing.T, extra string) *world {
	t.Helper()
	t.Parallel() // every world has its own folder
	for _, tool := range []string{"git", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	w := &world{t: t, dir: t.TempDir()}
	w.work = filepath.Join(w.dir, "work")
	w.key, w.other = filepath.Join(w.dir, "key"), filepath.Join(w.dir, "other")
	remote := filepath.Join(w.dir, "remote.git")
	w.cmd(w.dir, "git", "init", "-q", "--bare", "-b", "main", remote)
	w.cmd(w.dir, "git", "init", "-q", "-b", "main", w.work)
	w.git("remote", "add", "origin", remote)
	for _, k := range []string{w.key, w.other} {
		w.cmd(w.dir, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "x", "-f", k)
	}
	pub, _ := os.ReadFile(w.key + ".pub")
	w.write(filepath.Join(w.dir, "allowed_signers"), "t@example.com "+string(pub), 0o644)
	w.write(filepath.Join(w.dir, "env-live"), "WHO=live-secret\n", 0o600)
	w.write(filepath.Join(w.dir, "env-candidate"), "WHO=\"test-secret\"\n", 0o600)
	w.write(filepath.Join(w.work, "ops/run.sh"), script, 0o755)

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	w.conf = filepath.Join(w.dir, "deployer.toml")
	step := func(s string) string { return fmt.Sprintf(`["./ops/run.sh", %q, %q]`, s, w.dir) }
	text := fmt.Sprintf(`
user = %q
state_dir = %q
[defaults]
repo = %q
tags = "v{version}-{env}"
min_free_gb = 0
live = { env_file = "%[4]s/env-live" }
candidate = { env_file = "%[4]s/env-candidate" }
[defaults.trust]
allowed_signers = "%[4]s/allowed_signers"
[defaults.health]
command = %[5]s
timeout = "1s"
interval = "10ms"
passes_needed = 2
`, me.Username, filepath.Join(w.dir, "state"), remote, w.dir, step("health"))
	text += "[defaults.commands]\n"
	for _, s := range []string{"build", "candidate_start", "candidate_stop", "deploy", "before_deploy", "after_deploy", "after_rollback"} {
		text += s + " = " + step(s) + "\n"
	}
	if !strings.Contains(extra, "[environments.prod]") {
		extra = "[environments.prod]\n" + extra
	}
	w.write(w.conf, text+extra, 0o600)
	w.commit(nil)
	w.git("push", "-q", "origin", "main")
	return w
}

// commit adds a commit whose steps behave as given; without any, every step works.
func (w *world) commit(on map[string]string) {
	w.t.Helper()
	old, _ := filepath.Glob(filepath.Join(w.work, "ops/on-*"))
	for _, f := range old {
		os.Remove(f)
	}
	for step, sh := range on {
		w.write(filepath.Join(w.work, "ops/on-"+step), sh+"\n", 0o644)
	}
	w.git("add", "-A")
	w.n++ // two equal commits in the same second would be the same commit
	w.git("commit", "-q", "--allow-empty", "-m", fmt.Sprintf("change %d", w.n))
}

// tag signs and pushes a tag of the current commit, together with main.
func (w *world) tag(name string) {
	w.t.Helper()
	w.git("-c", "gpg.format=ssh", "-c", "user.signingKey="+w.key, "tag", "-s", "-f", "-m", "release", name)
	w.git("push", "-q", "-f", "origin", "main", name)
}

func (w *world) release(name string, on map[string]string) { w.t.Helper(); w.commit(on); w.tag(name) }

func (w *world) cli(args ...string) (string, int) {
	w.t.Helper()
	c := exec.Command(os.Args[0], append(args, "--config", w.conf)...)
	c.Env = append(os.Environ(), "RUN_AS_PROGRAM=1", "TOOL_SECRET=must-not-leak")
	out, err := c.CombinedOutput()
	if err != nil && c.ProcessState == nil {
		w.t.Fatal(err)
	}
	w.t.Logf("$ %s\n%s", strings.Join(args, " "), out)
	return string(out), c.ProcessState.ExitCode()
}

func (w *world) ok(args ...string) string {
	w.t.Helper()
	out, code := w.cli(args...)
	if code != 0 {
		w.t.Fatalf("%v: exit code %d", args, code)
	}
	return out
}

func (w *world) fails(args ...string) string {
	w.t.Helper()
	out, code := w.cli(args...)
	if code == 0 {
		w.t.Fatalf("%v: worked, but should have failed", args)
	}
	return out
}

func (w *world) status(env string) engine.Status {
	w.t.Helper()
	var s []engine.Status
	if err := json.Unmarshal([]byte(w.ok("status", env, "--json")), &s); err != nil {
		w.t.Fatal(err)
	}
	return s[0]
}

// is checks what is live, both really and in the tool's records.
func (w *world) is(tag string) {
	w.t.Helper()
	b, _ := os.ReadFile(filepath.Join(w.dir, "live"))
	if got := strings.TrimSpace(string(b)); got != tag {
		w.t.Fatalf("%q is live, want %q", got, tag)
	}
	if r := w.status("prod").Running; r == nil || r.Tag != tag {
		w.t.Fatalf("recorded as running: %+v, want %s", r, tag)
	}
}

func (w *world) calls() []string {
	b, _ := os.ReadFile(filepath.Join(w.dir, "calls"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (w *world) deploys(tag string) (n int) {
	for _, c := range w.calls() {
		if strings.HasPrefix(c, "deploy "+tag+" ") {
			n++
		}
	}
	return n
}

func live(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, "")
	w.ok("init", "prod", "--fresh")
	w.release("v1.9.0-prod", nil)
	w.ok("run", "prod")
	w.is("v1.9.0-prod")
	return w
}

func TestDeploy(t *testing.T) {
	w := newWorld(t, "")
	if out := w.fails("run", "prod"); !strings.Contains(out, "--fresh") {
		t.Error("a run without a state must say how to start")
	}
	w.ok("init", "prod", "--fresh")
	w.ok("run", "prod")
	w.tag("v3.0.0") // other tags are ignored
	w.tag("v3.0.0-staging")
	w.tag("v1.9.0-prod")
	w.release("v1.10.0-prod", nil)
	if out := w.ok("run", "prod", "--dry-run"); !strings.Contains(out, "would deploy v1.10.0-prod") {
		t.Error("dry run did not choose 1.10.0")
	}
	w.ok("run", "prod")
	w.is("v1.10.0-prod")
	var steps []string
	for _, c := range w.calls() {
		if !strings.HasPrefix(c, "health") {
			steps = append(steps, c)
		}
	}
	want := []string{
		"build v1.10.0-prod none deploy nobody", // no settings of live or the candidate
		"candidate_start v1.10.0-prod candidate deploy test-secret",
		"candidate_stop v1.10.0-prod candidate deploy test-secret",
		"before_deploy v1.10.0-prod live deploy live-secret",
		"deploy v1.10.0-prod live deploy live-secret",
		"after_deploy v1.10.0-prod live deploy live-secret",
	}
	if !slices.Equal(steps, want) {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(steps, "\n"), strings.Join(want, "\n"))
	}
	w.ok("run", "prod")
	if w.deploys("v1.10.0-prod") != 1 {
		t.Error("deployed twice")
	}
	if _, err := os.Stat(filepath.Join(w.dir, "candidate")); err == nil {
		t.Error("the candidate still runs")
	}
}

func TestRollbackStaysRolledBack(t *testing.T) {
	w := live(t)
	w.release("v2.0.0-prod", nil)
	w.ok("run", "prod")
	w.ok("rollback", "prod")
	w.is("v1.9.0-prod")
	if !slices.Contains(w.calls(), "deploy v1.9.0-prod live restore live-secret") {
		t.Error("the old release was not told that it is being restored")
	}
	w.ok("run", "prod")
	w.is("v1.9.0-prod")

	w.ok("retry", "prod", "v2.0.0-prod") // on purpose, once
	w.ok("run", "prod")
	w.is("v2.0.0-prod")
	w.ok("rollback", "prod")
	w.ok("run", "prod")
	w.is("v1.9.0-prod")

	w.release("v2.0.1-prod", nil) // the fix needs no extra step
	w.ok("run", "prod")
	w.is("v2.0.1-prod")
	w.fails("rollback", "prod", "--to", "v2.0.0-prod")
}

func TestRollbackByHandStays(t *testing.T) {
	w := live(t)
	w.release("v2.0.0-prod", nil)
	w.ok("run", "prod")
	w.write(filepath.Join(w.dir, "live"), "v1.9.0-prod\n", 0o644) // without the tool
	w.ok("run", "prod")
	if w.deploys("v2.0.0-prod") != 1 {
		t.Fatal("v2.0.0 came back by itself")
	}
	w.ok("adopt", "prod", "v1.9.0-prod")
	w.is("v1.9.0-prod")
	w.ok("run", "prod")
	w.is("v1.9.0-prod")
	if s := w.status("prod"); s.Highest != "2.0.0" {
		t.Errorf("highest = %s, must not go down", s.Highest)
	}
}

func TestAdoptedReleaseIsBuiltBeforeRestore(t *testing.T) {
	w := newWorld(t, "")
	w.tag("v1.0.0-prod")
	w.write(filepath.Join(w.dir, "live"), "v1.0.0-prod\n", 0o644)
	w.ok("adopt", "prod", "v1.0.0-prod")
	w.release("v2.0.0-prod", nil)
	w.ok("run", "prod")
	w.ok("rollback", "prod")
	w.is("v1.0.0-prod")
	if !slices.Contains(w.calls(), "build v1.0.0-prod none restore nobody") {
		t.Error("v1.0.0 was restored without being built")
	}
}

func TestFailures(t *testing.T) {
	for _, c := range []struct {
		name, step, sh, stage string
		deploys               int // of the bad release
		restores              int
	}{
		{"build", "build", "exit 1", state.StageBuild, 0, 0},
		{"candidate does not start", "candidate_start", "exit 1", state.StageCandidate, 0, 0},
		{"candidate is unhealthy", "health", `[ "$DEPLOYER_TARGET" = live ] || exit 1`, state.StageCandidate, 0, 0},
		{"before_deploy", "before_deploy", "exit 1", state.StagePrepare, 0, 0},
		{"deploy refuses", "deploy", "exit 10", state.StageSwitch, 1, 0},
		{"deploy fails half way", "deploy", `echo broken > "$2/live"; exit 1`, state.StageSwitch, 1, 1},
		{"live is unhealthy", "health", `[ "$DEPLOYER_TARGET" = candidate ] || exit 1`, state.StageLiveCheck, 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := live(t)
			w.release("v2.0.0-prod", map[string]string{c.step: c.sh})
			w.fails("run", "prod")
			w.is("v1.9.0-prod")
			if n := w.deploys("v2.0.0-prod"); n != c.deploys {
				t.Errorf("deploy ran %d times, want %d", n, c.deploys)
			}
			if n := w.deploys("v1.9.0-prod") - 1; n != c.restores {
				t.Errorf("%d restores, want %d", n, c.restores)
			}
			s := w.status("prod")
			if len(s.Rejected) != 1 || s.Rejected[0].Tag != "v2.0.0-prod" || s.Rejected[0].Stage != c.stage {
				t.Errorf("rejected: %+v, want stage %s", s.Rejected, c.stage)
			}
			if _, err := os.Stat(filepath.Join(w.dir, "candidate")); err == nil {
				t.Error("the candidate still runs")
			}
			before := len(w.calls())
			w.ok("run", "prod") // not tried again
			if len(w.calls()) != before {
				t.Error("the rejected release was tried again")
			}
			w.release("v2.0.1-prod", nil)
			w.ok("run", "prod")
			w.is("v2.0.1-prod")
		})
	}
}

func TestAfterDeployIsOnlyAWarning(t *testing.T) {
	w := live(t)
	w.release("v2.0.0-prod", map[string]string{"after_deploy": "exit 1"})
	w.ok("run", "prod")
	w.is("v2.0.0-prod")
}

func TestKilledAtEveryStage(t *testing.T) {
	for _, c := range []struct{ step, sh, live string }{
		{"build", killOnce, "v2.0.0-prod"}, // tried once more
		{"candidate_start", killOnce, "v2.0.0-prod"},
		{"candidate_stop", killOnce, "v2.0.0-prod"},
		{"before_deploy", killOnce, "v2.0.0-prod"},
		{"deploy", killOnce, "v1.9.0-prod"},                                                      // unknown state, so restored
		{"health", `if [ "$DEPLOYER_TARGET" = live ]; then ` + killOnce + `; fi`, "v2.0.0-prod"}, // checked again
		{"after_deploy", killOnce, "v2.0.0-prod"},
	} {
		t.Run(c.step, func(t *testing.T) {
			w := live(t)
			w.release("v2.0.0-prod", map[string]string{c.step: c.sh})
			if _, code := w.cli("run", "prod"); code != -1 {
				t.Fatalf("exit code %d, want a killed program", code)
			}
			w.cli("run", "prod")
			w.is(c.live)
			w.ok("run", "prod")
			w.is(c.live)
			if s := w.status("prod"); s.Attempt != nil || s.Down != nil {
				t.Errorf("left over: %+v %+v", s.Attempt, s.Down)
			}
		})
	}
	t.Run("build twice", func(t *testing.T) {
		w := live(t)
		w.release("v2.0.0-prod", map[string]string{"build": "kill -9 $PPID; exit 1"})
		w.cli("run", "prod")
		w.cli("run", "prod")
		w.fails("run", "prod")
		w.ok("run", "prod")
		w.is("v1.9.0-prod")
	})
	t.Run("restore", func(t *testing.T) {
		w := newWorld(t, "")
		w.ok("init", "prod", "--fresh")
		w.release("v1.9.0-prod", map[string]string{"deploy": `if [ "$DEPLOYER_ACTION" = restore ]; then ` + killOnce + `; fi`})
		w.ok("run", "prod")
		w.release("v2.0.0-prod", map[string]string{"deploy": "exit 1"})
		w.cli("run", "prod")
		w.fails("run", "prod")
		w.is("v1.9.0-prod")
		w.ok("run", "prod")
		w.is("v1.9.0-prod")
	})
	t.Run("rollback", func(t *testing.T) {
		w := newWorld(t, "")
		w.ok("init", "prod", "--fresh")
		w.release("v1.9.0-prod", map[string]string{"deploy": `if [ "$DEPLOYER_ACTION" = restore ]; then ` + killOnce + `; fi`})
		w.ok("run", "prod")
		w.release("v2.0.0-prod", nil)
		w.ok("run", "prod")
		w.cli("rollback", "prod")
		w.ok("run", "prod")
		w.is("v1.9.0-prod")
	})
}

func TestStoppedPolitely(t *testing.T) {
	w := live(t)
	w.release("v2.0.0-prod", map[string]string{"build": `if [ ! -f "$2/slept" ]; then touch "$2/slept"; sleep 60; fi`})
	c := exec.Command(os.Args[0], "run", "prod", "--config", w.conf)
	c.Env = append(os.Environ(), "RUN_AS_PROGRAM=1")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if _, err := os.Stat(filepath.Join(w.dir, "slept")); err == nil {
			break
		}
		if i > 500 {
			t.Fatal("the build did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out := w.ok("run", "prod"); !strings.Contains(out, "another run") {
		t.Error("a second run did not notice the first")
	}
	w.fails("rollback", "prod")
	w.ok("pause", "prod") // works during a run
	w.ok("resume", "prod")
	start := time.Now()
	c.Process.Signal(syscall.SIGTERM)
	c.Wait()
	if time.Since(start) > 5*time.Second {
		t.Error("the build was not stopped")
	}
	w.ok("run", "prod")
	w.is("v2.0.0-prod")
}

func TestTrust(t *testing.T) {
	refuse := func(name, why string, push func(w *world)) {
		t.Run(name, func(t *testing.T) {
			w := live(t)
			w.release("v2.0.0-prod", nil)
			push(w)
			out, _ := w.cli("run", "prod")
			if !strings.Contains(out, "refused v99.0.0-prod") || !strings.Contains(out, why) {
				t.Errorf("not refused because %q", why)
			}
			w.is("v2.0.0-prod") // a bad tag does not block a good one
			w.ok("run", "prod")
			w.is("v2.0.0-prod")
		})
	}
	push := func(w *world) { w.git("push", "-q", "-f", "origin", "v99.0.0-prod") }
	sign := func(w *world, key string) {
		w.git("-c", "gpg.format=ssh", "-c", "user.signingKey="+key, "tag", "-s", "-f", "-m", "x", "v99.0.0-prod")
	}
	refuse("unsigned", "not signed", func(w *world) { w.git("tag", "-a", "-m", "x", "v99.0.0-prod"); push(w) })
	refuse("lightweight", "not signed", func(w *world) { w.git("tag", "v99.0.0-prod"); push(w) })
	refuse("unknown key", "not from a key", func(w *world) { sign(w, w.other); push(w) })
	refuse("renamed", "under another name", func(w *world) {
		w.git("push", "-q", "origin", "refs/tags/v1.9.0-prod:refs/tags/v99.0.0-prod")
	})
	refuse("not on the branch", "not on the branch", func(w *world) {
		w.git("checkout", "-q", "-b", "side")
		w.commit(nil)
		sign(w, w.key)
		push(w)
	})
	refuse("changed after signing", "not from a key", func(w *world) {
		sign(w, w.key)
		raw := strings.Replace(w.git("cat-file", "tag", "v99.0.0-prod"), "\nx\n", "\ny\n", 1) + "\n"
		w.write(filepath.Join(w.dir, "raw"), raw, 0o644)
		w.git("update-ref", "refs/tags/v99.0.0-prod", w.git("hash-object", "-t", "tag", "-w", filepath.Join(w.dir, "raw")))
		push(w)
	})

	t.Run("older history", func(t *testing.T) { // merged, signed and higher, but without the running code
		w := live(t)
		w.git("tag", "base")
		w.release("v2.0.0-prod", nil)
		w.ok("run", "prod")
		w.git("checkout", "-q", "--detach", "base")
		w.release("v3.0.0-prod", nil)
		if out := w.fails("run", "prod"); !strings.Contains(out, "not on the branch") && !strings.Contains(out, "does not contain") {
			t.Error("not refused")
		}
		w.is("v2.0.0-prod")
	})
	t.Run("pushed again correctly", func(t *testing.T) {
		w := live(t)
		w.commit(nil)
		w.git("push", "-q", "origin", "main")
		w.git("tag", "-a", "-m", "x", "v2.0.0-prod")
		w.git("push", "-q", "origin", "v2.0.0-prod")
		w.fails("run", "prod")
		w.tag("v2.0.0-prod")
		w.ok("run", "prod")
		w.is("v2.0.0-prod")
	})
	t.Run("missing key list rejects nothing", func(t *testing.T) {
		w := live(t)
		w.release("v2.0.0-prod", nil)
		signers := filepath.Join(w.dir, "allowed_signers")
		good, _ := os.ReadFile(signers)
		w.write(signers, "# empty\n", 0o644)
		w.fails("run", "prod")
		w.write(signers, string(good), 0o666) // anyone could add a key
		w.fails("run", "prod")
		if s := w.status("prod"); len(s.Rejected) != 0 || s.Waiting == nil || s.Waiting.Count != 2 {
			t.Errorf("rejected %+v, waiting %+v", s.Rejected, s.Waiting)
		}
		w.write(signers, string(good), 0o644)
		w.ok("run", "prod")
		w.is("v2.0.0-prod")
	})
}

func TestUnsafeSettingsWarn(t *testing.T) {
	w := newWorld(t, "isolated_check = false\n[environments.prod.trust]\nsigned_tags = false\n")
	for _, out := range []string{w.ok("init", "prod", "--fresh"), w.ok("check"), w.ok("status")} {
		if !strings.Contains(out, "isolated_check is OFF") || !strings.Contains(out, "signed_tags is OFF") {
			t.Error("a warning is missing")
		}
	}
	w.git("tag", "v1.0.0-prod")
	w.git("push", "-q", "origin", "v1.0.0-prod")
	if out := w.ok("run", "prod"); !strings.Contains(out, "WITHOUT being tested") {
		t.Error("the run does not warn")
	}
	w.is("v1.0.0-prod")
	for _, c := range w.calls() {
		if strings.HasPrefix(c, "candidate") {
			t.Error("a candidate was started")
		}
	}
}

func TestDownAndRepaired(t *testing.T) {
	w := newWorld(t, "")
	w.ok("init", "prod", "--fresh")
	w.release("v1.0.0-prod", map[string]string{"deploy": `[ "$DEPLOYER_ACTION" = deploy ] || exit 1`})
	w.ok("run", "prod")
	w.release("v2.0.0-prod", map[string]string{"deploy": `echo broken > "$2/live"; exit 1`})
	w.fails("run", "prod")
	if out := w.ok("status"); !strings.Contains(out, "DOWN since") {
		t.Error("status does not say that live is down")
	}
	w.fails("run", "prod")
	w.write(filepath.Join(w.dir, "live"), "v1.0.0-prod\n", 0o644)
	w.ok("run", "prod")
	if w.status("prod").Down != nil {
		t.Error("still down after the repair")
	}
	w.write(filepath.Join(w.dir, "live"), "broken\n", 0o644)
	w.release("v2.0.1-prod", nil)
	w.ok("run", "prod")
	w.is("v2.0.1-prod")
}

func TestPause(t *testing.T) {
	w := live(t)
	w.release("v2.0.0-prod", nil)
	w.ok("pause", "prod")
	w.ok("run", "prod")
	w.is("v1.9.0-prod")
	w.ok("resume", "prod")
	w.ok("run", "prod")
	w.is("v2.0.0-prod")
}

func TestOldReleasesAreDeleted(t *testing.T) {
	w := newWorld(t, "keep_releases = 2\n")
	t.Cleanup(func() { exec.Command("chmod", "-R", "u+w", w.dir).Run() }) // the read-only folders below
	w.ok("init", "prod", "--fresh")
	for i := 1; i <= 4; i++ {
		w.release(fmt.Sprintf("v%d-prod", i), map[string]string{"build": "mkdir ro; touch ro/x; chmod 500 ro"})
		w.ok("run", "prod")
	}
	dirs, _ := os.ReadDir(filepath.Join(w.dir, "state/prod/releases"))
	if len(dirs) != 2 {
		t.Errorf("%d releases kept, want 2", len(dirs))
	}
	w.ok("rollback", "prod")
	w.is("v3-prod")
}

func TestEnvironmentsAreSeparate(t *testing.T) {
	w := newWorld(t, "[environments.prod]\n[environments.staging]\n")
	w.ok("init", "prod", "--fresh")
	w.ok("init", "staging", "--fresh")
	w.release("v1-prod", nil)
	w.release("v5-staging", map[string]string{"build": "exit 1"})
	w.fails("run", "staging")
	w.ok("run", "prod")
	w.is("v1-prod")
}

func TestTimeout(t *testing.T) {
	w := newWorld(t, "[environments.prod.timeouts]\nbuild = \"300ms\"\n")
	w.ok("init", "prod", "--fresh")
	w.release("v1-prod", map[string]string{"build": "sleep 60 & sleep 60"})
	start := time.Now()
	if out := w.fails("run", "prod"); !strings.Contains(out, "stopped after 300ms") {
		t.Error("the reason does not name the time limit")
	}
	if time.Since(start) > 8*time.Second {
		t.Error("the build was not stopped in time")
	}
}

// outside is a fake heartbeat service and a fake GitHub.
type outside struct {
	sync.Mutex
	seen   []string
	open   map[int]map[string]any
	broken bool
}

func (o *outside) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	o.Lock()
	defer o.Unlock()
	body, _ := io.ReadAll(r.Body)
	if strings.HasPrefix(r.URL.Path, "/ping") {
		o.seen = append(o.seen, strings.TrimPrefix(r.URL.Path, "/ping/uuid"))
		return
	}
	if o.broken || r.Header.Get("Authorization") != "Bearer issue-token" {
		http.Error(rw, "no", http.StatusForbidden)
		return
	}
	var in map[string]any
	json.Unmarshal(body, &in)
	var n int
	switch {
	case r.Method == "GET":
		list := []map[string]any{}
		for i, issue := range o.open {
			if slices.Contains(issue["labels"].([]any), any(r.URL.Query().Get("labels"))) {
				list = append(list, map[string]any{"number": i})
			}
		}
		json.NewEncoder(rw).Encode(list)
	case r.Method == "PATCH":
		fmt.Sscanf(r.URL.Path, "/repos/me/shop/issues/%d", &n)
		delete(o.open, n)
	case strings.HasSuffix(r.URL.Path, "/issues"):
		o.open[len(o.seen)+1000] = in
		o.seen = append(o.seen, "issue: "+in["title"].(string))
	}
}

func TestHeartbeatAndReports(t *testing.T) {
	o := &outside{open: map[int]map[string]any{}}
	srv := httptest.NewServer(o)
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "beat"), []byte(srv.URL+"/ping/uuid\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "token"), []byte("issue-token\n"), 0o600)
	w := newWorld(t, fmt.Sprintf(`
[[environments.prod.heartbeat]]
service = "healthchecks"
url = { file = "%[1]s/beat" }
[environments.prod.github]
issues = true
repo = "me/shop"
token = { file = "%[1]s/token" }
api_url = %[2]q
`, dir, srv.URL))
	take := func() []string {
		o.Lock()
		defer o.Unlock()
		s := o.seen
		o.seen = nil
		return s
	}
	expect := func(want ...string) {
		t.Helper()
		if got := take(); !slices.Equal(got, want) {
			t.Errorf("sent %q, want %q", got, want)
		}
	}
	w.ok("check", "prod")
	w.ok("init", "prod", "--fresh")
	w.release("v1-prod", nil)
	take()
	w.ok("run", "prod")
	expect("/start", "")

	w.release("v2-prod", map[string]string{"build": "echo password-in-log; exit 1"})
	o.broken = true
	w.fails("run", "prod")
	expect("/start", "/fail")
	o.broken = false
	w.ok("run", "prod") // the report is sent later
	expect("/start", "", "issue: [prod] v2-prod failed at build")
	for _, issue := range o.open {
		if strings.Contains(issue["body"].(string), "password-in-log") {
			t.Error("a report contains log lines")
		}
	}
	w.release("v3-prod", nil)
	w.ok("run", "prod")
	if len(o.open) != 0 {
		t.Error("the fixed issue is still open")
	}
	take()

	// A lasting problem: no success ping, and one report, not one per run.
	remote := filepath.Join(w.dir, "remote.git")
	os.Rename(remote, remote+".away")
	for range 4 {
		w.fails("run", "prod")
	}
	expect("/start", "/start", "/start", "issue: [prod] The deployer cannot do its work", "/start")
	os.Rename(remote+".away", remote)
	w.ok("run", "prod")
	if len(o.open) != 0 {
		t.Error("the solved problem is still open")
	}

	os.WriteFile(filepath.Join(dir, "beat"), []byte("http://127.0.0.1:1/ping/uuid\n"), 0o600)
	if out := w.ok("run", "prod"); strings.Contains(out, "uuid") {
		t.Error("the heartbeat address was printed")
	}
}

func TestToolSecretsAreNotPassedOn(t *testing.T) {
	w := newWorld(t, "")
	w.ok("init", "prod", "--fresh")
	w.release("v1-prod", map[string]string{"build": `env > "$2/seen-env"`, "deploy": `env > "$2/seen-env2"`})
	w.ok("run", "prod")
	for _, f := range []string{"seen-env", "seen-env2"} {
		b, err := os.ReadFile(filepath.Join(w.dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "must-not-leak") {
			t.Error("a command received the deployer's own environment")
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"fly"}, {"run"}, {"run", "a", "b"}, {"run", "a", "--fast"}, {"rollback", "a", "--to"}, {"config", "x", "y"}} {
		if code := Main(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit code %d, want 2", args, code)
		}
	}
	if code := Main([]string{"help"}, io.Discard, io.Discard); code != 0 {
		t.Error("help failed")
	}
}
