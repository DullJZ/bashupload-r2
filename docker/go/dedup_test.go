package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/redis/go-redis/v9"
)

func newTestDedupCoordinator(t *testing.T) (*redisDedupCoordinator, *redis.Client, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return newRedisDedupCoordinator(client, "test:dedup", 5*time.Second, time.Second, time.Minute), client, server
}

func testAliasRecord(physical string, createdAt, expiresAt time.Time) aliasRecord {
	return aliasRecord{
		Version:     dedupAliasVersion,
		BlobKey:     physical,
		CreatedAt:   createdAt.UTC().UnixMilli(),
		ExpiresAt:   expiresAt.UTC().UnixMilli(),
		ContentType: "text/plain; charset=utf-8",
		Size:        7,
	}
}

func publishTestAlias(t *testing.T, coordinator *redisDedupCoordinator, logical, physical, alias string, record aliasRecord) bool {
	t.Helper()
	ctx := context.Background()
	pending, err := coordinator.reservePending(ctx, physical)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := coordinator.acquire(ctx, logical)
	if err != nil {
		pending.Release(ctx)
		t.Fatal(err)
	}
	selected, adopted, err := coordinator.publishAlias(ctx, lock, pending, logical, alias, record, time.Hour)
	lock.Release(ctx)
	pending.Release(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if selected.BlobKey == "" {
		t.Fatal("publish returned an empty physical key")
	}
	return adopted
}

func TestPublishAliasAtomicallyStoresCompleteRedisMetadata(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	ctx := context.Background()
	logical := strings.Repeat("a", 64)
	physical := "b/" + strings.Repeat("b", 48)
	alias := "a/" + strings.Repeat("c", 48)
	now := time.Now().UTC().Truncate(time.Second)
	record := testAliasRecord(physical, now, now.Add(time.Hour))

	if !publishTestAlias(t, coordinator, logical, physical, alias, record) {
		t.Fatal("first physical candidate was not adopted")
	}

	payload, err := client.HGet(ctx, coordinator.aliasRecordsKey(), alias).Result()
	if err != nil {
		t.Fatal(err)
	}
	var stored aliasRecord
	if err := json.Unmarshal([]byte(payload), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Version != dedupAliasVersion || stored.BlobKey != physical || stored.ContentType != record.ContentType || stored.Size != record.Size || stored.CreatedAt <= 0 || stored.ExpiresAt-stored.CreatedAt != time.Hour.Milliseconds() {
		t.Fatalf("stored alias = %+v", stored)
	}
	if got, err := client.HGet(ctx, coordinator.aliasMapKey(), alias).Result(); err != nil || got != physical {
		t.Fatalf("alias map = %q, %v", got, err)
	}
	if got, err := client.HGet(ctx, coordinator.blobLogicalKey(), physical).Result(); err != nil || got != logical {
		t.Fatalf("logical map = %q, %v", got, err)
	}
	if got, err := client.Get(ctx, coordinator.activeKey(logical)).Result(); err != nil || got != physical {
		t.Fatalf("active blob = %q, %v", got, err)
	}
	if _, err := client.ZScore(ctx, coordinator.pendingKey(), physical).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("adopted blob remains pending: %v", err)
	}
	if score, err := client.ZScore(ctx, coordinator.refsKey(physical), alias).Result(); err != nil || int64(score) != stored.ExpiresAt {
		t.Fatalf("reference score = %v, %v", score, err)
	}
}

func TestDuplicatePublishUsesActiveBlobAndLeavesCandidateUnmapped(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	ctx := context.Background()
	logical := strings.Repeat("1", 64)
	first := "b/" + strings.Repeat("2", 48)
	second := "b/" + strings.Repeat("3", 48)
	firstAlias := "a/" + strings.Repeat("4", 48)
	secondAlias := "a/" + strings.Repeat("5", 48)
	now := time.Now().UTC().Truncate(time.Second)
	publishTestAlias(t, coordinator, logical, first, firstAlias, testAliasRecord(first, now, now.Add(time.Hour)))

	pending, err := coordinator.reservePending(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Release(ctx)
	lock, err := coordinator.acquire(ctx, logical)
	if err != nil {
		t.Fatal(err)
	}
	record := testAliasRecord(second, now, now.Add(2*time.Hour))
	if owner, err := client.Get(ctx, lock.key).Result(); err != nil || owner != lock.token {
		t.Fatalf("lock owner before duplicate publish = %q want %q err=%v", owner, lock.token, err)
	}
	selected, adopted, err := coordinator.publishAlias(ctx, lock, pending, logical, secondAlias, record, 2*time.Hour)
	lock.Release(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if selected.BlobKey != first || adopted {
		t.Fatalf("duplicate selected=%q adopted=%t", selected.BlobKey, adopted)
	}
	payload, err := client.HGet(ctx, coordinator.aliasRecordsKey(), secondAlias).Result()
	if err != nil {
		t.Fatal(err)
	}
	var stored aliasRecord
	if err := json.Unmarshal([]byte(payload), &stored); err != nil || stored.BlobKey != first {
		t.Fatalf("duplicate alias record = %+v, %v", stored, err)
	}
	if _, err := client.HGet(ctx, coordinator.blobLogicalKey(), second).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("discarded candidate gained a logical mapping: %v", err)
	}
	if _, err := client.ZScore(ctx, coordinator.pendingKey(), second).Result(); err != nil {
		t.Fatalf("discarded candidate lost pending cleanup marker: %v", err)
	}
}

func TestResolveAliasAndReaderLeaseUseRedisTimeAtomically(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	logical := strings.Repeat("6", 64)
	physical := "b/" + strings.Repeat("7", 48)
	alias := "a/" + strings.Repeat("8", 48)
	record := testAliasRecord(physical, redisNow.Add(-time.Hour), redisNow.Add(time.Hour))
	publishTestAlias(t, coordinator, logical, physical, alias, record)

	resolved, lease, err := coordinator.resolveAliasAndAcquireReader(context.Background(), alias)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	if resolved.BlobKey != record.BlobKey || resolved.ContentType != record.ContentType || resolved.Size != record.Size || resolved.ExpiresAt-resolved.CreatedAt != time.Hour.Milliseconds() {
		t.Fatalf("resolved record = %+v", resolved)
	}
	if score, err := client.ZScore(context.Background(), coordinator.readersKey(physical), lease.token).Result(); err != nil || int64(score) != redisNow.Add(defaultDedupReaderTTL).UnixMilli() {
		t.Fatalf("reader expiry = %v, %v", score, err)
	}
}

func TestResolveExpiredAliasRemovesItAndSchedulesBlob(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	logical := strings.Repeat("9", 64)
	physical := "b/" + strings.Repeat("a", 48)
	alias := "a/" + strings.Repeat("b", 48)
	record := testAliasRecord(physical, redisNow.Add(-2*time.Hour), redisNow.Add(-time.Hour))
	payload, _ := json.Marshal(record)
	if err := client.HSet(context.Background(), coordinator.aliasRecordsKey(), alias, payload).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(context.Background(), coordinator.aliasMapKey(), alias, physical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(context.Background(), coordinator.aliasesKey(), redis.Z{Score: float64(record.ExpiresAt), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(context.Background(), coordinator.blobLogicalKey(), physical, logical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(context.Background(), coordinator.refsKey(physical), redis.Z{Score: float64(record.ExpiresAt), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}

	_, lease, err := coordinator.resolveAliasAndAcquireReader(context.Background(), alias)
	if !errors.Is(err, errDedupAliasExpired) || lease != nil {
		t.Fatalf("expired resolve lease=%v err=%v", lease, err)
	}
	if _, err := client.HGet(context.Background(), coordinator.aliasRecordsKey(), alias).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("expired alias record remains: %v", err)
	}
	if score, err := client.ZScore(context.Background(), coordinator.gcKey(), physical).Result(); err != nil || int64(score) != redisNow.Add(coordinator.blobGrace).UnixMilli() {
		t.Fatalf("expired blob gc score = %v, %v", score, err)
	}
}

func TestReaderLeaseBlocksBlobDeletion(t *testing.T) {
	coordinator, _, server := newTestDedupCoordinator(t)
	now := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	server.SetTime(now)
	ctx := context.Background()
	logical := strings.Repeat("c", 64)
	physical := "b/" + strings.Repeat("d", 48)
	alias := "a/" + strings.Repeat("e", 48)
	publishTestAlias(t, coordinator, logical, physical, alias, testAliasRecord(physical, now.Add(-2*time.Hour), now.Add(time.Hour)))
	_, lease, err := coordinator.resolveAliasAndAcquireReader(ctx, alias)
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.removeAlias(ctx, alias); err != nil {
		t.Fatal(err)
	}
	lock, err := coordinator.acquire(ctx, logical)
	if err != nil {
		t.Fatal(err)
	}
	_, shouldDelete, err := coordinator.prepareBlobDelete(ctx, lock, logical, physical, now.Add(2*time.Hour))
	lock.Release(ctx)
	if err != nil || shouldDelete {
		t.Fatalf("active reader allowed delete=%t err=%v", shouldDelete, err)
	}
	lease.Release(ctx)

	lock, err = coordinator.acquire(ctx, logical)
	if err != nil {
		t.Fatal(err)
	}
	_, shouldDelete, err = coordinator.prepareBlobDelete(ctx, lock, logical, physical, now.Add(2*time.Hour))
	lock.Release(ctx)
	if err != nil || !shouldDelete {
		t.Fatalf("released reader blocked delete=%t err=%v", shouldDelete, err)
	}
}

func TestPendingReservationUsesRedisTimeAndOwnership(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	physical := "b/" + strings.Repeat("f", 48)
	lease, err := coordinator.reservePending(context.Background(), physical)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	wantDue := redisNow.Add(coordinator.lockTTL + dedupDeleteRetryDelay).UnixMilli()
	if score, err := client.ZScore(context.Background(), coordinator.pendingKey(), physical).Result(); err != nil || int64(score) != wantDue {
		t.Fatalf("pending due = %v, %v", score, err)
	}
	if owner, err := client.Get(context.Background(), coordinator.pendingLeaseKey(physical)).Result(); err != nil || owner != lease.token {
		t.Fatalf("pending owner = %q, %v", owner, err)
	}
}

func TestPublishFailsClosedWhenRedisUnavailable(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	ctx := context.Background()
	logical := strings.Repeat("0", 64)
	physical := "b/" + strings.Repeat("1", 48)
	alias := "a/" + strings.Repeat("2", 48)
	pending, err := coordinator.reservePending(ctx, physical)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := coordinator.acquire(ctx, logical)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err = coordinator.publishAlias(ctx, lock, pending, logical, alias, testAliasRecord(physical, time.Now(), time.Now().Add(time.Hour)), time.Hour)
	if err == nil {
		t.Fatal("publish succeeded without Redis")
	}
}

func TestReconcileIsNonDestructiveAndRepairsDerivedIndexes(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	previous := dedupCoordinator
	dedupCoordinator = coordinator
	t.Cleanup(func() { dedupCoordinator = previous })
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	logical := strings.Repeat("3", 64)
	physical := "b/" + strings.Repeat("4", 48)
	unknown := "b/" + strings.Repeat("5", 48)
	alias := "a/" + strings.Repeat("6", 48)
	record := testAliasRecord(physical, now, now.Add(time.Hour))
	payload, _ := json.Marshal(record)
	if err := client.HSet(ctx, coordinator.blobLogicalKey(), physical, logical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, coordinator.aliasRecordsKey(), alias, payload).Err(); err != nil {
		t.Fatal(err)
	}

	report, err := reconcileDedupState(ctx, now, []string{physical, unknown}, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.RedisBlobsScanned != 1 || report.R2BlobsScanned != 2 || report.R2UnknownToRedis != 1 || report.AliasesRepaired != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if got, err := client.HGet(ctx, coordinator.aliasRecordsKey(), alias).Result(); err != nil || got != string(payload) {
		t.Fatalf("authoritative record changed: %q, %v", got, err)
	}
	if got, err := client.HGet(ctx, coordinator.aliasMapKey(), alias).Result(); err != nil || got != physical {
		t.Fatalf("derived alias map not repaired: %q, %v", got, err)
	}
	if got, err := client.Get(ctx, coordinator.activeKey(logical)).Result(); err != nil || got != physical {
		t.Fatalf("derived active pointer not repaired: %q, %v", got, err)
	}
	if _, err := client.HGet(ctx, coordinator.blobLogicalKey(), unknown).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("unknown R2 blob was imported into Redis: %v", err)
	}
	if got, err := client.HGet(ctx, coordinator.blobLogicalKey(), physical).Result(); err != nil || got != logical {
		t.Fatalf("authoritative missing mapping was deleted: %q, %v", got, err)
	}
	if got, err := client.HGet(ctx, coordinator.orphanBlobsKey(), unknown).Result(); err != nil || got != "unknown to Redis" {
		t.Fatalf("unknown blob was not recorded as an orphan candidate: %q, %v", got, err)
	}
	if score, err := client.ZScore(ctx, coordinator.orphanCandidatesKey(), unknown).Result(); err != nil || int64(score) != now.Add(coordinator.blobGrace).UnixMilli() {
		t.Fatalf("orphan candidate due time = %v, %v", score, err)
	}
	redisUnknown, err := client.Keys(ctx, coordinator.orphanBlobsKey()).Result()
	if err != nil || len(redisUnknown) != 1 {
		t.Fatalf("orphan inventory = %v, %v", redisUnknown, err)
	}
	if _, err := client.ZScore(ctx, coordinator.gcKey(), unknown).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("orphan was pushed onto the delete queue immediately: %v", err)
	}
}

func TestResolveAliasTrustsAuthoritativeRecordOverDerivedIndex(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	ctx := context.Background()
	logical := strings.Repeat("1", 64)
	physical := "b/" + strings.Repeat("2", 48)
	alias := "a/" + strings.Repeat("3", 48)
	record := testAliasRecord(physical, redisNow.Add(-time.Hour), redisNow.Add(time.Hour))
	publishTestAlias(t, coordinator, logical, physical, alias, record)

	// A corrupt derived score must not expire an authoritative record early.
	if err := client.ZAdd(ctx, coordinator.aliasesKey(), redis.Z{Score: float64(redisNow.Add(-time.Hour).UnixMilli()), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	resolved, lease, err := coordinator.resolveAliasAndAcquireReader(ctx, alias)
	if err != nil {
		t.Fatalf("valid alias rejected because of a derived score: %v", err)
	}
	lease.Release(ctx)
	if resolved.ExpiresAt != record.ExpiresAt {
		t.Fatalf("resolved expiry = %d want %d", resolved.ExpiresAt, record.ExpiresAt)
	}
	if score, err := client.ZScore(ctx, coordinator.aliasesKey(), alias).Result(); err != nil || int64(score) != record.ExpiresAt {
		t.Fatalf("derived index was not repaired: %v, %v", score, err)
	}
	if _, err := client.HGet(ctx, coordinator.aliasRecordsKey(), alias).Result(); err != nil {
		t.Fatalf("authoritative record was removed: %v", err)
	}

	// The authority also governs expiration: a derived score far in the future
	// must not keep an expired alias downloadable.
	expired := testAliasRecord(physical, redisNow.Add(-3*time.Hour), redisNow.Add(-2*time.Hour))
	expiredPayload, _ := json.Marshal(expired)
	if err := client.HSet(ctx, coordinator.aliasRecordsKey(), alias, expiredPayload).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.aliasesKey(), redis.Z{Score: float64(redisNow.Add(100 * time.Hour).UnixMilli()), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := coordinator.resolveAliasAndAcquireReader(ctx, alias); !errors.Is(err, errDedupAliasExpired) {
		t.Fatalf("expired alias served because of a derived score: %v", err)
	}
	if _, err := client.HGet(ctx, coordinator.aliasRecordsKey(), alias).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("expired authoritative record remains: %v", err)
	}
}

func TestQuarantinedBlobIsFencedFromGarbageCollection(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	previous := dedupCoordinator
	dedupCoordinator = coordinator
	t.Cleanup(func() { dedupCoordinator = previous })
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	logical := strings.Repeat("4", 64)
	physical := "b/" + strings.Repeat("5", 48)
	if err := client.HSet(ctx, coordinator.blobLogicalKey(), physical, logical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.gcKey(), redis.Z{Score: float64(now.Add(-time.Hour).UnixMilli()), Member: physical}).Err(); err != nil {
		t.Fatal(err)
	}

	// reconcile without the blob present in R2 must quarantine and unqueue it.
	report, err := reconcileDedupState(ctx, now, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.RedisMissingInR2 != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if _, err := client.ZScore(ctx, coordinator.gcKey(), physical).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("quarantined blob stayed on the delete queue: %v", err)
	}
	lock, err := coordinator.acquire(ctx, logical)
	if err != nil {
		t.Fatal(err)
	}
	_, shouldDelete, err := coordinator.prepareBlobDelete(ctx, lock, logical, physical, now)
	lock.Release(ctx)
	if err != nil || shouldDelete {
		t.Fatalf("quarantined blob preparation delete=%t err=%v", shouldDelete, err)
	}
	if got, err := client.HGet(ctx, coordinator.blobLogicalKey(), physical).Result(); err != nil || got != logical {
		t.Fatalf("authoritative mapping was lost: %q, %v", got, err)
	}
}

func cleanupTiming(t *testing.T) (last float64, count uint64, sum float64) {
	t.Helper()
	families, err := appMetrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		switch family.GetName() {
		case "bashupload_cleanup_last_success_timestamp_seconds":
			last = family.Metric[0].GetGauge().GetValue()
		case "bashupload_cleanup_duration_seconds":
			histogram := family.Metric[0].GetHistogram()
			count, sum = histogram.GetSampleCount(), histogram.GetSampleSum()
		}
	}
	return last, count, sum
}

func TestCleanupCycleMetrics(t *testing.T) {
	success := transferCounterDelta(t, "bashupload_cleanup_runs_total", "result", "success")
	failure := transferCounterDelta(t, "bashupload_cleanup_runs_total", "result", "error")
	partial := transferCounterDelta(t, "bashupload_cleanup_runs_total", "result", "partial")
	headErrors := transferCounterDelta(t, "bashupload_cleanup_object_errors_total", "operation", "regular_head")
	deleteErrors := transferCounterDelta(t, "bashupload_cleanup_object_errors_total", "operation", "regular_delete")
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("continuation-token") != "":
			t.Error("pagination continued after cancellation")
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/paged"):
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken></ListBucketResult>`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/empty"):
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated>
				<Contents><Key>denied</Key><LastModified>2000-01-01T00:00:00Z</LastModified></Contents>
				<Contents><Key>expired</Key><LastModified>2000-01-01T00:00:00Z</LastModified></Contents>
			</ListBucketResult>`))
		case r.Method == http.MethodHead && r.URL.Path == "/test/expired":
			w.Header().Set("X-Amz-Meta-Expirationtime", "2000-01-02T00:00:00Z")
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer storage.Close()
	client, bucket, coordinator := s3Client, bucketName, dedupCoordinator
	defer func() { s3Client, bucketName, dedupCoordinator = client, bucket, coordinator }()
	s3Client = s3.New(session.Must(session.NewSession(&aws.Config{
		Endpoint: aws.String(storage.URL), Region: aws.String("us-east-1"),
		S3ForcePathStyle: aws.Bool(true), Credentials: credentials.AnonymousCredentials,
	})))
	bucketName, dedupCoordinator = "empty", nil
	_, count, sum := cleanupTiming(t)
	start := time.Now().Unix()
	if err := runCleanupCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	last, samples, seconds := cleanupTiming(t)
	if last < float64(start) || last >= float64(time.Now().Unix()+1) || samples != count+1 || seconds <= sum {
		t.Fatalf("unexpected success timing: last=%v samples=%d seconds=%v", last, samples, seconds)
	}

	bucketName = "test"
	if err := runCleanupCycle(context.Background()); err != nil {
		t.Fatalf("best-effort object errors stopped cleanup: %v", err)
	}
	headErrors(1)
	deleteErrors(1)
	partial(1)
	if got, n, s := cleanupTiming(t); got != last || n != samples+1 || s <= seconds {
		t.Fatalf("unexpected partial timing: last=%v samples=%d seconds=%v", got, n, s)
	}

	// Cancel after a successful response, before the SDK invokes the page
	// callback. Returning false from that callback is not an SDK error.
	bucketName = "paged"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listCtx, cancelList := context.WithCancel(context.Background())
	defer cancelList()
	s3Client.Handlers.Complete.PushBack(func(r *request.Request) {
		if r.Operation.Name == "ListObjectsV2" && r.Error == nil {
			if r.Context() == listCtx {
				cancelList()
			} else {
				cancel()
			}
		}
	})
	if _, err := listObjectKeys(listCtx, "b/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("list canceled during pagination: got %v", err)
	}
	if err := runCleanupCycle(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup canceled during pagination: got %v", err)
	}
	if got, n, _ := cleanupTiming(t); got != last || n != samples+2 {
		t.Fatalf("unexpected canceled timing: last=%v samples=%d", got, n)
	}
	success(1)
	failure(1)
	partial(1)
}

func TestCleanupQueueQuarantinesBrokenMembersInsteadOfStarving(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	previous := dedupCoordinator
	dedupCoordinator = coordinator
	t.Cleanup(func() { dedupCoordinator = previous })
	redisNow := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	ctx := context.Background()

	queues := []struct {
		name  string
		queue string
	}{
		{"pending", coordinator.pendingKey()},
		{"gc", coordinator.gcKey()},
	}
	for _, queue := range queues {
		broken := "not-a-blob-key"
		if err := client.ZAdd(ctx, queue.queue, redis.Z{Score: float64(redisNow.Add(-time.Hour).UnixMilli()), Member: broken}).Err(); err != nil {
			t.Fatal(err)
		}
		cleanup := cleanupDedupPending
		if queue.name == "gc" {
			cleanup = cleanupDedupBlobs
		}
		if err := cleanup(ctx, 1); err != nil {
			t.Fatalf("%s cleanup: %v", queue.name, err)
		}
		if _, err := client.ZScore(ctx, queue.queue, broken).Result(); !errors.Is(err, redis.Nil) {
			t.Fatalf("%s queue still blocks on the broken member: %v", queue.name, err)
		}
		if got, err := client.HGet(ctx, coordinator.quarantineBlobsKey(), broken).Result(); err != nil || got == "" {
			t.Fatalf("%s quarantine reason = %q, %v", queue.name, got, err)
		}
	}
}

func TestOrphanCleanupDeletesOnlyUnmappedBlobsAfterGrace(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 13, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	ctx := context.Background()
	orphan := "b/" + strings.Repeat("6", 48)
	mapped := "b/" + strings.Repeat("7", 48)
	logical := strings.Repeat("8", 64)
	if err := client.HSet(ctx, coordinator.blobLogicalKey(), mapped, logical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.orphanCandidatesKey(), redis.Z{Score: float64(redisNow.Add(-time.Hour).UnixMilli()), Member: orphan}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, coordinator.orphanBlobsKey(), orphan, "unknown to Redis").Err(); err != nil {
		t.Fatal(err)
	}
	// A blob that gained a mapping must be fenced even if a candidate remains.
	if err := client.ZAdd(ctx, coordinator.orphanCandidatesKey(), redis.Z{Score: float64(redisNow.Add(-time.Hour).UnixMilli()), Member: mapped}).Err(); err != nil {
		t.Fatal(err)
	}

	token, shouldDelete, err := coordinator.prepareOrphanDelete(ctx, orphan)
	if err != nil || !shouldDelete {
		t.Fatalf("orphan prepare delete=%t token=%q err=%v", shouldDelete, token, err)
	}
	if _, err := client.ZScore(ctx, coordinator.orphanCandidatesKey(), orphan).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("orphan candidate was not claimed: %v", err)
	}
	if err := coordinator.finishOrphanDelete(ctx, orphan, token); err != nil {
		t.Fatal(err)
	}
	if _, err := client.HGet(ctx, coordinator.orphanBlobsKey(), orphan).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("orphan inventory entry survived deletion: %v", err)
	}
	if _, shouldDelete, err := coordinator.prepareOrphanDelete(ctx, mapped); err != nil || shouldDelete {
		t.Fatalf("mapped blob was cleared for orphan deletion: %v, %v", shouldDelete, err)
	}
	if got, err := client.HGet(ctx, coordinator.blobLogicalKey(), mapped).Result(); err != nil || got != logical {
		t.Fatalf("authoritative mapping lost: %q, %v", got, err)
	}
}

func TestOrphanCandidateIsNotRecordedWhilePendingOrLeased(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 14, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	ctx := context.Background()
	inflight := "b/" + strings.Repeat("9", 48)
	lease, err := coordinator.reservePending(ctx, inflight)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(ctx)

	recorded, err := coordinator.recordOrphanCandidate(ctx, inflight, "unknown to Redis", redisNow.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if recorded {
		t.Fatal("in-flight upload was recorded as an orphan")
	}
	if _, err := client.HGet(ctx, coordinator.orphanBlobsKey(), inflight).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("in-flight upload entered the orphan inventory: %v", err)
	}
}

func TestOpaquePhysicalAndAliasKeys(t *testing.T) {
	logical := strings.Repeat("a", 64)
	first, err := physicalBlobKey()
	if err != nil {
		t.Fatal(err)
	}
	second, err := physicalBlobKey()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || !isValidPhysicalBlobKey(first) || strings.Contains(first, logical) || strings.Count(first, "/") != 1 {
		t.Fatalf("physical keys are not opaque: %q %q", first, second)
	}
	alias, err := aliasKey()
	if err != nil || !isValidAliasKey(alias) {
		t.Fatalf("invalid alias key %q: %v", alias, err)
	}
}

func TestInvalidAliasRecordReleasesAtomicReaderLease(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	now := time.Date(2026, 9, 21, 14, 0, 0, 0, time.UTC)
	server.SetTime(now)
	ctx := context.Background()
	physical := "b/" + strings.Repeat("8", 48)
	alias := "a/" + strings.Repeat("9", 48)
	if err := client.HSet(ctx, coordinator.aliasRecordsKey(), alias, "not-json").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, coordinator.aliasMapKey(), alias, physical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.aliasesKey(), redis.Z{Score: float64(now.Add(time.Hour).UnixMilli()), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := coordinator.resolveAliasAndAcquireReader(ctx, alias); err == nil {
		t.Fatal("invalid alias record resolved")
	}
	if count, err := client.ZCard(ctx, coordinator.readersKey(physical)).Result(); err != nil || count != 0 {
		t.Fatalf("invalid alias leaked reader lease: count=%d err=%v", count, err)
	}
}

func TestRemoveAliasRepairsCorruptDerivedMappingFromAuthority(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	ctx := context.Background()
	alias := "a/" + strings.Repeat("1", 48)
	physical := "b/" + strings.Repeat("2", 48)
	corrupt := "refs:arbitrary:key"
	record := testAliasRecord(physical, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	payload, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, coordinator.aliasRecordsKey(), alias, payload).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, coordinator.aliasMapKey(), alias, corrupt).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.aliasesKey(), redis.Z{Score: float64(record.ExpiresAt), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.removeAlias(ctx, alias); err != nil {
		t.Fatal(err)
	}
	// A corrupt derived mapping must never be trusted as a storage key.
	if _, err := client.Exists(ctx, coordinator.key("refs", corrupt)).Result(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.HGet(ctx, coordinator.quarantineAliasesKey(), alias).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("valid authoritative record was quarantined: %v", err)
	}
	if got, err := client.HGet(ctx, coordinator.aliasMapKey(), alias).Result(); err != nil || got != physical {
		t.Fatalf("derived mapping was not repaired from authority: %q, %v", got, err)
	}
	if _, err := client.HGet(ctx, coordinator.aliasRecordsKey(), alias).Result(); err != nil {
		t.Fatalf("authoritative record was dropped: %v", err)
	}
}

func TestRemoveAliasQuarantinesInvalidAuthoritativeRecord(t *testing.T) {
	coordinator, client, _ := newTestDedupCoordinator(t)
	ctx := context.Background()
	alias := "a/" + strings.Repeat("3", 48)
	physical := "b/" + strings.Repeat("4", 48)
	if err := client.HSet(ctx, coordinator.aliasRecordsKey(), alias, "not-json").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, coordinator.aliasMapKey(), alias, physical).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.aliasesKey(), redis.Z{Score: float64(time.Now().UnixMilli()), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, coordinator.refsKey(physical), redis.Z{Score: float64(time.Now().UnixMilli()), Member: alias}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.removeAlias(ctx, alias); err != nil {
		t.Fatal(err)
	}
	if got, err := client.HGet(ctx, coordinator.quarantineAliasesKey(), alias).Result(); err != nil || got != "not-json" {
		t.Fatalf("invalid authoritative record was not quarantined: %q, %v", got, err)
	}
	if _, err := client.HGet(ctx, coordinator.aliasMapKey(), alias).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("derived mapping survived quarantine: %v", err)
	}
	if _, err := client.ZScore(ctx, coordinator.aliasesKey(), alias).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("expiry index survived quarantine: %v", err)
	}
	if _, err := client.ZScore(ctx, coordinator.refsKey(physical), alias).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("reference index survived quarantine: %v", err)
	}
}

