package main

import (
	"context"
	"log/slog"
	"net/http"
	"path"
	"sync"
)

type probeResults struct {
	mu    sync.Mutex
	fails map[string]int
	down  map[string]bool
}

func (p *probeResults) isDown(base string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.down[base]
}

func (p *probeResults) record(base string, ok bool, threshold int) (changed bool, down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := p.down[base]
	if ok {
		p.fails[base] = 0
		p.down[base] = false
	} else {
		p.fails[base]++
		if p.fails[base] >= threshold {
			p.down[base] = true
		}
	}
	return was != p.down[base], p.down[base]
}

func probeTarget(m *Mirror, repos []string) string {
	for _, repo := range repos {
		if _, ok := m.Checks[repo]; ok || m.AlwaysFresh {
			return m.Base + repo + "/" + path.Base(repo) + ".db"
		}
	}
	return m.Base
}

func (a *App) probeOnce(ctx context.Context, target string) bool {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.ProbeTimeout.Duration)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return false
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

func (a *App) probeMirrors(ctx context.Context) {
	s := a.state.Load()
	mirrors := append(append([]*Mirror{}, s.Mirrors...), s.Fallback...)
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, m := range mirrors {
		if m.Disabled {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			ok := a.probeOnce(ctx, probeTarget(m, s.Repos))
			changed, down := a.probes.record(m.Base, ok, a.cfg.ProbeFailures)
			m.Unreachable.Store(down)
			if changed {
				slog.Info("mirror reachability changed", "mirror", m.Host, "unreachable", down)
			}
		}()
	}
	wg.Wait()
	n := 0
	for _, m := range a.state.Load().Mirrors {
		m.Unreachable.Store(a.probes.isDown(m.Base))
		if m.Unreachable.Load() {
			n++
		}
	}
	unreachableMirrors.Set(float64(n))
}
