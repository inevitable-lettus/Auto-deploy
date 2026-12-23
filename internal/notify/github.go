package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/inevitable-lettus/auto-deploy/internal/brand"
	"github.com/inevitable-lettus/auto-deploy/internal/config"
	"github.com/inevitable-lettus/auto-deploy/internal/state"
)

// Topic groups reports, so that a fix closes only the issues it fixed.
type Topic string

const (
	Release Topic = "release" // a release was rejected
	Refused Topic = "refused" // a tag failed the trust checks; never closed by itself, so that someone looks
	Down    Topic = "down"    // live is failing and could not be restored
	Waiting Topic = "waiting" // runs cannot do their work
)

// report is one unsent message. It waits in a file until GitHub accepts it.
type report struct {
	Topic Topic  `json:"topic"`
	Title string `json:"title,omitempty"` // empty: close the topic's open issues
	Body  string `json:"body"`
}

// Reporter opens and closes GitHub issues for one environment.
type Reporter struct {
	Env  string
	Conf config.GitHub
	Dir  string // unsent reports
}

// Problem queues a new issue. Reports never contain log lines, because logs can contain secrets.
func (r *Reporter) Problem(t Topic, title, body string) error {
	return r.queue(report{Topic: t, Title: fmt.Sprintf("[%s] %s", r.Env, title), Body: body})
}

// Fixed queues closing every open issue of a topic.
func (r *Reporter) Fixed(t Topic, body string) error {
	return r.queue(report{Topic: t, Body: body})
}

func (r *Reporter) queue(p report) error {
	if !r.Conf.Issues {
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	// The name keeps reports in order.
	name := fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), p.Topic)
	return state.WriteFile(filepath.Join(r.Dir, name), b, 0o640)
}

// Flush sends the waiting reports in order and keeps what could not be sent.
func (r *Reporter) Flush(ctx context.Context) error {
	if !r.Conf.Issues {
		return nil
	}
	files, err := filepath.Glob(filepath.Join(r.Dir, "*.json"))
	if err != nil || len(files) == 0 {
		return err
	}
	token, err := r.Conf.Token.Read(ctx)
	if err != nil {
		return fmt.Errorf("github.token: %w", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var p report
		if json.Unmarshal(b, &p) != nil {
			os.Remove(f) // damaged; it must not block the ones behind it
			continue
		}
		if err := r.send(ctx, token, p); err != nil {
			return fmt.Errorf("GitHub report not sent, will try again: %w", err)
		}
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reporter) label(t Topic) string { return brand.Name + ":" + r.Env + ":" + string(t) }

func (r *Reporter) send(ctx context.Context, token string, p report) error {
	issues := "/repos/" + r.Conf.Repo + "/issues"
	if p.Title != "" {
		return r.call(ctx, token, "POST", issues,
			map[string]any{"title": p.Title, "body": p.Body, "labels": []string{r.label(p.Topic)}}, nil)
	}
	var open []struct {
		Number      int `json:"number"`
		PullRequest any `json:"pull_request"`
	}
	q := issues + "?state=open&per_page=100&labels=" + url.QueryEscape(r.label(p.Topic))
	if err := r.call(ctx, token, "GET", q, nil, &open); err != nil {
		return err
	}
	for _, i := range open {
		if i.PullRequest != nil {
			continue
		}
		one := fmt.Sprintf("%s/%d", issues, i.Number)
		if err := r.call(ctx, token, "POST", one+"/comments", map[string]any{"body": p.Body}, nil); err != nil {
			return err
		}
		if err := r.call(ctx, token, "PATCH", one,
			map[string]any{"state": "closed", "state_reason": "completed"}, nil); err != nil {
			return err
		}
	}
	return nil
}

// Test checks that the token can read the repository's issues.
func (r *Reporter) Test(ctx context.Context) error {
	token, err := r.Conf.Token.Read(ctx)
	if err != nil {
		return err
	}
	var out []any
	return r.call(ctx, token, "GET", "/repos/"+r.Conf.Repo+"/issues?per_page=1", nil, &out)
}

func (r *Reporter) call(ctx context.Context, token, method, path string, body, out any) error {
	base := strings.TrimSuffix(r.Conf.APIURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, in)
	if err != nil {
		return errors.New("github.api_url is not a valid URL")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", brand.Name)
	res, err := client.Do(req)
	if err != nil {
		return withoutURL(err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("GitHub answered %s to %s %s", res.Status, method, strings.SplitN(path, "?", 2)[0])
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}
