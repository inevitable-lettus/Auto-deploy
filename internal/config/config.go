// Package config loads the server's one settings file. Settings come in layers: built-in values,
// [defaults], the environment's [groups.<name>] and [environments.<name>]. The most specific wins.
package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/version"
)

// builtin holds the value of every setting that has one before the file is read.
const builtin = `
branch = "main"
poll_every = "15m"
isolated_check = true
keep_releases = 3
min_free_gb = 2

[trust]
signed_tags = true
allowed_signers = "` + brand.ConfigDir + `/allowed_signers"

[health]
timeout = "60s"
interval = "2s"
passes_needed = 3

[timeouts]
build = "30m"
candidate = "5m"
deploy = "15m"
hook = "10m"
`

// File is the whole settings file.
type File struct {
	Path     string
	User     string // the system user that runs releases
	StateDir string
	envs     map[string]*Env
}

// Env is the final settings of one environment.
type Env struct {
	Name          string            `toml:"-"`
	Origin        map[string]string `toml:"-"` // setting -> the layer it came from
	Values        map[string]any    `toml:"-"` // setting -> its final value, for "config show"
	Pattern       version.Pattern   `toml:"-"`
	StateDir      string            `toml:"-"`
	Group         string            `toml:"group"`
	Repo          string            `toml:"repo"`
	Branch        string            `toml:"branch"`
	Tags          string            `toml:"tags"`
	PollEvery     Duration          `toml:"poll_every"`
	IsolatedCheck bool              `toml:"isolated_check"`
	KeepReleases  int               `toml:"keep_releases"`
	MinFreeGB     int               `toml:"min_free_gb"`
	Trust         Trust             `toml:"trust"`
	Git           Git               `toml:"git"`
	Commands      Commands          `toml:"commands"`
	Health        Health            `toml:"health"`
	Timeouts      Timeouts          `toml:"timeouts"`
	Live          Target            `toml:"live"`
	Candidate     Target            `toml:"candidate"`
	Heartbeat     []Heartbeat       `toml:"heartbeat"`
	GitHub        GitHub            `toml:"github"`
}

type Trust struct {
	SignedTags     bool   `toml:"signed_tags"`
	AllowedSigners string `toml:"allowed_signers"`
}

// Git says how to fetch a private repository.
type Git struct {
	Token  *Secret `toml:"token"`
	SSHKey string  `toml:"ssh_key"`
}

type Commands struct {
	Build           []string `toml:"build"`
	CandidateStart  []string `toml:"candidate_start"`
	CandidateStop   []string `toml:"candidate_stop"`
	Deploy          []string `toml:"deploy"`
	BeforeBuild     []string `toml:"before_build"`
	AfterBuild      []string `toml:"after_build"`
	BeforeCandidate []string `toml:"before_candidate"`
	AfterCandidate  []string `toml:"after_candidate"`
	BeforeDeploy    []string `toml:"before_deploy"`
	AfterDeploy     []string `toml:"after_deploy"`
	BeforeRollback  []string `toml:"before_rollback"`
	AfterRollback   []string `toml:"after_rollback"`
}

type Health struct {
	URL          string   `toml:"url"`
	Host         string   `toml:"host"`
	Command      []string `toml:"command"`
	Timeout      Duration `toml:"timeout"`
	Interval     Duration `toml:"interval"`
	PassesNeeded int      `toml:"passes_needed"`
}

type Timeouts struct {
	Build     Duration `toml:"build"`
	Candidate Duration `toml:"candidate"`
	Deploy    Duration `toml:"deploy"`
	Hook      Duration `toml:"hook"`
}

// Target is one copy of the app: the live one, or the candidate under test.
type Target struct {
	Port    int    `toml:"port"`
	EnvFile string `toml:"env_file"`
}

// Heartbeat is one outside service that raises an alert when the pings stop.
type Heartbeat struct {
	Service string  `toml:"service"`
	URL     *Secret `toml:"url"`     // the presets
	Success *Secret `toml:"success"` // service = "custom"
	Start   *Secret `toml:"start"`
	Fail    *Secret `toml:"fail"`
}

type GitHub struct {
	Issues bool    `toml:"issues"`
	Repo   string  `toml:"repo"`
	Token  *Secret `toml:"token"`
	APIURL string  `toml:"api_url"`
}

