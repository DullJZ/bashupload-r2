package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// Compare deltas so tests can share the application registry in any order.
func transferCounterDelta(t *testing.T, name, label, value string) func(float64) {
	t.Helper()
	read := func() float64 {
		t.Helper()
		families, err := appMetrics.registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			for _, metric := range family.Metric {
				if label == "" && value == "" && len(metric.Label) == 0 {
					return metric.GetCounter().GetValue()
				}
				for _, pair := range metric.Label {
					if pair.GetName() == label && pair.GetValue() == value {
						return metric.GetCounter().GetValue()
					}
				}
			}
		}
		return 0
	}
	before := read()
	return func(want float64) {
		t.Helper()
		if got := read() - before; got != want {
			t.Errorf("%s{%s=%q} increased by %v, want %v", name, label, value, got, want)
		}
	}
}

func TestTransferMetricsWithoutStats(t *testing.T) {
	upload := transferCounterDelta(t, "bashupload_uploads_total", "mode", "regular")
	uploadBytes := transferCounterDelta(t, "bashupload_uploaded_bytes_total", "", "")
	downloadBytes := transferCounterDelta(t, "bashupload_downloaded_bytes_total", "", "")
	complete := transferCounterDelta(t, "bashupload_downloads_total", "result", "complete")
	partial := transferCounterDelta(t, "bashupload_downloads_total", "result", "partial")
	recordUploadTransfer(nil, 7, time.Now())
	recordDownloadTransfer(nil, 0, 0, nil, time.Now())
	recordDownloadTransfer(nil, 3, 5, nil, time.Now())
	recordDownloadTransfer(nil, 5, 5, io.ErrUnexpectedEOF, time.Now())
	recordDownloadTransfer(nil, 5, -1, nil, time.Now())
	upload(1)
	uploadBytes(7)
	downloadBytes(13)
	complete(1)
	partial(3)
}

func TestRedisStatsStoreRecordsTransfersAtomically(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := newRedisStatsStore(client, "test:stats:")

	completedAt := time.Date(2026, 8, 31, 1, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	server.SetTime(completedAt.UTC())
	if err := store.RecordTransferBatch(context.Background(), completedAt, statsCounters{
		UploadCount: 1,
		UploadBytes: 123,
	}, "writer-a", 1); err != nil {
		t.Fatalf("record upload: %v", err)
	}

	const concurrentDownloads = 25
	var waitGroup sync.WaitGroup
	for index := 0; index < concurrentDownloads; index++ {
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			if err := store.RecordTransferBatch(context.Background(), completedAt, statsCounters{
				DownloadBytes:        7,
				PartialDownloadCount: 1,
				PartialDownloadBytes: 7,
			}, fmt.Sprintf("writer-download-%d", index), 1); err != nil {
				t.Errorf("record partial download: %v", err)
			}
		}(index)
	}
	waitGroup.Wait()

	key := "test:stats:daily:2026-08-30"
	values, err := client.HMGet(context.Background(), key, statsFields...).Result()
	if err != nil {
		t.Fatalf("read hash: %v", err)
	}
	got := countersFromRedisValues(values)
	want := statsCounters{
		UploadCount:          1,
		UploadBytes:          123,
		DownloadBytes:        concurrentDownloads * 7,
		PartialDownloadCount: concurrentDownloads,
		PartialDownloadBytes: concurrentDownloads * 7,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected counters\n got: %#v\nwant: %#v", got, want)
	}

	if ttl := server.TTL(key); ttl != 0 {
		t.Fatal("unconfirmed statistics must not expire")
	}
	later := startOfUTCDay(completedAt).Add(23 * time.Hour)
	server.SetTime(later)
	if err := store.RecordTransferBatch(context.Background(), later, statsCounters{DownloadCount: 1}, "writer-a", 2); err != nil {
		t.Fatalf("record later transfer: %v", err)
	}
	if !client.SIsMember(context.Background(), store.pendingDaysKey(), "2026-08-30").Val() || server.TTL(key) != 0 {
		t.Fatal("day must remain pending until archive confirmation")
	}
}

