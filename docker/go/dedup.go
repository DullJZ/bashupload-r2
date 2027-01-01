package main

import (
	"context"
	"crypto/hmac"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	"github.com/redis/go-redis/v9"
)

const (
	defaultDedupRedisPrefix = "bashupload:dedup"
	defaultDedupLockTTL     = 30 * time.Second
	minimumDedupLockTTL     = 3 * time.Second
	defaultDedupLockWait    = 10 * time.Second
	defaultDedupBlobGrace   = 15 * time.Minute
	defaultDedupReaderTTL   = 2 * time.Minute
	dedupDeleteMarkerTTL    = 2 * time.Minute
	dedupDeleteRequestLimit = 30 * time.Second
	dedupDeleteRetryDelay   = time.Minute
	defaultCleanupInterval  = 5 * time.Minute
	defaultCleanupBatchSize = 100
	defaultCleanupWorkers   = 8
	dedupAliasVersion       = 1
	cleanupGlobalLockName   = "cleanup-global"
	reconcileLockWait       = 30 * time.Second
)

var (
	errDedupBlobDeleting       = errors.New("blob deletion is already in progress")
	errInvalidLogicalMapping   = errors.New("invalid logical mapping")
	errDedupReaderLost         = errors.New("dedup reader lease was lost")
	errDedupAliasMissing       = errors.New("dedup alias does not exist")
	errDedupAliasExpired       = errors.New("dedup alias has expired")
	errDedupPublicationUnclear = errors.New("dedup publication outcome is unclear")
	errDedupPendingFenced      = errors.New("dedup pending upload was fenced")

	renewOwnedKeyScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)
	renewPendingScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call("EXISTS", KEYS[3]) == 1 then return 0 end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call("PEXPIRE", KEYS[1], ARGV[2])
	redis.call("ZADD", KEYS[2], tostring(nowms + tonumber(ARGV[2]) + tonumber(ARGV[3])), ARGV[4])
return nowms + tonumber(ARGV[2])
`)

	releaseOwnedKeyScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)
	reservePendingScript = redis.NewScript(`
if redis.call("EXISTS", KEYS[3]) == 1 or redis.call("HEXISTS", KEYS[4], ARGV[4]) == 1 then return 0 end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
if not redis.call("SET", KEYS[1], ARGV[1], "NX", "PX", ARGV[2]) then
  return 0
end
redis.call("ZADD", KEYS[2], tostring(nowms + tonumber(ARGV[3])), ARGV[4])
return nowms
`)
	publishDedupAliasScript = redis.NewScript(resumeCommitLua + `
if #KEYS > 11 and not canFinish() then return {-5, "", ""} end
local function validPhysical(value)
  return type(value) == "string" and #value == 50 and string.sub(value, 1, 2) == "b/" and string.match(string.sub(value, 3), "^[0-9a-fA-F]+$") ~= nil
end
local existing = redis.call("HGET", KEYS[4], ARGV[5])
if existing then
  local mapped = redis.call("HGET", KEYS[5], ARGV[5])
  if mapped and validPhysical(mapped) then return {3, mapped, existing} end
  return {-2, "", ""}
end
if redis.call("GET", KEYS[1]) ~= ARGV[1] then
  return {0, "", ""}
end
local physical = redis.call("GET", KEYS[2])
if physical and not validPhysical(physical) then
  return {-3, "", ""}
end
if not validPhysical(ARGV[3]) then
  return {-3, "", ""}
end
if redis.call("GET", KEYS[3]) ~= ARGV[2] then
  return {-1, "", ""}
end
if redis.call("EXISTS", KEYS[11]) == 1 then
  return {-4, "", ""}
end
local adopted = 0
if not physical then
  if redis.call("GET", KEYS[3]) ~= ARGV[2] then
    return {-1, "", ""}
  end
  physical = ARGV[3]
  adopted = 1
  redis.call("SET", KEYS[2], physical)
  redis.call("HSET", KEYS[9], physical, ARGV[4])
  redis.call("ZREM", KEYS[10], physical)
  redis.call("DEL", KEYS[3])
end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
local expiresms = nowms + tonumber(ARGV[8])
local record = cjson.encode({version=tonumber(ARGV[6]), blobKey=physical, createdAt=nowms,
  expiresAt=expiresms, contentType=ARGV[7], size=tonumber(ARGV[9])})
redis.call("HSET", KEYS[4], ARGV[5], record)
redis.call("HSET", KEYS[5], ARGV[5], physical)
redis.call("ZADD", KEYS[6], tostring(expiresms), ARGV[5])
redis.call("ZADD", KEYS[7] .. physical, tostring(expiresms), ARGV[5])
local current = redis.call("ZSCORE", KEYS[8], physical)
local gc = expiresms + tonumber(ARGV[10])
if (not current) or gc > tonumber(current) then
  redis.call("ZADD", KEYS[8], tostring(gc), physical)
end
if #KEYS > 11 then finishUpload() end
return {adopted + 1, physical, record}
`)
	confirmPublishedAliasScript = redis.NewScript(`
local record = redis.call("HGET", KEYS[1], ARGV[1])
local mapped = redis.call("HGET", KEYS[2], ARGV[1])
if not record or not mapped then return {0, "", ""} end
return {1, mapped, record}
`)
	resolveDedupAliasScript = redis.NewScript(`
local function validPhysical(value)
  return type(value) == "string" and #value == 50 and string.sub(value, 1, 2) == "b/" and string.match(string.sub(value, 3), "^[0-9a-fA-F]+$") ~= nil
end
local payload = redis.call("HGET", KEYS[1], ARGV[1])
if not payload then return {0} end
local decoded, record = pcall(cjson.decode, payload)
if not decoded or type(record) ~= "table" then return {-3} end
local physical = record.blobKey
local created = tonumber(record.createdAt)
local expires = tonumber(record.expiresAt)
local size = tonumber(record.size)
if not validPhysical(physical) or tonumber(record.version) ~= tonumber(ARGV[6]) or not created or created <= 0 or not expires or expires < created or not size or size < 0 or type(record.contentType) ~= "string" then
  return {-3}
end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
if expires <= nowms then
  redis.call("HDEL", KEYS[1], ARGV[1])
  redis.call("HDEL", KEYS[2], ARGV[1])
  redis.call("ZREM", KEYS[3], ARGV[1])
  local refs = KEYS[4] .. physical
  redis.call("ZREM", refs, ARGV[1])
  local tail = redis.call("ZREVRANGE", refs, 0, 0, "WITHSCORES")
  local due = nowms + tonumber(ARGV[4])
  if #tail == 2 then due = tonumber(tail[2]) + tonumber(ARGV[4]) end
  redis.call("ZADD", KEYS[5], tostring(due), physical)
  return {-1}
end
if redis.call("EXISTS", KEYS[6] .. physical, KEYS[8] .. physical) > 0 then
  return {-2}
end
redis.call("HSET", KEYS[2], ARGV[1], physical)
redis.call("ZADD", KEYS[3], tostring(expires), ARGV[1])
redis.call("ZADD", KEYS[4] .. physical, tostring(expires), ARGV[1])
local readerExpires = nowms + tonumber(ARGV[2])
redis.call("ZADD", KEYS[7] .. physical, tostring(readerExpires), ARGV[3])
redis.call("PEXPIRE", KEYS[7] .. physical, ARGV[5])
return {1, payload, physical, readerExpires}
`)
	renewDedupReaderScript = redis.NewScript(`
if redis.call("EXISTS", KEYS[1]) == 1 then return -1 end
if not redis.call("ZSCORE", KEYS[2], ARGV[1]) then return 0 end
local now = redis.call("TIME")
local expires = now[1] * 1000 + math.floor(now[2] / 1000) + tonumber(ARGV[2])
redis.call("ZADD", KEYS[2], "XX", tostring(expires), ARGV[1])
redis.call("PEXPIRE", KEYS[2], ARGV[3])
return expires
`)
	releaseDedupReaderScript = redis.NewScript(`
redis.call("ZREM", KEYS[1], ARGV[1])
if redis.call("ZCARD", KEYS[1]) == 0 then redis.call("DEL", KEYS[1]) end
return 1
`)
	removeDedupAliasScript = redis.NewScript(`
local function validPhysical(value)
  return type(value) == "string" and #value == 50 and string.sub(value, 1, 2) == "b/" and string.match(string.sub(value, 3), "^[0-9a-fA-F]+$") ~= nil
end
local mapped = redis.call("HGET", KEYS[2], ARGV[1])
local payload = redis.call("HGET", KEYS[1], ARGV[1])
if not payload then
  redis.call("HDEL", KEYS[2], ARGV[1])
  redis.call("ZREM", KEYS[3], ARGV[1])
  if validPhysical(mapped) then redis.call("ZREM", KEYS[4] .. mapped, ARGV[1]) end
  return ""
end
local decoded, record = pcall(cjson.decode, payload)
local physical = decoded and type(record) == "table" and record.blobKey or nil
local created = decoded and type(record) == "table" and tonumber(record.createdAt) or nil
local expires = decoded and type(record) == "table" and tonumber(record.expiresAt) or nil
local size = decoded and type(record) == "table" and tonumber(record.size) or nil
if not decoded or type(record) ~= "table" or not validPhysical(physical) or tonumber(record.version) ~= tonumber(ARGV[3]) or not created or created <= 0 or not expires or expires < created or not size or size < 0 or type(record.contentType) ~= "string" then
  redis.call("HSET", KEYS[6], ARGV[1], payload)
  redis.call("HDEL", KEYS[2], ARGV[1])
  redis.call("ZREM", KEYS[3], ARGV[1])
  if validPhysical(mapped) then redis.call("ZREM", KEYS[4] .. mapped, ARGV[1]) end
  return ""
