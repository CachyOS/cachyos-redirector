package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	parsed, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	d.Duration = parsed
	return nil
}

type MirrorOverride struct {
	Weight      *float64 `yaml:"weight"`
	Disabled    bool     `yaml:"disabled"`
	Latitude    *float64 `yaml:"latitude"`
	Longitude   *float64 `yaml:"longitude"`
	CountryCode string   `yaml:"country_code"`
}

type ExtraMirror struct {
	URL         string `yaml:"url"`
	CountryCode string `yaml:"country_code"`
	Tier        int    `yaml:"tier"`
}

type Config struct {
	Listen           string                    `yaml:"listen"`
	MetricsListen    string                    `yaml:"metrics_listen"`
	APIURL           string                    `yaml:"api_url"`
	APIRefresh       Duration                  `yaml:"api_refresh"`
	APITimeout       Duration                  `yaml:"api_timeout"`
	MaxStale         Duration                  `yaml:"max_stale"`
	StartupGrace     Duration                  `yaml:"startup_grace"`
	SyncTolerance    Duration                  `yaml:"sync_tolerance"`
	DBRefresh        Duration                  `yaml:"db_refresh"`
	DBSource         string                    `yaml:"db_source"`
	GeoIPDB          string                    `yaml:"geoip_db"`
	GeoIPReload      Duration                  `yaml:"geoip_reload"`
	TrustedProxies   []string                  `yaml:"trusted_proxies"`
	AllowHTTP        bool                      `yaml:"allow_http"`
	GlobalDistanceKm float64                   `yaml:"global_distance_km"`
	DistanceFactor   float64                   `yaml:"distance_factor"`
	DistanceSlackKm  float64                   `yaml:"distance_slack_km"`
	DefaultWeight    float64                   `yaml:"default_weight"`
	TierWeights      map[int]float64           `yaml:"tier_weights"`
	MetalinkURLs     int                       `yaml:"metalink_urls"`
	Repos            []string                  `yaml:"repos"`
	FallbackMirrors  []string                  `yaml:"fallback_mirrors"`
	Mirrors          map[string]MirrorOverride `yaml:"mirrors"`
	ExtraMirrors     []ExtraMirror             `yaml:"extra_mirrors"`
	ProbeInterval    Duration                  `yaml:"probe_interval"`
	ProbeTimeout     Duration                  `yaml:"probe_timeout"`
	ProbeFailures    int                       `yaml:"probe_failures"`

	trusted []netip.Prefix
}

func defaultConfig() Config {
	return Config{
		Listen:           ":8080",
		MetricsListen:    ":9090",
		APIURL:           "https://dashboard.cachyos.org/api/v1/mirrors",
		APIRefresh:       Duration{2 * time.Minute},
		APITimeout:       Duration{15 * time.Second},
		MaxStale:         Duration{time.Hour},
		StartupGrace:     Duration{2 * time.Minute},
		SyncTolerance:    Duration{time.Hour},
		DBRefresh:        Duration{2 * time.Minute},
		GeoIPReload:      Duration{time.Hour},
		GlobalDistanceKm: 1500,
		DistanceFactor:   1.5,
		DistanceSlackKm:  500,
		DefaultWeight:    100,
		MetalinkURLs:     8,
		ProbeInterval:    Duration{2 * time.Minute},
		ProbeTimeout:     Duration{5 * time.Second},
		ProbeFailures:    2,
	}
}

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := defaultConfig()
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.prepare(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) prepare() error {
	if c.ProbeFailures < 1 {
		c.ProbeFailures = 1
	}
	if c.GeoIPDB == "" {
		return errors.New("geoip_db is required")
	}
	if c.Listen == "" || c.MetricsListen == "" || c.Listen == c.MetricsListen {
		return errors.New("listen and metrics_listen must be set and differ")
	}
	for name, d := range map[string]Duration{
		"api_refresh": c.APIRefresh, "api_timeout": c.APITimeout, "max_stale": c.MaxStale,
		"sync_tolerance": c.SyncTolerance, "db_refresh": c.DBRefresh, "geoip_reload": c.GeoIPReload,
	} {
		if d.Duration <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if c.DistanceFactor < 1 {
		return errors.New("distance_factor must be at least 1")
	}
	if c.DistanceSlackKm < 0 {
		return errors.New("distance_slack_km must not be negative")
	}
	if c.GlobalDistanceKm < 0 {
		return errors.New("global_distance_km must not be negative")
	}
	if c.DefaultWeight < 0 {
		return errors.New("default_weight must not be negative")
	}
	for tier, w := range c.TierWeights {
		if w < 0 {
			return fmt.Errorf("tier_weights[%d] must not be negative", tier)
		}
	}
	if c.MetalinkURLs < 1 || c.MetalinkURLs > 100 {
		return errors.New("metalink_urls must be between 1 and 100")
	}
	for _, s := range c.TrustedProxies {
		prefix, err := parsePrefix(s)
		if err != nil {
			return fmt.Errorf("trusted_proxies: %w", err)
		}
		c.trusted = append(c.trusted, prefix)
	}
	for _, repo := range c.Repos {
		if !validRepoPath(repo) {
			return fmt.Errorf("repos: invalid repo path %q", repo)
		}
	}
	if c.DBSource != "" {
		base, err := normaliseBase(c.DBSource, true)
		if err != nil {
			return fmt.Errorf("db_source: %w", err)
		}
		c.DBSource = base
	}
	for i, raw := range c.FallbackMirrors {
		base, err := normaliseBase(raw, c.AllowHTTP)
		if err != nil {
			return fmt.Errorf("fallback_mirrors: %w", err)
		}
		c.FallbackMirrors[i] = base
	}
	overrides := make(map[string]MirrorOverride, len(c.Mirrors))
	for raw, o := range c.Mirrors {
		base, err := normaliseBase(raw, c.AllowHTTP)
		if err != nil {
			return fmt.Errorf("mirrors: %w", err)
		}
		if o.Weight != nil && *o.Weight < 0 {
			return fmt.Errorf("mirrors %s: weight must not be negative", base)
		}
		if (o.Latitude == nil) != (o.Longitude == nil) {
			return fmt.Errorf("mirrors %s: set both latitude and longitude", base)
		}
		if o.Latitude != nil && (math.Abs(*o.Latitude) > 90 || math.Abs(*o.Longitude) > 180) {
			return fmt.Errorf("mirrors %s: latitude must be within ±90 and longitude within ±180", base)
		}
		o.CountryCode = strings.ToUpper(o.CountryCode)
		overrides[base] = o
	}
	c.Mirrors = overrides
	for i, extra := range c.ExtraMirrors {
		base, err := normaliseBase(extra.URL, c.AllowHTTP)
		if err != nil {
			return fmt.Errorf("extra_mirrors: %w", err)
		}
		if extra.Tier < 1 {
			return fmt.Errorf("extra_mirrors %s: tier must be 1 or higher", base)
		}
		c.ExtraMirrors[i].URL = base
		c.ExtraMirrors[i].CountryCode = strings.ToUpper(extra.CountryCode)
	}
	return nil
}

func parsePrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		prefix, err := netip.ParsePrefix(s)
		return prefix.Masked(), err
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()), nil
}

func (c *Config) tierWeight(tier int) float64 {
	if w, ok := c.TierWeights[tier]; ok {
		return w
	}
	return 1
}