func TestValidateRedisPrefixesRejectsSharedNamespace(t *testing.T) {
	for _, testCase := range []struct {
		stats string
		dedup string
		valid bool
	}{
		{stats: "bashupload:stats", dedup: "bashupload:dedup", valid: true},
		{stats: " shared: ", dedup: "shared", valid: false},
		{stats: "", dedup: "bashupload:dedup", valid: true},
	} {
		err := validateRedisPrefixes(testCase.stats, testCase.dedup)
		if (err == nil) != testCase.valid {
			t.Errorf("stats=%q dedup=%q valid=%t err=%v", testCase.stats, testCase.dedup, testCase.valid, err)
		}
	}
}

func TestRedisStatsStoreDeduplicatesRetriedBatch(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := newRedisStatsStore(client, "test:stats")
	completedAt := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	delta := statsCounters{UploadCount: 1, UploadBytes: 42}

	for attempt := 0; attempt < 2; attempt++ {
		if err := store.RecordTransferBatch(context.Background(), completedAt, delta, "writer-a", 1); err != nil {
			t.Fatalf("record batch attempt %d: %v", attempt+1, err)
		}
	}
	values, err := client.HMGet(context.Background(), store.dailyKey(completedAt), statsFields...).Result()
	if err != nil {
		t.Fatal(err)
	}
	if got := countersFromRedisValues(values); got != delta {
		t.Fatalf("retried batch counted more than once: %#v", got)
	}
}

func TestCopyDownloadWithStatsUsesCompletionTime(t *testing.T) {
	recorder := &captureStatsRecorder{}
	completedAt := time.Date(2026, 9, 22, 0, 0, 1, 0, time.UTC)
	if _, err := copyDownloadWithStats(io.Discard, strings.NewReader("x"), 1, recorder, func() time.Time { return completedAt }); err != nil {
		t.Fatal(err)
	}
	if len(recorder.recordedAt) != 1 || !recorder.recordedAt[0].Equal(completedAt) {
		t.Fatalf("completion time not used: %#v", recorder.recordedAt)
	}
}

// startTestServer runs the real handler wrapper so the inflightTracker is
// exercised the same way main() wires it.
func startTestServer(t *testing.T, inflight *inflightTracker, handler http.HandlerFunc) (*http.Server, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", trackInflight(inflight, handler))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return server, listener.Addr().String()
}

func totalRecorded(store *memoryStatsStore) statsCounters {
	store.mu.Lock()
	defer store.mu.Unlock()
	var total statsCounters
	for _, delta := range store.recorded {
		total.add(delta)
	}
	return total
}

func TestGracefulShutdownDrainsStatsAfterInflightHandlers(t *testing.T) {
	store := &memoryStatsStore{}
	recorder := newAsyncStatsRecorder(store, time.Hour)
	inflight := newInflightTracker()

	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	server, address := startTestServer(t, inflight, func(w http.ResponseWriter, r *http.Request) {
		close(handlerStarted)
		<-releaseHandler
		// A transfer that completes during the shutdown window must still be
		// counted; this is what makes Shutdown-before-drain ordering necessary.
		recordUploadTransfer(recorder, 7, time.Now())
		w.WriteHeader(http.StatusOK)
	})

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, err := http.Get("http://" + address + "/slow")
		if err == nil {
			_ = response.Body.Close()
		}
	}()

	<-handlerStarted

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		gracefulShutdown(server, recorder, inflight, 10*time.Second, 10*time.Second, 5*time.Second)
	}()

	// Let Shutdown begin while the handler is still in flight, then let the
	// handler finish and record its transfer.
	time.Sleep(100 * time.Millisecond)
	close(releaseHandler)

	select {
	case <-shutdownDone:
	case <-time.After(20 * time.Second):
		t.Fatal("gracefulShutdown did not return")
	}
	<-requestDone

	if total := totalRecorded(store); total != (statsCounters{UploadCount: 1, UploadBytes: 7}) {
		t.Fatalf("transfer completed during shutdown was not drained: %#v", total)
	}
}

