package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type memoryArchive struct {
	data                        []byte
	reads, writes, conflicts    int
	loadErr, saveErr, verifyErr error
	afterSave                   func()
}

func (o *memoryArchive) load(context.Context) ([]byte, string, error) {
	o.reads++
	if o.data == nil {
		return nil, "", o.loadErr
	}
	return o.data, fmt.Sprintf(`"v%d"`, o.writes), o.loadErr
}
func (o *memoryArchive) verifyConditions(context.Context) error { return o.verifyErr }
func (o *memoryArchive) save(_ context.Context, b []byte, tag string) error {
	if o.saveErr != nil {
		return o.saveErr
	}
	if o.conflicts > 0 {
		o.conflicts--
		return errStatsConflict
	}
	if (o.data == nil && tag != "") || (o.data != nil && tag != fmt.Sprintf(`"v%d"`, o.writes)) {
		return errStatsConflict
	}
	o.data = b
	o.writes++
	if o.afterSave != nil {
		o.afterSave()
	}
	return nil
}

func archiveFixture(t *testing.T) (*statsArchiver, *memoryArchive, *miniredis.Miniredis, time.Time) {
	t.Helper()
	server := miniredis.RunT(t)
	now := time.Date(2026, 12, 29, 0, 10, 0, 0, time.UTC)
	server.SetTime(now)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	obj := &memoryArchive{}
	cfg := statsSettings{enabled: true, history: 367, retention: 72 * time.Hour, archiveTime: 10 * time.Minute, cache: time.Hour}
	return &statsArchiver{store: newRedisStatsStore(client, "test"), object: obj, cfg: cfg}, obj, server, now
}

func TestArchiveBootstrapLateWriteAndExpiry(t *testing.T) {
	a, o, db, now := archiveFixture(t)
	ctx := context.Background()
	s := a.store
	day := now.AddDate(0, 0, -1)
	old := now.AddDate(0, 0, -120)
	db.HSet(s.dailyKey(old), "uploadCount", "7")
	record := func(d time.Time, n int64) {
		t.Helper()
		if err := s.RecordTransferBatch(ctx, d, statsCounters{UploadCount: 1, UploadBytes: 99}, "writer", n); err != nil {
			t.Fatal(err)
		}
	}
	record(day, 1)
	record(now, 2)
	o.conflicts = 1
	o.afterSave = func() { record(day, 3); o.afterSave = nil }
	archive := func(at time.Time, count int64) {
		t.Helper()
		if err := a.archive(ctx, at); err != nil {
			t.Fatal(err)
		}
		m, err := decodeStatsMetadata(o.data)
		if err != nil {
			t.Fatal(err)
		}
		if m.Stats.Totals.UploadCount != count {
			t.Fatalf("unexpected totals %+v", m.Stats)
		}
	}
	archive(now, 8)
	if db.TTL(s.dailyKey(day)) != 0 || !s.client.SIsMember(ctx, s.pendingDaysKey(), day.Format(time.DateOnly)).Val() {
		t.Fatal("late write lost pending protection")
	}
	archive(now, 9)
	archive(now, 9)
	if o.writes != 2 {
		t.Fatalf("replay wrote %d times", o.writes)
	}
	if db.Exists(s.dailyKey(old)) {
		t.Fatal("expired legacy day not retired")
	}
	for _, key := range []string{s.dailyKey(day), s.receiptsKey(day)} {
		if got := db.TTL(key); got != 72*time.Hour-10*time.Minute {
			t.Fatalf("%s TTL %v", key, got)
		}
	}
	record(day, 4)
	if db.TTL(s.dailyKey(day)) != 0 || db.TTL(s.receiptsKey(day)) != 0 {
		t.Fatal("late update kept old TTL")
	}
	archive(now, 10)
	archive(now.AddDate(0, 0, 1).Add(-time.Minute), 10)
	archive(now.AddDate(0, 0, 1), 11)
	db.FastForward(5 * 24 * time.Hour)
	archive(now.AddDate(0, 0, 400), 11)
	m, _ := decodeStatsMetadata(o.data)
	if len(m.Stats.Daily) != 0 {
		t.Fatal("history was not pruned")
	}
}

