package main

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	defaultStatsRedisPrefix = "bashupload:stats"
	legacyStatsDays         = 367

	statsRecordTimeout = 2 * time.Second
	statsRetryInterval = time.Second
	// httpShutdownTimeout bounds how long Server.Shutdown waits for in-flight
	// handlers after a stop signal. Statistics are drained only after that
	// completes, so statsDrainTimeout is a separate budget rather than shared.
	httpShutdownTimeout = 30 * time.Second
	// Server.Shutdown returns when httpShutdownTimeout expires even if handlers
	// are still running, and a handler that finishes afterwards still records a
	// transfer. httpStragglerTimeout is the extra window spent waiting for those
	// handlers before the drain, which would otherwise discard their counters.
	httpStragglerTimeout = 15 * time.Second
	statsDrainTimeout    = 30 * time.Second
	// terminationBudget is the total a container needs before SIGKILL. Pods must
	// be configured above this; the Helm chart validates its grace period.
	terminationBudget = httpShutdownTimeout + httpStragglerTimeout + statsDrainTimeout
)

var statsFields = []string{
	"uploadCount",
	"uploadBytes",
	"downloadCount",
	"downloadBytes",
	"partialDownloadCount",
	"partialDownloadBytes",
}

var recordTransferScript = redis.NewScript(`
local lastBatch = redis.call("HGET", KEYS[2], ARGV[8])
if lastBatch and tonumber(lastBatch) >= tonumber(ARGV[9]) then
  return 0
end

local fields = {
  "uploadCount",
  "uploadBytes",
  "downloadCount",
  "downloadBytes",
  "partialDownloadCount",
  "partialDownloadBytes"
}

for index, field in ipairs(fields) do
  local delta = tonumber(ARGV[index])
  if delta ~= 0 then
    redis.call("HINCRBY", KEYS[1], field, delta)
  end
end

redis.call("PERSIST", KEYS[1])
redis.call("HSET", KEYS[2], ARGV[8], ARGV[9])
redis.call("PERSIST", KEYS[2])
redis.call("SADD", KEYS[3], ARGV[7])
return 1
`)

type statsCounters struct {
	UploadCount          int64 `json:"uploadCount"`
	UploadBytes          int64 `json:"uploadBytes"`
	DownloadCount        int64 `json:"downloadCount"`
	DownloadBytes        int64 `json:"downloadBytes"`
	PartialDownloadCount int64 `json:"partialDownloadCount"`
	PartialDownloadBytes int64 `json:"partialDownloadBytes"`
}

type dailyStats struct {
	Date string `json:"date"`
	statsCounters
}

type statsResponse struct {
	Stale     bool          `json:"stale,omitempty"`
	From      string        `json:"from"`
	To        string        `json:"to"`
	Days      int           `json:"days"`
	UpdatedAt string        `json:"updatedAt"`
	Totals    statsCounters `json:"totals"`
	Daily     []dailyStats  `json:"daily"`
}

type StatsStore interface {
	RecordTransferBatch(context.Context, time.Time, statsCounters, string, int64) error
}

type redisStatsStore struct {
	client redis.UniversalClient
	prefix string
}

func normalizeRedisPrefix(prefix, fallback string) string {
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), ":")
	if prefix == "" {
		return fallback
	}
	return prefix
}

func validateRedisPrefixes(statsPrefix, dedupPrefix string) error {
	statsPrefix = normalizeRedisPrefix(statsPrefix, defaultStatsRedisPrefix)
	dedupPrefix = normalizeRedisPrefix(dedupPrefix, defaultDedupRedisPrefix)
	if statsPrefix == dedupPrefix {
		return fmt.Errorf("STATS_REDIS_PREFIX and DEDUP_REDIS_PREFIX must be different")
	}
	return nil
}

func newRedisStatsStoreFromURL(rawURL, prefix string) (*redisStatsStore, error) {
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}

	options.DialTimeout = statsRecordTimeout
	options.ReadTimeout = statsRecordTimeout
	options.WriteTimeout = statsRecordTimeout
	options.PoolTimeout = statsRecordTimeout

	return newRedisStatsStore(redis.NewClient(options), prefix), nil
}

func newRedisStatsStore(client redis.UniversalClient, prefix string) *redisStatsStore {
	return &redisStatsStore{
		client: client,
		prefix: normalizeRedisPrefix(prefix, defaultStatsRedisPrefix),
	}
}

func (s *redisStatsStore) RecordTransferBatch(ctx context.Context, completedAt time.Time, delta statsCounters, writerID string, sequence int64) error {
	if writerID == "" || sequence <= 0 {
		return errors.New("record transfer: invalid batch identity")
	}
	key := s.dailyKey(completedAt)
	receiptsKey := s.receiptsKey(completedAt)
	_, err := recordTransferScript.Run(ctx, s.client, []string{key, receiptsKey, s.pendingDaysKey()},
		delta.UploadCount,
		delta.UploadBytes,
		delta.DownloadCount,
		delta.DownloadBytes,
		delta.PartialDownloadCount,
		delta.PartialDownloadBytes,
		completedAt.UTC().Format(time.DateOnly),
		writerID,
		sequence,
	).Result()
	if err != nil {
		return fmt.Errorf("record transfer: %w", err)
	}
	return nil
}

type transferStatsRecorder interface {
	Record(time.Time, statsCounters)
}

type asyncStatsRecorder struct {
	store    StatsStore
	writerID string

	mu           sync.Mutex
	pending      map[time.Time]statsCounters
	nextSequence int64
	closed       bool

	wake      chan struct{}
	abort     chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	abortOnce sync.Once
}

