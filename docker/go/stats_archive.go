package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

type statsSettings struct {
	enabled     bool
	key         string
	history     int
	retention   time.Duration
	flush       time.Duration
	archiveTime time.Duration
	retry       time.Duration
	cache       time.Duration
	refresh     time.Duration
}

func readStatsSettings() (statsSettings, error) {
	cfg := statsSettings{
		enabled: true, key: "meta.json", history: 367,
		retention: 72 * time.Hour, flush: 30 * time.Second, archiveTime: 10 * time.Minute,
		retry: 15 * time.Minute, cache: time.Hour, refresh: time.Hour,
	}
	if v := os.Getenv("STATS_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, errors.New("invalid STATS_ENABLED")
		}
		cfg.enabled = enabled
	}
	if key := os.Getenv("STATS_META_KEY"); key != "" {
		if !regexp.MustCompile(`^meta[A-Za-z0-9._-]{0,100}\.json$`).MatchString(key) {
			return cfg, errors.New("STATS_META_KEY must be a root-level meta*.json key")
		}
		cfg.key = key
	}
	if v := os.Getenv("STATS_HISTORY_DAYS"); v != "" {
		days, err := strconv.Atoi(v)
		if err != nil || days < 366 || days > 3660 {
			return cfg, errors.New("STATS_HISTORY_DAYS must be 366..3660")
		}
		cfg.history = days
	}
	if v := os.Getenv("STATS_ARCHIVE_TIME"); v != "" {
		clock, err := time.Parse("15:04", v)
		if err != nil {
			return cfg, errors.New("STATS_ARCHIVE_TIME must be HH:MM UTC")
		}
		cfg.archiveTime = time.Duration(clock.Hour()*60+clock.Minute()) * time.Minute
	}
	for name, target := range map[string]*time.Duration{
		"STATS_REDIS_RETENTION_HOURS":    &cfg.retention,
		"STATS_FLUSH_INTERVAL_SECONDS":   &cfg.flush,
		"STATS_ARCHIVE_RETRY_SECONDS":    &cfg.retry,
		"STATS_CACHE_TTL_SECONDS":        &cfg.cache,
		"STATS_REFRESH_INTERVAL_SECONDS": &cfg.refresh,
	} {
		v := os.Getenv(name)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 86400 {
			return cfg, fmt.Errorf("invalid %s", name)
		}
		unit := time.Second
		if name == "STATS_REDIS_RETENTION_HOURS" {
			unit = time.Hour
			if n > cfg.history*24 {
				return cfg, errors.New("Redis statistics retention exceeds archive history")
			}
		}
		*target = time.Duration(n) * unit
	}
	return cfg, nil
}

type statsMetadata struct {
	Version   int           `json:"version"`
	CreatedAt time.Time     `json:"createdAt"`
	UpdatedAt time.Time     `json:"updatedAt"`
	Stats     archivedStats `json:"stats"`
}
type archivedStats struct {
	Timezone string                   `json:"timezone"`
	Through  string                   `json:"archivedThrough"`
	Totals   statsCounters            `json:"totals"`
	Daily    map[string]statsCounters `json:"daily"`
}

func (c statsCounters) valid() bool {
	return c.UploadCount >= 0 && c.UploadBytes >= 0 && c.DownloadCount >= 0 && c.DownloadBytes >= 0 && c.PartialDownloadCount >= 0 && c.PartialDownloadBytes >= 0 && c.PartialDownloadBytes <= c.DownloadBytes
}

// A restored or missing Redis day must never decrement previously archived totals.
func (c statsCounters) delta(old statsCounters) (statsCounters, error) {
	d := statsCounters{
		UploadCount: c.UploadCount - old.UploadCount, UploadBytes: c.UploadBytes - old.UploadBytes,
		DownloadCount: c.DownloadCount - old.DownloadCount, DownloadBytes: c.DownloadBytes - old.DownloadBytes,
		PartialDownloadCount: c.PartialDownloadCount - old.PartialDownloadCount,
		PartialDownloadBytes: c.PartialDownloadBytes - old.PartialDownloadBytes,
	}
	if !c.valid() || !d.valid() {
		return statsCounters{}, errors.New("inconsistent or decreasing transfer counters")
	}
	return d, nil
}

