package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/felixge/httpsnoop"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Initialized once before starting workers. A nil registry owner disables observation.
var appMetrics *serviceMetrics

type serviceMetrics struct {
	registry                                                            *prometheus.Registry
	requests, uploads, downloads, dedup, cleanup, storage, objectErrors *prometheus.CounterVec
	uploadBytes, downloadBytes, limited, retries                        prometheus.Counter
	active                                                              *prometheus.GaugeVec
	lastCleanup                                                         prometheus.Gauge
	latency, storageLatency                                             *prometheus.HistogramVec
	cleanupDuration                                                     prometheus.Histogram
}

func newServiceMetrics() *serviceMetrics {
	r := prometheus.NewRegistry()
	f := promauto.With(r)
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return f.NewCounterVec(prometheus.CounterOpts{Namespace: "bashupload", Name: name, Help: help}, labels)
	}
	duration := func(name, help string) prometheus.HistogramOpts {
		return prometheus.HistogramOpts{Namespace: "bashupload", Name: name, Help: help,
			Buckets: []float64{0.01, 0.1, 0.5, 1, 5, 30, 120, 600}}
	}
	return &serviceMetrics{
		registry:        r,
		requests:        counter("http_requests_total", "Completed HTTP requests by route and status class.", "route", "status_class"),
		active:          f.NewGaugeVec(prometheus.GaugeOpts{Name: "bashupload_http_inflight", Help: "Requests currently handled."}, []string{"route"}),
		latency:         f.NewHistogramVec(duration("http_request_duration_seconds", "Handler duration including streaming."), []string{"route"}),
		limited:         counter("rate_limited_total", "Requests rejected with HTTP 429.").WithLabelValues(),
		uploads:         counter("uploads_total", "Published uploads by publication mode.", "mode"),
		uploadBytes:     counter("uploaded_bytes_total", "Logical payload bytes of published uploads.").WithLabelValues(),
		downloads:       counter("downloads_total", "Download streams by completion result.", "result"),
		downloadBytes:   counter("downloaded_bytes_total", "Bytes written to download responses including partial transfers.").WithLabelValues(),
		dedup:           counter("dedup_total", "Published aliases that reused or adopted a blob.", "result"),
		storage:         counter("s3_operations_total", "S3 SDK calls by final outcome, including R2.", "operation", "result"),
		storageLatency:  f.NewHistogramVec(duration("s3_operation_duration_seconds", "SDK call duration including retries, excluding response body streaming."), []string{"operation"}),
		retries:         counter("s3_retries_total", "Retries reported by completed S3 calls.").WithLabelValues(),
		objectErrors:    counter("cleanup_object_errors_total", "Object-level cleanup failures by operation.", "operation"),
		cleanup:         counter("cleanup_runs_total", "Expiration and GC cycles by return status.", "result"),
		cleanupDuration: f.NewHistogram(duration("cleanup_duration_seconds", "Expiration and GC cycle duration.")),
		lastCleanup:     f.NewGauge(prometheus.GaugeOpts{Name: "bashupload_cleanup_last_success_timestamp_seconds", Help: "Unix time of last successful cycle, zero before first success."}),
	}
}

func observeUpload(mode string, size int64) {
	if m := appMetrics; m != nil {
		m.uploads.WithLabelValues(mode).Inc()
		m.uploadBytes.Add(float64(size))
	}
}

func observeDownload(size int64, complete bool) {
	if m := appMetrics; m != nil {
		result := "partial"
		if complete {
			result = "complete"
		}
		m.downloads.WithLabelValues(result).Inc()
		m.downloadBytes.Add(float64(size))
	}
}

func observeDedup(hit bool) {
	if m := appMetrics; m != nil {
		result := "miss"
		if hit {
			result = "hit"
		}
		m.dedup.WithLabelValues(result).Inc()
	}
}