end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
if expires > nowms then
  redis.call("HSET", KEYS[2], ARGV[1], physical)
  redis.call("ZADD", KEYS[3], tostring(expires), ARGV[1])
  redis.call("ZADD", KEYS[4] .. physical, tostring(expires), ARGV[1])
  if validPhysical(mapped) and mapped ~= physical then redis.call("ZREM", KEYS[4] .. mapped, ARGV[1]) end
  return ""
end
redis.call("HDEL", KEYS[1], ARGV[1])
redis.call("HDEL", KEYS[2], ARGV[1])
redis.call("ZREM", KEYS[3], ARGV[1])
local refs = KEYS[4] .. physical
redis.call("ZREM", refs, ARGV[1])
if validPhysical(mapped) and mapped ~= physical then redis.call("ZREM", KEYS[4] .. mapped, ARGV[1]) end
local tail = redis.call("ZREVRANGE", refs, 0, 0, "WITHSCORES")
local due = nowms + tonumber(ARGV[2])
if #tail == 2 then due = tonumber(tail[2]) + tonumber(ARGV[2]) end
redis.call("ZADD", KEYS[5], tostring(due), physical)
return physical
`)
	prepareDedupBlobDeleteScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return -1 end
if redis.call("HEXISTS", KEYS[7], ARGV[2]) == 1 then
  redis.call("ZREM", KEYS[4], ARGV[2])
  return 0
end
redis.call("ZREMRANGEBYSCORE", KEYS[3], "-inf", ARGV[3])
local tail = redis.call("ZREVRANGE", KEYS[3], 0, 0, "WITHSCORES")
if #tail == 2 then
  redis.call("ZADD", KEYS[4], tostring(tonumber(tail[2]) + tonumber(ARGV[4])), ARGV[2])
  return 0
end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call("ZREMRANGEBYSCORE", KEYS[5], "-inf", nowms)
local reader = redis.call("ZRANGE", KEYS[5], 0, 0, "WITHSCORES")
if #reader == 2 then
  redis.call("ZADD", KEYS[4], tostring(tonumber(reader[2])), ARGV[2])
  return 0
end
if not redis.call("SET", KEYS[6], ARGV[7], "NX", "PX", ARGV[6]) then return 0 end
if redis.call("GET", KEYS[2]) == ARGV[2] then redis.call("DEL", KEYS[2]) end
	redis.call("ZADD", KEYS[4], tostring(tonumber(ARGV[3]) + tonumber(ARGV[5])), ARGV[2])
return 1
`)
	abortDedupBlobDeleteScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[2] then
  redis.call("DEL", KEYS[1])
  local now = redis.call("TIME")
  local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
  redis.call("ZADD", KEYS[2], tostring(nowms + tonumber(ARGV[3])), ARGV[1])
  return 1
end
return 0
`)
	preparePendingDeleteScript = redis.NewScript(`
if redis.call("ZSCORE", KEYS[1], ARGV[1]) == false then return 0 end
if redis.call("EXISTS", KEYS[2]) == 1 then return 0 end
if redis.call("HEXISTS", KEYS[4], ARGV[1]) == 1 then
  redis.call("ZREM", KEYS[1], ARGV[1])
  return 0
end
if not redis.call("SET", KEYS[3], ARGV[2], "NX", "PX", ARGV[3]) then return 0 end
return 1
`)
	abortPendingDeleteScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[2] then return 0 end
redis.call("DEL", KEYS[1])
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call("ZADD", KEYS[2], tostring(nowms + tonumber(ARGV[3])), ARGV[1])
return 1
`)
	finishPendingDeleteScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[2] then return 0 end
redis.call("ZREM", KEYS[2], ARGV[1])
redis.call("HDEL", KEYS[3], ARGV[1])
redis.call("DEL", KEYS[1])
return 1
`)
	abandonPendingScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[2] then return 0 end
redis.call("ZREM", KEYS[2], ARGV[1])
redis.call("DEL", KEYS[1])
return 1
`)
	finishDedupBlobDeleteScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[2] then return 0 end
redis.call("ZREM", KEYS[2], ARGV[1])
redis.call("DEL", KEYS[3])
redis.call("DEL", KEYS[4])
redis.call("HDEL", KEYS[5], ARGV[1])
redis.call("DEL", KEYS[1])
return 1
`)
)

type aliasRecord struct {
	Version     int    `json:"version"`
	BlobKey     string `json:"blobKey"`
	CreatedAt   int64  `json:"createdAt"`
	ExpiresAt   int64  `json:"expiresAt"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
}

type redisDedupCoordinator struct {
	client    redis.UniversalClient
	prefix    string
	lockTTL   time.Duration
	lockWait  time.Duration
	blobGrace time.Duration
}

type dedupLock struct {
	coordinator *redisDedupCoordinator
	key         string
	token       string
	stop        chan struct{}
	done        chan struct{}
	lost        atomic.Bool
	releaseOnce sync.Once
}

type pendingBlobLease struct {
	retention   time.Duration
	coordinator *redisDedupCoordinator
	physical    string
	key         string
	token       string
	stop        chan struct{}
	done        chan struct{}
	lost        atomic.Bool
	cancelMu    sync.Mutex
	cancel      context.CancelFunc
	expiresAt   atomic.Int64
	releaseOnce sync.Once
}

type dedupReaderLease struct {
	coordinator *redisDedupCoordinator
	physical    string
	token       string
	stop        chan struct{}
	done        chan struct{}
	lost        atomic.Bool
	deadlineMu  sync.Mutex
	deadline    time.Time
	releaseOnce sync.Once
	interruptMu sync.Mutex
	interrupt   func()
}

type dedupLeaseReader struct {
	reader io.Reader
	lease  *dedupReaderLease
}

type reconcileReport struct {
	AliasesScanned        int  `json:"aliasesScanned"`
	AliasesRepaired       int  `json:"aliasesRepaired"`
	AliasesInvalid        int  `json:"aliasesInvalid"`
	DerivedPruned         int  `json:"derivedPruned"`
	RedisBlobsScanned     int  `json:"redisBlobsScanned"`
	RedisMissingInR2      int  `json:"redisMissingInR2"`
	R2BlobsScanned        int  `json:"r2BlobsScanned"`
	R2UnknownToRedis      int  `json:"r2UnknownToRedis"`
	OrphansRecorded       int  `json:"orphansRecorded"`
	UnreferencedScheduled int  `json:"unreferencedScheduled"`
	Applied               bool `json:"applied"`
}

func newRedisDedupCoordinatorFromURL(rawURL, prefix string, lockTTL, lockWait, blobGrace time.Duration) (*redisDedupCoordinator, error) {
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL for deduplication: %w", err)
	}
	options.DialTimeout = 2 * time.Second
	options.ReadTimeout = 2 * time.Second
	options.WriteTimeout = 2 * time.Second
	options.PoolTimeout = 2 * time.Second
	return newRedisDedupCoordinator(redis.NewClient(options), prefix, lockTTL, lockWait, blobGrace), nil
}

func newRedisDedupCoordinator(client redis.UniversalClient, prefix string, lockTTL, lockWait, blobGrace time.Duration) *redisDedupCoordinator {
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), ":")
	if prefix == "" {
		prefix = defaultDedupRedisPrefix
	}
	if lockTTL < minimumDedupLockTTL {
		lockTTL = defaultDedupLockTTL
	}
	if lockWait <= 0 {
		lockWait = defaultDedupLockWait
	}
	if blobGrace < 0 {
		blobGrace = defaultDedupBlobGrace
	}
	return &redisDedupCoordinator{client: client, prefix: prefix, lockTTL: lockTTL, lockWait: lockWait, blobGrace: blobGrace}
}

func (c *redisDedupCoordinator) key(parts ...string) string {
	return c.prefix + ":" + strings.Join(parts, ":")
}
func (c *redisDedupCoordinator) lockKey(logical string) string     { return c.key("lock", logical) }
func (c *redisDedupCoordinator) activeKey(logical string) string   { return c.key("active", logical) }
func (c *redisDedupCoordinator) refsKey(physical string) string    { return c.key("refs", physical) }
func (c *redisDedupCoordinator) readersKey(physical string) string { return c.key("readers", physical) }
func (c *redisDedupCoordinator) deletingKey(physical string) string {
	return c.key("deleting", physical)
}
func (c *redisDedupCoordinator) pendingLeaseKey(physical string) string {
	return c.key("pending-lease", physical)
}
func (c *redisDedupCoordinator) pendingDeleteKey(physical string) string {
	return c.key("pending-delete", physical)
}
func (c *redisDedupCoordinator) aliasesKey() string           { return c.key("aliases") }
func (c *redisDedupCoordinator) aliasRecordsKey() string      { return c.key("alias-records") }
func (c *redisDedupCoordinator) aliasMapKey() string          { return c.key("alias-blobs") }
func (c *redisDedupCoordinator) blobLogicalKey() string       { return c.key("blob-logical") }
func (c *redisDedupCoordinator) quarantineBlobsKey() string   { return c.key("quarantine-blobs") }
func (c *redisDedupCoordinator) quarantineAliasesKey() string { return c.key("quarantine-aliases") }
func (c *redisDedupCoordinator) orphanBlobsKey() string       { return c.key("orphan-blobs") }
func (c *redisDedupCoordinator) orphanClaimsKey() string      { return c.key("orphan-claims") }
func (c *redisDedupCoordinator) orphanCandidatesKey() string  { return c.key("orphan-candidates") }
func (c *redisDedupCoordinator) pendingKey() string           { return c.key("pending") }
func (c *redisDedupCoordinator) gcKey() string                { return c.key("gc") }

