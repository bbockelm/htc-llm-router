// Package metrics defines the router's Prometheus series.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics holds the series that are updated as things happen. The ones that
// describe current state are collected on each scrape; see package fleet.
type Metrics struct {
	Registry *prometheus.Registry

	Requests    *prometheus.CounterVec
	Throttled   *prometheus.CounterVec
	Retries     *prometheus.CounterVec
	Resumes     *prometheus.CounterVec
	Preemptions *prometheus.CounterVec
	Fallbacks   *prometheus.CounterVec
	QueueWait   *prometheus.HistogramVec
	TTFT        *prometheus.HistogramVec
	Duration    *prometheus.HistogramVec
	Tokens      *prometheus.CounterVec
	DecodeRatio *prometheus.HistogramVec
	OutputSpeed *prometheus.HistogramVec

	WorkersLost    *prometheus.CounterVec
	WorkerFailures *prometheus.CounterVec
	WorkerLifetime *prometheus.HistogramVec
	Startup        *prometheus.HistogramVec
	Submitted      *prometheus.CounterVec
	PoolErrors     *prometheus.CounterVec
}

// New registers everything on a registry of its own.
func New() *Metrics {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "htc_llm_" + name, Help: help}, labels)
		r.MustRegister(c)
		return c
	}
	hist := func(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
		h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "htc_llm_" + name, Help: help, Buckets: buckets}, labels)
		r.MustRegister(h)
		return h
	}
	secs := []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800}
	long := []float64{10, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400, 43200, 86400}
	return &Metrics{
		Registry: r,

		Requests:    counter("requests_total", "Client requests, by final status code.", "model", "class", "api", "code"),
		Throttled:   counter("throttled_total", "Requests refused because the model was saturated.", "model", "class"),
		Retries:     counter("retries_total", "Attempts abandoned and tried again on another worker.", "model", "reason"),
		Resumes:     counter("resumed_streams_total", "Streams continued on another worker after some output.", "model", "result"),
		Preemptions: counter("preemptions_total", "Batch requests pushed off a worker by interactive ones.", "model"),
		Fallbacks:   counter("fallbacks_total", "Requests answered by another model than the one asked for.", "from", "to"),
		QueueWait:   hist("queue_wait_seconds", "Time from arrival to the first worker.", secs, "model", "class"),
		TTFT:        hist("time_to_first_token_seconds", "Time from a worker being assigned to its first output, for streams.", secs, "model", "class", "hardware"),
		Duration:    hist("request_duration_seconds", "Time from arrival to the last byte.", secs, "model", "class"),
		Tokens:      counter("tokens_total", "Tokens, by kind: prompt, cached or output.", "model", "class", "kind"),
		DecodeRatio: hist("decode_speed_ratio", "Observed output speed over the profile's, per stream.",
			[]float64{.1, .25, .5, .7, .85, 1, 1.15, 1.5, 2, 4}, "model", "hardware", "deployment"),
		OutputSpeed: hist("output_tokens_per_second", "Output tokens per second after the first, per stream.",
			[]float64{1, 2, 5, 10, 15, 20, 30, 40, 50, 60, 80, 100, 150, 200, 300, 500}, "model", "hardware"),

		WorkersLost:    counter("workers_lost_total", "Workers that disappeared while in service.", "model", "hardware"),
		WorkerFailures: counter("worker_failures_total", "Workers that failed, by stage.", "model", "deployment", "stage"),
		WorkerLifetime: hist("worker_lifetime_seconds", "Time a worker was in service.", long, "model", "hardware"),
		Startup:        hist("worker_startup_seconds", "Time from job start to ready, download included.", long, "model", "hardware", "deployment"),
		Submitted:      counter("workers_submitted_total", "Worker jobs submitted.", "model", "deployment"),
		PoolErrors:     counter("pool_errors_total", "Failed operations on the job queue.", "op"),
	}
}