// A handler that outlives Server.Shutdown's deadline still records a transfer
// when it finishes. The drain must wait for it instead of reporting "ignored
// after shutdown" and losing the counter.
func TestGracefulShutdownWaitsForHandlerOutlivingShutdownDeadline(t *testing.T) {
	store := &memoryStatsStore{}
	recorder := newAsyncStatsRecorder(store, time.Hour)
	inflight := newInflightTracker()

	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	server, address := startTestServer(t, inflight, func(w http.ResponseWriter, r *http.Request) {
		close(handlerStarted)
		<-releaseHandler
		recordUploadTransfer(recorder, 9, time.Now())
		w.WriteHeader(http.StatusOK)
	})

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, err := http.Get("http://" + address + "/slow")
		if err == nil {
			_ = response.Body.Close()
		}
	}()

	<-handlerStarted

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		// The HTTP budget expires well before the handler is released.
		gracefulShutdown(server, recorder, inflight, 100*time.Millisecond, 10*time.Second, 5*time.Second)
	}()

	time.Sleep(400 * time.Millisecond)
	close(releaseHandler)

	select {
	case <-shutdownDone:
	case <-time.After(20 * time.Second):
		t.Fatal("gracefulShutdown did not return")
	}
	<-requestDone

	if total := totalRecorded(store); total != (statsCounters{UploadCount: 1, UploadBytes: 9}) {
		t.Fatalf("handler finishing after the shutdown deadline was not drained: %#v", total)
	}
}

// A handler that never returns must not block process exit forever; the
// straggler window bounds the wait.
func TestGracefulShutdownGivesUpOnStuckHandler(t *testing.T) {
	store := &memoryStatsStore{}
	recorder := newAsyncStatsRecorder(store, time.Hour)
	inflight := newInflightTracker()

	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	server, address := startTestServer(t, inflight, func(w http.ResponseWriter, r *http.Request) {
		close(handlerStarted)
		<-releaseHandler
		w.WriteHeader(http.StatusOK)
	})

	go func() { _, _ = http.Get("http://" + address + "/slow") }()
	<-handlerStarted
	t.Cleanup(func() { close(releaseHandler) })

	startedAt := time.Now()
	gracefulShutdown(server, recorder, inflight, 100*time.Millisecond, 200*time.Millisecond, time.Second)
	if elapsed := time.Since(startedAt); elapsed > 5*time.Second {
		t.Fatalf("stuck handler blocked shutdown for %s", elapsed)
	}
}

func TestGracefulShutdownDrainsWithoutHTTPTraffic(t *testing.T) {
	store := &memoryStatsStore{}
	recorder := newAsyncStatsRecorder(store, time.Hour)
	recordUploadTransfer(recorder, 11, time.Now())

	// A server that never served traffic, as when ListenAndServe fails to bind.
	server := &http.Server{Addr: "127.0.0.1:0"}
	gracefulShutdown(server, recorder, newInflightTracker(), 5*time.Second, time.Second, 5*time.Second)

	if total := totalRecorded(store); total != (statsCounters{UploadCount: 1, UploadBytes: 11}) {
		t.Fatalf("accepted statistics were not drained: %#v", total)
	}
}

func TestTerminationBudgetFitsChartGracePeriod(t *testing.T) {
	// The Helm default grace period must exceed the shutdown budget, otherwise
	// SIGKILL truncates the drain. Keep these in sync with values.yaml.
	const chartGrace = 75 * time.Second
	if terminationBudget > chartGrace {
		t.Fatalf("termination budget %s exceeds the chart grace period %s", terminationBudget, chartGrace)
	}
}

func TestCloseStatsRecorderToleratesNil(t *testing.T) {
	if err := closeStatsRecorder(nil, time.Second); err != nil {
		t.Fatalf("nil recorder: %v", err)
	}
}