// quarantineQueueMemberScript removes one unusable member from a dedup work
// queue and records it for operators. Members are never deleted here: the
// object may still exist in R2 and only a human can decide its fate.
var quarantineQueueMemberScript = redis.NewScript(`
redis.call("ZREM", KEYS[1], ARGV[1])
redis.call("HSET", KEYS[2], ARGV[1], ARGV[2])
return 1
`)

// orphanCandidateScript records an R2 blob that Redis does not know about, so a
// later cleanup cycle can delete it only after the grace period has elapsed and
// only while it is still unmapped, unleased, and not already being deleted.
var orphanCandidateScript = redis.NewScript(`
if redis.call("HEXISTS", KEYS[1], ARGV[1]) == 1 then return 0 end
if redis.call("HEXISTS", KEYS[2], ARGV[1]) == 1 then return 0 end
if redis.call("ZSCORE", KEYS[3], ARGV[1]) then return 0 end
if redis.call("EXISTS", KEYS[4], KEYS[5], KEYS[8]) > 0 then return 0 end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call("ZREMRANGEBYSCORE", KEYS[7], "-inf", nowms)
if redis.call("ZCARD", KEYS[7]) > 0 then return 0 end
redis.call("HSET", KEYS[1], ARGV[1], ARGV[2])
redis.call("ZADD", KEYS[6], ARGV[3], ARGV[1])
return 1
`)

// Restore abandoned claims in bounded batches. Only the marker owner can
// finish or abort a claim; if it crashes, the next scan retries after its TTL.
var dueOrphanCandidatesScript = redis.NewScript(`
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
local expired = redis.call("ZRANGEBYSCORE", KEYS[2], "-inf", nowms, "LIMIT", 0, ARGV[1])
for _, physical in ipairs(expired) do
  redis.call("ZADD", KEYS[1], "NX", nowms, physical)
  redis.call("ZREM", KEYS[2], physical)
end
return redis.call("ZRANGEBYSCORE", KEYS[1], "-inf", nowms, "LIMIT", 0, ARGV[1])
`)

// orphanDeletePrepareScript fences one due orphan for deletion.
// It returns 1 when the blob is ready to delete and the candidate is claimed,
// 0 when the deletion must be retried later because a pending upload or another
// deletion is in flight (the candidate is pushed past the retry delay so a
// bounded batch never spins on the same member), and -1 when the candidate must
// be dropped because the blob regained an authoritative mapping.
var orphanDeletePrepareScript = redis.NewScript(`
if redis.call("ZSCORE", KEYS[7], ARGV[1]) == false then return 0 end
if redis.call("HEXISTS", KEYS[2], ARGV[1]) == 1 then
  redis.call("HDEL", KEYS[1], ARGV[1])
  redis.call("ZREM", KEYS[7], ARGV[1])
  return -1
end
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call("ZREMRANGEBYSCORE", KEYS[8], "-inf", nowms)
if redis.call("ZCARD", KEYS[8]) > 0 or redis.call("ZSCORE", KEYS[3], ARGV[1]) or redis.call("EXISTS", KEYS[4], KEYS[5], KEYS[6]) > 0 then
  redis.call("ZADD", KEYS[7], tostring(nowms + tonumber(ARGV[4])), ARGV[1])
  return 0
end
if not redis.call("SET", KEYS[6], ARGV[2], "NX", "PX", ARGV[3]) then return 0 end
redis.call("ZADD", KEYS[9], nowms + tonumber(ARGV[3]), ARGV[1])
redis.call("ZREM", KEYS[7], ARGV[1])
return 1
`)

var orphanDeleteAbortScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[2] then return 0 end
redis.call("ZREM", KEYS[3], ARGV[1])
redis.call("DEL", KEYS[1])
local now = redis.call("TIME")
local nowms = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call("ZADD", KEYS[2], tostring(nowms + tonumber(ARGV[3])), ARGV[1])
return 1
`)

var orphanDeleteFinishScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[2] then return 0 end
redis.call("ZREM", KEYS[4], ARGV[1])
redis.call("DEL", KEYS[1])
redis.call("HDEL", KEYS[2], ARGV[1])
redis.call("ZREM", KEYS[3], ARGV[1])
return 1
`)

func (c *redisDedupCoordinator) acquire(ctx context.Context, logical string) (*dedupLock, error) {
	return c.acquireWait(ctx, logical, c.lockWait)
}

func (c *redisDedupCoordinator) acquireWait(ctx context.Context, logical string, wait time.Duration) (*dedupLock, error) {
	token, err := secureHexToken(24)
	if err != nil {
		return nil, err
	}
	lock := &dedupLock{coordinator: c, key: c.lockKey(logical), token: token, stop: make(chan struct{}), done: make(chan struct{})}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, setErr := c.client.SetNX(waitCtx, lock.key, token, c.lockTTL).Result()
		if setErr != nil {
			return nil, fmt.Errorf("acquire dedup lock: %w", setErr)
		}
		if ok {
			go lock.heartbeat()
			return lock, nil
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("acquire dedup lock: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (l *dedupLock) heartbeat() {
	heartbeatOwnedKey(l.coordinator, l.key, l.token, l.stop, l.done, &l.lost)
}
func (l *dedupLock) Release(ctx context.Context) {
	l.releaseOnce.Do(func() { releaseOwnedKey(ctx, l.coordinator, l.key, l.token, l.stop, l.done) })
}
func (l *dedupLock) Lost() bool { return l.lost.Load() }

func heartbeatOwnedKey(c *redisDedupCoordinator, key, token string, stop, done chan struct{}, lost *atomic.Bool) {
	defer close(done)
	interval := c.lockTTL / 3
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			result, err := renewOwnedKeyScript.Run(ctx, c.client, []string{key}, token, c.lockTTL.Milliseconds()).Int64()
			cancel()
			if err != nil || result != 1 {
				lost.Store(true)
				return
			}
		}
	}
}

func releaseOwnedKey(ctx context.Context, c *redisDedupCoordinator, key, token string, stop, done chan struct{}) {
	close(stop)
	<-done
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _ = releaseOwnedKeyScript.Run(releaseCtx, c.client, []string{key}, token).Result()
}

func (c *redisDedupCoordinator) reservePending(ctx context.Context, physical string) (*pendingBlobLease, error) {
	return c.reservePendingFor(ctx, physical, dedupDeleteRetryDelay)
}

func (c *redisDedupCoordinator) reservePendingFor(ctx context.Context, physical string, retention time.Duration) (*pendingBlobLease, error) {
	if !isValidPhysicalBlobKey(physical) {
		return nil, errors.New("invalid physical blob key")
	}
	token, err := secureHexToken(24)
	if err != nil {
		return nil, err
	}
	lease := &pendingBlobLease{retention: retention, coordinator: c, physical: physical, key: c.pendingLeaseKey(physical), token: token, stop: make(chan struct{}), done: make(chan struct{})}
	result, err := reservePendingScript.Run(ctx, c.client, []string{lease.key, c.pendingKey(), c.pendingDeleteKey(physical), c.blobLogicalKey()}, token, c.lockTTL.Milliseconds(), (c.lockTTL + retention).Milliseconds(), physical).Int64()
	if err != nil {
		return nil, fmt.Errorf("reserve pending dedup blob: %w", err)
	}
	if result == 0 {
		return nil, errors.New("pending dedup blob collision")
	}
	lease.expiresAt.Store(result + c.lockTTL.Milliseconds())
	go lease.heartbeat()
	return lease, nil
}