func decodeStatsMetadata(data []byte) (*statsMetadata, error) {
	var m statsMetadata
	// Do not rewrite an unknown schema, even if it happens to contain stats.
	if !json.Valid(data) {
		return nil, errors.New("malformed statistics archive")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode statistics: %w", err)
	}
	s := m.Stats
	if m.Version != 1 || m.CreatedAt.IsZero() || m.UpdatedAt.Before(m.CreatedAt) || s.Timezone != "UTC" || s.Daily == nil || !s.Totals.valid() {
		return nil, errors.New("invalid statistics metadata")
	}
	if _, err := time.Parse(time.DateOnly, s.Through); err != nil {
		return nil, errors.New("invalid archive cutoff")
	}
	var sum statsCounters
	for day, c := range s.Daily {
		if _, err := time.Parse(time.DateOnly, day); err != nil || day > s.Through || !c.valid() {
			return nil, errors.New("invalid archived day")
		}
		sum.add(c)
		if !sum.valid() {
			return nil, errors.New("archived counters overflow")
		}
	}
	if _, err := s.Totals.delta(sum); err != nil {
		return nil, err
	}
	return &m, nil
}

// Check the exact snapshot again in Redis. A late write between GET and PUT
// persists its day and leaves it pending for the next archive instead of expiring it.
var confirmStatsDay = redis.NewScript(`
local fields = {'uploadCount','uploadBytes','downloadCount','downloadBytes','partialDownloadCount','partialDownloadBytes'}
local values = redis.call('HMGET', KEYS[1], unpack(fields))
for i=1,6 do
  if (values[i] or '0') ~= ARGV[i] then return 0 end
end
redis.call('EXPIREAT', KEYS[1], ARGV[7])
redis.call('EXPIREAT', KEYS[2], ARGV[7])
redis.call('SREM', KEYS[3], ARGV[8])
return 1`)

type statsStorage interface {
	load(context.Context) ([]byte, string, error)
	save(context.Context, []byte, string) error
	verifyConditions(context.Context) error
}

type statsArchiver struct {
	store    *redisStatsStore
	object   statsStorage
	cfg      statsSettings
	verified bool
}

