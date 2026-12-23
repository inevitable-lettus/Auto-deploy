package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inevitable-lettus/auto-deploy/internal/config"
)

func TestExampleIsValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deployer.toml")
	// Also with every optional part switched on.
	full := strings.NewReplacer("# [", "[", "# token", "token", "# service", "service", "# url", "url", "# issues", "issues",
		"# repo", "repo", "# poll", "poll", "# live", "live", "# candidate", "candidate").Replace(Example)
	for _, text := range []string{Example, full} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		e, err := f.Env("prod")
		if err != nil {
			t.Fatal(err)
		}
		if text == full && (len(f.Names()) != 2 || len(e.Heartbeat) != 1 || !e.GitHub.Issues || e.Git.Token == nil) {
			t.Error("the optional parts were not switched on")
		}
	}
}

func TestQuote(t *testing.T) {
	if got := quote(`/a b/100%$x"`); got != `"/a b/100%%$$x\""` {
		t.Error(got)
	}
}
