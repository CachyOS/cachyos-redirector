package main

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	registry = prometheus.NewRegistry()

	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cachyos_redirector_requests_total", Help: "Repo requests by mode and status code.",
	}, []string{"mode", "code"})
	redirectsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cachyos_redirector_redirects_total", Help: "Redirects by mirror host.",
	}, []string{"mirror"})
	noCandidateTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cachyos_redirector_no_candidate_total", Help: "Requests with no mirror to send to.",
	}, []string{"repo"})
	apiRefreshTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cachyos_redirector_api_refresh_total", Help: "Mirror API refreshes by result.",
	}, []string{"result"})
	dbRefreshTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cachyos_redirector_db_refresh_total", Help: "Repo db refreshes by repo and result.",
	}, []string{"repo", "result"})
	dbPackages = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cachyos_redirector_db_packages", Help: "Packages in the repo db index.",
	}, []string{"repo"})
	unreachableMirrors = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "cachyos_redirector_unreachable_mirrors", Help: "Mirrors skipped because the reachability probe failed.",
	})
	healthyMirrors = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cachyos_redirector_healthy_mirrors", Help: "Mirrors eligible for a repo path.",
	}, []string{"repo"})
)

func registerMetrics(stateAge func() float64) {
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		requestsTotal, redirectsTotal, noCandidateTotal, apiRefreshTotal, dbRefreshTotal, dbPackages, healthyMirrors, unreachableMirrors,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "cachyos_redirector_state_age_seconds", Help: "Seconds since the last good mirror API response.",
		}, stateAge),
	)
}

var metricsHandler = promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
