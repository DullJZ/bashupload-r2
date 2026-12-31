package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
)

func testStatsObject(t *testing.T, handler http.HandlerFunc) statsObject {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	sess := session.Must(session.NewSession(&aws.Config{
		Region: aws.String("us-east-1"), Endpoint: aws.String(server.URL), S3ForcePathStyle: aws.Bool(true),
		Credentials: credentials.NewStaticCredentials("test", "test", ""), MaxRetries: aws.Int(0),
	}))
	return statsObject{client: s3.New(sess), bucket: "test", key: "meta.json"}
}

func TestStatsObjectLoadErrors(t *testing.T) {
	for _, tc := range []struct {
		status  int
		code    string
		missing bool
	}{
		{404, "NoSuchKey", true}, {404, "", true}, {404, "NoSuchBucket", false},
		{403, "AccessDenied", false}, {500, "InternalError", false}, {200, "", false},
	} {
		t.Run(fmt.Sprintf("%d%s", tc.status, tc.code), func(t *testing.T) {
			s := testStatsObject(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if tc.code != "" {
					fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", tc.code)
				}
			})
			data, tag, err := s.load(context.Background())
			if data != nil || tag != "" || (err == nil) != tc.missing {
				t.Fatalf("load = %q, %q, %v", data, tag, err)
			}
		})
	}
}

func TestStatsObjectRequestsStrongETag(t *testing.T) {
	s := testStatsObject(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") == "identity" {
			w.Header().Set("ETag", `"original"`)
		} else {
			w.Header().Set("ETag", `W/"original"`)
		}
		io.WriteString(w, `{}`)
	})
	_, tag, err := s.load(context.Background())
	if err != nil || tag != `"original"` {
		t.Fatalf("expected strong ETag: tag=%q err=%v", tag, err)
	}
	if err := s.save(context.Background(), nil, `W/"original"`); err == nil {
		t.Fatal("weak ETag accepted for conditional PUT")
	}
}

func TestStatsObjectLimitsAndSigning(t *testing.T) {
	ctx := context.Background()
	data := bytes.Repeat([]byte{0xff}, 4<<20)
	s := testStatsObject(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("ETag", `"abc-2"`)
			w.(http.Flusher).Flush()
			w.Write(data)
			if r.URL.Path == "/test/meta-big.json" {
				w.Write([]byte("!"))
			}
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, data) || r.Method != http.MethodPut {
			t.Errorf("unexpected %s, len=%d, err=%v", r.Method, len(body), err)
		}
		auth := r.Header.Get("Authorization")
		switch {
		case r.Header.Get("If-Match") == `"abc-2"` && r.Header.Get("If-None-Match") == "" && strings.Contains(auth, ";if-match;"):
			w.WriteHeader(409)
		case r.Header.Get("If-None-Match") == "*" && r.Header.Get("If-Match") == "" && strings.Contains(auth, ";if-none-match;"):
			w.WriteHeader(412)
		default:
			t.Errorf("missing signed condition: %v", r.Header)
		}
	})
	got, tag, err := s.load(ctx)
	if err != nil || tag != `"abc-2"` || !bytes.Equal(got, data) {
		t.Fatalf("load: len=%d tag=%q err=%v", len(got), tag, err)
	}
	for _, value := range []string{"", tag} {
		if err := s.save(ctx, data, value); !errors.Is(err, errStatsConflict) {
			t.Fatalf("expected conflict: %v", err)
		}
	}
	for _, invalid := range []string{"*", "abc", `"a","b"`} {
		if err := s.save(ctx, nil, invalid); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
	s.key = "meta-big.json"
	if _, _, err := s.load(ctx); err == nil {
		t.Fatal("oversized read")
	}
	if err := s.save(ctx, append(data, 0), tag); err == nil {
		t.Fatal("oversized write")
	}
}

func TestStatsObjectProbe(t *testing.T) {
	for _, ignored := range []string{"neither", "If-Match", "If-None-Match"} {
		t.Run(ignored, func(t *testing.T) {
			var mu sync.Mutex
			var key, body string
			var deleted bool
			s := testStatsObject(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				path := strings.TrimPrefix(r.URL.Path, "/test/")
				if !isStatsObjectKey(path) || path == "meta.json" || (key != "" && key != path) {
					t.Errorf("unexpected probe key %q", path)
				}
				key = path
				switch r.Method {
				case http.MethodPut:
					data, _ := io.ReadAll(r.Body)
					if body != "" && ignored != "If-None-Match" && r.Header.Get("If-None-Match") == "*" {
						w.WriteHeader(412)
						return
					}
					if tag := r.Header.Get("If-Match"); ignored != "If-Match" && tag != "" && tag != `"current"` {
						w.WriteHeader(412)
						return
					}
					body = string(data)
				case http.MethodGet:
					w.Header().Set("ETag", `"current"`)
					io.WriteString(w, body)
				case http.MethodDelete:
					deleted = true
					w.WriteHeader(204)
				}
			})
			err := s.verifyConditions(context.Background())
			mu.Lock()
			defer mu.Unlock()
			if (err == nil) != (ignored == "neither") || !deleted {
				t.Fatalf("verify = %v, deleted=%v", err, deleted)
			}
		})
	}
}

func TestStatsObjectReservedKeys(t *testing.T) {
	for _, key := range []string{"meta.json", "meta-old.json", "metaXYZ.json"} {
		if !isStatsObjectKey(key) {
			t.Fatalf("not protected: %s", key)
		}
	}
	for _, key := range []string{"meta.txt", "meta/x.json", "a/meta.json", "other.json"} {
		if isStatsObjectKey(key) {
			t.Fatalf("unexpected reservation: %s", key)
		}
	}
}