func TestAsyncStatsRecorderAggregatesBurstAndDrainsOnClose(t *testing.T) {
	store := &memoryStatsStore{}
	recorder := newAsyncStatsRecorder(store, time.Hour)
	completedAt := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	const transfers = 1000
	for index := 0; index < transfers; index++ {
		recordUploadTransfer(recorder, 3, completedAt)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := recorder.Close(ctx); err != nil {
		t.Fatalf("close recorder: %v", err)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	var total statsCounters
	for _, delta := range store.recorded {
		total.add(delta)
	}
	if total != (statsCounters{UploadCount: transfers, UploadBytes: transfers * 3}) {
		t.Fatalf("burst was not drained completely: %#v", total)
	}
}

func TestBuildStatsResponseUsesInclusiveUTCBoundaries(t *testing.T) {
	m := &statsMetadata{UpdatedAt: time.Date(2026, 9, 1, 7, 45, 30, 0, time.FixedZone("UTC+8", 8*60*60)), Stats: archivedStats{Through: "2026-08-31", Daily: map[string]statsCounters{
		"2026-08-28": {UploadCount: 100}, "2026-08-29": {UploadCount: 1, UploadBytes: 10}, "2026-08-31": {DownloadCount: 2, DownloadBytes: 20},
	}}}
	response := buildStatsResponse(m, 3, 367)

	if response.From != "2026-08-29" || response.To != "2026-08-31" || response.Days != 3 {
		t.Fatalf("unexpected boundaries: %#v", response)
	}
	if response.UpdatedAt != "2026-08-31T23:45:30Z" {
		t.Fatalf("unexpected updatedAt: %s", response.UpdatedAt)
	}
	if len(response.Daily) != 3 {
		t.Fatalf("unexpected daily length: %d", len(response.Daily))
	}
	if response.Daily[0].Date != "2026-08-29" || response.Daily[1].Date != "2026-08-30" || response.Daily[2].Date != "2026-08-31" {
		t.Fatalf("daily rows are not ascending and zero-filled: %#v", response.Daily)
	}
	if response.Daily[1].statsCounters != (statsCounters{}) {
		t.Fatalf("missing day was not zero-filled: %#v", response.Daily[1])
	}
	wantTotals := statsCounters{UploadCount: 1, UploadBytes: 10, DownloadCount: 2, DownloadBytes: 20}
	if response.Totals != wantTotals {
		t.Fatalf("unexpected totals: got %#v want %#v", response.Totals, wantTotals)
	}
}

func TestStatsHandlerValidationAndCache(t *testing.T) {
	now := time.Date(2026, 9, 1, 1, 0, 0, 0, time.UTC)
	obj := &memoryArchive{}
	obj.data, _ = json.Marshal(statsMetadata{Version: 1, CreatedAt: now, UpdatedAt: now, Stats: archivedStats{Timezone: "UTC", Through: "2026-08-31", Daily: map[string]statsCounters{}}})
	handler := &statsAPIHandler{object: obj, cfg: statsSettings{enabled: true, cache: time.Hour, history: 367}, now: func() time.Time { return now }}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("default request status: got %d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Cache-Control"); got != "public, max-age=0, s-maxage=5" {
		t.Fatalf("unexpected cache policy: %q", got)
	}
	var response statsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Days != 30 || len(response.Daily) != 30 || response.From != "2026-08-02" || response.To != "2026-08-31" {
		t.Fatalf("unexpected default response: %#v", response)
	}

	now = now.Add(time.Hour - time.Second)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if obj.reads != 1 {
		t.Fatalf("response was not cached: read calls=%d", obj.reads)
	}

	now = now.Add(time.Second)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if obj.reads != 2 {
		t.Fatalf("cache lived longer than one hour: read calls=%d", obj.reads)
	}

	for _, path := range []string{
		"/api/stats?days=0",
		"/api/stats?days=367",
		"/api/stats?days=abc",
		"/api/stats?days=",
		"/api/stats?days=1&days=2",
	} {
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: got status %d want %d", path, recorder.Code, http.StatusBadRequest)
		}
	}

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/stats", nil))
	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST validation: status=%d allow=%q", recorder.Code, recorder.Header().Get("Allow"))
	}

	recorder = httptest.NewRecorder()
	(&statsAPIHandler{}).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("disabled backend status: got %d", recorder.Code)
	}

	obj.loadErr = errors.New("offline")
	recorder = httptest.NewRecorder()
	(&statsAPIHandler{object: obj, cfg: handler.cfg, now: handler.now}).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/stats?days=1", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed backend status: got %d", recorder.Code)
	}
}

func TestTransferAccountingAndFailOpen(t *testing.T) {
	recorder := &captureStatsRecorder{}
	completedAt := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	recordUploadTransfer(recorder, 123, completedAt)
	recordDownloadTransfer(recorder, 100, 100, nil, completedAt)
	recordDownloadTransfer(recorder, 40, 100, errors.New("client disconnected"), completedAt)
	recordDownloadTransfer(recorder, 99, 100, nil, completedAt)
	recordDownloadTransfer(recorder, 0, 0, nil, completedAt)
	recordDownloadTransfer(recorder, 0, 100, errors.New("no payload sent"), completedAt)

	want := []statsCounters{
		{UploadCount: 1, UploadBytes: 123},
		{DownloadCount: 1, DownloadBytes: 100},
		{DownloadBytes: 40, PartialDownloadCount: 1, PartialDownloadBytes: 40},
		{DownloadBytes: 99, PartialDownloadCount: 1, PartialDownloadBytes: 99},
		{DownloadCount: 1},
		{PartialDownloadCount: 1},
	}
	if !reflect.DeepEqual(recorder.recorded, want) {
		t.Fatalf("unexpected transfer deltas\n got: %#v\nwant: %#v", recorder.recorded, want)
	}
}