func TestPendingDeleteAbortUsesRedisTime(t *testing.T) {
	coordinator, client, server := newTestDedupCoordinator(t)
	redisNow := time.Date(2026, 9, 21, 15, 0, 0, 0, time.UTC)
	server.SetTime(redisNow)
	ctx := context.Background()
	physical := "b/" + strings.Repeat("3", 48)
	if err := client.ZAdd(ctx, coordinator.pendingKey(), redis.Z{Score: float64(redisNow.UnixMilli()), Member: physical}).Err(); err != nil {
		t.Fatal(err)
	}
	token, shouldDelete, err := coordinator.preparePendingDelete(ctx, physical)
	if err != nil || !shouldDelete {
		t.Fatalf("prepare pending delete token=%q shouldDelete=%t err=%v", token, shouldDelete, err)
	}
	if err := coordinator.abortPendingDelete(ctx, physical, token); err != nil {
		t.Fatal(err)
	}
	score, err := client.ZScore(ctx, coordinator.pendingKey(), physical).Result()
	if err != nil || int64(score) != redisNow.Add(dedupDeleteRetryDelay).UnixMilli() {
		t.Fatalf("retry score=%v err=%v", score, err)
	}
}
func TestReconcileModeRejectsDuplicateAndMixedFlags(t *testing.T) {
	for _, args := range [][]string{{}, {"--dry-run", "--apply"}, {"--dry-run", "--dry-run"}, {"--unknown"}} {
		if _, code := parseReconcileMode(args); code == 0 {
			t.Fatalf("parseReconcileMode(%q) unexpectedly succeeded", args)
		}
	}
	if apply, code := parseReconcileMode([]string{"--apply"}); code != 0 || !apply {
		t.Fatalf("--apply parsed as apply=%t code=%d", apply, code)
	}
	if apply, code := parseReconcileMode([]string{"--dry-run"}); code != 0 || apply {
		t.Fatalf("--dry-run parsed as apply=%t code=%d", apply, code)
	}
}

func TestUploadOptionsAndCORSHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	handleRequest(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status=%d", recorder.Code)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-Content-SHA256") {
		t.Fatalf("CORS headers=%q", got)
	}
}
func TestAliasRecordValidationAndLeaseReader(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	record := testAliasRecord("b/"+strings.Repeat("7", 48), now, now.Add(time.Hour))
	if err := validateAliasRecord(record); err != nil {
		t.Fatal(err)
	}
	record.ExpiresAt = now.Add(-time.Second).UnixMilli()
	if err := validateAliasRecord(record); err == nil {
		t.Fatal("alias expiring before creation was accepted")
	}
	lease := &dedupReaderLease{}
	reader := dedupLeaseReader{reader: strings.NewReader("payload"), lease: lease}
	buffer := make([]byte, 7)
	if count, err := reader.Read(buffer); err != nil || count != 7 {
		t.Fatalf("read before lease loss: count=%d err=%v", count, err)
	}
	lease.lost.Store(true)
	if count, err := reader.Read(buffer); !errors.Is(err, errDedupReaderLost) || count != 0 {
		t.Fatalf("read after lease loss: count=%d err=%v", count, err)
	}
}
