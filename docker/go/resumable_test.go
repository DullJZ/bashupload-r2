package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3iface"
	"github.com/redis/go-redis/v9"
)

type fakeResumeS3 struct {
	s3iface.S3API
	parts                       map[int64][]byte
	writes, completions, aborts int
	object                      []byte
	lostComplete, lostPart      bool
	failAbort                   bool
}

func (f *fakeResumeS3) CreateMultipartUploadWithContext(ctx aws.Context, input *s3.CreateMultipartUploadInput, options ...request.Option) (*s3.CreateMultipartUploadOutput, error) {
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("upload")}, nil
}
func (f *fakeResumeS3) UploadPartWithContext(ctx aws.Context, input *s3.UploadPartInput, options ...request.Option) (*s3.UploadPartOutput, error) {
	body, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	f.parts[*input.PartNumber] = body
	f.writes++
	if f.lostPart {
		f.lostPart = false
		return nil, errors.New("lost part response")
	}
	return &s3.UploadPartOutput{ETag: aws.String(resumeHash(body))}, nil
}
func (f *fakeResumeS3) HeadObjectWithContext(ctx aws.Context, input *s3.HeadObjectInput, options ...request.Option) (*s3.HeadObjectOutput, error) {
	if f.object == nil {
		return nil, awserr.New("NotFound", "missing", nil)
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(int64(len(f.object)))}, nil
}
func (f *fakeResumeS3) CompleteMultipartUploadWithContext(ctx aws.Context, input *s3.CompleteMultipartUploadInput, options ...request.Option) (*s3.CompleteMultipartUploadOutput, error) {
	f.completions++
	for _, part := range input.MultipartUpload.Parts {
		f.object = append(f.object, f.parts[*part.PartNumber]...)
	}
	if f.lostComplete {
		f.lostComplete = false
		return nil, errors.New("lost complete response")
	}
	return &s3.CompleteMultipartUploadOutput{}, nil
}
func (f *fakeResumeS3) AbortMultipartUploadWithContext(ctx aws.Context, input *s3.AbortMultipartUploadInput, options ...request.Option) (*s3.AbortMultipartUploadOutput, error) {
	if f.failAbort {
		return nil, errors.New("storage unavailable")
	}
	f.aborts++
	return &s3.AbortMultipartUploadOutput{}, nil
}

type resumeFixture struct {
	server    *resumeServer
	storage   *fakeResumeS3
	redis     *miniredis.Miniredis
	token, id string
}

func newResumeFixture(t *testing.T) *resumeFixture {
	t.Helper()
	// httptest uses the same client IP across cases. Keep quotas local to each fixture.
	previousLimiter := uploadLimiter
	uploadLimiter = &rateLimiter{limit: 10, window: time.Minute, entries: make(map[string]*rateLimitEntry)}
	t.Cleanup(func() { uploadLimiter = previousLimiter })
	db := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: db.Addr()})
	t.Cleanup(func() { client.Close() })
	storage := &fakeResumeS3{parts: map[int64][]byte{}}
	token := strings.Repeat("a", 64)
	return &resumeFixture{&resumeServer{db: client, stats: newRedisStatsStore(client, ""), s3: storage, slots: make(chan struct{}, 4)}, storage, db, token, resumeHash([]byte(token))}
}
func (f *resumeFixture) call(method, suffix string, body []byte, hash string) (map[string]interface{}, error) {
	path := "/api/uploads/" + f.id + suffix
	if suffix == "create" {
		path = "/api/uploads"
	}
	r := httptest.NewRequest(method, "https://upload.test"+path, bytes.NewReader(body))
	r.Header.Set("X-Upload-Token", f.token)
	r.Header.Set("X-Part-SHA256", hash)
	result, err := f.server.handle(r)
	if err != nil {
		return nil, err
	}
	return result.(map[string]interface{}), nil
}
func (f *resumeFixture) create(t *testing.T, chunks ...[]byte) {
	t.Helper()
	hashes := ""
	var size int
	for _, chunk := range chunks {
		hashes += resumeHash(chunk)
		size += len(chunk)
	}
	body, _ := json.Marshal(map[string]interface{}{"name": "file.bin", "size": size, "fingerprint": resumeHash([]byte(hashes)), "expirationSeconds": 3600})
	if _, err := f.call("POST", "create", body, ""); err != nil {
		t.Fatal(err)
	}
}
func requireResumeStatus(t *testing.T, err error, status int) {
	t.Helper()
	var apiError *resumeError
	if !errors.As(err, &apiError) || apiError.status != status {
		t.Fatalf("expected HTTP %d, got %v", status, err)
	}
}

