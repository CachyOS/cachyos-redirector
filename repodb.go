package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	maxDBBytes       = 32 << 20
	maxUnpackedBytes = 512 << 20
	maxDBEntries     = 200_000
)

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

type FileInfo struct {
	Size      int64
	SHA256    string
	FirstSeen time.Time
}

type RepoIndex struct {
	Files        map[string]FileInfo
	Fetched      time.Time
	Source       string
	ETag         string
	LastModified string
}

func parseRepoDB(data []byte) (map[string]FileInfo, error) {
	var r io.Reader = bytes.NewReader(data)
	switch {
	case bytes.HasPrefix(data, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(32<<20), zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		r = dec
	case bytes.HasPrefix(data, []byte{0x1f, 0x8b}):
		dec, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		r = dec
	}
	tr := tar.NewReader(io.LimitReader(r, maxUnpackedBytes))
	files := map[string]FileInfo{}
	skipped := 0
	for entries := 0; ; entries++ {
		if entries > maxDBEntries {
			return nil, fmt.Errorf("repo db has more than %d entries", maxDBEntries)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg || !strings.HasSuffix(hdr.Name, "/desc") {
			continue
		}
		desc, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			return nil, err
		}
		name, info, ok := parseDesc(desc)
		if !ok {
			skipped++
			continue
		}
		files[name] = info
	}
	if skipped > 0 {
		slog.Warn("repo db entries without a valid %FILENAME% or %CSIZE% were skipped", "count", skipped)
	}
	if len(files) == 0 {
		return nil, errors.New("repo db has no packages")
	}
	return files, nil
}

func parseDesc(desc []byte) (string, FileInfo, bool) {
	var name, key string
	var info FileInfo
	sc := bufio.NewScanner(bytes.NewReader(desc))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			key = ""
		case len(line) > 2 && strings.HasPrefix(line, "%") && strings.HasSuffix(line, "%"):
			key = line
		case key == "%FILENAME%":
			name = line
		case key == "%CSIZE%":
			info.Size, _ = strconv.ParseInt(line, 10, 64)
		case key == "%SHA256SUM%":
			info.SHA256 = strings.ToLower(line)
		}
	}
	if sc.Err() != nil {
		return "", FileInfo{}, false
	}
	if !sha256Re.MatchString(info.SHA256) {
		info.SHA256 = ""
	}
	return name, info, validFileName(name) && info.Size > 0
}

func (s *State) dbSources(cfg *Config, repo string) []string {
	var sources []string
	if cfg.DBSource != "" {
		sources = append(sources, cfg.DBSource)
	}
	var best *Mirror
	for _, m := range s.Mirrors {
		c, ok := m.Checks[repo]
		if m.Tier != 1 || m.Disabled || m.Status == "error" || !ok || c.Status != "synced" {
			continue
		}
		if best == nil || c.LastUpdated.After(best.Checks[repo].LastUpdated) {
			best = m
		}
	}
	if best != nil {
		sources = append(sources, best.Base)
	}
	for _, m := range s.Fallback {
		if !m.Disabled && !slices.Contains(sources, m.Base) {
			sources = append(sources, m.Base)
		}
	}
	return sources
}

func (a *App) refreshDBs(ctx context.Context) {
	for _, repo := range a.state.Load().Repos {
		if err := a.refreshDB(ctx, repo); err != nil {
			slog.Warn("repo db refresh failed", "repo", repo, "err", err)
			dbRefreshTotal.WithLabelValues(repo, "error").Inc()
		}
	}
}

func (a *App) refreshDB(ctx context.Context, repo string) error {
	st := a.state.Load()
	sources := st.dbSources(a.cfg, repo)
	if len(sources) == 0 {
		return errors.New("no healthy source")
	}
	var errs []error
	for _, source := range sources {
		err := a.fetchDB(ctx, repo, source, st.Indexes[repo])
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", source, err))
	}
	return errors.Join(errs...)
}

func (a *App) fetchDB(ctx context.Context, repo, source string, old *RepoIndex) error {
	_, name, _ := strings.Cut(repo, "/")
	target, ok := mirrorURL(source, repo, name+".db")
	if !ok {
		return errors.New("invalid db url")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	if old != nil && old.Source == source {
		if old.ETag != "" {
			req.Header.Set("If-None-Match", old.ETag)
		}
		if old.LastModified != "" {
			req.Header.Set("If-Modified-Since", old.LastModified)
		}
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified && old != nil {
		dbRefreshTotal.WithLabelValues(repo, "not_modified").Inc()
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDBBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxDBBytes {
		return fmt.Errorf("repo db larger than %d MiB", maxDBBytes>>20)
	}
	files, err := parseRepoDB(data)
	if err != nil {
		return err
	}
	published, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err != nil {
		published = time.Now()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	cur := a.state.Load()
	prev := cur.Indexes[repo]
	for name, info := range files {
		if prev == nil {
			continue
		}
		if known, ok := prev.Files[name]; ok {
			info.FirstSeen = known.FirstSeen
		} else {
			info.FirstSeen = published
		}
		files[name] = info
	}
	next := *cur
	next.Indexes = maps.Clone(cur.Indexes)
	next.Indexes[repo] = &RepoIndex{
		Files:        files,
		Fetched:      time.Now(),
		Source:       source,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}
	a.state.Store(&next)
	dbRefreshTotal.WithLabelValues(repo, "ok").Inc()
	dbPackages.WithLabelValues(repo).Set(float64(len(files)))
	return nil
}
