package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const base = `
[defaults]
repo = "https://example.com/shop.git"
tags = "v{version}-{env}"
[defaults.commands]
build = ["make"]
deploy = ["make", "deploy"]
candidate_start = ["make", "start"]
candidate_stop = ["make", "stop"]
[defaults.health]
url = "http://127.0.0.1:{port}/healthz"
[defaults.live]
port = 8080
[defaults.candidate]
port = 8081
`

func load(t *testing.T, extra string) *File {
	t.Helper()
	f, err := parse(base + extra)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLayers(t *testing.T) {
	f := load(t, `
[groups.testing]
poll_every = "2m"
branch = "develop"
[groups.testing.health]
command = ["./check", "{env}"]
[environments.staging]
group = "testing"
branch = "next"
commands = { build = ["other"] }
[environments.qa]
group = "testing"
[environments.prod]
`)
	s, _ := f.Env("staging")
	q, _ := f.Env("qa")
	p, _ := f.Env("prod")
	for _, c := range []struct{ got, want string }{
		{s.Branch, "next"}, {q.Branch, "develop"}, {p.Branch, "main"},
		{s.PollEvery.String(), "2m"}, {p.PollEvery.String(), "15m"},
		{s.Tags, "v{version}-staging"}, {p.Tags, "v{version}-prod"},
		{strings.Join(s.Commands.Build, " "), "other"}, {strings.Join(s.Commands.Deploy, " "), "make deploy"},
		{strings.Join(q.Health.Command, " "), "./check qa"}, {q.Health.URL, ""}, // a command replaces a URL
		{s.Origin["branch"], "environments.staging"}, {q.Origin["branch"], "groups.testing"},
		{p.Origin["branch"], "built-in"}, {p.Origin["tags"], "defaults"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if p.Health.URL == "" || !p.IsolatedCheck || !p.Trust.SignedTags || len(p.Warnings()) != 0 {
		t.Error("prod lost a default")
	}
}

func TestRefused(t *testing.T) {
	for name, c := range map[string]struct{ extra, want string }{
		"typing mistake":          {"[environments.prod]\nbrnch = \"x\"", `environments.prod: unknown setting "brnch"`},
		"mistake in unused group": {"[groups.x.trust]\nsigned = true\n[environments.prod]", `groups.x: unknown setting "trust.signed"`},
		"unknown group":           {"[environments.prod]\ngroup = \"x\"", `group "x" is not defined`},
		"unknown top setting":     {"[environments.prod]\n[extra]\na = 1", `unknown setting "extra"`},
		"no environments":         {"", "no environments"},
		"secret in the file":      {"[environments.prod.git]\ntoken = \"abc\"", "must not be written in this file"},
		"token in the address":    {"[environments.prod]\nrepo = \"https://u:p@example.com/x\"", "user name or password"},
		"same ports":              {"[environments.prod]\ncandidate = { port = 8080 }", "candidate needs its own"},
		"same env file":           {"[environments.prod]\nlive = { env_file = \"/a\" }\ncandidate = { env_file = \"/x/../a\" }", "must not get live settings"},
		"health tests live":       {"[environments.prod.health]\nurl = \"http://localhost/\"", "must contain {port}"},
		"no candidate commands":   {"[environments.prod.commands]\ncandidate_stop = []", "isolated_check = false"},
		"bad duration":            {"[environments.prod]\npoll_every = \"often\"", "not a duration"},
		"number as duration":      {"[environments.prod]\npoll_every = 15", "poll_every"},
		"bad service":             {"[environments.prod]\nheartbeat = [{ service = \"pager\" }]", "not known"},
		"bad name":                {"[environments.\"../x\"]", "environment name"},
		"issues without token":    {"[environments.prod.github]\nissues = true\nrepo = \"a/b\"", "github.token"},
		"tag without version":     {"[environments.prod]\ntags = \"release\"", "exactly once"},
	} {
		_, err := parse(base + c.extra)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}

func TestIsolatedCheckCanBeTurnedOff(t *testing.T) {
	f := load(t, "[environments.prod]\nisolated_check = false\ncommands = { candidate_start = [], candidate_stop = [] }\nhealth = { url = \"http://localhost/\" }")
	e, _ := f.Env("prod")
	if w := e.Warnings(); len(w) != 1 || !strings.Contains(w[0], "WITHOUT being tested") {
		t.Errorf("warnings: %q", w)
	}
}

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x")
	write := func(text string, mode os.FileMode) {
		os.WriteFile(path, []byte(text), 0o600)
		os.Chmod(path, mode)
	}
	s := Secret{File: path}
	write("hush\n", 0o640)
	if v, err := s.Read(context.Background()); v != "hush" || err != nil {
		t.Errorf("got %q, %v", v, err)
	}
	write("hush\n", 0o644)
	if _, err := s.Read(context.Background()); err == nil || strings.Contains(err.Error(), "hush") {
		t.Errorf("a secret that everyone can read: %v", err)
	}
	c := Secret{Command: []string{"echo", "from-command"}}
	if v, err := c.Read(context.Background()); v != "from-command" || err != nil {
		t.Errorf("got %q, %v", v, err)
	}

	write("# note\nA=1\nexport B=\"two words\"\nC=a=b # kept\n\nD=\n", 0o600)
	vars, err := ReadEnvFile(path)
	if got := strings.Join(vars, "|"); err != nil || got != "A=1|B=two words|C=a=b # kept|D=" {
		t.Errorf("got %q, %v", got, err)
	}
	write("A=1\nsecret text\n", 0o600)
	if _, err := ReadEnvFile(path); err == nil || strings.Contains(err.Error(), "secret text") {
		t.Errorf("a bad line: %v", err)
	}

	write("", 0o644)
	if err := CheckTrusted(path); err != nil {
		t.Error(err)
	}
	os.Chmod(dir, 0o777) // anyone could replace the file
	if CheckTrusted(path) == nil {
		t.Error("a file in a folder that everyone can change was trusted")
	}
}
