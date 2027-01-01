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
	"sync/atomic"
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

var errLostResumeReply = errors.New("lost Redis publication reply")

type loseResumeReply struct {
	fired       atomic.Bool
	afterCommit func()
}

func (*loseResumeReply) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*loseResumeReply) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *loseResumeReply) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err != nil || (cmd.Name() != "eval" && cmd.Name() != "evalsha") {
			return err
		}
		script, _ := cmd.Args()[1].(string)
		if script != finishResumeScript.Hash() && script != publishDedupAliasScript.Hash() && !strings.HasPrefix(script, resumeCommitLua) {
			return nil
		}
		if !h.fired.CompareAndSwap(false, true) {
			return nil
		}
		if h.afterCommit != nil {
			h.afterCommit()
		}
		cmd.SetErr(errLostResumeReply)
		return errLostResumeReply
	}
}

func TestResumePublicationAndStatistics(t *testing.T) {
	previous, secret := dedupUploadEnabled, dedupSecret
	dedupUploadEnabled, dedupSecret = true, strings.Repeat("d", 32)
	t.Cleanup(func() { dedupUploadEnabled, dedupSecret = previous, secret })
	for _, tc := range []struct {
		mode                       string
		dedupUploads, hits, misses float64
		loseReply                  bool
	}{
		{"existing blob", 1, 1, 1, false}, // ordinary miss, then resumable hit
		{"new blob", 0, 0, 1, false},
		{"one time", 0, 0, 0, false},
		{"existing blob", 1, 1, 1, true},
		{"new blob", 0, 0, 1, true},
		{"one time", 0, 0, 0, true},
	} {
		mode, name := tc.mode, tc.mode
		if tc.loseReply {
			name += "/lost Redis reply"
		}
		t.Run(name, func(t *testing.T) {
			regular := transferCounterDelta(t, "bashupload_uploads_total", "mode", "regular")
			dedup := transferCounterDelta(t, "bashupload_uploads_total", "mode", "dedup")
			resumed := transferCounterDelta(t, "bashupload_uploads_total", "mode", "resumable")
			hits := transferCounterDelta(t, "bashupload_dedup_total", "result", "hit")
			misses := transferCounterDelta(t, "bashupload_dedup_total", "result", "miss")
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
			uploaded := transferCounterDelta(t, "bashupload_uploaded_bytes_total", "", "")
			store.lostComplete = true
			if _, err := f.call("POST", "/complete", nil, ""); err == nil {
				t.Fatal("expected interrupted completion")
			}
			daily := f.server.stats.dailyKey(time.Now())
			if f.server.db.Exists(ctx, daily).Val() != 0 {
				t.Fatal("counted incomplete session")
			}
			resumed(0)
			uploaded(0)
			if tc.loseReply {
				hook := &loseResumeReply{}
				f.server.db.AddHook(hook)
				if _, err := f.call("POST", "/complete", nil, ""); err != nil || !hook.fired.Load() {
					t.Fatalf("reply lost = %v, completion error = %v", hook.fired.Load(), err)
				}
				resumed(1)
				uploaded(float64(len(body)))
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
			regular(0)
			dedup(tc.dedupUploads)
			resumed(1)
			uploaded(float64(len(body)))
			hits(tc.hits)
			misses(tc.misses)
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

func TestResumeUnconfirmedPublication(t *testing.T) {
	previous, secret := dedupUploadEnabled, dedupSecret
	dedupSecret = strings.Repeat("d", 32)
	t.Cleanup(func() { dedupUploadEnabled, dedupSecret = previous, secret })
	for _, fault := range []string{"other attempt", "missing receipt", "wrong mapping", "invalid record", "alias without receipt"} {
		t.Run(fault, func(t *testing.T) {
			dedupUploadEnabled = fault != "other attempt"
			f := newResumeFixture(t)
			store := &publishingS3{fakeResumeS3: f.storage}
			f.server.s3 = store
			c := newRedisDedupCoordinator(f.server.db, "test:dedup", 5*time.Second, time.Second, time.Minute)
			f.server.dedup = c
			body := []byte("example")
			var original string
			if dedupUploadEnabled {
				original = ordinaryUpload(t, c, body) // a confirmed hit would delete the candidate
			}
			f.create(t, body)
			if _, err := f.call("PUT", "/parts/1", body, resumeHash(body)); err != nil {
				t.Fatal(err)
			}
			resumed := transferCounterDelta(t, "bashupload_uploads_total", "mode", "resumable")
			uploaded := transferCounterDelta(t, "bashupload_uploaded_bytes_total", "", "")
			hits := transferCounterDelta(t, "bashupload_dedup_total", "result", "hit")
			misses := transferCounterDelta(t, "bashupload_dedup_total", "result", "miss")
			hook := &loseResumeReply{afterCommit: func() {
				key := resumePrefix + f.id
				raw, err := f.redis.Get(key)
				var session resumeSession
				if err != nil || json.Unmarshal([]byte(raw), &session) != nil || session.State != "completed" {
					t.Fatalf("expected completed session before losing reply: %v", err)
				}
				switch fault {
				case "other attempt":
					session.CommitID = resumeHash([]byte("another lease"))
					other, _ := json.Marshal(session)
					if err := f.redis.Set(key, string(other)); err != nil {
						t.Fatal(err)
					}
				case "missing receipt":
					f.redis.Del(key)
				case "wrong mapping":
					f.redis.HSet(c.aliasMapKey(), session.Alias, session.Key)
				case "invalid record":
					f.redis.HSet(c.aliasRecordsKey(), session.Alias, "{}")
				}
			}}
			if fault == "alias without receipt" {
				session, err := f.server.load(context.Background(), f.id)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{c.aliasMapKey(), c.aliasRecordsKey()} {
					f.redis.HSet(key, session.Alias, f.redis.HGet(key, original))
				}
			} else {
				f.server.db.AddHook(hook)
			}
			_, err := f.call("POST", "/complete", nil, "")
			if fault != "alias without receipt" && !hook.fired.Load() {
				t.Fatal("did not simulate Redis reply loss")
			}
			want := errLostResumeReply
			if dedupUploadEnabled {
				want = errDedupPublicationUnclear
			}
			if !errors.Is(err, want) || store.deleted != "" {
				t.Fatalf("unconfirmed publish: error=%v, deleted=%q", err, store.deleted)
			}
			resumed(0)
			uploaded(0)
			hits(0)
			misses(0)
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
