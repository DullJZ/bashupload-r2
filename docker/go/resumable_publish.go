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
	now := time.Now().UTC()
	completed := *session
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
	if pending == nil {
		result, err := finishResumeScript.Run(ctx, s.db, receipt.keys, receipt.args...).Int()
		if err != nil {
			return err
		}
		if result != 1 {
			return errors.New("resumable completion lease lost")
		}
	} else {
		record := aliasRecord{Version: dedupAliasVersion, BlobKey: session.Key, ContentType: session.Type, Size: session.Size}
		_, adopted, err := s.dedup.publishWithReceipt(ctx, lock, pending, logical, session.Alias, record, time.Duration(session.ExpirationSeconds)*time.Second, &receipt)
		if err != nil {
			return err
		}
		// Never delete a candidate on an uncertain outcome. Pending GC retries
		// failures, including a crash immediately after a dedup hit.
		if !adopted {
			if _, err := s.s3.DeleteObjectWithContext(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key)}); err == nil {
				_ = s.dedup.abandonPending(ctx, pending)
			}
		}
	}
	*session = completed
	return nil
}