func newAsyncStatsRecorder(store StatsStore, interval time.Duration) *asyncStatsRecorder {
	if store == nil {
		return nil
	}

	writerID, err := newStatsWriterID()
	if err != nil {
		log.Printf("Statistics disabled: generate writer ID: %v", err)
		return nil
	}
	recorder := &asyncStatsRecorder{
		store:    store,
		writerID: writerID,
		pending:  make(map[time.Time]statsCounters),
		wake:     make(chan struct{}, 1),
		abort:    make(chan struct{}),
		done:     make(chan struct{}),
	}
	go recorder.run(interval)
	return recorder
}

func newStatsWriterID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := cryptorand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func (r *asyncStatsRecorder) Record(completedAt time.Time, delta statsCounters) {
	if r == nil {
		return
	}

	day := startOfUTCDay(completedAt)
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		log.Printf("Stats recording ignored after shutdown")
		return
	}
	combined := r.pending[day]
	combined.add(delta)
	r.pending[day] = combined
	r.mu.Unlock()
}

func (r *asyncStatsRecorder) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		r.signal()
	})

	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		r.abortOnce.Do(func() { close(r.abort) })
		return ctx.Err()
	}
}

func (r *asyncStatsRecorder) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *asyncStatsRecorder) run(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer close(r.done)
	for {
		select {
		case <-ticker.C:
		case <-r.wake:
		case <-r.abort:
			return
		}
		// Detach one window so new events never trigger extra writes during a flush.
		r.mu.Lock()
		pending, closed := r.pending, r.closed
		r.pending = make(map[time.Time]statsCounters)
		r.mu.Unlock()
		for day, delta := range pending {
			r.nextSequence++
			for {
				ctx, cancel := context.WithTimeout(context.Background(), statsRecordTimeout)
				err := r.store.RecordTransferBatch(ctx, day, delta, r.writerID, r.nextSequence)
				cancel()
				if err == nil {
					break
				}
				log.Printf("Stats recording failed; retrying: %v", err)
				select {
				case <-time.After(statsRetryInterval):
				case <-r.abort:
					return
				}
			}
		}
		if closed {
			return
		}
	}
}

func (s *redisStatsStore) pendingDaysKey() string { return s.prefix + ":pending-days" }

func (s *redisStatsStore) dailyKey(date time.Time) string {
	return s.prefix + ":daily:" + date.UTC().Format(time.DateOnly)
}

func (s *redisStatsStore) receiptsKey(date time.Time) string {
	return s.prefix + ":receipts:" + date.UTC().Format(time.DateOnly)
}

func countersFromRedisValues(values []interface{}) statsCounters {
	counters := make([]int64, len(statsFields))
	for index, value := range values {
		if value == nil {
			continue
		}
		parsed, err := strconv.ParseInt(fmt.Sprint(value), 10, 64)
		if err == nil {
			counters[index] = parsed
		}
	}

	return statsCounters{
		UploadCount:          counters[0],
		UploadBytes:          counters[1],
		DownloadCount:        counters[2],
		DownloadBytes:        counters[3],
		PartialDownloadCount: counters[4],
		PartialDownloadBytes: counters[5],
	}
}

func parseStatsDays(r *http.Request) (int, error) {
	values, present := r.URL.Query()["days"]
	if !present {
		return 30, nil
	}
	if len(values) != 1 || values[0] == "" {
		return 0, fmt.Errorf("days must be an integer from 1 through 366")
	}

	if values[0] == "all" {
		return 0, nil
	}
	days, err := strconv.Atoi(values[0])
	if err != nil || days < 1 || days > 366 {
		return 0, fmt.Errorf("days must be an integer from 1 through 366")
	}
	return days, nil
}

func writeStatsJSON(w http.ResponseWriter, response statsResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=0, s-maxage=5")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Stats response encoding failed: %v", err)
	}
}

func startOfUTCDay(value time.Time) time.Time {
	value = value.UTC()
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, time.UTC)
}

func (c *statsCounters) add(other statsCounters) {
	c.UploadCount += other.UploadCount
	c.UploadBytes += other.UploadBytes
	c.DownloadCount += other.DownloadCount
	c.DownloadBytes += other.DownloadBytes
	c.PartialDownloadCount += other.PartialDownloadCount
	c.PartialDownloadBytes += other.PartialDownloadBytes
}

func recordUploadTransfer(recorder transferStatsRecorder, payloadBytes int64, completedAt time.Time) {
	recordUploadByMode(recorder, "regular", payloadBytes, completedAt)
}

func recordUploadByMode(recorder transferStatsRecorder, mode string, payloadBytes int64, completedAt time.Time) {
	observeUpload(mode, payloadBytes)
	if recorder == nil {
		return
	}
	recorder.Record(completedAt, statsCounters{
		UploadCount: 1,
		UploadBytes: payloadBytes,
	})
}

func recordDownloadTransfer(recorder transferStatsRecorder, payloadBytes, expectedBytes int64, copyErr error, completedAt time.Time) {
	complete := copyErr == nil && expectedBytes >= 0 && payloadBytes == expectedBytes
	observeDownload(payloadBytes, complete)

	delta := statsCounters{DownloadBytes: payloadBytes}
	if complete {
		delta.DownloadCount = 1
	} else {
		delta.PartialDownloadCount = 1
		delta.PartialDownloadBytes = payloadBytes
	}
	if recorder != nil {
		recorder.Record(completedAt, delta)
	}
}

func copyDownloadWithStats(dst io.Writer, src io.Reader, expectedBytes int64, recorder transferStatsRecorder, now func() time.Time) (int64, error) {
	payloadBytes, copyErr := io.Copy(dst, src)
	recordDownloadTransfer(recorder, payloadBytes, expectedBytes, copyErr, now())
	return payloadBytes, copyErr
}
