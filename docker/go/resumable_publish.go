package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/redis/go-redis/v9"
)

// Both publication paths append five keys and six arguments. Commit the receipt
// and daily counters in the same Redis script as the optional alias. A lost
// response can then be recovered without charging a second upload.
const resumeCommitLua = `
local function canFinish()
  local lock, session = KEYS[#KEYS-4], KEYS[#KEYS-3]
  if redis.call('GET', lock) ~= ARGV[#ARGV-5] then return false end
  local raw = redis.call('GET', session)
  return raw and cjson.decode(raw).state == 'completing'
end
local function finishUpload()
  local session, expiry, daily = KEYS[#KEYS-3], KEYS[#KEYS-2], KEYS[#KEYS-1]
  redis.call('SET', session, ARGV[#ARGV-4])
  redis.call('ZADD', expiry, ARGV[#ARGV-3], ARGV[#ARGV-2])
  if ARGV[#ARGV] == '' then return end
  redis.call('HINCRBY', daily, 'uploadCount', 1)
  redis.call('HINCRBY', daily, 'uploadBytes', ARGV[#ARGV-1])
  redis.call('PERSIST', daily)
  redis.call('SADD', KEYS[#KEYS], ARGV[#ARGV])
end
`

var finishResumeScript = redis.NewScript(resumeCommitLua + `
if not canFinish() then return 0 end
finishUpload()
return 1`)

// Check the exact attempt, not just a completed state: a successor may have
// published after our lease expired. Read the alias and its mapping atomically.
var confirmResumeScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return false end
if #KEYS == 1 then return 'ok' end
local mapped = redis.call('HGET', KEYS[2], ARGV[2])
if not mapped or mapped ~= redis.call('GET', KEYS[4]) then return false end
if mapped ~= ARGV[3] and redis.call('GET', KEYS[5]) ~= ARGV[4] then return false end
return {mapped, redis.call('HGET', KEYS[3], ARGV[2])}
`)

func (s *resumeServer) confirmResume(ctx context.Context, completed *resumeSession, body []byte, logical string, pending *pendingBlobLease) (adopted, confirmed bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	keys := []string{resumePrefix + completed.ID}
	if pending == nil {
		result, err := confirmResumeScript.Run(ctx, s.db, keys, body).Text()
		return false, err == nil && result == "ok"
	}
	c := s.dedup
	keys = append(keys, c.aliasMapKey(), c.aliasRecordsKey(), c.activeKey(logical), pending.key)
	result, err := confirmResumeScript.Run(ctx, s.db, keys, body, completed.Alias, pending.physical, pending.token).StringSlice()
	if err != nil || len(result) != 2 {
		return false, false
	}
	var record aliasRecord
	if json.Unmarshal([]byte(result[1]), &record) != nil || validateAliasRecord(record) != nil ||
		record.BlobKey != result[0] || record.Size != completed.Size || record.ContentType != completed.Type {
		return false, false
	}
	return record.BlobKey == pending.physical, true
}

type resumeReceipt struct {
	keys []string
	args []any
}

func (s *resumeServer) publish(ctx context.Context, lease *resumeLease, session *resumeSession, pending *pendingBlobLease) error {
	var logical string
	var lock *dedupLock
	if pending != nil {
		// The client's fingerprint hashes the list of part hashes, not the file.
		// Read the private candidate once, without buffering or uploading it again.
		object, err := s.s3.GetObjectWithContext(ctx, &s3.GetObjectInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key)})
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(h, object.Body)
		object.Body.Close()
		if err != nil {
			return err
		}
		if n != session.Size {
			return errors.New("resumable object length changed")
		}
		logical = dedupLogicalKey(hex.EncodeToString(h.Sum(nil)), dedupSecret)
		lock, err = s.dedup.acquire(ctx, logical)
		if err != nil {
			return err
		}
		defer lock.Release(context.Background())
	}
	commitID, err := resumeRandom()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	completed := *session
	completed.CommitID = commitID
	completed.State = "completed"
	completed.ExpiresAt = now.Add(resumeTTL).UnixMilli()
	body, err := json.Marshal(completed)
	if err != nil {
		return err
	}
	key := resumePrefix + session.ID
	daily, pendingDays, date := key, key, ""
	if s.stats != nil {
		daily, pendingDays, date = s.stats.dailyKey(now), s.stats.pendingDaysKey(), now.Format(time.DateOnly)
	}
	receipt := resumeReceipt{
		keys: []string{key + ":lock", key, resumePrefix + "expiry", daily, pendingDays},
		args: []any{lease.token, body, completed.ExpiresAt, session.ID, session.Size, date},
	}
	var adopted bool
	if pending == nil {
		var result int
		result, err = finishResumeScript.Run(ctx, s.db, receipt.keys, receipt.args...).Int()
		if err == nil && result != 1 {
			err = errors.New("resumable completion lease lost")
		}
	} else {
		record := aliasRecord{Version: dedupAliasVersion, BlobKey: session.Key, ContentType: session.Type, Size: session.Size}
		_, adopted, err = s.dedup.publishWithReceipt(ctx, lock, pending, logical, session.Alias, record, time.Duration(session.ExpirationSeconds)*time.Second, &receipt)
	}
	// A transparent Redis retry can report lost ownership after the first
	// execution committed. Never retry publication or charge Redis again.
	if err != nil {
		var confirmed bool
		adopted, confirmed = s.confirmResume(ctx, &completed, body, logical, pending)
		if !confirmed {
			return err
		}
	}
	if pending != nil {
		observeDedup(!adopted)
		// Never delete a candidate on an uncertain outcome. Pending GC retries
		// failures, including a crash immediately after a dedup hit.
		if !adopted {
			if _, err := s.s3.DeleteObjectWithContext(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key)}); err == nil {
				_ = s.dedup.abandonPending(ctx, pending)
			}
		}
	}
	// Redis already charged daily stats. Replays return the stored receipt without publishing.
	observeUpload("resumable", session.Size)
	*session = completed
	return nil
}