func (a *statsArchiver) snapshot(ctx context.Context, cutoff time.Time, first bool) (map[string]statsCounters, error) {
	s := a.store
	dirty, err := s.client.SMembers(ctx, s.pendingDaysKey()).Result()
	if err != nil {
		return nil, err
	}
	dates := map[string]time.Time{}
	for _, day := range dirty {
		date, err := time.Parse(time.DateOnly, day)
		if err != nil {
			return nil, err
		}
		if !date.After(cutoff) {
			dates[day] = date
		}
	}
	// Bootstrap pre-upgrade hashes; subsequent runs also cover late legacy writes.
	days := int(a.cfg.retention/time.Hour/24) + 1
	if first {
		days = legacyStatsDays
	}
	for i := 0; i < days; i++ {
		date := cutoff.AddDate(0, 0, -i)
		dates[date.Format(time.DateOnly)] = date
	}
	commands := make(map[string]*redis.SliceCmd, len(dates))
	_, err = s.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for day, date := range dates {
			commands[day] = pipe.HMGet(ctx, s.dailyKey(date), statsFields...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rows := make(map[string]statsCounters)
	for day, cmd := range commands {
		values, err := cmd.Result()
		if err != nil {
			return nil, err
		}
		missing := true
		for _, v := range values {
			if v != nil {
				missing = false
				if _, err := strconv.ParseInt(fmt.Sprint(v), 10, 64); err != nil {
					return nil, fmt.Errorf("invalid Redis counters for %s", day)
				}
			}
		}
		if !missing {
			rows[day] = countersFromRedisValues(values)
		}
	}
	return rows, nil
}

func (a *statsArchiver) archive(ctx context.Context, now time.Time) error {
	now = now.UTC()
	cutoff := startOfUTCDay(now.Add(-a.cfg.archiveTime)).AddDate(0, 0, -1)
	checkpointKey := a.store.prefix + ":archived-through"
	checkpoint, err := a.store.client.Get(ctx, checkpointKey).Result()
	if err != nil && err != redis.Nil {
		return err
	}
	for attempt := 0; attempt < 3; attempt++ {
		data, etag, err := a.object.load(ctx)
		if err != nil {
			return err
		}
		m := &statsMetadata{Version: 1, CreatedAt: now, Stats: archivedStats{Timezone: "UTC", Daily: make(map[string]statsCounters)}}
		if data != nil {
			m, err = decodeStatsMetadata(data)
			if err != nil {
				return err
			}
		}
		if m.Stats.Through < checkpoint {
			return errors.New("statistics archive missing or older than Redis checkpoint; restore backup")
		}
		through := cutoff.Format(time.DateOnly)
		if m.UpdatedAt.After(now) || m.Stats.Through > through {
			return errors.New("statistics cutoff is in the future")
		}
		rows, err := a.snapshot(ctx, cutoff, checkpoint == "")
		if err != nil {
			return err
		}
		changed := m.Stats.Through != through
		for day, c := range rows {
			old, ok := m.Stats.Daily[day]
			if ok && old == c {
				continue
			}
			delta, err := c.delta(old)
			if err != nil {
				return fmt.Errorf("%s: %w", day, err)
			}
			m.Stats.Totals.add(delta)
			if !m.Stats.Totals.valid() {
				return errors.New("statistics overflow")
			}
			m.Stats.Daily[day] = c
			changed = true
		}
		oldest := cutoff.AddDate(0, 0, 1-a.cfg.history).Format(time.DateOnly)
		for day := range m.Stats.Daily {
			// Keep the baseline for an older pending day through its acknowledgement.
			if _, pending := rows[day]; day < oldest && !pending {
				delete(m.Stats.Daily, day)
				changed = true
			}
		}
		if changed {
			if !a.verified {
				if err := a.object.verifyConditions(ctx); err != nil {
					return err
				}
				a.verified = true
			}
			m.Stats.Through = through
			m.UpdatedAt = now
			raw, err := json.Marshal(m)
			if err != nil {
				return err
			}
			if err = a.object.save(ctx, raw, etag); errors.Is(err, errStatsConflict) {
				continue
			} else if err != nil {
				return err
			}
		}
		for day, c := range rows {
			date, _ := time.Parse(time.DateOnly, day)
			expires := date.AddDate(0, 0, 1).Add(a.cfg.retention)
			keys := []string{a.store.dailyKey(date), a.store.receiptsKey(date), a.store.pendingDaysKey()}
			if err := confirmStatsDay.Run(ctx, a.store.client, keys,
				c.UploadCount, c.UploadBytes, c.DownloadCount, c.DownloadBytes,
				c.PartialDownloadCount, c.PartialDownloadBytes, expires.Unix(), day).Err(); err != nil {
				return err
			}
		}
		if changed {
			log.Printf("Statistics archived through %s UTC (%d daily records)", through, len(m.Stats.Daily))
		}
		return a.store.client.Set(ctx, checkpointKey, through, 0).Err()
	}
	return errStatsConflict
}

func (a *statsArchiver) run(ctx context.Context) {
	for ctx.Err() == nil {
		now := time.Now().UTC()
		next := startOfUTCDay(now).Add(a.cfg.archiveTime)
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		if err := a.once(ctx); err != nil {
			log.Printf("Statistics archive failed: %v", err)
			if retry := time.Now().Add(a.cfg.retry); retry.Before(next) {
				next = retry
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (a *statsArchiver) once(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c := newRedisDedupCoordinator(a.store.client, a.store.prefix, defaultDedupLockTTL, defaultDedupLockWait, 0)
	lock, err := c.acquire(ctx, "stats-archive")
	if err != nil {
		return err
	}
	defer lock.Release(context.Background())
	return a.archive(ctx, time.Now())
}
