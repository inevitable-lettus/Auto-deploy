// Package state keeps what the tool remembers about one environment, in that environment's own folder.
package state

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/version"
)

// Release is one version of the project.
type Release struct {
	Tag     string    `json:"tag"`
	Version string    `json:"version"`
	Object  string    `json:"object"` // the tag object, or the commit for a tag without one
	Commit  string    `json:"commit"`
	Dir     string    `json:"dir"`
	Built   bool      `json:"built"` // false for a release recorded with "adopt" and never built here
	LiveAt  time.Time `json:"live_at,omitzero"`
}

// Rejection stops one exact tag object from being tried again.
type Rejection struct {
	Tag    string    `json:"tag"`
	Object string    `json:"object"`
	Stage  string    `json:"stage"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// The stages of an attempt. What the next run does after a crash depends on the stage.
const (
	StageTrust     = "trust checks"
	StageBuild     = "build"
	StageCandidate = "isolated check"
	StagePrepare   = "before_deploy"
	StageSwitch    = "switch"
	StageLiveCheck = "live check"
	StageRestore   = "restore"
)

// Attempt is the work in progress. If one is left over, the last run was cut short.
type Attempt struct {
	Release   Release   `json:"release"`
	Rollback  bool      `json:"rollback,omitempty"` // Release is the version being restored by hand
	Retry     bool      `json:"retry,omitempty"`    // allowed by "retry"
	Stage     string    `json:"stage"`
	Reason    string    `json:"reason,omitempty"` // why the previous version is being restored
	Log       string    `json:"log,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// Problem is a condition that lasts longer than one run.
type Problem struct {
	Reason   string    `json:"reason"`
	Since    time.Time `json:"since"`
	Count    int       `json:"count,omitempty"`
	Reported bool      `json:"reported,omitempty"`
}

// State is everything remembered about one environment.
type State struct {
	Format   int         `json:"format"`
	Running  *Release    `json:"running,omitempty"`
	Previous []Release   `json:"previous,omitempty"` // newest first
	Highest  string      `json:"highest,omitempty"`  // highest version ever switched live; never goes down
	Rejected []Rejection `json:"rejected,omitempty"`
	Attempt  *Attempt    `json:"attempt,omitempty"`
	CutShort string      `json:"cut_short,omitempty"` // tag object whose build or isolated check was interrupted once
	Retry    string      `json:"retry,omitempty"`     // tag allowed one more attempt
	Down     *Problem    `json:"down,omitempty"`      // live failed its check and could not be restored
	Waiting  *Problem    `json:"waiting,omitempty"`   // the last run could not do its work
}

const format = 1

// ErrMissing means that this environment was never set up, or that its state was lost.
var ErrMissing = errors.New("no state")

// Rejection returns the rejection of this exact tag object, if there is one.
func (s *State) Rejection(tag, object string) *Rejection {
	for i, r := range s.Rejected {
		if r.Tag == tag && r.Object == object {
			return &s.Rejected[i]
		}
	}
	return nil
}

const keepRejected = 500

// Reject records a rejection, replacing an older one of the same tag object.
func (s *State) Reject(r Rejection) {
	s.Unreject(r.Tag, r.Object)
	s.Rejected = append(s.Rejected, r)
	if n := len(s.Rejected); n > keepRejected {
		s.Rejected = s.Rejected[n-keepRejected:]
	}
}

// Unreject forgets the rejections of a tag. An empty object means every object with that name.
func (s *State) Unreject(tag, object string) {
	var kept []Rejection
	for _, x := range s.Rejected {
		if x.Tag != tag || (object != "" && x.Object != object) {
			kept = append(kept, x)
		}
	}
	s.Rejected = kept
}

// RaiseHighest records that a version is about to be switched live.
func (s *State) RaiseHighest(v version.Version) error {
	if s.Highest != "" {
		h, err := version.Parse(s.Highest)
		if err != nil {
			return fmt.Errorf("state: %w", err)
		}
		if v.Compare(h) <= 0 {
			return nil
		}
	}
	s.Highest = v.String()
	return nil
}

// Entry is one finished piece of work in the history.
type Entry struct {
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
	Action      string    `json:"action"` // deploy, rollback or adopt
	Tag         string    `json:"tag"`
	Commit      string    `json:"commit,omitempty"`
	Result      string    `json:"result"` // live, rejected, restored, down or failed
	Stage       string    `json:"stage,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	LiveChanged bool      `json:"live_changed"`
	Log         string    `json:"log,omitempty"`
}

// Dir is an environment's folder.
type Dir struct{ Path string }

func (d Dir) file(name string) string { return filepath.Join(d.Path, name) }

func (d Dir) Releases() string { return d.file("releases") }
func (d Dir) Logs() string     { return d.file("logs") }
func (d Dir) Repo() string     { return d.file("repo.git") }
func (d Dir) Reports() string  { return d.file("reports") }

// Create makes the environment's folders.
func (d Dir) Create() error {
	for _, p := range []string{d.Path, d.Releases(), d.Logs(), d.Reports()} {
		if err := os.MkdirAll(p, 0o750); err != nil {
			return err
		}
	}
	return nil
}

// Load reads the state. A missing file is ErrMissing, never an empty state: with an empty one, every old
// tag would look new.
func (d Dir) Load() (*State, error) {
	b, err := os.ReadFile(d.file("state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	s := &State{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", d.file("state.json"), err)
	}
	if s.Format != format {
		return nil, fmt.Errorf("%s has format %d; this version reads format %d", d.file("state.json"), s.Format, format)
	}
	return s, nil
}

// Save replaces the state file in one step, so a power cut leaves the old one or the new one.
func (d Dir) Save(s *State) error {
	s.Format = format
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(d.file("state.json"), append(b, '\n'), 0o640)
}

// WriteFile replaces a file in one step.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails harmlessly after the rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// ErrBusy means that another run or command is working on this environment.
var ErrBusy = errors.New("another run or command is working on this environment")

// Lock takes the environment's lock without waiting. The system frees it if the process dies.
func (d Dir) Lock() (release func(), err error) {
	f, err := os.OpenFile(d.file("lock"), os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// Pause and Resume use a file of their own, so they work while a run holds the lock.
func (d Dir) Pause() error {
	return WriteFile(d.file("paused"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o640)
}

func (d Dir) Resume() error {
	if err := os.Remove(d.file("paused")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Paused is true also when the file cannot be read, because the safe answer is not to deploy.
func (d Dir) Paused() bool {
	_, err := os.Stat(d.file("paused"))
	return !errors.Is(err, os.ErrNotExist)
}

// AddHistory appends one entry.
func (d Dir) AddHistory(e Entry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(d.file("history.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

// History returns all entries, newest first. A line cut off by a crash is skipped.
func (d Dir) History() ([]Entry, error) {
	f, err := os.Open(d.file("history.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append([]Entry{e}, out...)
		}
	}
	return out, sc.Err()
}
