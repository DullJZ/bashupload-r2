package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
)

func init() {
	// Exercise transfer and cleanup instrumentation without an external listener.
	appMetrics = newServiceMetrics()
}

func TestMetricsListener(t *testing.T) {
	t.Setenv("METRICS_ADDR", "")
	before := appMetrics
	startMetrics()()
	if appMetrics != before {
		t.Fatal("disabled listener changed registry")
	}
	m := newServiceMetrics()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := m.serve(listener)
	t.Cleanup(stop)
	base := "http://" + listener.Addr().String()
	get := func(path string, want int) string {
		t.Helper()
		res, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s: %d, %v", path, res.StatusCode, err)
		}
		return string(body)
	}
	get("/api/config", 404)
	if _, pattern := http.DefaultServeMux.Handler(httptest.NewRequest("GET", "/metrics", nil)); pattern == "/metrics" {
		t.Fatal("metrics exposed on business mux")
	}
	handler := m.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
	}))
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("PUT", fmt.Sprintf("/private-%d?key=secret", i), nil))
			if w.Code != 429 || !w.Flushed {
				t.Error("response changed")
			}
		}(i)
	}
	wg.Wait()
	m.observeS3(&request.Request{Operation: &request.Operation{Name: "HeadObject"}, Time: time.Now(), RetryCount: 2, Error: awserr.New("NoSuchKey", "private-object", nil)})
	body := get("/metrics", 200)
	for _, want := range []string{
		`bashupload_http_requests_total{route="upload",status_class="4xx"} 32`,
		`bashupload_http_inflight{route="upload"} 0`, `bashupload_rate_limited_total 32`,
		`bashupload_s3_operations_total{operation="HeadObject",result="not_found"} 1`,
		`bashupload_s3_retries_total 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(body, "private-") || strings.Contains(body, "secret") {
		t.Fatal("leaked request data")
	}
	stop()
	if conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("listener still running")
	}
}

func TestMetricsStorageResult(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, "success"}, {context.Canceled, "canceled"},
		{awserr.New("RequestError", "", context.DeadlineExceeded), "timeout"},
		{awserr.New("RequestError", "", &net.DNSError{Err: "dns"}), "network"},
		{awserr.New("SlowDown", "", nil), "throttled"},
		{awserr.NewRequestFailure(awserr.New("Unknown", "", nil), 503, ""), "server_error"},
		{awserr.NewRequestFailure(awserr.New("Unknown", "", nil), 403, ""), "access_denied"},
		{errors.New("private error"), "other"},
	} {
		if got := storageResult(tc.err); got != tc.want {
			t.Errorf("%v: got %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestChunkedLimitClosesConnection(t *testing.T) {
	oldMax, oldUploader, oldPassword, oldLimiter, oldBucket := maxUploadSize, uploader, password, uploadLimiter, bucketName
	defer func() {
		maxUploadSize, uploader, password, uploadLimiter, bucketName = oldMax, oldUploader, oldPassword, oldLimiter, oldBucket
	}()
	maxUploadSize, password, uploadLimiter, bucketName = 8, "", nil, "test"
	uploader = s3manager.NewUploader(session.Must(session.NewSession()))
	for _, m := range []*serviceMetrics{nil, newServiceMetrics()} {
		t.Run(fmt.Sprintf("metrics=%t", m != nil), func(t *testing.T) {
			server := httptest.NewServer(m.instrument(http.HandlerFunc(handleRequest)))
			defer server.Close()
			req, err := http.NewRequest(http.MethodPut, server.URL+"/test.txt", io.NopCloser(strings.NewReader("123456789")))
			if err != nil {
				t.Fatal(err)
			}
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != 413 || !res.Close {
				t.Fatalf("got status=%d close=%t", res.StatusCode, res.Close)
			}
		})
	}
}