func TestCopyDownloadWithStatsCountsActualBytes(t *testing.T) {
	recorder := &captureStatsRecorder{}
	completedAt := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	var complete bytes.Buffer
	written, err := copyDownloadWithStats(&complete, strings.NewReader("hello"), 5, recorder, func() time.Time { return completedAt })
	if err != nil || written != 5 || complete.String() != "hello" {
		t.Fatalf("complete copy: written=%d err=%v body=%q", written, err, complete.String())
	}

	var partial bytes.Buffer
	written, err = copyDownloadWithStats(&partial, io.MultiReader(strings.NewReader("abc"), errorReader{}), 5, recorder, func() time.Time { return completedAt })
	if err == nil || written != 3 || partial.String() != "abc" {
		t.Fatalf("partial copy: written=%d err=%v body=%q", written, err, partial.String())
	}

	var empty bytes.Buffer
	written, err = copyDownloadWithStats(&empty, strings.NewReader(""), 0, recorder, func() time.Time { return completedAt })
	if err != nil || written != 0 {
		t.Fatalf("empty copy: written=%d err=%v", written, err)
	}

	want := []statsCounters{
		{DownloadCount: 1, DownloadBytes: 5},
		{DownloadBytes: 3, PartialDownloadCount: 1, PartialDownloadBytes: 3},
		{DownloadCount: 1},
	}
	if !reflect.DeepEqual(recorder.recorded, want) {
		t.Fatalf("unexpected copied transfer deltas\n got: %#v\nwant: %#v", recorder.recorded, want)
	}
}

func TestAsyncStatsRecorderIsFailOpen(t *testing.T) {
	failingStore := &memoryStatsStore{recordErr: errors.New("redis unavailable")}
	recorder := newAsyncStatsRecorder(failingStore, 10*time.Millisecond)

	var logs synchronizedBuffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	startedAt := time.Now()
	recordUploadTransfer(recorder, 7, time.Now())
	if elapsed := time.Since(startedAt); elapsed > 100*time.Millisecond {
		t.Fatalf("stats recording blocked transfer path for %s", elapsed)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		failingStore.mu.Lock()
		recorded := len(failingStore.recorded)
		failingStore.mu.Unlock()
		if recorded == 1 && strings.Contains(logs.String(), "Stats recording failed; retrying") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	failingStore.mu.Lock()
	recorded := len(failingStore.recorded)
	failingStore.recordErr = nil
	failingStore.mu.Unlock()
	if recorded != 1 {
		t.Fatalf("stats failure was not attempted: records=%d logs=%q", recorded, logs.String())
	}
	recorder.signal()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := recorder.Close(ctx); err != nil {
		t.Fatalf("close recorder: %v", err)
	}
	failingStore.mu.Lock()
	defer failingStore.mu.Unlock()
	if len(failingStore.recorded) != 2 || failingStore.recorded[1] != (statsCounters{UploadCount: 1, UploadBytes: 7}) {
		t.Fatalf("failed batch was not retried intact: %#v", failingStore.recorded)
	}
}

type captureStatsRecorder struct {
	recordedAt []time.Time
	recorded   []statsCounters
}

func (r *captureStatsRecorder) Record(completedAt time.Time, delta statsCounters) {
	r.recordedAt = append(r.recordedAt, completedAt)
	r.recorded = append(r.recorded, delta)
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) {
	return 0, errors.New("read interrupted")
}

type synchronizedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

type memoryStatsStore struct {
	mu sync.Mutex

	recordErr  error
	recordedAt []time.Time
	recorded   []statsCounters
}

func (s *memoryStatsStore) RecordTransferBatch(_ context.Context, completedAt time.Time, delta statsCounters, _ string, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordedAt = append(s.recordedAt, completedAt)
	s.recorded = append(s.recorded, delta)
	return s.recordErr
}