func (l *pendingBlobLease) heartbeat() {
	defer close(l.done)
	interval := l.coordinator.lockTTL / 3
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			result, err := renewPendingScript.Run(ctx, l.coordinator.client, []string{l.key, l.coordinator.pendingKey(), l.coordinator.pendingDeleteKey(l.physical)}, l.token, l.coordinator.lockTTL.Milliseconds(), l.retention.Milliseconds(), l.physical).Int64()
			cancel()
			if err != nil || result <= 0 {
				l.markLost()
				return
			}
			l.expiresAt.Store(result)
		}
	}
}
func (l *pendingBlobLease) setCancel(cancel context.CancelFunc) {
	l.cancelMu.Lock()
	l.cancel = cancel
	lost := l.lost.Load()
	l.cancelMu.Unlock()
	if lost && cancel != nil {
		cancel()
	}
}
func (l *pendingBlobLease) markLost() {
	if !l.lost.CompareAndSwap(false, true) {
		return
	}
	l.cancelMu.Lock()
	cancel := l.cancel
	l.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
func (l *pendingBlobLease) Release(ctx context.Context) {
	l.releaseOnce.Do(func() { releaseOwnedKey(ctx, l.coordinator, l.key, l.token, l.stop, l.done) })
}
func (l *pendingBlobLease) Lost() bool { return l.lost.Load() }

func (c *redisDedupCoordinator) abandonPending(ctx context.Context, lease *pendingBlobLease) error {
	if lease == nil || !isValidPhysicalBlobKey(lease.physical) {
		return errors.New("invalid pending blob")
	}
	result, err := abandonPendingScript.Run(ctx, c.client, []string{lease.key, c.pendingKey()}, lease.physical, lease.token).Int64()
	lease.Release(ctx)
	if err != nil {
		return err
	}
	if result != 1 {
		return errors.New("pending lease ownership lost")
	}
	return nil
}

func (c *redisDedupCoordinator) publishAlias(ctx context.Context, lock *dedupLock, pending *pendingBlobLease, logical, alias string, record aliasRecord, lifetime time.Duration) (aliasRecord, bool, error) {
	return c.publishWithReceipt(ctx, lock, pending, logical, alias, record, lifetime, nil)
}

func (c *redisDedupCoordinator) publishWithReceipt(ctx context.Context, lock *dedupLock, pending *pendingBlobLease, logical, alias string, record aliasRecord, lifetime time.Duration, receipt *resumeReceipt) (aliasRecord, bool, error) {
	if lock == nil || lock.Lost() || pending == nil || pending.Lost() {
		return aliasRecord{}, false, errors.New("dedup lease was lost")
	}
	if !isValidLogicalKey(logical) || !isValidAliasKey(alias) || !isValidPhysicalBlobKey(pending.physical) || lifetime <= 0 {
		return aliasRecord{}, false, errors.New("invalid dedup publish input")
	}
	if record.Version != dedupAliasVersion || record.BlobKey != pending.physical || record.Size < 0 {
		return aliasRecord{}, false, errors.New("invalid dedup publish record")
	}
	if _, _, err := mime.ParseMediaType(record.ContentType); err != nil {
		return aliasRecord{}, false, errors.New("invalid alias content type")
	}
	keys := []string{
		lock.key, c.activeKey(logical), pending.key, c.aliasRecordsKey(), c.aliasMapKey(), c.aliasesKey(),
		c.key("refs", ""), c.gcKey(), c.blobLogicalKey(), c.pendingKey(), c.pendingDeleteKey(pending.physical),
	}
	args := []any{lock.token, pending.token, pending.physical, logical, alias, record.Version, record.ContentType, lifetime.Milliseconds(), record.Size, c.blobGrace.Milliseconds()}
	if receipt != nil {
		keys = append(keys, receipt.keys...)
		args = append(args, receipt.args...)
	}
	result, err := publishDedupAliasScript.Run(ctx, c.client, keys, args...).Slice()
	if err != nil {
		if receipt != nil {
			return aliasRecord{}, false, fmt.Errorf("%w: %v", errDedupPublicationUnclear, err)
		}
		confirmed, adopted, confirmErr := c.confirmPublishedAlias(context.WithoutCancel(ctx), alias, pending.physical)
		if confirmErr == nil {
			return confirmed, adopted, nil
		}
		return aliasRecord{}, false, fmt.Errorf("%w: %v (publish error: %v)", errDedupPublicationUnclear, confirmErr, err)
	}
	if len(result) != 3 {
		return aliasRecord{}, false, errors.New("publish dedup alias returned an invalid result")
	}
	code, ok := result[0].(int64)
	// Code 3 returns an existing alias without running finishUpload.
	if receipt != nil && code == 3 {
		return aliasRecord{}, false, errDedupPublicationUnclear
	}
	if !ok || code <= 0 {
		return aliasRecord{}, false, errors.New("publish dedup alias: ownership lost")
	}
	physical, _ := result[1].(string)
	payload, _ := result[2].(string)
	var stored aliasRecord
	if !isValidPhysicalBlobKey(physical) || json.Unmarshal([]byte(payload), &stored) != nil || validateAliasRecord(stored) != nil || stored.BlobKey != physical {
		return aliasRecord{}, false, errors.New("publish dedup alias returned invalid metadata")
	}
	return stored, stored.BlobKey == pending.physical, nil
}

func (c *redisDedupCoordinator) confirmPublishedAlias(ctx context.Context, alias, candidate string) (aliasRecord, bool, error) {
	var record aliasRecord
	if !isValidAliasKey(alias) || !isValidPhysicalBlobKey(candidate) {
		return record, false, errors.New("invalid publication confirmation input")
	}
	result, err := confirmPublishedAliasScript.Run(ctx, c.client, []string{c.aliasRecordsKey(), c.aliasMapKey()}, alias).Slice()
	if err != nil {
		return record, false, err
	}
	if len(result) != 3 {
		return record, false, errors.New("publication confirmation returned invalid result")
	}
	ok, okType := result[0].(int64)
	mapped, mappedType := result[1].(string)
	payload, payloadType := result[2].(string)
	if !okType || ok != 1 || !mappedType || !payloadType || mapped != candidate || json.Unmarshal([]byte(payload), &record) != nil || validateAliasRecord(record) != nil || record.BlobKey != mapped {
		return aliasRecord{}, false, errors.New("publication is not confirmed")
	}
	return record, true, nil
}

func (c *redisDedupCoordinator) resolveAliasAndAcquireReader(ctx context.Context, alias string) (aliasRecord, *dedupReaderLease, error) {
	var record aliasRecord
	if !isValidAliasKey(alias) {
		return record, nil, errDedupAliasMissing
	}
	token, err := secureHexToken(24)
	if err != nil {
		return record, nil, err
	}
	result, err := resolveDedupAliasScript.Run(ctx, c.client, []string{
		c.aliasRecordsKey(), c.aliasMapKey(), c.aliasesKey(), c.key("refs", ""), c.gcKey(), c.key("deleting", ""), c.key("readers", ""), c.key("pending-delete", ""),
	}, alias, defaultDedupReaderTTL.Milliseconds(), token, c.blobGrace.Milliseconds(), (2 * defaultDedupReaderTTL).Milliseconds(), dedupAliasVersion).Slice()
	if err != nil {
		return record, nil, fmt.Errorf("resolve dedup alias: %w", err)
	}
	if len(result) == 0 {
		return record, nil, errors.New("resolve dedup alias returned an invalid result")
	}
	code, ok := result[0].(int64)
	if !ok {
		return record, nil, errors.New("resolve dedup alias returned an invalid status")
	}
	switch code {
	case 0:
		return record, nil, errDedupAliasMissing
	case -1:
		return record, nil, errDedupAliasExpired
	case -2:
		return record, nil, errDedupBlobDeleting
	case -3:
		return record, nil, errDedupAliasMissing
	case 1:
	default:
		return record, nil, errors.New("resolve dedup alias returned an invalid status")
	}
	if len(result) != 4 {
		return record, nil, errors.New("resolve dedup alias returned incomplete metadata")
	}
	payload, ok := result[1].(string)
	physical, _ := result[2].(string)
	releaseInvalidLease := func() {
		if isValidPhysicalBlobKey(physical) {
			_, _ = releaseDedupReaderScript.Run(context.WithoutCancel(ctx), c.client, []string{c.readersKey(physical)}, token).Result()
		}
	}
	if !ok || json.Unmarshal([]byte(payload), &record) != nil || validateAliasRecord(record) != nil {
		releaseInvalidLease()
		return aliasRecord{}, nil, errors.New("invalid dedup alias record")
	}
	if physical != record.BlobKey {
		releaseInvalidLease()
		return aliasRecord{}, nil, errors.New("dedup alias indexes disagree")
	}
	if _, ok := result[3].(int64); !ok {
		releaseInvalidLease()
		return aliasRecord{}, nil, errors.New("invalid dedup reader expiration")
	}
	lease := &dedupReaderLease{coordinator: c, physical: physical, token: token, stop: make(chan struct{}), done: make(chan struct{}), deadline: time.Now().Add(defaultDedupReaderTTL)}
	go lease.heartbeat()
	return record, lease, nil
}

func (l *dedupReaderLease) heartbeat() {
	defer close(l.done)
	interval := defaultDedupReaderTTL / 6
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			result, err := renewDedupReaderScript.Run(ctx, l.coordinator.client, []string{l.coordinator.deletingKey(l.physical), l.coordinator.readersKey(l.physical)}, l.token, defaultDedupReaderTTL.Milliseconds(), (2 * defaultDedupReaderTTL).Milliseconds()).Int64()
			cancel()
			if err != nil {
				l.deadlineMu.Lock()
				deadline := l.deadline
				l.deadlineMu.Unlock()
				if time.Until(deadline) <= interval+2*time.Second {
					l.markLost()
					return
				}
				continue
			}
			if result <= 0 {
				l.markLost()
				return
			}
			l.deadlineMu.Lock()
			l.deadline = time.Now().Add(defaultDedupReaderTTL)
			l.deadlineMu.Unlock()
		}
	}
}