// Duration is written as "90s", "15m" or "2h".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil || v <= 0 {
		return fmt.Errorf("%q is not a duration such as \"90s\" or \"15m\"", b)
	}
	d.Duration = v
	return nil
}

// String leaves out the zeros that time.Duration adds: "15m", not "15m0s".
func (d Duration) String() string {
	s := d.Duration.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

type rawFile struct {
	User         string                    `toml:"user"`
	StateDir     string                    `toml:"state_dir"`
	Defaults     map[string]any            `toml:"defaults"`
	Groups       map[string]map[string]any `toml:"groups"`
	Environments map[string]map[string]any `toml:"environments"`
}

var nameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,30}$`)

// Load reads and validates the file. The error lists every problem found, not only the first.
func Load(path string) (*File, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := CheckTrusted(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s does not exist; run \"%s init\" to create it", path, brand.Name)
		}
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s:\n%w", path, err)
	}
	f.Path = path
	return f, nil
}

func parse(data string) (*File, error) {
	var raw rawFile
	_, err := toml.Decode(data, &raw)
	if err != nil {
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return nil, errors.New(pe.ErrorWithPosition())
		}
		return nil, err
	}
	var errs []error
	var top map[string]any
	if _, err := toml.Decode(data, &top); err != nil {
		return nil, err
	}
	known := []string{"user", "state_dir", "defaults", "groups", "environments"}
	for _, k := range slices.Sorted(maps.Keys(top)) {
		if slices.Contains(known, k) {
			continue
		}
		errs = append(errs, fmt.Errorf("unknown setting %q; put settings under [defaults], [groups.<name>] or [environments.<name>]", k))
	}
	f := &File{User: raw.User, StateDir: raw.StateDir, envs: map[string]*Env{}}
	if f.User == "" {
		f.User = brand.Name
	}
	if f.StateDir == "" {
		f.StateDir = brand.StateDir
	}
	if !filepath.IsAbs(f.StateDir) {
		errs = append(errs, fmt.Errorf("state_dir %q must be a full path", f.StateDir))
	}

	// Each layer is checked by itself first, so that a typing mistake is reported where it was made,
	// even in a group that nothing uses.
	checkLayer := func(name string, m map[string]any, isEnv bool) {
		if _, has := m["group"]; has && !isEnv {
			errs = append(errs, fmt.Errorf("%s.group: only an environment can belong to a group", name))
		}
		if _, err := decodeEnv(m); err != nil {
			errs = append(errs, prefixErr(name, err))
		}
	}
	checkLayer("defaults", raw.Defaults, false)
	for _, g := range slices.Sorted(maps.Keys(raw.Groups)) {
		checkLayer("groups."+g, raw.Groups[g], false)
	}
	if len(raw.Environments) == 0 {
		errs = append(errs, errors.New("no environments: add at least one, such as [environments.prod]"))
	}
	for _, name := range slices.Sorted(maps.Keys(raw.Environments)) {
		if !nameRule.MatchString(name) {
			errs = append(errs, fmt.Errorf("environment name %q: use lower case letters, digits, - and _, at most 31", name))
		}
		checkLayer("environments."+name, raw.Environments[name], true)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	for _, name := range slices.Sorted(maps.Keys(raw.Environments)) {
		e, err := buildEnv(name, raw)
		if err != nil {
			errs = append(errs, prefixErr("environments."+name, err))
			continue
		}
		e.StateDir = filepath.Join(f.StateDir, name)
		f.envs[name] = e
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return f, nil
}

func prefixErr(prefix string, err error) error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, prefixErr(prefix, e))
		}
		return errors.Join(out...)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// decodeEnv turns one layer, or the merged settings, into an Env and refuses unknown settings.
func decodeEnv(m map[string]any) (*Env, error) {
	var b strings.Builder
	if err := toml.NewEncoder(&b).Encode(m); err != nil {
		return nil, err
	}
	e := &Env{}
	md, err := toml.Decode(b.String(), e)
	if err != nil {
		var pe toml.ParseError
		if errors.As(err, &pe) { // the line number would be in our own re-encoded text
			if pe.LastKey != "" {
				return nil, fmt.Errorf("%s: %s", pe.LastKey, pe.Message)
			}
			return nil, errors.New(pe.Message)
		}
		return nil, errors.New(strings.TrimPrefix(err.Error(), "toml: "))
	}
	var errs []error
	for _, k := range md.Undecoded() {
		errs = append(errs, fmt.Errorf("unknown setting %q", k))
	}
	return e, errors.Join(errs...)
}

func buildEnv(name string, raw rawFile) (*Env, error) {
	var base map[string]any
	if _, err := toml.Decode(builtin, &base); err != nil {
		return nil, err
	}
	merged, origin := map[string]any{}, map[string]string{}
	mergeInto(merged, base, "", "built-in", origin)
	mergeInto(merged, raw.Defaults, "", "defaults", origin)
	own := raw.Environments[name]
	if g, ok := own["group"].(string); ok && g != "" {
		group, found := raw.Groups[g]
		if !found {
			return nil, fmt.Errorf("group %q is not defined; add [groups.%s]", g, g)
		}
		mergeInto(merged, group, "", "groups."+g, origin)
	}
	mergeInto(merged, own, "", "environments."+name, origin)
	merged = expandEnv(merged, name).(map[string]any)

	e, err := decodeEnv(merged)
	if err != nil {
		return nil, err
	}
	e.Name, e.Origin, e.Values = name, origin, map[string]any{}
	flatten(merged, "", e.Values)
	return e, e.validate()
}

// atomic tables hold one choice among several forms, so a layer replaces them whole.
var atomic = map[string]bool{"git.token": true, "github.token": true}

func mergeInto(dst, src map[string]any, prefix, layer string, origin map[string]string) {
	if prefix == "health." { // url and command are two forms of the same choice
		for a, b := range map[string]string{"url": "command", "command": "url"} {
			_, hasA := src[a]
			_, hasB := src[b]
			if hasA && !hasB {
				delete(dst, b)
				delete(origin, prefix+b)
			}
		}
	}
	for k, v := range src {
		path := prefix + k
		if table, ok := v.(map[string]any); ok && !atomic[path] {
			sub, ok := dst[k].(map[string]any)
			if !ok {
				sub = map[string]any{}
				dst[k] = sub
			}
			mergeInto(sub, table, path+".", layer, origin)
			continue
		}
		dst[k] = v
		origin[path] = layer
	}
}

func flatten(m map[string]any, prefix string, out map[string]any) {
	for k, v := range m {
		if t, ok := v.(map[string]any); ok && !atomic[prefix+k] {
			flatten(t, prefix+k+".", out)
			continue
		}
		out[prefix+k] = v
	}
}

// expandEnv replaces {env} in every text value, so one default can serve all environments.
func expandEnv(v any, env string) any {
	switch t := v.(type) {
	case string:
		return strings.ReplaceAll(t, "{env}", env)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = expandEnv(x, env)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = expandEnv(x, env)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, x := range t {
			out[i] = expandEnv(x, env).(map[string]any)
		}
		return out
	}
	return v
}

func (e *Env) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	switch {
	case e.Repo == "":
		bad("repo is required")
	case strings.HasPrefix(e.Repo, "-"):
		bad("repo %q is not a git address", e.Repo)
	default:
		if u, err := url.Parse(e.Repo); err == nil && u.User != nil {
			if _, has := u.User.Password(); has || strings.HasPrefix(u.Scheme, "http") {
				bad("repo must not contain a user name or password; use git.token")
			}
		}
	}
	if e.Branch == "" || strings.HasPrefix(e.Branch, "-") || strings.ContainsAny(e.Branch, " *?[\\^~:") {
		bad("branch %q is not a branch name", e.Branch)
	}
	if e.Tags == "" {
		bad("tags is required, such as \"v{version}-%s\"", e.Name)
	} else if p, err := version.ParsePattern(e.Tags); err != nil {
		errs = append(errs, err)
	} else {
		e.Pattern = p
	}
	if e.KeepReleases < 2 {
		bad("keep_releases must be at least 2: the running release and one to restore")
	}
	if e.MinFreeGB < 0 {
		bad("min_free_gb cannot be negative")
	}

	need := func(cmd []string, name string) {
		if len(cmd) == 0 {
			bad("commands.%s is required", name)
		}
	}
	need(e.Commands.Build, "build")
	need(e.Commands.Deploy, "deploy")
	if e.IsolatedCheck && (len(e.Commands.CandidateStart) == 0 || len(e.Commands.CandidateStop) == 0) {
		bad("commands.candidate_start and commands.candidate_stop are required, because every release is tested in a " +
			"second copy before it goes live. If this project cannot run two copies, set isolated_check = false")
	}
	for name, v := range e.Values {
		if list, ok := v.([]any); ok && strings.HasPrefix(name, "commands.") && len(list) > 0 && list[0] == "" {
			bad("%s starts with an empty text", name)
		}
	}

	usesPort := strings.Contains(e.Health.URL, "{port}")
	switch {
	case e.Health.URL == "" && len(e.Health.Command) == 0:
		bad("health.url or health.command is required")
	case e.Health.URL != "" && len(e.Health.Command) > 0:
		bad("set health.url or health.command, not both")
	case e.Health.URL != "":
		u, err := url.Parse(strings.ReplaceAll(e.Health.URL, "{port}", "1"))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("health.url %q is not an http or https address", e.Health.URL)
		}
		if e.IsolatedCheck && !usesPort {
			bad("health.url must contain {port}; otherwise the isolated check would test the live version")
		}
	}
	if e.Health.PassesNeeded < 1 {
		bad("health.passes_needed must be at least 1")
	}
	for name, port := range map[string]int{"live.port": e.Live.Port, "candidate.port": e.Candidate.Port} {
		if port < 0 || port > 65535 {
			bad("%s %d is not a port", name, port)
		}
	}
	if usesPort && e.Live.Port == 0 {
		bad("live.port is required, because health.url uses {port}")
	}
	if e.IsolatedCheck {
		if usesPort && e.Candidate.Port == 0 {
			bad("candidate.port is required, because health.url uses {port}")
		}
		if e.Live.Port != 0 && e.Live.Port == e.Candidate.Port {
			bad("live.port and candidate.port are both %d; the candidate needs its own", e.Live.Port)
		}
		if e.Live.EnvFile != "" && sameFile(e.Live.EnvFile, e.Candidate.EnvFile) {
			bad("live.env_file and candidate.env_file are the same file; the candidate must not get live settings")
		}
	}
	for name, p := range map[string]string{"live.env_file": e.Live.EnvFile, "candidate.env_file": e.Candidate.EnvFile,
		"git.ssh_key": e.Git.SSHKey, "trust.allowed_signers": e.Trust.AllowedSigners} {
		if p != "" && !filepath.IsAbs(p) {
			bad("%s %q must be a full path", name, p)
		}
	}
	if e.Trust.SignedTags && e.Trust.AllowedSigners == "" {
		bad("trust.allowed_signers is required while trust.signed_tags is on")
	}
	if e.Git.Token != nil && !strings.HasPrefix(e.Repo, "https://") {
		bad("git.token only works with an https:// repo")
	}

	for i, h := range e.Heartbeat {
		switch h.Service {
		case "healthchecks", "betterstack":
			if h.URL == nil || h.Success != nil || h.Start != nil || h.Fail != nil {
				bad("heartbeat %d: service %q takes only url", i+1, h.Service)
			}
		case "custom":
			if h.Success == nil || h.URL != nil {
				bad("heartbeat %d: service \"custom\" takes success, and optionally start and fail", i+1)
			}
		default:
			bad("heartbeat %d: service %q is not known; use healthchecks, betterstack or custom", i+1, h.Service)
		}
	}
	if e.GitHub.Issues && (e.GitHub.Token == nil || !regexp.MustCompile(`^[\w.-]+/[\w.-]+$`).MatchString(e.GitHub.Repo)) {
		bad("github.issues needs github.repo (\"owner/name\") and github.token")
	}
	return errors.Join(errs...)
}

func sameFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// Env returns one environment's settings.
func (f *File) Env(name string) (*Env, error) {
	if e, ok := f.envs[name]; ok {
		return e, nil
	}
	return nil, fmt.Errorf("no environment %q in %s; it has: %s", name, f.Path, strings.Join(f.Names(), ", "))
}

// Names lists the environments in order.
func (f *File) Names() []string { return slices.Sorted(maps.Keys(f.envs)) }

// Warnings lists the safety features that this environment has turned off.
func (e *Env) Warnings() []string {
	var out []string
	if !e.IsolatedCheck {
		out = append(out, "isolated_check is OFF. New releases go live WITHOUT being tested first. A broken release stays "+
			"live until the check after the switch fails and the previous one is restored. Turn this on if the project "+
			"can run a second copy.")
	}
	if !e.Trust.SignedTags {
		out = append(out, "trust.signed_tags is OFF. Anyone who can push to the repository can run code on this server.")
	}
	return out
}
