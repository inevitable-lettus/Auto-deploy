// Package git calls the server's own git program.
package git

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Repo is a local copy of the project's repository, used only by this tool.
type Repo struct {
	Dir    string // a bare repository
	URL    string
	Branch string
	Token  string // for https; empty when none is needed
	SSHKey string
}

// Error is a git command that failed.
type Error struct {
	Args   string
	Code   int // -1 when git did not exit by itself
	Output string
}

func (e *Error) Error() string {
	out := e.Output
	if out == "" {
		out = fmt.Sprintf("exit code %d", e.Code)
	}
	return fmt.Sprintf("git %s: %s", e.Args, out)
}

const networkTimeout = 5 * time.Minute

func (r *Repo) environ() []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if r.Token != "" {
		// In the environment, not in the arguments, because other users can see a process's arguments.
		cred := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + r.Token))
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http."+r.URL+".extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+cred)
	}
	ssh := "ssh -o BatchMode=yes -o ConnectTimeout=20 -o StrictHostKeyChecking=accept-new"
	if r.SSHKey != "" {
		ssh += " -o IdentitiesOnly=yes -i '" + strings.ReplaceAll(r.SSHKey, "'", `'\''`) + "'"
	}
	return append(env, "GIT_SSH_COMMAND="+ssh)
}

func (r *Repo) hide(s string) string {
	if r.Token != "" {
		s = strings.ReplaceAll(s, r.Token, "[hidden]")
	}
	return s
}

func (r *Repo) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = r.environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // Ctrl-C goes to this tool only
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if err == nil {
		return out.String(), nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("git %s: %w", args[0], context.Cause(ctx))
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return "", fmt.Errorf("git: %w", err)
	}
	name := args[0]
	for i := 0; i < len(args); i++ { // skip "-C dir" and "-c key=value"
		if args[i] == "-C" || args[i] == "-c" || args[i] == "--git-dir" {
			i++
			continue
		}
		name = args[i]
		break
	}
	return out.String(), &Error{Args: name, Code: exit.ExitCode(), Output: r.hide(strings.TrimSpace(errOut.String()))}
}

func (r *Repo) local(ctx context.Context, args ...string) (string, error) {
	return r.run(ctx, append([]string{"--git-dir", r.Dir}, args...)...)
}

// RemoteTags asks the server for every tag and the object it points to. It downloads nothing.
func (r *Repo) RemoteTags(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, networkTimeout, errors.New("timed out"))
	defer cancel()
	head := "refs/heads/" + r.Branch
	out, err := r.run(ctx, "ls-remote", "--", r.URL, head, "refs/tags/*")
	if err != nil {
		return nil, err
	}
	tags, hasBranch := map[string]string{}, false
	for line := range strings.Lines(out) {
		object, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		if ref == head {
			hasBranch = true
		}
		if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok && !strings.HasSuffix(tag, "^{}") {
			tags[tag] = object
		}
	}
	if !hasBranch {
		return nil, fmt.Errorf("the repository has no branch %q", r.Branch)
	}
	return tags, nil
}

// Fetch downloads the branch and the named tags.
func (r *Repo) Fetch(ctx context.Context, tags ...string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, 6*networkTimeout, errors.New("timed out"))
	defer cancel()
	if _, err := os.Stat(filepath.Join(r.Dir, "HEAD")); err != nil {
		if _, err := r.run(ctx, "init", "--quiet", "--bare", "--template=", r.Dir); err != nil {
			return err
		}
	}
	// A run killed inside git can leave a lock file that stops every later fetch. The environment's own
	// lock is held here, so nothing else is using this repository.
	filepath.WalkDir(r.Dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".lock") {
			os.Remove(p)
		}
		return nil
	})
	args := []string{"fetch", "--quiet", "--force", "--no-tags", "--", r.URL,
		"+refs/heads/" + r.Branch + ":refs/heads/" + r.Branch}
	for _, t := range tags {
		args = append(args, "+refs/tags/"+t+":refs/tags/"+t)
	}
	_, err := r.local(ctx, args...)
	return err
}

// Tag is a fetched tag.
type Tag struct {
	Name      string
	Object    string
	Commit    string
	Annotated bool
	// InnerName is the name written inside an annotated tag, which its signature covers.
	InnerName string
	// SSHSigned only says that a signature is present, not that it is good.
	SSHSigned bool
}

// ReadTag reads a fetched tag.
func (r *Repo) ReadTag(ctx context.Context, name string) (Tag, error) {
	t := Tag{Name: name}
	out, err := r.local(ctx, "rev-parse", "--verify", "--end-of-options", "refs/tags/"+name)
	if err != nil {
		return t, err
	}
	t.Object = strings.TrimSpace(out)
	kind, err := r.local(ctx, "cat-file", "-t", t.Object)
	if err != nil {
		return t, err
	}
	if strings.TrimSpace(kind) == "commit" {
		t.Commit = t.Object
		return t, nil
	}
	if strings.TrimSpace(kind) != "tag" {
		return t, nil // no commit: the trust checks refuse it
	}
	t.Annotated = true
	body, err := r.local(ctx, "cat-file", "tag", t.Object)
	if err != nil {
		return t, err
	}
	header, message, _ := strings.Cut(body, "\n\n")
	target, isCommit := "", false
	for line := range strings.Lines(header) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch key {
		case "object":
			target = value
		case "type":
			isCommit = value == "commit"
		case "tag":
			t.InnerName = value
		}
	}
	if isCommit {
		t.Commit = target
	}
	t.SSHSigned = strings.Contains(message, "-----BEGIN SSH SIGNATURE-----")
	return t, nil
}

// VerifyTag checks the tag's SSH signature against the server's list of keys. The settings given here
// override any that are in the repository's own config.
func (r *Repo) VerifyTag(ctx context.Context, object, allowedSigners string) error {
	_, err := r.local(ctx, "-c", "gpg.ssh.allowedSignersFile="+allowedSigners, "-c", "gpg.ssh.program=ssh-keygen",
		"-c", "gpg.ssh.revocationFile=", "-c", "gpg.minTrustLevel=fully", "verify-tag", object)
	return err
}

// IsAncestor is true when old is part of new's history. An unknown commit is not.
func (r *Repo) IsAncestor(ctx context.Context, old, new string) (bool, error) {
	for _, c := range []string{old, new} {
		if _, err := r.local(ctx, "cat-file", "-e", c+"^{commit}"); err != nil {
			var ge *Error
			if errors.As(err, &ge) && ge.Code > 0 {
				return false, nil
			}
			return false, err
		}
	}
	_, err := r.local(ctx, "merge-base", "--is-ancestor", old, new)
	var ge *Error
	if errors.As(err, &ge) && ge.Code == 1 {
		return false, nil
	}
	return err == nil, err
}

// OnBranch is true when the commit has been merged into the branch.
func (r *Repo) OnBranch(ctx context.Context, commit string) (bool, error) {
	head, err := r.local(ctx, "rev-parse", "--verify", "refs/heads/"+r.Branch)
	if err != nil {
		return false, err
	}
	return r.IsAncestor(ctx, commit, strings.TrimSpace(head))
}

// Checkout puts a commit in a new folder.
func (r *Repo) Checkout(ctx context.Context, commit, dir string) error {
	if _, err := r.run(ctx, "clone", "--quiet", "--no-checkout", "--template=", "--", r.Dir, dir); err != nil {
		return err
	}
	_, err := r.run(ctx, "-C", dir, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", commit)
	return err
}