func (l *dedupReaderLease) setInterrupt(interrupt func()) {
	l.interruptMu.Lock()
	l.interrupt = interrupt
	lost := l.lost.Load()
	l.interruptMu.Unlock()
	if lost && interrupt != nil {
		interrupt()
	}
}
func (l *dedupReaderLease) markLost() {
	if !l.lost.CompareAndSwap(false, true) {
		return
	}
	l.interruptMu.Lock()
	interrupt := l.interrupt
	l.interruptMu.Unlock()
	if interrupt != nil {
		interrupt()
	}
}
func (l *dedupReaderLease) Release(ctx context.Context) {
	if l == nil {
		return
	}
	l.releaseOnce.Do(func() {
		close(l.stop)
		<-l.done
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = releaseDedupReaderScript.Run(releaseCtx, l.coordinator.client, []string{l.coordinator.readersKey(l.physical)}, l.token).Result()
	})
}
func (l *dedupReaderLease) Lost() bool { return l != nil && l.lost.Load() }
func (r dedupLeaseReader) Read(buffer []byte) (int, error) {
	if r.lease != nil && r.lease.Lost() {
		return 0, errDedupReaderLost
	}
	return r.reader.Read(buffer)
}

func (c *redisDedupCoordinator) removeAlias(ctx context.Context, alias string) error {
	_, err := removeDedupAliasScript.Run(ctx, c.client, []string{c.aliasRecordsKey(), c.aliasMapKey(), c.aliasesKey(), c.key("refs", ""), c.gcKey(), c.quarantineAliasesKey()}, alias, c.blobGrace.Milliseconds(), dedupAliasVersion).Result()
	return err
}

func (c *redisDedupCoordinator) dueAliases(ctx context.Context, limit int64) ([]string, error) {
	now, err := c.redisTime(ctx)
	if err != nil {
		return nil, err
	}
	return c.client.ZRangeByScore(ctx, c.aliasesKey(), &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(now.UnixMilli(), 10), Count: limit}).Result()
}
func (c *redisDedupCoordinator) dueBlobs(ctx context.Context, limit int64) ([]string, error) {
	now, err := c.redisTime(ctx)
	if err != nil {
		return nil, err
	}
	return c.client.ZRangeByScore(ctx, c.gcKey(), &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(now.UnixMilli(), 10), Count: limit}).Result()
}
func (c *redisDedupCoordinator) duePending(ctx context.Context, limit int64) ([]string, error) {
	now, err := c.redisTime(ctx)
	if err != nil {
		return nil, err
	}
	return c.client.ZRangeByScore(ctx, c.pendingKey(), &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(now.UnixMilli(), 10), Count: limit}).Result()
}
func (c *redisDedupCoordinator) redisTime(ctx context.Context) (time.Time, error) {
	return c.client.Time(ctx).Result()
}
func (c *redisDedupCoordinator) logicalForBlob(ctx context.Context, physical string) (string, error) {
	if !isValidPhysicalBlobKey(physical) {
		return "", errors.New("invalid physical blob key")
	}
	logical, err := c.client.HGet(ctx, c.blobLogicalKey(), physical).Result()
	if err != nil {
		return "", err
	}
	if !isValidLogicalKey(logical) {
		return "", errInvalidLogicalMapping
	}
	return logical, nil
}

func (c *redisDedupCoordinator) prepareBlobDelete(ctx context.Context, lock *dedupLock, logical, physical string, now time.Time) (string, bool, error) {
	if lock == nil || lock.Lost() {
		return "", false, errors.New("dedup lock was lost")
	}
	if !isValidLogicalKey(logical) || !isValidPhysicalBlobKey(physical) {
		return "", false, errors.New("invalid dedup blob deletion input")
	}
	deleteToken, err := secureHexToken(24)
	if err != nil {
		return "", false, err
	}
	result, err := prepareDedupBlobDeleteScript.Run(ctx, c.client, []string{lock.key, c.activeKey(logical), c.refsKey(physical), c.gcKey(), c.readersKey(physical), c.deletingKey(physical), c.quarantineBlobsKey()}, lock.token, physical, now.UTC().UnixMilli(), c.blobGrace.Milliseconds(), dedupDeleteRetryDelay.Milliseconds(), dedupDeleteMarkerTTL.Milliseconds(), deleteToken).Int64()
	if err != nil {
		return "", false, fmt.Errorf("prepare dedup blob deletion: %w", err)
	}
	if result == 1 {
		return deleteToken, true, nil
	}
	if result == 0 {
		return "", false, nil
	}
	return "", false, errors.New("prepare dedup blob deletion: lock ownership lost")
}
func (c *redisDedupCoordinator) finishBlobDelete(ctx context.Context, physical, token string) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	result, err := finishDedupBlobDeleteScript.Run(ctx, c.client, []string{c.deletingKey(physical), c.gcKey(), c.refsKey(physical), c.readersKey(physical), c.blobLogicalKey()}, physical, token).Int64()
	if err != nil {
		return err
	}
	if result != 1 {
		return errors.New("finish dedup blob deletion: marker ownership lost")
	}
	return nil
}
func (c *redisDedupCoordinator) abortBlobDelete(ctx context.Context, physical, token string, now time.Time) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	_, err := abortDedupBlobDeleteScript.Run(ctx, c.client, []string{c.deletingKey(physical), c.gcKey()}, physical, token, dedupDeleteRetryDelay.Milliseconds()).Result()
	return err
}
func (c *redisDedupCoordinator) preparePendingDelete(ctx context.Context, physical string) (string, bool, error) {
	if !isValidPhysicalBlobKey(physical) {
		return "", false, errors.New("invalid physical blob key")
	}
	token, err := secureHexToken(24)
	if err != nil {
		return "", false, err
	}
	result, err := preparePendingDeleteScript.Run(ctx, c.client, []string{c.pendingKey(), c.pendingLeaseKey(physical), c.pendingDeleteKey(physical), c.quarantineBlobsKey()}, physical, token, dedupDeleteMarkerTTL.Milliseconds()).Int64()
	return token, result == 1, err
}
func (c *redisDedupCoordinator) abortPendingDelete(ctx context.Context, physical, token string) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	_, err := abortPendingDeleteScript.Run(ctx, c.client, []string{c.pendingDeleteKey(physical), c.pendingKey()}, physical, token, dedupDeleteRetryDelay.Milliseconds()).Result()
	return err
}
func (c *redisDedupCoordinator) finishPendingDelete(ctx context.Context, physical, token string) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	result, err := finishPendingDeleteScript.Run(ctx, c.client, []string{c.pendingDeleteKey(physical), c.pendingKey(), c.quarantineBlobsKey()}, physical, token).Int64()
	if err != nil {
		return err
	}
	if result != 1 {
		return errors.New("finish pending deletion: marker ownership lost")
	}
	return nil
}
func (c *redisDedupCoordinator) acknowledgePendingDelete(ctx context.Context, physical string) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	return c.client.ZRem(ctx, c.pendingKey(), physical).Err()
}

// quarantineQueueMember moves one unusable queue member out of the work queue so
// a bounded batch always makes progress, keeping the reason for operators.
func (c *redisDedupCoordinator) quarantineQueueMember(ctx context.Context, queueKey, reasonKey, member, reason string) error {
	_, err := quarantineQueueMemberScript.Run(ctx, c.client, []string{queueKey, reasonKey}, member, reason).Result()
	return err
}

// recordOrphanCandidate remembers an R2 blob with no Redis mapping. It is not
// deleted here; orphan cleanup deletes it only after the grace period.
func (c *redisDedupCoordinator) recordOrphanCandidate(ctx context.Context, physical, reason string, due time.Time) (bool, error) {
	if !isValidPhysicalBlobKey(physical) {
		return false, errors.New("invalid physical blob key")
	}
	result, err := orphanCandidateScript.Run(ctx, c.client, []string{
		c.orphanBlobsKey(), c.quarantineBlobsKey(), c.gcKey(), c.pendingLeaseKey(physical), c.deletingKey(physical), c.orphanCandidatesKey(),
		c.readersKey(physical), c.pendingDeleteKey(physical),
	}, physical, reason, due.UTC().UnixMilli()).Int64()
	if err != nil {
		return false, err
	}
	return result == 1, nil
}

func (c *redisDedupCoordinator) dueOrphanCandidates(ctx context.Context, batch int64) ([]string, error) {
	return dueOrphanCandidatesScript.Run(ctx, c.client, []string{c.orphanCandidatesKey(), c.orphanClaimsKey()}, batch).StringSlice()
}

// prepareOrphanDelete reports whether the orphan may be deleted now.
func (c *redisDedupCoordinator) prepareOrphanDelete(ctx context.Context, physical string) (string, bool, error) {
	if !isValidPhysicalBlobKey(physical) {
		return "", false, errors.New("invalid physical blob key")
	}
	token, err := secureHexToken(24)
	if err != nil {
		return "", false, err
	}
	result, err := orphanDeletePrepareScript.Run(ctx, c.client, []string{
		c.orphanBlobsKey(), c.blobLogicalKey(), c.pendingKey(), c.pendingLeaseKey(physical), c.deletingKey(physical),
		c.pendingDeleteKey(physical), c.orphanCandidatesKey(), c.readersKey(physical), c.orphanClaimsKey(),
	}, physical, token, dedupDeleteMarkerTTL.Milliseconds(), dedupDeleteRetryDelay.Milliseconds()).Int64()
	if err != nil {
		return "", false, err
	}
	return token, result == 1, nil
}

func (c *redisDedupCoordinator) abortOrphanDelete(ctx context.Context, physical, token string) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	_, err := orphanDeleteAbortScript.Run(ctx, c.client, []string{c.pendingDeleteKey(physical), c.orphanCandidatesKey(), c.orphanClaimsKey()}, physical, token, dedupDeleteRetryDelay.Milliseconds()).Result()
	return err
}

