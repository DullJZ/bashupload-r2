package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestGCOrphanChecksReadersAtDiscoveryAndClaim(t *testing.T) {
	c, client, server := newTestDedupCoordinator(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	server.SetTime(now)
	physical := "b/" + strings.Repeat("a", 48)
	lease := func(expires time.Time) {
		t.Helper()
		if err := client.ZAdd(ctx, c.readersKey(physical), redis.Z{Score: float64(expires.UnixMilli()), Member: "reader"}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	lease(now.Add(time.Minute))
	if recorded, err := c.recordOrphanCandidate(ctx, physical, "unknown", now); err != nil || recorded {
		t.Fatalf("recorded with active reader: %v, %v", recorded, err)
	}
	lease(now)
	if recorded, err := c.recordOrphanCandidate(ctx, physical, "unknown", now); err != nil || !recorded {
		t.Fatalf("recorded after expiry: %v, %v", recorded, err)
	}
	lease(now.Add(time.Minute))
	if _, ok, err := c.prepareOrphanDelete(ctx, physical); err != nil || ok {
		t.Fatalf("claimed with new reader: %v, %v", ok, err)
	}
	if score, err := client.ZScore(ctx, c.orphanCandidatesKey(), physical).Result(); err != nil || int64(score) <= now.UnixMilli() {
		t.Fatalf("retry score: %v, %v", score, err)
	}
	server.SetTime(now.Add(time.Minute + dedupDeleteRetryDelay))
	if _, ok, err := c.prepareOrphanDelete(ctx, physical); err != nil || !ok {
		t.Fatalf("claimed after expiry: %v, %v", ok, err)
	}
}

func TestGCOrphanRecoversAbandonedClaim(t *testing.T) {
	c, _, server := newTestDedupCoordinator(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	server.SetTime(now)
	physical := "b/" + strings.Repeat("b", 48)
	if recorded, err := c.recordOrphanCandidate(ctx, physical, "unknown", now); err != nil || !recorded {
		t.Fatalf("recorded: %v, %v", recorded, err)
	}
	claim := func() string {
		t.Helper()
		token, ok, err := c.prepareOrphanDelete(ctx, physical)
		if err != nil || !ok {
			t.Fatalf("claimed: %v, %v", ok, err)
		}
		return token
	}
	checkDue := func(want int) {
		t.Helper()
		due, err := c.dueOrphanCandidates(ctx, 1)
		if err != nil || len(due) != want || (want == 1 && due[0] != physical) {
			t.Fatalf("want %d due, got %v, %v", want, due, err)
		}
	}
	advance := func() {
		now = now.Add(dedupDeleteMarkerTTL)
		server.FastForward(dedupDeleteMarkerTTL)
		server.SetTime(now)
	}
	old := claim()
	checkDue(0)
	advance()
	checkDue(1)
	current := claim()
	if err := c.finishOrphanDelete(ctx, physical, old); err == nil {
		t.Fatal("stale owner finished a reclaimed deletion")
	}
	if err := c.finishOrphanDelete(ctx, physical, current); err != nil {
		t.Fatal(err)
	}
	advance()
	checkDue(0)
}

type gcFailingLookup struct{ redis.UniversalClient }

func (gcFailingLookup) HGet(ctx context.Context, key, field string) *redis.StringCmd {
	return redis.NewStringResult("", context.DeadlineExceeded)
}

func TestGCMappingLookupFailureDoesNotQuarantine(t *testing.T) {
	c, client, _ := newTestDedupCoordinator(t)
	previous := dedupCoordinator
	dedupCoordinator = c
	t.Cleanup(func() { dedupCoordinator = previous })
	ctx := context.Background()
	physical := "b/" + strings.Repeat("c", 48)
	if err := client.ZAdd(ctx, c.gcKey(), redis.Z{Member: physical}).Err(); err != nil {
		t.Fatal(err)
	}
	c.client = gcFailingLookup{client}
	if err := cleanupDedupBlobs(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lookup error: %v", err)
	}
	if err := client.ZScore(ctx, c.gcKey(), physical).Err(); err != nil {
		t.Fatalf("lost GC job: %v", err)
	}
	if err := client.HGet(ctx, c.quarantineBlobsKey(), physical).Err(); !errors.Is(err, redis.Nil) {
		t.Fatalf("unexpected quarantine: %v", err)
	}
	c.client = client
	if err := cleanupDedupBlobs(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := client.HGet(ctx, c.quarantineBlobsKey(), physical).Err(); err != nil {
		t.Fatalf("missing mapping not quarantined: %v", err)
	}
}