func TestArchiveFailureKeepsRedisAndExistingObject(t *testing.T) {
	a, o, db, now := archiveFixture(t)
	ctx := context.Background()
	day := now.AddDate(0, 0, -1)
	s := a.store
	if err := s.RecordTransferBatch(ctx, day, statsCounters{DownloadCount: 2}, "writer", 1); err != nil {
		t.Fatal(err)
	}
	offline := errors.New("offline")
	checkFailure := func() {
		t.Helper()
		if a.archive(ctx, now) == nil {
			t.Fatal("expected failure")
		}
		if o.writes != 0 || db.TTL(s.dailyKey(day)) != 0 || !db.Exists(s.dailyKey(day)) {
			t.Fatal("failed archive discarded data")
		}
	}
	o.loadErr = offline
	checkFailure()
	o.loadErr = nil
	o.verifyErr = offline
	checkFailure()
	o.verifyErr = nil
	o.saveErr = offline
	checkFailure()
	o.saveErr = nil
	o.data = []byte(`{"version":1}`)
	checkFailure()
	o.data = nil
	o.conflicts = 3
	checkFailure()
	if err := a.archive(ctx, now); err != nil {
		t.Fatal(err)
	}
	db.Del(s.dailyKey(day))
	if err := a.archive(ctx, now); err != nil {
		t.Fatal(err)
	}
	if o.writes != 1 {
		t.Fatal("missing Redis hash overwrote archive")
	}
	o.data = nil
	if a.archive(ctx, now) == nil || o.writes != 1 {
		t.Fatal("recreated missing archive after successful migration")
	}
}

func TestArchivedAPIAllRangesAndStaleFallback(t *testing.T) {
	a, o, _, now := archiveFixture(t)
	h := statsAPIHandler{object: o, cfg: a.cfg, now: func() time.Time { return now }}
	get := func(days string, status int) statsResponse {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/stats?days="+days, nil))
		if w.Code != status {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		var response statsResponse
		if status == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
		}
		return response
	}
	get("7", 204)
	now = now.Add(2 * time.Minute)
	m := statsMetadata{Version: 1, CreatedAt: now, UpdatedAt: now, Stats: archivedStats{Timezone: "UTC", Through: "2026-12-28", Totals: statsCounters{UploadCount: 42}, Daily: map[string]statsCounters{"2026-12-28": {UploadCount: 2}}}}
	o.data, _ = json.Marshal(m)
	for _, days := range []string{"7", "30", "90"} {
		r := get(days, 200)
		if r.To != "2026-12-28" || r.Totals.UploadCount != 2 || r.Stale {
			t.Fatal("wrong window")
		}
	}
	r := get("all", 200)
	if r.Totals.UploadCount != 42 || len(r.Daily) != 367 || o.reads != 2 {
		t.Fatal("all ranges must share one snapshot")
	}
	now = now.Add(time.Hour)
	o.loadErr = errors.New("unavailable")
	if !get("7", 200).Stale || !get("all", 200).Stale || o.reads != 3 {
		t.Fatal("failed refresh did not preserve cached archive")
	}
}

func TestStatsArchiveSettings(t *testing.T) {
	for name, value := range map[string]string{"STATS_META_KEY": "b/private.json", "STATS_HISTORY_DAYS": "10", "STATS_ARCHIVE_TIME": "24:60", "STATS_FLUSH_INTERVAL_SECONDS": "0", "STATS_CACHE_TTL_SECONDS": "-1", "STATS_REDIS_RETENTION_HOURS": "never"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := readStatsSettings(); err == nil {
				t.Fatal("invalid setting accepted")
			}
		})
	}
}

func TestStatsDisabledDoesNotBlockResumable(t *testing.T) {
	f := newResumeFixture(t)
	store := f.server.stats
	f.server.stats = nil
	data := []byte("abc")
	f.create(t, data)
	if _, err := f.call("PUT", "/parts/1", data, resumeHash(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.call("POST", "/complete", nil, ""); err != nil {
		t.Fatal(err)
	}
	if f.redis.Exists(store.pendingDaysKey()) || f.redis.Exists(store.dailyKey(time.Now())) {
		t.Fatal("disabled statistics still recorded a transfer")
	}
}

func TestArchiveProtectedFromDownloadAndExpiry(t *testing.T) {
	for _, key := range []string{"meta.json", "meta-history.json"} {
		req := httptest.NewRequest(http.MethodGet, "/"+key, nil)
		w := httptest.NewRecorder()
		downloadFile(w, req, key)
		if w.Code != http.StatusNotFound {
			t.Fatalf("reserved key returned %d", w.Code)
		}
		// No storage client is configured in this test: neither path may touch S3.
		cleanupRegularObject(context.Background(), key, time.Unix(0, 0))
	}
}

func TestArchiveDoesNotReadLiveRedis(t *testing.T) {
	a, o, db, now := archiveFixture(t)
	ctx := context.Background()
	day := now.AddDate(0, 0, -1)
	if err := a.store.RecordTransferBatch(ctx, day, statsCounters{UploadCount: 1}, "writer", 1); err != nil {
		t.Fatal(err)
	}
	if err := a.archive(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := a.store.RecordTransferBatch(ctx, day, statsCounters{UploadCount: 3}, "writer", 2); err != nil {
		t.Fatal(err)
	}
	db.Close()
	handler := statsAPIHandler{object: o, cfg: a.cfg, now: func() time.Time { return now }}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/stats?days=all", nil))
	var got statsResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Totals.UploadCount != 1 {
		t.Fatalf("expected only the archived upload, got %d", got.Totals.UploadCount)
	}
}
