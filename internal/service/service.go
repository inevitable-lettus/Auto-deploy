// Package service prepares the server: the system user, the folders and the systemd timers.
package service

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/config"
)

const unitDir = "/etc/systemd/system"

//go:embed example.toml
var Example string

func unit(env, kind string) string { return brand.Name + "-" + env + "." + kind }

// units returns the service and the timer of one environment.
func units(f *config.File, e *config.Env, program string) map[string]string {
	return map[string]string{
		unit(e.Name, "service"): fmt.Sprintf(`# Written by "%[1]s enable %[2]s". Changes are lost when it runs again.
[Unit]
Description=Look for a new %[2]s release and deploy it
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
User=%[3]s
ExecStart=%[4]s run %[2]s --config %[5]s
# Every step has its own time limit in the settings file.
TimeoutStartSec=infinity
TimeoutStopSec=30s
`, brand.Name, e.Name, f.User, quote(program), quote(f.Path)),
		unit(e.Name, "timer"): fmt.Sprintf(`# Written by "%[1]s enable %[2]s". Changes are lost when it runs again.
[Unit]
Description=Look for new %[2]s releases every %[3]s

[Timer]
OnActiveSec=30s
OnUnitInactiveSec=%[4]ds
AccuracySec=5s

[Install]
WantedBy=timers.target
`, brand.Name, e.Name, e.PollEvery, int(e.PollEvery.Seconds())),
	}
}

// quote protects a path inside a systemd command line.
func quote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(s)
	return `"` + s + `"`
}

// Enabled is true when this server deploys the environment.
func Enabled(env string) bool {
	_, err := os.Stat(filepath.Join(unitDir, unit(env, "timer")))
	return err == nil
}

// Outdated is true when the settings changed in a way that needs "enable" again.
func Outdated(f *config.File, e *config.Env) bool {
	b, err := os.ReadFile(filepath.Join(unitDir, unit(e.Name, "timer")))
	return err == nil && string(b) != units(f, e, "")[unit(e.Name, "timer")]
}

// Enable installs and starts the environment's timer.
func Enable(f *config.File, e *config.Env) error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if program, err = filepath.EvalSymlinks(program); err != nil {
		return err
	}
	// The timer runs this file with access to live, so nobody else may be able to replace it.
	if err := config.CheckTrusted(program); err != nil {
		return fmt.Errorf("install %s in /usr/local/bin first: %w", brand.Name, err)
	}
	for name, text := range units(f, e, program) {
		if err := os.WriteFile(filepath.Join(unitDir, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	if err := systemctl("enable", unit(e.Name, "timer")); err != nil {
		return err
	}
	return systemctl("restart", unit(e.Name, "timer")) // also picks up a changed poll_every
}

// Disable removes the timer. A run that is in progress finishes.
func Disable(env string) error {
	if !Enabled(env) {
		return fmt.Errorf("%s is not enabled on this server", env)
	}
	if err := systemctl("disable", "--now", unit(env, "timer")); err != nil {
		return err
	}
	for _, kind := range []string{"timer", "service"} {
		if err := os.Remove(filepath.Join(unitDir, unit(env, kind))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return systemctl("daemon-reload")
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Setup creates the user, the folders and an example settings file. It never changes a file that exists.
func Setup(say func(string, ...any)) error {
	u, err := user.Lookup(brand.Name)
	if err != nil {
		out, err := exec.Command("useradd", "--system", "--user-group", "--home-dir", brand.StateDir,
			"--shell", "/usr/sbin/nologin", brand.Name).CombinedOutput()
		if err != nil {
			return fmt.Errorf("useradd: %w: %s", err, strings.TrimSpace(string(out)))
		}
		say("created the user %s", brand.Name)
		if u, err = user.Lookup(brand.Name); err != nil {
			return err
		}
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)

	for _, d := range []struct {
		path string
		mode os.FileMode
		uid  int
		gid  int
	}{
		{brand.ConfigDir, 0o755, 0, 0},
		// The group can read these but not change them: releases run as this user.
		{brand.ConfigDir + "/secrets", 0o750, 0, gid},
		{brand.ConfigDir + "/env", 0o750, 0, gid},
		{brand.StateDir, 0o750, uid, gid},
	} {
		if _, err := os.Stat(d.path); err == nil {
			continue
		}
		if err := os.Mkdir(d.path, d.mode); err != nil {
			return err
		}
		if err := errors.Join(os.Chown(d.path, d.uid, d.gid), os.Chmod(d.path, d.mode)); err != nil {
			return err
		}
		say("created %s", d.path)
	}
	for path, text := range map[string]string{
		brand.ConfigFile: Example,
		brand.ConfigDir + "/allowed_signers": "# The SSH keys that may sign releases, one per line, such as:\n" +
			"# you@example.com namespaces=\"git\" ssh-ed25519 AAAA...\n",
	} {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			say("kept %s as it is", path)
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.WriteString(text)
		if err = errors.Join(err, f.Chmod(0o644), f.Close()); err != nil {
			return err
		}
		say("created %s", path)
	}
	return nil
}
