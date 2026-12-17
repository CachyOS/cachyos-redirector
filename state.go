package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type apiResponse struct {
	Mirrors []json.RawMessage `json:"mirrors"`
}

type apiMirror struct {
	URL           string     `json:"url"`
	CountryCode   string     `json:"country_code"`
	Tier          int        `json:"tier"`
	OverallStatus string     `json:"overall_status"`
	LastSync      *time.Time `json:"last_sync"`
	Checks        []apiCheck `json:"checks"`
}

type apiCheck struct {
	Path           string    `json:"path"`
	Status         string    `json:"status"`
	SyncLagSeconds *float64  `json:"sync_lag_seconds"`
	LastUpdated    time.Time `json:"last_updated"`
}

type Check struct {
	Status      string
	Lag         *float64
	LastUpdated time.Time
}

type Mirror struct {
	Base        string
	Host        string
	Country     string
	Tier        int
	Status      string
	Weight      float64
	Disabled    bool
	HasLoc      bool
	Lat, Lon    float64
	Checks      map[string]Check
	AlwaysFresh bool
	Unreachable atomic.Bool
}

type State struct {
	Fetched  time.Time
	Mirrors  []*Mirror
	Fallback []*Mirror
	Repos    []string
	Newest   map[string]time.Time
	Indexes  map[string]*RepoIndex
}

func (s *State) hasRepo(repo string) bool {
	if s.Fetched.IsZero() {
		return validRepoPath(repo)
	}
	_, ok := slices.BinarySearch(s.Repos, repo)
	return ok
}

func normaliseBase(raw string, allowHTTP bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if u.Scheme != "https" && (!allowHTTP || u.Scheme != "http") {
		return "", fmt.Errorf("%q: scheme must be https", raw)
	}
	if u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%q: needs a host and no user info, query or fragment", raw)
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimSuffix(path.Clean("/"+u.Path), "/") + "/"
	u.RawPath = ""
	return u.String(), nil
}

func fetchMirrors(ctx context.Context, client *http.Client, apiURL string) ([]apiMirror, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mirror api: status %d", resp.StatusCode)
	}
	var body apiResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("mirror api: %w", err)
	}
	var mirrors []apiMirror
	for i, raw := range body.Mirrors {
		var m apiMirror
		if err := json.Unmarshal(raw, &m); err != nil {
			slog.Warn("skipping mirror the api sent in an unexpected shape", "index", i, "err", err)
			continue
		}
		mirrors = append(mirrors, m)
	}
	if len(mirrors) == 0 {
		return nil, errors.New("mirror api: no usable mirrors")
	}
	return mirrors, nil
}

func (a *App) buildState(ctx context.Context, apiMirrors []apiMirror, fetched time.Time) *State {
	cfg := a.cfg
	byBase := map[string]*Mirror{}
	repos := map[string]bool{}
	for _, r := range cfg.Repos {
		repos[r] = true
	}
	for _, am := range apiMirrors {
		base, err := normaliseBase(am.URL, cfg.AllowHTTP)
		if err != nil {
			slog.Warn("dropping mirror", "url", am.URL, "err", err)
			continue
		}
		m := &Mirror{Base: base, Country: strings.ToUpper(am.CountryCode), Tier: am.Tier, Status: am.OverallStatus, Checks: map[string]Check{}}
		for _, c := range am.Checks {
			if !validRepoPath(c.Path) {
				continue
			}
			repos[c.Path] = true
			m.Checks[c.Path] = Check{Status: c.Status, Lag: c.SyncLagSeconds, LastUpdated: c.LastUpdated}
		}
		byBase[base] = m
	}
	for _, extra := range cfg.ExtraMirrors {
		if _, ok := byBase[extra.URL]; ok {
			continue
		}
		byBase[extra.URL] = &Mirror{Base: extra.URL, Country: extra.CountryCode, Tier: extra.Tier, Status: "healthy", AlwaysFresh: true, Checks: map[string]Check{}}
	}

	next := &State{Fetched: fetched, Newest: map[string]time.Time{}, Indexes: map[string]*RepoIndex{}}
	next.Repos = slices.Sorted(maps.Keys(repos))
	for _, base := range slices.Sorted(maps.Keys(byBase)) {
		m := byBase[base]
		a.applyOverride(m)
		m.Unreachable.Store(a.probes.isDown(m.Base))
		next.Mirrors = append(next.Mirrors, m)
		for repo, c := range m.Checks {
			if rejectReason(cfg, m, repo, time.Time{}) == "" && c.LastUpdated.After(next.Newest[repo]) {
				next.Newest[repo] = c.LastUpdated
			}
		}
	}
	toLocate := slices.Clone(next.Mirrors)
	for _, base := range cfg.FallbackMirrors {
		m, ok := byBase[base]
		if !ok {
			m = &Mirror{Base: base, Country: "GLOBAL", Tier: 1, Status: "healthy", AlwaysFresh: true}
			a.applyOverride(m)
			toLocate = append(toLocate, m)
		}
		next.Fallback = append(next.Fallback, m)
	}
	a.locateMirrors(ctx, toLocate)
	return next
}

func (a *App) applyOverride(m *Mirror) {
	u, _ := url.Parse(m.Base)
	m.Host = u.Hostname()
	m.Weight = a.cfg.DefaultWeight
	o := a.cfg.Mirrors[m.Base]
	if o.Weight != nil {
		m.Weight = *o.Weight
	}
	m.Disabled = o.Disabled
	if o.CountryCode != "" {
		m.Country = o.CountryCode
	}
	if o.Latitude != nil {
		m.HasLoc, m.Lat, m.Lon = true, *o.Latitude, *o.Longitude
	}
}

func (a *App) refreshMirrors(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.APITimeout.Duration)
	defer cancel()
	apiMirrors, err := fetchMirrors(ctx, a.client, a.cfg.APIURL)
	if err != nil {
		apiRefreshTotal.WithLabelValues("error").Inc()
		return err
	}
	fetched := time.Now()
	next := a.buildState(context.WithoutCancel(ctx), apiMirrors, fetched)

	a.mu.Lock()
	prev := a.state.Load()
	next.Indexes = prev.Indexes
	a.state.Store(next)
	a.mu.Unlock()

	apiRefreshTotal.WithLabelValues("ok").Inc()
	newer := prev.Fetched.IsZero()
	for _, repo := range next.Repos {
		healthyMirrors.WithLabelValues(repo).Set(float64(countEligible(a.cfg, next.Mirrors, repo)))
		newer = newer || next.Newest[repo].After(prev.Newest[repo])
	}
	if newer {
		a.kickDB()
	}
	return nil
}
