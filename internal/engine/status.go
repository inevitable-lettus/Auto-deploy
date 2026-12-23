package engine

import (
	"errors"

	"github.com/inevitable-lettus/auto-deploy/internal/config"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
)

// Status is what "status" shows for one environment.
type Status struct {
	Environment string   `json:"environment"`
	SetUp       bool     `json:"set_up"`
	Enabled     bool     `json:"enabled"`
	Paused      bool     `json:"paused"`
	Warnings    []string `json:"warnings"`
	*state.State
}

// ReadStatus reads an environment's state without taking its lock, so it also works during a run.
func ReadStatus(conf *config.Env) (Status, error) {
	dir := state.Dir{Path: conf.StateDir}
	s := Status{Environment: conf.Name, Warnings: conf.Warnings()}
	if s.Warnings == nil {
		s.Warnings = []string{}
	}
	st, err := dir.Load()
	if errors.Is(err, state.ErrMissing) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.SetUp, s.Paused, s.State = true, dir.Paused(), st
	return s, nil
}
