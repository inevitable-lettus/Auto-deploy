package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Secret says where a secret is kept. The settings file never holds the secret itself.
type Secret struct {
	File    string
	Env     string
	Command []string
}

func (s *Secret) UnmarshalTOML(v any) error {
	forms := `{ file = "/path" }, { env = "NAME" } or { command = ["program", "argument"] }`
	m, ok := v.(map[string]any)
	if !ok {
		return errors.New("a secret must not be written in this file; point to it with " + forms)
	}
	if len(m) != 1 {
		return errors.New("a secret takes exactly one of " + forms)
	}
	for k, x := range m {
		switch k {
		case "file":
			s.File, _ = x.(string)
			ok = filepath.IsAbs(s.File)
		case "env":
			s.Env, _ = x.(string)
			ok = s.Env != ""
		case "command":
			list, _ := x.([]any)
			for _, a := range list {
				arg, isText := a.(string)
				if !isText {
					return errors.New("a secret's command must be a list of texts")
				}
				s.Command = append(s.Command, arg)
			}
			ok = len(s.Command) > 0 && s.Command[0] != ""
		default:
			ok = false
		}
	}
	if !ok {
		return errors.New("a secret must be " + forms)
	}
	return nil
}

// Read fetches the secret. Its errors never contain the value.
func (s *Secret) Read(ctx context.Context) (string, error) {
	var out string
	switch {
	case s.File != "":
		if err := CheckPrivate(s.File); err != nil {
			return "", err
		}
		b, err := os.ReadFile(s.File)
		if err != nil {
			return "", err
		}
		out = string(b)
	case s.Env != "":
		out = os.Getenv(s.Env)
	default:
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		b, err := exec.CommandContext(ctx, s.Command[0], s.Command[1:]...).Output()
		if err != nil {
			return "", fmt.Errorf("secret command %s: %w", s.Command[0], err)
		}
		out = string(b)
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "", fmt.Errorf("secret from %s is empty", s.from())
	}
	if strings.ContainsAny(out, "\r\n") {
		return "", fmt.Errorf("secret from %s has more than one line", s.from())
	}
	return out, nil
}

func (s *Secret) from() string {
	switch {
	case s.File != "":
		return s.File
	case s.Env != "":
		return "variable " + s.Env
	}
	return "command " + s.Command[0]
}

// CheckPrivate refuses a file that other users can read, or that its group can change.
func CheckPrivate(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", path)
	}
	if st.Mode().Perm()&0o027 != 0 {
		return fmt.Errorf("%s can be read by other users (mode %04o); run: chmod 640 %s", path, st.Mode().Perm(), path)
	}
	return nil
}

// CheckTrusted refuses a file that anyone but root and the current user could change. It looks at the
// folders above it too, because whoever can write to a folder can replace the files in it.
func CheckTrusted(path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	for p := real; ; p = filepath.Dir(p) {
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		uid := st.Sys().(*syscall.Stat_t).Uid
		if uid != 0 && int(uid) != os.Geteuid() {
			return fmt.Errorf("%s belongs to another user; %s must belong to root", p, path)
		}
		if st.Mode().Perm()&0o022 != 0 && st.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("other users can change %s (mode %04o), so %s cannot be trusted; run: chmod go-w %s",
				p, st.Mode().Perm(), path, p)
		}
		if p == "/" {
			return nil
		}
	}
}

// OwnedByRoot is false when a release, which runs as this tool's user, could change the file.
func OwnedByRoot(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Sys().(*syscall.Stat_t).Uid == 0
}

// ReadEnvFile reads NAME=value lines. Values are taken as they are: no variables are expanded. One pair
// of matching quotes around a value is removed.
func ReadEnvFile(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	if err := CheckPrivate(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, line := range bytes.Split(data, []byte("\n")) {
		text := strings.TrimSpace(string(line))
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(text, "export "), "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" || strings.ContainsAny(name, " \t\"'") {
			return nil, fmt.Errorf("%s line %d is not NAME=value", path, i+1) // never print the line
		}
		value = strings.TrimSpace(value)
		if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
			value = value[1 : n-1]
		}
		out = append(out, name+"="+value)
	}
	return out, nil
}
