package main

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

//go:embed centroids.csv
var centroidsCSV string

type point struct{ Lat, Lon float64 }

var centroids = parseCentroids(centroidsCSV)

func parseCentroids(csv string) map[string]point {
	out := map[string]point{}
	for line := range strings.Lines(csv) {
		parts := strings.Split(strings.TrimSpace(line), ",")
		if len(parts) != 3 {
			continue
		}
		lat, err1 := strconv.ParseFloat(parts[1], 64)
		lon, err2 := strconv.ParseFloat(parts[2], 64)
		if err1 == nil && err2 == nil {
			out[parts[0]] = point{lat, lon}
		}
	}
	return out
}

type Place struct {
	Country string
	HasLoc  bool
	Lat     float64
	Lon     float64
}

type Geo struct {
	path    string
	reader  atomic.Pointer[maxminddb.Reader]
	modTime time.Time
	size    int64
	dbip    atomic.Bool
}

func openGeo(path string) (*Geo, error) {
	g := &Geo{path: path}
	if err := g.reload(); err != nil {
		return nil, err
	}
	return g, nil
}

func (g *Geo) reload() error {
	info, err := os.Stat(g.path)
	if err != nil {
		return err
	}
	if info.ModTime().Equal(g.modTime) && info.Size() == g.size {
		return nil
	}
	reader, err := maxminddb.Open(g.path)
	if err != nil {
		return err
	}
	if !strings.Contains(strings.ToLower(reader.Metadata.DatabaseType), "city") {
		_ = reader.Close()
		return fmt.Errorf("%s is a %q database, a City database is needed", g.path, reader.Metadata.DatabaseType)
	}
	if err := reader.Verify(); err != nil {
		_ = reader.Close()
		return fmt.Errorf("%s failed verification: %w", g.path, err)
	}
	old := g.reader.Swap(reader)
	g.modTime, g.size = info.ModTime(), info.Size()
	g.dbip.Store(strings.Contains(strings.ToLower(reader.Metadata.DatabaseType), "dbip"))
	if old != nil {
		time.AfterFunc(time.Minute, func() { _ = old.Close() })
	}
	slog.Info("geoip database loaded", "path", g.path, "type", reader.Metadata.DatabaseType, "built", reader.Metadata.BuildTime())
	return nil
}

func (g *Geo) Lookup(ip netip.Addr) (Place, bool) {
	var rec struct {
		Country struct {
			ISOCode string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
		Location struct {
			Latitude  *float64 `maxminddb:"latitude"`
			Longitude *float64 `maxminddb:"longitude"`
		} `maxminddb:"location"`
	}
	if !ip.IsValid() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return Place{}, false
	}
	if err := g.reader.Load().Lookup(ip).Decode(&rec); err != nil {
		return Place{}, false
	}
	p := Place{Country: rec.Country.ISOCode}
	if rec.Location.Latitude != nil && rec.Location.Longitude != nil {
		p.HasLoc, p.Lat, p.Lon = true, *rec.Location.Latitude, *rec.Location.Longitude
	} else if c, ok := centroids[p.Country]; ok {
		p.HasLoc, p.Lat, p.Lon = true, c.Lat, c.Lon
	}
	return p, p.HasLoc
}

func clientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	ip := parseIP(r.RemoteAddr)
	if !isTrusted(ip, trusted) {
		return ip
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		hop := parseIP(strings.TrimSpace(hops[i]))
		if !hop.IsValid() {
			return ip
		}
		ip = hop
		if !isTrusted(ip, trusted) {
			return ip
		}
	}
	return ip
}

func parseIP(s string) netip.Addr {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap().WithZone("")
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap().WithZone("")
	}
	return netip.Addr{}
}

func isTrusted(ip netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

type hostLocation struct {
	resolved time.Time
	place    Place
	found    bool
}

type locationCache struct {
	mu    sync.Mutex
	hosts map[string]hostLocation
}

func (a *App) locateMirrors(ctx context.Context, mirrors []*Mirror) {
	var wg sync.WaitGroup
	for _, m := range mirrors {
		if m.HasLoc || m.Country == "GLOBAL" {
			continue
		}
		wg.Go(func() {
			loc := a.locateHost(ctx, m.Host)
			if loc.found && loc.place.Country == m.Country {
				m.HasLoc, m.Lat, m.Lon = true, loc.place.Lat, loc.place.Lon
			} else if c, ok := centroids[m.Country]; ok {
				m.HasLoc, m.Lat, m.Lon = true, c.Lat, c.Lon
			}
		})
	}
	wg.Wait()
}

func (a *App) locateHost(ctx context.Context, host string) hostLocation {
	a.locations.mu.Lock()
	cached, ok := a.locations.hosts[host]
	a.locations.mu.Unlock()
	if ok && time.Since(cached.resolved) < 24*time.Hour {
		return cached
	}
	loc := hostLocation{resolved: time.Now()}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return cached
	}
	if len(addrs) > 0 {
		loc.place, loc.found = a.geo.Lookup(addrs[0].Unmap())
	}
	a.locations.mu.Lock()
	a.locations.hosts[host] = loc
	a.locations.mu.Unlock()
	return loc
}

func distanceKm(lat1, lon1, lat2, lon2 float64) float64 {
	const earthRadiusKm = 6371.0
	rad := math.Pi / 180
	dLat := (lat2 - lat1) * rad
	dLon := (lon2 - lon1) * rad
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * earthRadiusKm * math.Asin(math.Sqrt(math.Min(1, h)))
}