func (c *redisDedupCoordinator) finishOrphanDelete(ctx context.Context, physical, token string) error {
	if !isValidPhysicalBlobKey(physical) {
		return errors.New("invalid physical blob key")
	}
	result, err := orphanDeleteFinishScript.Run(ctx, c.client, []string{c.pendingDeleteKey(physical), c.orphanBlobsKey(), c.orphanCandidatesKey(), c.orphanClaimsKey()}, physical, token).Int64()
	if err != nil {
		return err
	}
	if result != 1 {
		return errors.New("finish orphan deletion: marker ownership lost")
	}
	return nil
}

func reconcileDedupState(ctx context.Context, now time.Time, r2Blobs []string, apply bool) (reconcileReport, error) {
	report := reconcileReport{Applied: apply}
	if dedupCoordinator == nil {
		return report, errors.New("reconcile requires Redis dedup coordination")
	}
	c := dedupCoordinator
	mappings, err := c.client.HGetAll(ctx, c.blobLogicalKey()).Result()
	if err != nil {
		return report, err
	}
	records, err := c.client.HGetAll(ctx, c.aliasRecordsKey()).Result()
	if err != nil {
		return report, err
	}
	r2Set := make(map[string]struct{}, len(r2Blobs))
	for _, physical := range r2Blobs {
		report.R2BlobsScanned++
		if isValidPhysicalBlobKey(physical) {
			r2Set[physical] = struct{}{}
		}
	}
	validMappings := make(map[string]string)
	for physical, logical := range mappings {
		report.RedisBlobsScanned++
		_, exists := r2Set[physical]
		if !isValidPhysicalBlobKey(physical) || !isValidLogicalKey(logical) || !exists {
			if !exists {
				report.RedisMissingInR2++
			}
			if apply {
				pipe := c.client.TxPipeline()
				pipe.HSet(ctx, c.quarantineBlobsKey(), physical, logical)
				// The blob is missing from R2, so a later GC cycle would treat the
				// deletion as successful and drop the authoritative mapping.
				pipe.ZRem(ctx, c.gcKey(), physical)
				if _, err := pipe.Exec(ctx); err != nil {
					return report, err
				}
			}
			continue
		}
		validMappings[physical] = logical
	}
	for physical := range r2Set {
		if _, ok := validMappings[physical]; ok {
			continue
		}
		report.R2UnknownToRedis++
		if !apply {
			continue
		}
		// Record the orphan but never delete it here: an upload that lost its
		// Redis publication can still be recovered by an operator.
		recorded, err := c.recordOrphanCandidate(ctx, physical, "unknown to Redis", now.Add(c.blobGrace))
		if err != nil {
			return report, err
		}
		if recorded {
			report.OrphansRecorded++
		}
	}

	type validAlias struct {
		alias  string
		record aliasRecord
	}
	validAliases := make(map[string]validAlias)
	validRefs := make(map[string]map[string]float64)
	activeByLogical := make(map[string]string)
	activeExpiry := make(map[string]int64)
	for alias, payload := range records {
		report.AliasesScanned++
		var record aliasRecord
		logical, mapped := "", false
		if json.Unmarshal([]byte(payload), &record) == nil && validateAliasRecord(record) == nil {
			logical, mapped = validMappings[record.BlobKey]
		}
		if !isValidAliasKey(alias) || !mapped || !isValidLogicalKey(logical) {
			report.AliasesInvalid++
			if apply {
				pipe := c.client.TxPipeline()
				pipe.HSet(ctx, c.quarantineAliasesKey(), alias, payload)
				pipe.HDel(ctx, c.aliasMapKey(), alias)
				pipe.ZRem(ctx, c.aliasesKey(), alias)
				if isValidPhysicalBlobKey(record.BlobKey) {
					pipe.ZRem(ctx, c.refsKey(record.BlobKey), alias)
				}
				if _, err := pipe.Exec(ctx); err != nil {
					return report, err
				}
			}
			continue
		}
		validAliases[alias] = validAlias{alias: alias, record: record}
		if validRefs[record.BlobKey] == nil {
			validRefs[record.BlobKey] = make(map[string]float64)
		}
		validRefs[record.BlobKey][alias] = float64(record.ExpiresAt)
		if record.ExpiresAt > now.UnixMilli() && record.ExpiresAt > activeExpiry[logical] {
			activeByLogical[logical] = record.BlobKey
			activeExpiry[logical] = record.ExpiresAt
		}
		report.AliasesRepaired++
	}
	if !apply {
		return report, nil
	}

	derivedAliases, err := c.client.HGetAll(ctx, c.aliasMapKey()).Result()
	if err != nil {
		return report, err
	}
	for alias := range derivedAliases {
		if _, ok := validAliases[alias]; !ok {
			if err := c.client.HDel(ctx, c.aliasMapKey(), alias).Err(); err != nil {
				return report, err
			}
			report.DerivedPruned++
		}
	}
	indexedAliases, err := c.client.ZRange(ctx, c.aliasesKey(), 0, -1).Result()
	if err != nil {
		return report, err
	}
	for _, alias := range indexedAliases {
		if _, ok := validAliases[alias]; !ok {
			if err := c.client.ZRem(ctx, c.aliasesKey(), alias).Err(); err != nil {
				return report, err
			}
			report.DerivedPruned++
		}
	}
	for alias, item := range validAliases {
		pipe := c.client.TxPipeline()
		pipe.HSet(ctx, c.aliasMapKey(), alias, item.record.BlobKey)
		pipe.ZAdd(ctx, c.aliasesKey(), redis.Z{Score: float64(item.record.ExpiresAt), Member: alias})
		pipe.ZAdd(ctx, c.refsKey(item.record.BlobKey), redis.Z{Score: float64(item.record.ExpiresAt), Member: alias})
		if _, err := pipe.Exec(ctx); err != nil {
			return report, err
		}
	}
	for physical := range mappings {
		if !isValidPhysicalBlobKey(physical) {
			continue
		}
		refs, err := c.client.ZRange(ctx, c.refsKey(physical), 0, -1).Result()
		if err != nil {
			return report, err
		}
		for _, alias := range refs {
			if _, ok := validRefs[physical][alias]; !ok {
				if err := c.client.ZRem(ctx, c.refsKey(physical), alias).Err(); err != nil {
					return report, err
				}
				report.DerivedPruned++
			}
		}
	}
	activeKeys, err := c.client.Keys(ctx, c.activeKey("*")).Result()
	if err != nil {
		return report, err
	}
	for _, key := range activeKeys {
		logical := strings.TrimPrefix(key, c.activeKey(""))
		physical, ok := activeByLogical[logical]
		if !ok {
			if err := c.client.Del(ctx, key).Err(); err != nil {
				return report, err
			}
			report.DerivedPruned++
			continue
		}
		if err := c.client.Set(ctx, key, physical, 0).Err(); err != nil {
			return report, err
		}
		delete(activeByLogical, logical)
	}
	for logical, physical := range activeByLogical {
		if err := c.client.Set(ctx, c.activeKey(logical), physical, 0).Err(); err != nil {
			return report, err
		}
	}
	for physical := range validMappings {
		if _, err := c.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			// A blob that is mapped again must never stay on the orphan track.
			pipe.HDel(ctx, c.orphanBlobsKey(), physical)
			pipe.ZRem(ctx, c.orphanCandidatesKey(), physical)
			pipe.ZRem(ctx, c.orphanClaimsKey(), physical)
			return nil
		}); err != nil {
			return report, err
		}
		if len(validRefs[physical]) == 0 {
			if err := c.client.ZAdd(ctx, c.gcKey(), redis.Z{Score: float64(now.Add(c.blobGrace).UnixMilli()), Member: physical}).Err(); err != nil {
				return report, err
			}
			report.UnreferencedScheduled++
		}
	}
	return report, nil
}

