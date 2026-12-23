// Package notify tells outside services how a run went.
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/config"
)

// Signal is what a heartbeat service is told.
type Signal int

const (
	Start Signal = iota
	Success
	Fail
)

var client = &http.Client{Timeout: 15 * time.Second}

// Address returns the URL to call for a signal, or "" when the service has none for it.
func Address(ctx context.Context, h config.Heartbeat, s Signal) (string, error) {
	if h.Service == "custom" {
		secret := map[Signal]*config.Secret{Start: h.Start, Success: h.Success, Fail: h.Fail}[s]
		if secret == nil {
			return "", nil
		}
		return secret.Read(ctx)
	}
	base, err := h.URL.Read(ctx)
	if err != nil {
		return "", err
	}
	base = strings.TrimSuffix(base, "/")
	switch s {
	case Fail:
		return base + "/fail", nil
	case Start:
		if h.Service == "betterstack" { // it has no start signal
			return "", nil
		}
		return base + "/start", nil
	}
	return base, nil
}

// Heartbeats sends a signal to every service. Errors are for the log only: a heartbeat never stops a run.
func Heartbeats(ctx context.Context, list []config.Heartbeat, s Signal) error {
	var errs []error
	for i, h := range list {
		addr, err := Address(ctx, h, s)
		if err == nil && addr != "" {
			err = ping(ctx, addr)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("heartbeat %d (%s): %w", i+1, h.Service, err))
		}
	}
	return errors.Join(errs...)
}

func ping(ctx context.Context, addr string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return errors.New("the address is not a valid URL")
	}
	res, err := client.Do(req)
	if err != nil {
		return withoutURL(err)
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("the service answered %s", res.Status)
	}
	return nil
}

// withoutURL drops the address from a request error, because a heartbeat address is itself a secret.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
