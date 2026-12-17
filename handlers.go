package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	segmentRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	fileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+@:~-]*$`)
)

func validRepoPath(repo string) bool {
	arch, name, ok := strings.Cut(repo, "/")
	return ok && segmentRe.MatchString(arch) && segmentRe.MatchString(name)
}

func validFileName(name string) bool {
	return len(name) <= 255 && fileNameRe.MatchString(name)
}

func parseRepoRequest(r *http.Request) (repo, file string, status int) {
	rawPath, _, _ := strings.Cut(r.RequestURI, "?")
	lower := strings.ToLower(rawPath)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return "", "", http.StatusBadRequest
	}
	segs := strings.Split(strings.TrimPrefix(r.URL.Path, "/repo/"), "/")
	if len(segs) != 3 || !validRepoPath(segs[0]+"/"+segs[1]) || !validFileName(segs[2]) {
		return "", "", http.StatusBadRequest
	}
	return segs[0] + "/" + segs[1], segs[2], 0
}

func mirrorURL(base, repo, file string) (string, bool) {
	arch, name, _ := strings.Cut(repo, "/")
	target := base + url.PathEscape(arch) + "/" + url.PathEscape(name) + "/" + url.PathEscape(file)
	b, err1 := url.Parse(base)
	u, err2 := url.Parse(target)
	ok := err1 == nil && err2 == nil && u.Scheme == b.Scheme && u.Host == b.Host && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && strings.HasPrefix(u.Path, b.Path)
	return target, ok
}

type mirrorLink struct {
	URL     string
	Host    string
	Country string
}

func mirrorLinks(sel Selection, repo, file string, limit int) []mirrorLink {
	var links []mirrorLink
	for _, c := range sel.Ordered {
		if len(links) == limit {
			break
		}
		if target, ok := mirrorURL(c.Mirror.Base, repo, file); ok {
			country := strings.ToLower(c.Mirror.Country)
			if len(country) != 2 {
				country = ""
			}
			links = append(links, mirrorLink{URL: target, Host: c.Mirror.Host, Country: country})
		}
	}
	return links
}

func (a *App) routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			writeBody(w, "text/plain; charset=utf-8", []byte("ok\n"))
		case r.URL.Path == "/readyz":
			if !a.ready(a.state.Load()) {
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
			writeBody(w, "text/plain; charset=utf-8", []byte("ready\n"))
		case strings.HasPrefix(r.URL.Path, "/repo/"):
			a.serveRepo(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func writeBody(w http.ResponseWriter, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

func (a *App) ready(st *State) bool {
	return !st.Fetched.IsZero() || (time.Since(a.started) >= a.cfg.StartupGrace.Duration && len(st.Fallback) > 0)
}

func (a *App) serveRepo(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := "redirect"
	if q.Has("mirrorlist") {
		mode = "mirrorlist"
	} else if q.Has("metalink") {
		mode = "metalink"
	}
	fail := func(code int) {
		requestsTotal.With(prometheus.Labels{"mode": mode, "code": fmt.Sprint(code)}).Inc()
		if code == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "60")
		}
		http.Error(w, http.StatusText(code), code)
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		fail(http.StatusMethodNotAllowed)
		return
	}
	repo, file, status := parseRepoRequest(r)
	if status != 0 {
		fail(status)
		return
	}
	st := a.state.Load()
	if !a.ready(st) {
		fail(http.StatusServiceUnavailable)
		return
	}
	if !st.hasRepo(repo) {
		fail(http.StatusNotFound)
		return
	}
	if stripped, ok := strings.CutSuffix(file, ".meta4"); ok && mode == "redirect" && validFileName(stripped) {
		mode, file = "metalink", stripped
	}

	ip := clientIP(r, a.cfg.trusted)
	place, known := a.geo.Lookup(ip)
	sel := st.selectMirrors(a.cfg, repo, file, place, known, time.Now())
	if mode == "mirrorlist" {
		a.serveMirrorlist(w, r, st, sel, repo, file, ip.String(), place, known)
		requestsTotal.With(prometheus.Labels{"mode": mode, "code": "200"}).Inc()
		return
	}
	links := mirrorLinks(sel, repo, file, a.cfg.MetalinkURLs)
	if len(links) == 0 {
		noCandidateTotal.WithLabelValues(repo).Inc()
		fail(http.StatusServiceUnavailable)
		return
	}
	if mode == "metalink" {
		serveMetalink(w, st.Indexes[repo], file, links)
		requestsTotal.With(prometheus.Labels{"mode": mode, "code": "200"}).Inc()
		return
	}
	for i, l := range links[1:] {
		link := fmt.Sprintf("<%s>; rel=duplicate; pri=%d", l.URL, i+1)
		if l.Country != "" {
			link += "; geo=" + l.Country
		}
		w.Header().Add("Link", link)
	}
	w.Header().Set("Location", links[0].URL)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
	redirectsTotal.WithLabelValues(links[0].Host).Inc()
	requestsTotal.With(prometheus.Labels{"mode": mode, "code": "302"}).Inc()
}

type metalinkDoc struct {
	XMLName   xml.Name     `xml:"urn:ietf:params:xml:ns:metalink metalink"`
	Generator string       `xml:"generator"`
	Published string       `xml:"published,omitempty"`
	File      metalinkFile `xml:"file"`
}

type metalinkFile struct {
	Name string        `xml:"name,attr"`
	Size int64         `xml:"size,omitempty"`
	Hash *metalinkHash `xml:"hash,omitempty"`
	URLs []metalinkURL `xml:"url"`
}

type metalinkHash struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type metalinkURL struct {
	Priority int    `xml:"priority,attr"`
	Location string `xml:"location,attr,omitempty"`
	Value    string `xml:",chardata"`
}

func serveMetalink(w http.ResponseWriter, idx *RepoIndex, file string, links []mirrorLink) {
	doc := metalinkDoc{Generator: "cachyos-redirector", File: metalinkFile{Name: file}}
	if idx != nil {
		doc.Published = idx.Fetched.UTC().Format(time.RFC3339)
		if info, ok := idx.Files[file]; ok {
			doc.File.Size = info.Size
			if info.SHA256 != "" {
				doc.File.Hash = &metalinkHash{Type: "sha-256", Value: info.SHA256}
			}
		}
	}
	for i, l := range links {
		doc.File.URLs = append(doc.File.URLs, metalinkURL{Priority: i + 1, Location: l.Country, Value: l.URL})
	}
	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", file+".meta4"))
	w.Header().Set("Cache-Control", "no-store")
	writeBody(w, "application/metalink4+xml", append([]byte(xml.Header), body...))
}

type mirrorlistRow struct {
	URL        string  `json:"url"`
	Country    string  `json:"country"`
	DistanceKm *int    `json:"distance_km"`
	Tier       int     `json:"tier"`
	Status     string  `json:"status"`
	LagSeconds *int    `json:"lag_seconds"`
	Weight     float64 `json:"weight"`
	Chance     float64 `json:"chance_percent"`
	Note       string  `json:"note,omitempty"`
}

type mirrorlistPage struct {
	Repo        string          `json:"repo"`
	File        string          `json:"file"`
	ClientIP    string          `json:"client_ip"`
	Country     string          `json:"client_country"`
	Located     bool            `json:"client_located"`
	Fallback    bool            `json:"fallback"`
	StateAge    string          `json:"state_age"`
	Mirrors     []mirrorlistRow `json:"mirrors"`
	Rejected    []mirrorlistRow `json:"rejected"`
	Attribution bool            `json:"-"`
}

func mirrorlistRows(repo string, cands []Candidate) []mirrorlistRow {
	rows := make([]mirrorlistRow, 0, len(cands))
	for _, c := range cands {
		row := mirrorlistRow{URL: c.Mirror.Base, Country: c.Mirror.Country, Tier: c.Mirror.Tier, Status: c.Mirror.Status,
			Weight: c.Weight, Chance: c.Chance * 100, Note: c.Reason}
		if c.Distance >= 0 {
			d := int(c.Distance)
			row.DistanceKm = &d
		}
		if check, ok := c.Mirror.Checks[repo]; ok {
			row.Status = check.Status
			if check.Lag != nil {
				lag := int(*check.Lag)
				row.LagSeconds = &lag
			}
		}
		rows = append(rows, row)
	}
	return rows
}

var mirrorlistTmpl = template.Must(template.New("mirrorlist").Parse(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>Mirrors for {{.Repo}}/{{.File}}</title>
<style>body{font-family:sans-serif;margin:2em}table{border-collapse:collapse}td,th{padding:.3em .8em;border-bottom:1px solid #ccc;text-align:left}</style>
</head>
<body>
<h1>{{.Repo}}/{{.File}}</h1>
<p>Client {{.ClientIP}}, country {{if .Country}}{{.Country}}{{else}}unknown{{end}}{{if not .Located}}, location unknown{{end}}. Mirror data {{.StateAge}}.{{if .Fallback}} No healthy mirror, using the fallback list.{{end}}</p>
<h2>Candidates</h2>
<table>
<tr><th>Mirror</th><th>Country</th><th>Distance km</th><th>Tier</th><th>Status</th><th>Lag s</th><th>Weight</th><th>Chance %</th><th>Note</th></tr>
{{range .Mirrors}}<tr><td>{{.URL}}</td><td>{{.Country}}</td><td>{{with .DistanceKm}}{{.}}{{end}}</td><td>{{.Tier}}</td><td>{{.Status}}</td><td>{{with .LagSeconds}}{{.}}{{end}}</td><td>{{.Weight}}</td><td>{{printf "%.1f" .Chance}}</td><td>{{.Note}}</td></tr>
{{end}}</table>
<h2>Left out</h2>
<table>
<tr><th>Mirror</th><th>Country</th><th>Distance km</th><th>Tier</th><th>Status</th><th>Lag s</th><th>Weight</th><th>Reason</th></tr>
{{range .Rejected}}<tr><td>{{.URL}}</td><td>{{.Country}}</td><td>{{with .DistanceKm}}{{.}}{{end}}</td><td>{{.Tier}}</td><td>{{.Status}}</td><td>{{with .LagSeconds}}{{.}}{{end}}</td><td>{{.Weight}}</td><td>{{.Note}}</td></tr>
{{end}}</table>
{{if .Attribution}}<p><a href="https://db-ip.com">IP Geolocation by DB-IP</a></p>{{end}}
</body>
</html>
`))

func (a *App) serveMirrorlist(w http.ResponseWriter, r *http.Request, st *State, sel Selection, repo, file, ip string, place Place, known bool) {
	page := mirrorlistPage{
		Repo: repo, File: file, ClientIP: ip, Country: place.Country, Located: known, Fallback: sel.Fallback,
		Mirrors: mirrorlistRows(repo, sel.Ordered), Rejected: mirrorlistRows(repo, sel.Rejected),
		Attribution: a.geo.dbip.Load(),
	}
	page.StateAge = "not fetched yet"
	if !st.Fetched.IsZero() {
		page.StateAge = "fetched " + time.Since(st.Fetched).Round(time.Second).String() + " ago"
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Query().Get("mirrorlist") == "json" || strings.Contains(r.Header.Get("Accept"), "application/json") {
		body, err := json.MarshalIndent(page, "", "  ")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBody(w, "application/json", append(body, '\n'))
		return
	}
	var buf bytes.Buffer
	if err := mirrorlistTmpl.Execute(&buf, page); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeBody(w, "text/html; charset=utf-8", buf.Bytes())
}