func handleDedupUpload(w http.ResponseWriter, r *http.Request, body io.Reader, declaredSHA, contentType string, metadata map[string]*string, expirationSeconds int64, expirationLimited, forceShortURL bool) {
	if dedupCoordinator == nil {
		http.Error(w, "Deduplication metadata is temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	physical, err := physicalBlobKey()
	if err != nil {
		http.Error(w, "Upload failed.", http.StatusInternalServerError)
		return
	}
	pending, err := dedupCoordinator.reservePending(r.Context(), physical)
	if err != nil {
		log.Printf("Dedup pending reservation failed: %v", err)
		http.Error(w, "Deduplication metadata is temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	defer pending.Release(context.Background())
	uploadCtx, cancelUpload := context.WithCancel(r.Context())
	defer cancelUpload()
	pending.setCancel(cancelUpload)
	uploadedBytes, actualSHA, err := uploadAndHash(uploadCtx, body, physical, contentType, metadata)
	if err != nil {
		if deleteErr := deleteObject(physical); deleteErr == nil {
			_ = dedupCoordinator.abandonPending(context.Background(), pending)
		} else {
			log.Printf("Dedup upload cleanup retained pending blob=%s err=%v", physical, deleteErr)
		}
		if isRequestBodyTooLarge(err) {
			http.Error(w, fmt.Sprintf("Upload failed: file too large. Max size is %s.", formatBytes(maxUploadSize)), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Upload failed.", http.StatusInternalServerError)
		return
	}
	if declaredSHA != "" && actualSHA != declaredSHA {
		if deleteErr := deleteObject(physical); deleteErr == nil {
			_ = dedupCoordinator.abandonPending(context.Background(), pending)
		} else {
			log.Printf("Dedup SHA mismatch cleanup retained pending blob=%s err=%v", physical, deleteErr)
		}
		http.Error(w, "SHA-256 mismatch; uploaded content does not match X-Content-SHA256.", http.StatusConflict)
		return
	}
	logical := dedupLogicalKey(actualSHA, dedupSecret)
	lock, err := dedupCoordinator.acquire(r.Context(), logical)
	if err != nil {
		if deleteErr := deleteObject(physical); deleteErr == nil {
			_ = dedupCoordinator.abandonPending(context.Background(), pending)
		} else {
			log.Printf("Dedup lock cleanup retained pending blob=%s err=%v", physical, deleteErr)
		}
		http.Error(w, "Deduplication metadata is temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	defer lock.Release(context.Background())
	alias, err := aliasKey()
	if err != nil {
		if deleteErr := deleteObject(physical); deleteErr == nil {
			_ = dedupCoordinator.abandonPending(context.Background(), pending)
		} else {
			log.Printf("Dedup alias cleanup retained pending blob=%s err=%v", physical, deleteErr)
		}
		http.Error(w, "Upload failed.", http.StatusInternalServerError)
		return
	}
	record := aliasRecord{Version: dedupAliasVersion, BlobKey: physical, ContentType: contentType, Size: uploadedBytes}
	selected, adopted, err := dedupCoordinator.publishAlias(r.Context(), lock, pending, logical, alias, record, time.Duration(expirationSeconds)*time.Second)
	if err != nil {
		if errors.Is(err, errDedupPublicationUnclear) {
			log.Printf("Dedup publication outcome unclear; retaining blob=%s and pending marker", physical)
			http.Error(w, "Deduplication publication outcome is temporarily unclear; retry later.", http.StatusServiceUnavailable)
			return
		}
		if deleteErr := deleteObject(physical); deleteErr == nil {
			if abandonErr := dedupCoordinator.abandonPending(context.Background(), pending); abandonErr != nil {
				log.Printf("Dedup pending cleanup failed blob=%s err=%v", physical, abandonErr)
			}
		} else {
			log.Printf("Dedup upload cleanup retained pending blob=%s err=%v", physical, deleteErr)
		}
		http.Error(w, "Deduplication metadata is temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	if !adopted {
		if deleteErr := deleteObject(physical); deleteErr == nil {
			if err := dedupCoordinator.abandonPending(context.Background(), pending); err != nil {
				log.Printf("Dedup duplicate pending cleanup failed blob=%s err=%v", physical, err)
			}
		} else {
			log.Printf("Dedup duplicate cleanup failed; retaining pending blob=%s err=%v", physical, deleteErr)
		}
	}
	log.Printf("[Dedup Upload] alias=%s blob=%s size=%s ip=%s", alias, selected.BlobKey, formatBytes(uploadedBytes), getClientIP(r))
	observeDedup(!adopted)
	recordUploadByMode(statsRecorder, "dedup", uploadedBytes, time.Now())
	writeDedupUploadResponse(w, r, alias, expirationSeconds, expirationLimited, forceShortURL)
}

func writeDedupUploadResponse(w http.ResponseWriter, r *http.Request, key string, expirationSeconds int64, expirationLimited, forceShortURL bool) {
	fileURL := absoluteFileURL(r, key)
	if forceShortURL || enableShortURL {
		if shortURL, err := generateShortURL(fileURL); err == nil && shortURL != "" {
			fileURL = shortURL
		}
	}
	expirationString := formatExpirationDuration(expirationSeconds)
	responseText := fmt.Sprintf("\n\n%s\n\nFile uploaded successfully.\n文件上传成功。\n\nExpires in %s.\n有效期：%s。\n", fileURL, expirationString, expirationString)
	if expirationLimited {
		responseText += "Requested expiration exceeded the server limit and was reduced.\n请求的有效期超过服务器上限，已自动缩短。\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-One-Time-Upload", "false")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, responseText)
}

func downloadAlias(w http.ResponseWriter, r *http.Request, alias string) {
	if dedupCoordinator == nil {
		http.Error(w, "File temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	record, lease, err := dedupCoordinator.resolveAliasAndAcquireReader(r.Context(), alias)
	if err != nil {
		switch {
		case errors.Is(err, errDedupAliasMissing), errors.Is(err, errDedupAliasExpired), errors.Is(err, errDedupBlobDeleting):
			http.Error(w, "File not found", http.StatusNotFound)
		default:
			log.Printf("Alias resolve failed alias=%s err=%v", alias, err)
			http.Error(w, "File temporarily unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	defer lease.Release(context.Background())
	downloadCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	output, err := s3Client.GetObjectWithContext(downloadCtx, &s3.GetObjectInput{Bucket: aws.String(bucketName), Key: aws.String(record.BlobKey)})
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	defer output.Body.Close()
	lease.setInterrupt(func() {
		cancel()
		_ = output.Body.Close()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
	})
	setDownloadSecurityHeaders(w)
	w.Header().Set("Content-Type", record.ContentType)
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.Header().Set("X-Expiration-Download", "true")
	w.Header().Set("X-Expiration-Time", time.UnixMilli(record.ExpiresAt).UTC().Format(time.RFC3339))
	w.Header().Set("Content-Length", strconv.FormatInt(record.Size, 10))
	if _, err := copyDownloadWithStats(w, dedupLeaseReader{reader: output.Body, lease: lease}, record.Size, statsRecorder, time.Now); err != nil {
		log.Printf("Alias download failed alias=%s blob=%s err=%v", alias, record.BlobKey, err)
	}
}

func validateAliasRecord(record aliasRecord) error {
	if record.Version != dedupAliasVersion || !isValidPhysicalBlobKey(record.BlobKey) || record.Size < 0 || record.CreatedAt <= 0 || record.ExpiresAt < record.CreatedAt {
		return errors.New("invalid alias record")
	}
	if _, _, err := mime.ParseMediaType(record.ContentType); err != nil {
		return errors.New("invalid alias content type")
	}
	return nil
}

func runCleanupService(ctx context.Context, loop bool) error {
	for {
		if err := runCleanupCycle(ctx); err != nil {
			log.Printf("Cleanup cycle failed: %v", err)
			if !loop {
				return err
			}
		}
		if !loop {
			return nil
		}
		timer := time.NewTimer(cleanupInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

var errCleanupPartial = errors.New("cleanup completed with object errors")

type cleanupPartialKey struct{}

// Track best-effort failures per cycle, including concurrent regular workers.
// They do not stop subsequent cleanup stages or change the service exit status.
func recordCleanupObjectError(ctx context.Context, operation string) {
	if partial, ok := ctx.Value(cleanupPartialKey{}).(*atomic.Bool); ok {
		partial.Store(true)
	}
	observeCleanupObjectError(operation)
}

func runCleanupCycle(ctx context.Context) (err error) {
	start := time.Now()
	var partial atomic.Bool
	ctx = context.WithValue(ctx, cleanupPartialKey{}, &partial)
	defer func() {
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && partial.Load() {
			observeCleanup(start, errCleanupPartial)
			return
		}
		observeCleanup(start, err)
	}()
	if dedupCoordinator == nil {
		return cleanupRegularObjects(ctx, cleanupWorkers)
	}
	lock, err := dedupCoordinator.acquire(ctx, cleanupGlobalLockName)
	if err != nil {
		return fmt.Errorf("dedup cleanup skipped: %w", err)
	}
	defer lock.Release(context.Background())
	if err := cleanupRegularObjects(ctx, cleanupWorkers); err != nil {
		return err
	}
	if err := cleanupDedupPending(ctx, cleanupBatchSize); err != nil {
		return err
	}
	if err := cleanupDedupAliases(ctx, cleanupBatchSize); err != nil {
		return err
	}
	if err := cleanupDedupBlobs(ctx, cleanupBatchSize); err != nil {
		return err
	}
	return cleanupDedupOrphans(ctx, cleanupBatchSize)
}

func cleanupDedupPending(ctx context.Context, batch int64) error {
	keys, err := dedupCoordinator.duePending(ctx, batch)
	if err != nil {
		return err
	}
	for _, physical := range keys {
		if !isValidPhysicalBlobKey(physical) {
			// Never leave an unusable member at the head of a bounded batch.
			if err := dedupCoordinator.quarantineQueueMember(ctx, dedupCoordinator.pendingKey(), dedupCoordinator.quarantineBlobsKey(), physical, "invalid pending blob key"); err != nil {
				return err
			}
			continue
		}
		token, shouldDelete, err := dedupCoordinator.preparePendingDelete(ctx, physical)
		if err != nil {
			return err
		}
		if !shouldDelete {
			continue
		}
		deleteCtx, cancel := context.WithTimeout(ctx, dedupDeleteRequestLimit)
		_, deleteErr := s3Client.DeleteObjectWithContext(deleteCtx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(physical)})
		cancel()
		if deleteErr != nil {
			recordCleanupObjectError(ctx, "pending_delete")
			_ = dedupCoordinator.abortPendingDelete(ctx, physical, token)
			continue
		}
		if err := dedupCoordinator.finishPendingDelete(ctx, physical, token); err != nil {
			return err
		}
	}
	return nil
}

func cleanupDedupAliases(ctx context.Context, batch int64) error {
	aliases, err := dedupCoordinator.dueAliases(ctx, batch)
	if err != nil {
		return err
	}
	for _, alias := range aliases {
		if err := dedupCoordinator.removeAlias(ctx, alias); err != nil {
			return err
		}
	}
	return nil
}

func cleanupDedupBlobs(ctx context.Context, batch int64) error {
	blobs, err := dedupCoordinator.dueBlobs(ctx, batch)
	if err != nil {
		return err
	}
	for _, physical := range blobs {
		if !isValidPhysicalBlobKey(physical) {
			if err := dedupCoordinator.quarantineQueueMember(ctx, dedupCoordinator.gcKey(), dedupCoordinator.quarantineBlobsKey(), physical, "invalid GC blob key"); err != nil {
				return err
			}
			continue
		}
		logical, err := dedupCoordinator.logicalForBlob(ctx, physical)
		if err != nil {
			if !errors.Is(err, redis.Nil) && !errors.Is(err, errInvalidLogicalMapping) {
				return fmt.Errorf("lookup logical mapping for %s: %w", physical, err)
			}
			// The mapping is gone or corrupt: nothing authorizes a delete, so the
			// member leaves the queue instead of blocking every later batch.
			if quarantineErr := dedupCoordinator.quarantineQueueMember(ctx, dedupCoordinator.gcKey(), dedupCoordinator.quarantineBlobsKey(), physical, "missing or invalid logical mapping"); quarantineErr != nil {
				return quarantineErr
			}
			continue
		}
		lock, err := dedupCoordinator.acquire(ctx, logical)
		if err != nil {
			recordCleanupObjectError(ctx, "blob_lock")
			continue
		}
		now, timeErr := dedupCoordinator.redisTime(ctx)
		if timeErr != nil {
			lock.Release(context.Background())
			return timeErr
		}
		token, shouldDelete, prepareErr := dedupCoordinator.prepareBlobDelete(ctx, lock, logical, physical, now)
		lock.Release(context.Background())
		if prepareErr != nil {
			return prepareErr
		}
		if !shouldDelete {
			continue
		}
		deleteCtx, cancel := context.WithTimeout(ctx, dedupDeleteRequestLimit)
		_, deleteErr := s3Client.DeleteObjectWithContext(deleteCtx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(physical)})
		cancel()
		if deleteErr != nil {
			recordCleanupObjectError(ctx, "blob_delete")
			_ = dedupCoordinator.abortBlobDelete(ctx, physical, token, now)
			continue
		}
		if err := dedupCoordinator.finishBlobDelete(ctx, physical, token); err != nil {
			return err
		}
	}
	return nil
}

// cleanupDedupOrphans deletes R2 blobs that reconcile recorded as unknown to
// Redis. Candidates are re-validated at delete time and skipped while they are
// mapped, leased, pending, or already being deleted.
func cleanupDedupOrphans(ctx context.Context, batch int64) error {
	candidates, err := dedupCoordinator.dueOrphanCandidates(ctx, batch)
	if err != nil {
		return err
	}
	for _, physical := range candidates {
		if !isValidPhysicalBlobKey(physical) {
			if err := dedupCoordinator.quarantineQueueMember(ctx, dedupCoordinator.orphanCandidatesKey(), dedupCoordinator.orphanBlobsKey(), physical, "invalid orphan candidate key"); err != nil {
				return err
			}
			continue
		}
		token, shouldDelete, err := dedupCoordinator.prepareOrphanDelete(ctx, physical)
		if err != nil {
			return err
		}
		if !shouldDelete {
			continue
		}
		deleteCtx, cancel := context.WithTimeout(ctx, dedupDeleteRequestLimit)
		_, deleteErr := s3Client.DeleteObjectWithContext(deleteCtx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(physical)})
		cancel()
		if deleteErr != nil {
			recordCleanupObjectError(ctx, "orphan_delete")
			_ = dedupCoordinator.abortOrphanDelete(ctx, physical, token)
			continue
		}
		if err := dedupCoordinator.finishOrphanDelete(ctx, physical, token); err != nil {
			return err
		}
	}
	return nil
}

func cleanupRegularObjects(ctx context.Context, workers int) error {
	if workers <= 0 {
		workers = defaultCleanupWorkers
	}
	type cleanupObject struct {
		key          string
		lastModified time.Time
	}
	jobs := make(chan cleanupObject, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for object := range jobs {
				cleanupRegularObject(ctx, object.key, object.lastModified)
			}
		}()
	}
	err := s3Client.ListObjectsV2PagesWithContext(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucketName), MaxKeys: aws.Int64(1000)}, func(page *s3.ListObjectsV2Output, _ bool) bool {
		for _, object := range page.Contents {
			if object == nil || object.Key == nil || object.LastModified == nil {
				continue
			}
			key := *object.Key
			if isStatsObjectKey(key) || strings.HasPrefix(key, "b/") {
				continue
			}
			select {
			case jobs <- cleanupObject{key: key, lastModified: *object.LastModified}:
			case <-ctx.Done():
				return false
			}
		}
		return ctx.Err() == nil
	})
	close(jobs)
	wg.Wait()
	// The SDK returns nil when the page callback stops enumeration.
	if err == nil {
		err = ctx.Err()
	}
	return err
}

func cleanupRegularObject(ctx context.Context, key string, lastModified time.Time) {
	if isStatsObjectKey(key) {
		return
	}
	head, err := s3Client.HeadObjectWithContext(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	if err != nil {
		recordCleanupObjectError(ctx, "regular_head")
		return
	}
	applyResumableExpiration(head)
	deleteNow := false
	if raw := head.Metadata["Expirationtime"]; raw != nil {
		if expiresAt, parseErr := time.Parse(time.RFC3339, *raw); parseErr == nil {
			deleteNow = time.Now().After(capExpirationTime(expiresAt, head.Metadata, lastModified))
		}
	} else {
		uploadedAt := lastModified
		if raw := head.Metadata["Uploadtime"]; raw != nil {
			if parsed, parseErr := time.Parse(time.RFC3339, *raw); parseErr == nil {
				uploadedAt = parsed
			}
		}
		deleteNow = time.Since(uploadedAt) > time.Duration(maxAge)*time.Second
	}
	if deleteNow {
		if _, err := s3Client.DeleteObjectWithContext(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)}); err != nil {
			recordCleanupObjectError(ctx, "regular_delete")
		}
	}
}

func listObjectKeys(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := s3Client.ListObjectsV2PagesWithContext(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucketName), Prefix: aws.String(prefix), MaxKeys: aws.Int64(1000)}, func(page *s3.ListObjectsV2Output, _ bool) bool {
		for _, object := range page.Contents {
			if object != nil && object.Key != nil {
				keys = append(keys, *object.Key)
			}
		}
		return ctx.Err() == nil
	})
	if err == nil {
		err = ctx.Err()
	}
	return keys, err
}

func uploadAndHash(ctx context.Context, body io.Reader, key, contentType string, metadata map[string]*string) (int64, string, error) {
	counter := &byteCounter{}
	hasher := sha256.New()
	_, err := uploader.UploadWithContext(ctx, &s3manager.UploadInput{Bucket: aws.String(bucketName), Key: aws.String(key), Body: io.TeeReader(body, io.MultiWriter(counter, hasher)), ContentType: aws.String(contentType), Metadata: metadata})
	if err != nil {
		return 0, "", err
	}
	return counter.Total(), hex.EncodeToString(hasher.Sum(nil)), nil
}

func dedupLogicalKey(shaHex, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.ToLower(shaHex)))
	return hex.EncodeToString(mac.Sum(nil))
}
func physicalBlobKey() (string, error) {
	token, err := secureHexToken(24)
	return "b/" + token, err
}
func isValidPhysicalBlobKey(key string) bool {
	if !strings.HasPrefix(key, "b/") || len(key) != 50 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(key, "b/"))
	return err == nil
}
func aliasKey() (string, error) {
	token, err := secureHexToken(24)
	return "a/" + token, err
}
func isValidAliasKey(key string) bool {
	if !strings.HasPrefix(key, "a/") || len(key) != 50 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(key, "a/"))
	return err == nil
}
func isValidLogicalKey(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
func secureHexToken(bytesCount int) (string, error) {
	buffer := make([]byte, bytesCount)
	if _, err := cryptorand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}
func isValidSHA256Hex(value string) bool { return isValidLogicalKey(value) }
func deleteObject(key string) error {
	if key == "" {
		return errors.New("empty object key")
	}
	if strings.HasPrefix(key, "b/") && !isValidPhysicalBlobKey(key) {
		return errors.New("invalid physical blob key")
	}
	if _, err := s3Client.DeleteObject(&s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)}); err != nil {
		log.Printf("Delete object failed key=%s err=%v", key, err)
		return err
	}
	return nil
}
func absoluteFileURL(r *http.Request, key string) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s/%s", scheme, r.Host, key)
}
func formatExpirationDuration(seconds int64) string {
	if seconds%86400 == 0 {
		return fmt.Sprintf("%d days / %d 天", seconds/86400, seconds/86400)
	}
	if seconds%3600 == 0 {
		return fmt.Sprintf("%d hours / %d 小时", seconds/3600, seconds/3600)
	}
	if seconds%60 == 0 {
		return fmt.Sprintf("%d minutes / %d 分钟", seconds/60, seconds/60)
	}
	return fmt.Sprintf("%d seconds / %d 秒", seconds, seconds)
}
