package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/s3"
)

func TestDownloadSecurityHeaders(t *testing.T) {
	const body = "example"
	storage := testStatsObject(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("X-Amz-Meta-Onetime", "false")
		if r.Method == http.MethodGet {
			io.WriteString(w, body)
		}
	})
	coordinator, _, _ := newTestDedupCoordinator(t)
	previousClient, previousBucket, previousCoordinator, previousPassword := s3Client, bucketName, dedupCoordinator, password
	t.Cleanup(func() {
		s3Client, bucketName, dedupCoordinator, password = previousClient, previousBucket, previousCoordinator, previousPassword
	})
	s3Client, bucketName, dedupCoordinator, password = storage.client.(*s3.S3), storage.bucket, coordinator, ""

	physical := "b/" + strings.Repeat("b", 48)
	alias := "a/" + strings.Repeat("c", 48)
	record := testAliasRecord(physical, time.Now(), time.Now().Add(time.Hour))
	record.ContentType = "text/html"
	publishTestAlias(t, coordinator, strings.Repeat("a", 64), physical, alias, record)

	for _, path := range []string{"/example.html", "/" + alias, "/index.html", "/upload.js", "/resumable.js", "/style.css"} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handleGetFile(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("unexpected response: %d", w.Code)
			}
			headers := w.Result().Header
			csp := headers.Get("Content-Security-Policy")
			if path != "/example.html" && path != "/"+alias {
				if strings.Contains(csp, "sandbox") {
					t.Fatal("application asset was sandboxed")
				}
				return
			}
			if csp != "sandbox; default-src 'none'" || headers.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("missing download protection: %v", headers)
			}
			if w.Body.String() != body || headers.Get("Content-Type") != "text/html" || headers.Get("X-Expiration-Download") != "true" {
				t.Fatal("download content or metadata changed")
			}
		})
	}
}