func observeCleanupObjectError(operation string) {
	if m := appMetrics; m != nil {
		m.objectErrors.WithLabelValues(operation).Inc()
	}
}

func observeCleanup(start time.Time, err error) {
	if m := appMetrics; m != nil {
		result := "error"
		if errors.Is(err, errCleanupPartial) {
			result = "partial"
		} else if err == nil {
			result = "success"
			m.lastCleanup.SetToCurrentTime()
		}
		m.cleanup.WithLabelValues(result).Inc()
		m.cleanupDuration.Observe(time.Since(start).Seconds())
	}
}

func metricRoute(r *http.Request) string {
	path := r.URL.Path
	switch {
	case path == "/api/config":
		return "config"
	case path == "/api/stats":
		return "stats"
	case path == "/api/uploads" || strings.HasPrefix(path, "/api/uploads/"):
		return "resumable"
	case path == "/short" || strings.HasPrefix(path, "/short/"):
		return "short"
	case r.Method == http.MethodPut || r.Method == http.MethodPost:
		return "upload"
	case r.Method != http.MethodGet:
		return "other"
	case path == "/" || path == "/index.html" || path == "/style.css" || path == "/upload.js" || path == "/resumable.js":
		return "static"
	default:
		return "download"
	}
}

func (m *serviceMetrics) instrument(next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := metricRoute(r)
		active := m.active.WithLabelValues(route)
		active.Inc()
		defer active.Dec()
		// Preserve optional ResponseWriter interfaces, including Flusher and ReaderFrom.
		result := httpsnoop.CaptureMetrics(next, w, r)
		m.requests.WithLabelValues(route, strconv.Itoa(result.Code/100)+"xx").Inc()
		m.latency.WithLabelValues(route).Observe(result.Duration.Seconds())
		if result.Code == http.StatusTooManyRequests {
			m.limited.Inc()
		}
	})
}

func storageResult(err error) string {
	if err == nil {
		return "success"
	}
	var awsErr awserr.Error
	if errors.As(err, &awsErr) {
		switch awsErr.Code() {
		case "NoSuchKey", "NotFound":
			return "not_found"
		case "AccessDenied", "SignatureDoesNotMatch", "InvalidAccessKeyId":
			return "access_denied"
		case "SlowDown", "Throttling", "ThrottlingException":
			return "throttled"
		case "RequestTimeout", "RequestTimeoutException":
			return "timeout"
		}
		if cause := awsErr.OrigErr(); cause != nil {
			err = cause
		}
	}
	var failure awserr.RequestFailure
	if errors.As(awsErr, &failure) {
		switch code := failure.StatusCode(); {
		case code == 404:
			return "not_found"
		case code == 401 || code == 403:
			return "access_denied"
		case code == 429:
			return "throttled"
		case code >= 500:
			return "server_error"
		}
	}
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &network):
		if network.Timeout() {
			return "timeout"
		}
		return "network"
	default:
		return "other"
	}
}

func (m *serviceMetrics) observeS3(r *request.Request) {
	// Operation.Name comes from the SDK, never from an object key or request URI.
	operation := r.Operation.Name
	m.storage.WithLabelValues(operation, storageResult(r.Error)).Inc()
	m.storageLatency.WithLabelValues(operation).Observe(time.Since(r.Time).Seconds())
	m.retries.Add(float64(r.RetryCount))
}

func (m *serviceMetrics) serve(listener net.Listener) func() {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{MaxRequestsInFlight: 3}))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Metrics server failed: %v", err)
		}
	}()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			_ = server.Close()
		}
	}
}

func startMetrics() func() {
	addr := strings.TrimSpace(os.Getenv("METRICS_ADDR"))
	if addr == "" {
		return func() {}
	}
	appMetrics = newServiceMetrics()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("Metrics listener: %v", err)
	}
	s3Client.Handlers.Complete.PushBack(appMetrics.observeS3)
	return appMetrics.serve(listener)
}
