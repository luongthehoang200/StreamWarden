// Package metrics defines the Prometheus metrics of every component.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	Ingested = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "streamwarden_events_ingested_total", Help: "Events offered to the API.",
	}, []string{"result"}) // accepted, shed, error

	Processed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "streamwarden_events_processed_total", Help: "Processing attempts by result.",
	}, []string{"result"}) // allow, review, enforce, retry, dead

	DecisionSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "streamwarden_decision_seconds", Help: "Time from ingestion to a committed decision.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 15, 60},
	})

	Backlog = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "streamwarden_queue_backlog", Help: "Events accepted but not yet processed.",
	})

	PermissionLookups = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "streamwarden_permission_lookups_total", Help: "Permission reads by where they were served from.",
	}, []string{"source"}) // cache, db, db_cache_down

	HTTPSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "streamwarden_http_request_seconds", Help: "HTTP latency.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5},
	}, []string{"route", "status"})
)