func TestResumeAcrossReplicasAndLostResponses(t *testing.T) {
	f := newResumeFixture(t)
	first := bytes.Repeat([]byte{7}, int(resumePartSize))
	last := []byte("last chunk")
	f.create(t, first, last)
	if _, err := f.call("POST", "/complete", nil, ""); err == nil {
		t.Fatal("completed missing parts")
	}
	f.storage.lostPart = true
	if _, err := f.call("PUT", "/parts/1", first, resumeHash(first)); err == nil {
		t.Fatal("expected lost response")
	}
	// A second replica uses the same durable session and retries the identical part.
	f.server = &resumeServer{db: f.server.db, stats: f.server.stats, s3: f.storage, slots: make(chan struct{}, 4)}
	if _, err := f.call("PUT", "/parts/1", first, resumeHash(first)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.call("PUT", "/parts/1", first, resumeHash(first)); err != nil {
		t.Fatal(err)
	}
	if f.storage.writes != 2 {
		t.Fatalf("duplicate part rewritten: %d", f.storage.writes)
	}
	if _, err := f.call("PUT", "/parts/2", last, resumeHash(last)); err != nil {
		t.Fatal(err)
	}
	f.storage.lostComplete = true
	if _, err := f.call("POST", "/complete", nil, ""); err == nil {
		t.Fatal("expected lost completion")
	}
	recovered, err := f.call("GET", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if recovered["state"] != "completed" {
		t.Fatalf("state: %v", recovered)
	}
	expected := append(append([]byte{}, first...), last...)
	if !bytes.Equal(expected, f.storage.object) {
		t.Fatal("completed file corrupted")
	}
	f.storage.object = nil // Already consumed by a one-time download.
	again, err := f.call("POST", "/complete", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if again["url"] != recovered["url"] || f.storage.completions != 1 {
		t.Fatal("completion was not idempotent")
	}
}

func TestResumeValidatesSizeHashAndFileIdentity(t *testing.T) {
	f := newResumeFixture(t)
	body := []byte("abc")
	f.create(t, body)
	_, err := f.call("PUT", "/parts/2", body, resumeHash(body))
	requireResumeStatus(t, err, 400)
	_, err = f.call("PUT", "/parts/1", body, "bad")
	requireResumeStatus(t, err, 400)
	_, err = f.call("PUT", "/parts/1", body, strings.Repeat("0", 64))
	requireResumeStatus(t, err, 400)
	_, err = f.call("PUT", "/parts/1", []byte("abcd"), resumeHash([]byte("abcd")))
	requireResumeStatus(t, err, 413)
	f.storage.lostPart = true
	f.call("PUT", "/parts/1", body, resumeHash(body))
	_, err = f.call("PUT", "/parts/1", []byte("xyz"), resumeHash([]byte("xyz")))
	requireResumeStatus(t, err, 409)
	if _, err = f.call("PUT", "/parts/1", body, resumeHash(body)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	session, _ := f.server.load(ctx, f.id)
	session.Fingerprint = strings.Repeat("0", 64)
	raw, _ := json.Marshal(session)
	f.server.db.Set(ctx, resumePrefix+f.id, raw, 0)
	_, err = f.call("POST", "/complete", nil, "")
	requireResumeStatus(t, err, 409)
	if f.storage.completions != 0 {
		t.Fatal("published mismatched file")
	}
	original := f.token
	f.token = strings.Repeat("b", 64)
	_, err = f.call("GET", "", nil, "")
	requireResumeStatus(t, err, 404)
	f.token = original
}

func TestResumeCleanupAndLeaseFencing(t *testing.T) {
	f := newResumeFixture(t)
	f.create(t, []byte("a"))
	ctx := context.Background()
	lease, err := f.server.lock(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := f.server.load(ctx, f.id)
	session.ExpiresAt = time.Now().Add(-time.Hour).UnixMilli()
	if err := lease.save(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := f.server.cleanupOne(ctx, f.id); err == nil {
		t.Fatal("cleanup ignored active lock")
	}
	f.redis.FastForward(3 * time.Minute)
	next, err := f.server.lock(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.save(ctx, session); err == nil {
		t.Fatal("stale owner overwrote session")
	}
	lease.release()
	if f.server.db.Get(ctx, resumePrefix+f.id+":lock").Val() != next.token {
		t.Fatal("stale owner unlocked successor")
	}
	next.release()
	f.storage.failAbort = true
	if err := f.server.cleanupOne(ctx, f.id); err == nil {
		t.Fatal("ignored storage error")
	}
	if existing, _ := f.server.load(ctx, f.id); existing == nil {
		t.Fatal("lost retryable cleanup state")
	}
	f.storage.failAbort = false
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); f.server.cleanupOne(ctx, f.id) }()
	}
	wg.Wait()
	if f.storage.aborts != 1 {
		t.Fatalf("aborts: %d", f.storage.aborts)
	}
	if existing, _ := f.server.load(ctx, f.id); existing != nil {
		t.Fatal("expired session retained")
	}
}

func TestResumeLimitsMissingAndCancellation(t *testing.T) {
	f := newResumeFixture(t)
	_, err := f.call("GET", "", nil, "")
	requireResumeStatus(t, err, 404)
	oversized, _ := json.Marshal(map[string]interface{}{"name": "big", "size": maxUploadSize + 1, "fingerprint": strings.Repeat("0", 64)})
	_, err = f.call("POST", "create", oversized, "")
	requireResumeStatus(t, err, 413)
	f.create(t, []byte("a"))
	if _, err = f.call("DELETE", "", nil, ""); err != nil {
		t.Fatal(err)
	}
	_, err = f.call("PUT", "/parts/1", []byte("a"), resumeHash([]byte("a")))
	requireResumeStatus(t, err, 409)
	_, err = f.call("POST", "/complete", nil, "")
	requireResumeStatus(t, err, 409)
	if f.storage.aborts != 1 {
		t.Fatal("multipart not aborted")
	}
}

func TestResumableExpirationStartsAtCompletion(t *testing.T) {
	completed := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	head := &s3.HeadObjectOutput{LastModified: &completed, Metadata: map[string]*string{"Resumable": aws.String("true"), "Expirationseconds": aws.String("3600")}}
	applyResumableExpiration(head)
	if aws.StringValue(head.Metadata["Expirationtime"]) != "2026-01-01T13:00:00Z" {
		t.Fatal("expiration does not use completion time")
	}
	legacy := &s3.HeadObjectOutput{Metadata: map[string]*string{"Expirationtime": aws.String("legacy")}}
	applyResumableExpiration(legacy)
	if aws.StringValue(legacy.Metadata["Expirationtime"]) != "legacy" {
		t.Fatal("changed legacy expiration")
	}
}

func TestResumableHTTPEntryPoints(t *testing.T) {
	f := newResumeFixture(t)
	originalServer, originalPassword := resumable, password
	resumable, password = f.server, "test-password"
	t.Cleanup(func() { resumable, password = originalServer, originalPassword })
	for _, method := range []string{"GET", "PUT", "POST", "DELETE"} {
		response := httptest.NewRecorder()
		handleResumable(response, httptest.NewRequest(method, "https://upload.test/api/uploads", nil))
		if response.Code != 401 {
			t.Fatalf("%s bypassed authentication: %d", method, response.Code)
		}
	}
	preflight := httptest.NewRecorder()
	handleResumable(preflight, httptest.NewRequest("OPTIONS", "https://upload.test/api/uploads", nil))
	if preflight.Code != 204 || !strings.Contains(preflight.Header().Get("Access-Control-Allow-Headers"), "X-Part-SHA256") {
		t.Fatal("invalid CORS preflight")
	}
	f.create(t, []byte("file"))
	r := httptest.NewRequest("GET", "https://upload.test/api/uploads/"+f.id, nil)
	r.Header.Set("Authorization", "test-password")
	r.Header.Set("X-Upload-Token", f.token)
	response := httptest.NewRecorder()
	handleResumable(response, r)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"partSize":8388608`) {
		t.Fatalf("status request: %d %s", response.Code, response.Body.String())
	}
	config := httptest.NewRecorder()
	handleConfig(config, httptest.NewRequest("GET", "https://upload.test/api/config", nil))
	if !strings.Contains(config.Body.String(), `"resumable":true`) {
		t.Fatal("missing feature advertisement")
	}
	asset := httptest.NewRecorder()
	handleGetFile(asset, httptest.NewRequest("GET", "https://upload.test/resumable.js", nil))
	if asset.Code != 200 || !strings.Contains(asset.Body.String(), "startResumableUpload") {
		t.Fatal("embedded client asset unavailable")
	}
}

type expiredResumeS3 struct{ *fakeResumeS3 }

func (f *expiredResumeS3) CompleteMultipartUploadWithContext(ctx aws.Context, input *s3.CompleteMultipartUploadInput, options ...request.Option) (*s3.CompleteMultipartUploadOutput, error) {
	return nil, awserr.New("NoSuchUpload", "expired", nil)
}
func TestResumeStorageLifecycleExpiration(t *testing.T) {
	f := newResumeFixture(t)
	body := []byte("file")
	f.create(t, body)
	if _, err := f.call("PUT", "/parts/1", body, resumeHash(body)); err != nil {
		t.Fatal(err)
	}
	f.server.s3 = &expiredResumeS3{f.storage}
	_, err := f.call("POST", "/complete", nil, "")
	requireResumeStatus(t, err, 410)
	result, err := f.call("GET", "", nil, "")
	if err != nil || result["state"] != "cancelled" {
		t.Fatalf("expired upload state: %v %v", result, err)
	}
}
