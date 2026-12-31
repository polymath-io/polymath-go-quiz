package web

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// durationBuckets are histogram buckets, in seconds; they start below one
// millisecond because normal quiz handling lands there.
var durationBuckets = []float64{
	0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01,
	0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5,
}

// routeKey carries the pointer through which an inner layer records which
// operation a request belongs to. The outermost middleware cannot read it back
// from r.Pattern because withClientAddress derives a new *http.Request
// mid-chain; a pointer in the context survives every derivation.
type routeKey struct{}

// noteRoute records name as the operation r belongs to, when a metrics
// middleware is watching it; otherwise it does nothing.
func noteRoute(r *http.Request, name string) {
	if p, ok := r.Context().Value(routeKey{}).(*string); ok {
		*p = name
	}
}

// Metrics collects the server's metrics. Unmatched routes collapse into one
// fixed fallback label, so random visitor input cannot grow the registry.
type Metrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewMetrics builds the collectors and registers them with reg.
func NewMetrics(reg *prometheus.Registry) (*Metrics, error) {
	m := &Metrics{registry: reg}

	m.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "quiz",
		Name:      "http_requests_total",
		Help:      "Requests handled, by route (method and path pattern) and status code.",
	}, []string{"route", "status"})

	m.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "quiz",
		Name:      "http_request_duration_seconds",
		Help:      "Request handling time, in seconds, by route. Buckets cover sub-millisecond latency.",
		Buckets:   durationBuckets,
	}, []string{"route"})

	if err := reg.Register(m.requests); err != nil {
		return nil, err
	}
	if err := reg.Register(m.duration); err != nil {
		return nil, err
	}
	return m, nil
}

// Middleware wraps next so every request — including ones refused before any
// handler runs — is counted and timed.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		route := new(string)
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		labelled := r.WithContext(context.WithValue(r.Context(), routeKey{}, route))

		// One defer so a panicking handler is still measured: net/http recovers,
		// logs and closes the connection without answering, so 500 stands in for
		// that server-side failure — then re-panic so it keeps doing so.
		defer func() {
			p := recover()
			if p != nil && !sw.wroteHeader {
				sw.status = http.StatusInternalServerError
			}

			name := *route
			if name == "" {
				// Nothing named the request: fall back to the pattern the muxes below
				// matched and recorded on the request we passed down, or "other".
				name = labelled.Pattern
				if name == "" {
					name = "other"
				}
			}

			m.requests.WithLabelValues(name, strconv.Itoa(sw.status)).Inc()
			m.duration.WithLabelValues(name).Observe(time.Since(start).Seconds())

			if p != nil {
				panic(p)
			}
		}()

		next.ServeHTTP(sw, labelled)
	})
}

// statusWriter records the status code without changing how the response is written.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(status int) {
	// The ResponseWriter ignores writes after the first; record that one too.
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write implicitly sends 200 on the first call; guard it so a later, ignored
// WriteHeader cannot rewrite the status actually delivered to the client.
func (w *statusWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(p)
}

// Unwrap lets ResponseController users reach the writer's optional interfaces.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (m *Metrics) Handler() http.Handler { // Prometheus text exposition of the registry.
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
