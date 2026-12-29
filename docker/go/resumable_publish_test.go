package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	"github.com/redis/go-redis/v9"
)

type publishingS3 struct {
	*fakeResumeS3
	deleted string
	reads   int
}

func (s *publishingS3) GetObjectWithContext(_ aws.Context, _ *s3.GetObjectInput, _ ...request.Option) (*s3.GetObjectOutput, error) {
	s.reads++
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(s.object))}, nil
}
func (s *publishingS3) DeleteObjectWithContext(_ aws.Context, in *s3.DeleteObjectInput, _ ...request.Option) (*s3.DeleteObjectOutput, error) {
	s.deleted = aws.StringValue(in.Key)
	return &s3.DeleteObjectOutput{}, nil
}

// Exercise the real single-request uploader against a disposable S3 endpoint.
func ordinaryUpload(t *testing.T, c *redisDedupCoordinator, body []byte) string {
	t.Helper()
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/s3/aws4_request") {
			t.Error("request not signed for configured S3 region")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "PUT" || !bytes.Equal(data, body) || !strings.HasPrefix(r.URL.Path, "/test/b/") {
			t.Errorf("unexpected storage request %s %s: %v", r.Method, r.URL.Path, err)
		}
		w.Header().Set("ETag", `"local"`)
	}))
	defer local.Close()
	priorUploader, priorBucket, priorCoordinator, priorShort, priorRecorder := uploader, bucketName, dedupCoordinator, enableShortURL, statsRecorder
	defer func() {
		uploader, bucketName, dedupCoordinator, enableShortURL, statsRecorder = priorUploader, priorBucket, priorCoordinator, priorShort, priorRecorder
	}()
	t.Setenv("S3_ENDPOINT", local.URL)
	t.Setenv("S3_REGION", "eu-west-1")
	t.Setenv("S3_FORCE_PATH_STYLE", "true")
	t.Setenv("S3_ACCESS_KEY_ID", "local")
	t.Setenv("S3_SECRET_ACCESS_KEY", "local")
	t.Setenv("S3_SESSION_TOKEN", "")
	t.Setenv("S3_BUCKET_NAME", "test")
	config, bucket, err := storageConfig()
	if err != nil {
		t.Fatal(err)
	}
	bucketName, dedupCoordinator, enableShortURL, statsRecorder = bucket, c, false, nil
	uploader = s3manager.NewUploader(session.Must(session.NewSession(config)))
	r := httptest.NewRequest("PUT", "https://upload.test/file.bin", bytes.NewReader(body))
	r.Header.Set("X-Expiration-Seconds", "7200")
	w := httptest.NewRecorder()
	handleUpload(w, r, false)
	if w.Code != 200 {
		t.Fatalf("ordinary upload %d: %s", w.Code, w.Body.String())
	}
	return strings.TrimPrefix(strings.Fields(w.Body.String())[0], "https://upload.test/")
}

func TestResumePublicationAndStatistics(t *testing.T) {
	previous, secret := dedupUploadEnabled, dedupSecret
	dedupUploadEnabled, dedupSecret = true, strings.Repeat("d", 32)
	t.Cleanup(func() { dedupUploadEnabled, dedupSecret = previous, secret })
	for _, mode := range []string{"existing blob", "new blob", "one time"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newResumeFixture(t)
			store := &publishingS3{fakeResumeS3: f.storage}
			f.server.s3 = store
			c := newRedisDedupCoordinator(f.server.db, "test:dedup", 5*time.Second, time.Second, time.Minute)
			f.server.dedup = c
			body := []byte("example")
			logical := dedupLogicalKey(resumeHash(body), dedupSecret)
			var physical, original string
			if mode == "existing blob" {
				original = ordinaryUpload(t, c, body)
				physical = f.server.db.HGet(ctx, c.aliasMapKey(), original).Val()
				if !isValidPhysicalBlobKey(physical) {
					t.Fatal("ordinary upload did not publish")
				}
			}
			if mode == "one time" {
				payload, _ := json.Marshal(map[string]any{"name": "example", "size": len(body), "fingerprint": resumeHash([]byte(resumeHash(body)))})
				if _, err := f.call("POST", "create", payload, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				f.create(t, body)
			}
			if _, err := f.call("PUT", "/parts/1", body, resumeHash(body)); err != nil {
				t.Fatal(err)
			}
			store.lostComplete = true
			if _, err := f.call("POST", "/complete", nil, ""); err == nil {
				t.Fatal("expected interrupted completion")
			}
			daily := f.server.stats.dailyKey(time.Now())
			if f.server.db.Exists(ctx, daily).Val() != 0 {
				t.Fatal("counted incomplete session")
			}
			var wg sync.WaitGroup
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, err := f.call("POST", "/complete", nil, "")
					var api *resumeError
					if err != nil && (!errors.As(err, &api) || api.status != 423) {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			result, err := f.call("POST", "/complete", nil, "")
			if err != nil {
				t.Fatal(err)
			}
			session, err := f.server.load(ctx, f.id)
			if err != nil {
				t.Fatal(err)
			}
			if session.State != "completed" || result["url"] != session.URL || store.completions != 1 {
				t.Fatalf("unexpected result %v", result)
			}
			stats := f.server.db.HGetAll(ctx, daily).Val()
			if stats["uploadCount"] != "1" || stats["uploadBytes"] != "7" {
				t.Fatalf("incorrect counters: %v", stats)
			}
			if mode == "one time" {
				if session.Alias != "" || store.reads != 0 || store.deleted != "" || strings.Contains(session.URL, "/b/") {
					t.Fatal("one-time upload entered dedup")
				}
				return
			}
			if store.reads != 1 || !strings.HasSuffix(session.URL, "/"+session.Alias) || !isValidAliasKey(session.Alias) || session.Alias == original {
				t.Fatal("invalid alias or redundant hashing")
			}
			if mode == "new blob" {
				physical = session.Key
				if store.deleted != "" {
					t.Fatal("deleted adopted object")
				}
			} else if store.deleted != session.Key || store.deleted == physical {
				t.Fatal("did not dispose only the duplicate")
			}
			if got := f.server.db.Get(ctx, c.activeKey(logical)).Val(); got != physical {
				t.Fatalf("wrong full hash mapping %s", got)
			}
			if got := f.server.db.HGet(ctx, c.aliasMapKey(), session.Alias).Val(); got != physical {
				t.Fatalf("wrong alias mapping %s", got)
			}
			if mode == "existing blob" {
				f.redis.SetTime(time.Now().Add(90 * time.Minute))
				if err := c.removeAlias(ctx, session.Alias); err != nil {
					t.Fatal(err)
				}
				if f.server.db.HExists(ctx, c.aliasMapKey(), session.Alias).Val() {
					t.Fatal("expired alias not removed")
				}
				if f.server.db.HGet(ctx, c.aliasMapKey(), original).Val() != physical {
					t.Fatal("original alias changed")
				}
			}
		})
	}
}

func TestResumeCleanupBackoff(t *testing.T) {
	f := newResumeFixture(t)
	ctx := context.Background()
	f.create(t, []byte("x"))
	lease, err := f.server.lock(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()
	f.server.db.ZAdd(ctx, resumePrefix+"expiry", redis.Z{Score: 1, Member: f.id})
	f.server.cleanup()
	if f.server.db.ZScore(ctx, resumePrefix+"expiry", f.id).Val() <= float64(time.Now().UnixMilli()) {
		t.Fatal("busy session remained first in cleanup queue")
	}
}
