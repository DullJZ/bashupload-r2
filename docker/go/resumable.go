package main

import (
	"bytes"
	"context"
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
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3iface"
	"github.com/redis/go-redis/v9"
)

const resumePartSize int64 = 8 * 1024 * 1024
const resumeTTL = 24 * time.Hour

var resumePrefix = normalizeRedisPrefix(os.Getenv("RESUMABLE_REDIS_PREFIX"), "bashupload:resumable") + ":"

var resumeHex = regexp.MustCompile(`^[a-f0-9]{64}$`)
var resumePath = regexp.MustCompile(`^/api/uploads/([a-f0-9]{64})(?:/(complete|parts/([1-9][0-9]*)))?$`)
var resumable *resumeServer

type resumePart struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	ETag   string `json:"etag,omitempty"`
}
type resumeSession struct {
	Fingerprint       string             `json:"fingerprint"`
	ID                string             `json:"id"`
	Alias             string             `json:"alias,omitempty"`
	Key               string             `json:"key"`
	UploadID          string             `json:"uploadId"`
	Size              int64              `json:"size"`
	Type              string             `json:"type"`
	ExpirationSeconds int64              `json:"expirationSeconds"`
	Short             bool               `json:"short"`
	CommitID          string             `json:"commitId,omitempty"`
	State             string             `json:"state"`
	Parts             map[int]resumePart `json:"parts"`
	ExpiresAt         int64              `json:"expiresAt"`
	URL               string             `json:"url"`
}
type resumeServer struct {
	db    redis.UniversalClient
	stats *redisStatsStore
	dedup *redisDedupCoordinator
	s3    s3iface.S3API
	slots chan struct{}
}
type resumeError struct {
	status  int
	message string
}

func (e *resumeError) Error() string              { return e.message }
func resumeFail(status int, message string) error { return &resumeError{status, message} }

func initResumable() error {
	if !strings.EqualFold(os.Getenv("ENABLE_RESUMABLE"), "true") {
		return nil
	}
	if dedupCoordinator == nil {
		return errors.New("ENABLE_RESUMABLE=true requires reachable REDIS_URL")
	}
	stats := statsBackend
	statsPrefix := normalizeRedisPrefix(os.Getenv("STATS_REDIS_PREFIX"), defaultStatsRedisPrefix)
	for _, prefix := range []string{statsPrefix, dedupCoordinator.prefix} {
		if strings.HasPrefix(resumePrefix, prefix+":") || strings.HasPrefix(prefix+":", resumePrefix) {
			return fmt.Errorf("RESUMABLE_REDIS_PREFIX overlaps Redis prefix %q", prefix)
		}
	}
	resumable = &resumeServer{db: dedupCoordinator.client, stats: stats, dedup: dedupCoordinator, s3: s3Client, slots: make(chan struct{}, 4)}
	// Session cleanup remains active when NO_CLEANUP disables published-file cleanup.
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			resumable.cleanup()
		}
	}()
	return nil
}
func resumeJSON(w http.ResponseWriter, status int, value interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
func resumeRead(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, resumeFail(413, "Request too large / 请求过大")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, resumeFail(413, "Request too large / 请求过大")
	}
	return body, nil
}
func resumeHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
func resumeRandom() (string, error) {
	b := make([]byte, 32)
	_, err := cryptorand.Read(b)
	return hex.EncodeToString(b), err
}

func handleResumable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Upload-Token, X-Part-SHA256")
	if r.Method == "OPTIONS" {
		w.WriteHeader(204)
		return
	}
	if resumable == nil {
		resumeJSON(w, 503, map[string]string{"error": "Resumable uploads unavailable / 续传未启用"})
		return
	}
	if password != "" && !checkPassword(r) {
		resumeJSON(w, 401, map[string]string{"error": "Unauthorized / 密码错误"})
		return
	}
	controller := http.NewResponseController(w)
	controller.SetReadDeadline(time.Now().Add(time.Minute))
	defer controller.SetReadDeadline(time.Time{})
	result, err := resumable.handle(r)
	if err != nil {
		status, message := 503, "Storage unavailable, retry / 存储暂不可用，请重试"
		var apiError *resumeError
		if errors.As(err, &apiError) {
			status, message = apiError.status, apiError.message
		} else {
			log.Printf("Resumable operation failed: %v", err)
		}
		resumeJSON(w, status, map[string]string{"error": message})
		return
	}
	resumeJSON(w, 200, result)
}

// Every replica uses the same lock. Fenced saves reject an expired owner.
// Request deadlines are shorter than the lease. Persist immutable part hashes
// before S3 writes so an ambiguous write can only be retried with identical data.
const resumeSaveScript = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[2], ARGV[2])
redis.call('ZADD', KEYS[3], ARGV[3], ARGV[4])
return 1`
const resumeUnlockScript = `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0`

type resumeLease struct {
	server    *resumeServer
	id, token string
}

func (s *resumeServer) lock(ctx context.Context, id string) (*resumeLease, error) {
	token, err := resumeRandom()
	if err != nil {
		return nil, err
	}
	ttl := 2 * time.Minute
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > ttl {
		ttl = time.Until(deadline) + time.Minute
	}
	ok, err := s.db.SetNX(ctx, resumePrefix+id+":lock", token, ttl).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, resumeFail(423, "Upload busy, retry / 上传处理中，请重试")
	}
	return &resumeLease{s, id, token}, nil
}
func (l *resumeLease) release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l.server.db.Eval(ctx, resumeUnlockScript, []string{resumePrefix + l.id + ":lock"}, l.token)
}
func (l *resumeLease) save(ctx context.Context, session *resumeSession) error {
	body, err := json.Marshal(session)
	if err != nil {
		return err
	}
	result, err := l.server.db.Eval(ctx, resumeSaveScript,
		[]string{resumePrefix + l.id + ":lock", resumePrefix + l.id, resumePrefix + "expiry"}, l.token, body, session.ExpiresAt, l.id).Int()
	if err != nil {
		return err
	}
	if result != 1 {
		return errors.New("upload lease lost")
	}
	return nil
}
func (s *resumeServer) load(ctx context.Context, id string) (*resumeSession, error) {
	raw, err := s.db.Get(ctx, resumePrefix+id).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var session resumeSession
	if err := json.Unmarshal(raw, &session); err != nil {
		return nil, err
	}
	return &session, nil
}
func resumePublic(session *resumeSession) map[string]interface{} {
	parts := make([]map[string]interface{}, 0, len(session.Parts))
	for number, part := range session.Parts {
		if part.ETag != "" {
			parts = append(parts, map[string]interface{}{"number": number, "sha256": part.SHA256, "size": part.Size})
		}
	}
	result := map[string]interface{}{"id": session.ID, "size": session.Size, "partSize": resumePartSize, "parts": parts, "state": session.State, "expiresAt": session.ExpiresAt, "expirationSeconds": session.ExpirationSeconds}
	if session.State == "completed" {
		result["url"] = session.URL
	}
	return result
}

func (s *resumeServer) handle(r *http.Request) (interface{}, error) {
	defer r.Body.Close()
	token := r.Header.Get("X-Upload-Token")
	if !resumeHex.MatchString(token) {
		return nil, resumeFail(401, "Invalid upload token / 上传令牌无效")
	}
	id := resumeHash([]byte(token))
	creating := r.URL.Path == "/api/uploads" && r.Method == "POST"
	match := resumePath.FindStringSubmatch(r.URL.Path)
	if !creating && (match == nil || id != match[1]) {
		return nil, resumeFail(404, "Upload session not found / 上传会话不存在")
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return nil, resumeFail(503, "Upload capacity busy / 上传繁忙，请重试")
	}
	timeout := time.Minute
	if !creating && (match[2] == "complete" || r.Method == "GET") {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	lease, err := s.lock(ctx, id)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	session, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if session != nil && time.Now().UnixMilli() >= session.ExpiresAt {
		return nil, resumeFail(410, "Upload session expired / 上传会话已过期")
	}
	if creating {
		if session == nil {
			if uploadLimiter != nil {
				if ok, _ := uploadLimiter.Allow(getClientIP(r)); !ok {
					return nil, resumeFail(429, "Too many uploads / 上传过于频繁")
				}
			}
			body, err := resumeRead(r, 4096)
			if err != nil {
				return nil, err
			}
			var input struct {
				Fingerprint       string `json:"fingerprint"`
				Name              string `json:"name"`
				Size              int64  `json:"size"`
				Type              string `json:"type"`
				ExpirationSeconds int64  `json:"expirationSeconds"`
				Short             bool   `json:"short"`
			}
			if err := json.Unmarshal(body, &input); err != nil {
				return nil, resumeFail(400, "Invalid JSON / 请求格式无效")
			}
			if !resumeHex.MatchString(input.Fingerprint) {
				return nil, resumeFail(400, "Invalid file fingerprint / 文件指纹无效")
			}
			if input.Size <= 0 || input.Size > maxUploadSize || (input.Size+resumePartSize-1)/resumePartSize > 10000 {
				return nil, resumeFail(413, "Invalid file size / 文件大小无效")
			}
			if len(input.Name) > 1024 || input.ExpirationSeconds < 0 || input.ExpirationSeconds > 315360000 {
				return nil, resumeFail(400, "Invalid upload options / 上传选项无效")
			}
			if !allowLifetimeOverMaxAge && input.ExpirationSeconds > maxAgeForMultiDownload {
				input.ExpirationSeconds = maxAgeForMultiDownload
			}
			contentType := sanitizeContentType(input.Type)
			if _, _, err := mime.ParseMediaType(contentType); err != nil {
				contentType = "application/octet-stream"
			}
			ext := determineExtension(contentType)
			if ext == "" {
				ext = ".bin"
			}
			key, err := resumeRandom()
			if err != nil {
				return nil, err
			}
			key += ext
			publicKey := key
			var alias string
			if dedupUploadEnabled && input.ExpirationSeconds > 0 {
				key, err = physicalBlobKey()
				if err != nil {
					return nil, err
				}
				alias, err = aliasKey()
				if err != nil {
					return nil, err
				}
				publicKey = alias
			}
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			if trustProxyHeaders && r.Header.Get("X-Forwarded-Proto") == "https" {
				scheme = "https"
			}
			session = &resumeSession{
				ID:                id,
				Fingerprint:       input.Fingerprint,
				Key:               key,
				Alias:             alias,
				Size:              input.Size,
				Type:              contentType,
				ExpirationSeconds: input.ExpirationSeconds,
				Short:             input.Short || enableShortURL,
				State:             "initializing",
				Parts:             map[int]resumePart{},
				ExpiresAt:         time.Now().Add(resumeTTL).UnixMilli(),
				URL:               scheme + "://" + r.Host + "/" + publicKey,
			}
			if err := lease.save(ctx, session); err != nil {
				return nil, err
			}
		}
		if session.State == "initializing" {
			oneTime := "true"
			if session.ExpirationSeconds > 0 {
				oneTime = "false"
			}
			output, err := s.s3.CreateMultipartUploadWithContext(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key), ContentType: aws.String(session.Type), Metadata: map[string]*string{"Resumable": aws.String("true"), "Onetime": aws.String(oneTime), "Expirationseconds": aws.String(strconv.FormatInt(session.ExpirationSeconds, 10))}})
			if err != nil {
				return nil, err
			}
			session.UploadID = aws.StringValue(output.UploadId)
			session.State = "uploading"
			if err := lease.save(ctx, session); err != nil {
				return nil, err
			}
		}
		return resumePublic(session), nil
	}
	if session == nil {
		return nil, resumeFail(404, "Upload session not found / 上传会话不存在")
	}
	action := match[2]
	if r.Method == "GET" && action == "" {
		if session.State == "completing" {
			if err := s.complete(ctx, lease, session); err != nil {
				return nil, err
			}
		}
		return resumePublic(session), nil
	}
	if r.Method == "DELETE" && action == "" {
		if session.State == "completed" || session.State == "completing" {
			return nil, resumeFail(409, "Upload already finalizing / 上传已进入完成阶段")
		}
		if err := s.abort(ctx, lease, session); err != nil {
			return nil, err
		}
		return resumePublic(session), nil
	}
	if r.Method == "PUT" && match[3] != "" {
		if session.State != "uploading" {
			return nil, resumeFail(409, "Upload is not active / 上传会话不可写")
		}
		number, err := strconv.Atoi(match[3])
		if err != nil || number < 1 || int64(number) > (session.Size+resumePartSize-1)/resumePartSize {
			return nil, resumeFail(400, "Invalid part number / 分片编号无效")
		}
		expected := session.Size - int64(number-1)*resumePartSize
		if expected > resumePartSize {
			expected = resumePartSize
		}
		hash := r.Header.Get("X-Part-SHA256")
		if !resumeHex.MatchString(hash) {
			return nil, resumeFail(400, "Invalid SHA-256 / 校验值无效")
		}
		body, err := resumeRead(r, expected)
		if err != nil {
			return nil, err
		}
		if int64(len(body)) != expected || resumeHash(body) != hash {
			return nil, resumeFail(400, "Part checksum or length mismatch / 分片校验失败")
		}
		previous, exists := session.Parts[number]
		if exists && previous.SHA256 != hash {
			return nil, resumeFail(409, "File differs from original upload / 文件与原上传内容不同")
		}
		if previous.ETag == "" {
			session.Parts[number] = resumePart{SHA256: hash, Size: expected}
			session.ExpiresAt = time.Now().Add(resumeTTL).UnixMilli()
			if err := lease.save(ctx, session); err != nil {
				return nil, err
			}
			output, err := s.s3.UploadPartWithContext(ctx, &s3.UploadPartInput{
				Bucket:        aws.String(bucketName),
				Key:           aws.String(session.Key),
				UploadId:      aws.String(session.UploadID),
				PartNumber:    aws.Int64(int64(number)),
				ContentLength: aws.Int64(expected),
				Body:          bytes.NewReader(body),
			})
			if err != nil {
				if resumeMissing(err) {
					return nil, s.unavailable(ctx, lease, session)
				}
				return nil, err
			}
			session.Parts[number] = resumePart{SHA256: hash, Size: expected, ETag: aws.StringValue(output.ETag)}
		}
		session.ExpiresAt = time.Now().Add(resumeTTL).UnixMilli()
		if err := lease.save(ctx, session); err != nil {
			return nil, err
		}
		return resumePublic(session), nil
	}
	if r.Method == "POST" && action == "complete" {
		if err := s.complete(ctx, lease, session); err != nil {
			return nil, err
		}
		return resumePublic(session), nil
	}
	return nil, resumeFail(405, "Method not allowed / 方法不支持")
}

func resumeMissing(err error) bool {
	var e awserr.Error
	return errors.As(err, &e) && (e.Code() == "NotFound" || e.Code() == "NoSuchKey" || e.Code() == "NoSuchUpload")
}
func (s *resumeServer) complete(ctx context.Context, lease *resumeLease, session *resumeSession) error {
	if session.State == "completed" {
		return nil
	}
	if session.State != "uploading" && session.State != "completing" {
		return resumeFail(409, "Upload is not active / 上传会话不可写")
	}
	parts := make([]*s3.CompletedPart, 0, len(session.Parts))
	for number := 1; int64(number) <= (session.Size+resumePartSize-1)/resumePartSize; number++ {
		part := session.Parts[number]
		if part.ETag == "" {
			return resumeFail(409, "Missing parts / 分片尚未传齐")
		}
		parts = append(parts, &s3.CompletedPart{PartNumber: aws.Int64(int64(number)), ETag: aws.String(part.ETag)})
	}
	var hashes strings.Builder
	for number := 1; number <= len(parts); number++ {
		hashes.WriteString(session.Parts[number].SHA256)
	}
	if resumeHash([]byte(hashes.String())) != session.Fingerprint {
		return resumeFail(409, "File fingerprint mismatch / 文件指纹不匹配")
	}
	session.State = "completing"
	if err := lease.save(ctx, session); err != nil {
		return err
	}
	var pending *pendingBlobLease
	if session.Alias != "" {
		if !dedupUploadEnabled || s.dedup == nil || !isValidAliasKey(session.Alias) || !isValidPhysicalBlobKey(session.Key) {
			return errors.New("invalid resumable dedup session")
		}
		var err error
		pending, err = s.dedup.reservePendingFor(ctx, session.Key, resumeTTL)
		if err != nil {
			return err
		}
		defer pending.Release(context.Background())
	}
	head, err := s.s3.HeadObjectWithContext(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key)})
	if err != nil && !resumeMissing(err) {
		return err
	}
	if resumeMissing(err) {
		_, err = s.s3.CompleteMultipartUploadWithContext(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key), UploadId: aws.String(session.UploadID), MultipartUpload: &s3.CompletedMultipartUpload{Parts: parts}})
		if err != nil {
			if !resumeMissing(err) {
				return err
			}
			head, err = s.s3.HeadObjectWithContext(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key)})
			if resumeMissing(err) {
				return s.unavailable(ctx, lease, session)
			}
			if err != nil {
				return err
			}
			if aws.Int64Value(head.ContentLength) != session.Size {
				return resumeFail(409, "Completed size mismatch / 合并后的大小不匹配")
			}
		}
	} else if aws.Int64Value(head.ContentLength) != session.Size {
		return resumeFail(409, "Completed size mismatch / 合并后的大小不匹配")
	}
	if err := s.publish(ctx, lease, session, pending); err != nil {
		return err
	}
	if session.Short {
		if short, err := generateShortURL(session.URL); err == nil && (strings.HasPrefix(short, "https://") || strings.HasPrefix(short, "http://")) {
			session.URL = short
			return lease.save(ctx, session)
		}
	}
	return nil
}
func (s *resumeServer) unavailable(ctx context.Context, lease *resumeLease, session *resumeSession) error {
	session.State = "cancelled"
	session.ExpiresAt = time.Now().Add(resumeTTL).UnixMilli()
	if err := lease.save(ctx, session); err != nil {
		return err
	}
	return resumeFail(410, "Stored upload expired, start again / 存储中的上传已失效，请重新上传")
}

func (s *resumeServer) abort(ctx context.Context, lease *resumeLease, session *resumeSession) error {
	if session.State == "cancelled" {
		return nil
	}
	session.State = "aborting"
	if err := lease.save(ctx, session); err != nil {
		return err
	}
	if session.UploadID != "" {
		_, err := s.s3.AbortMultipartUploadWithContext(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(session.Key), UploadId: aws.String(session.UploadID)})
		if err != nil && !resumeMissing(err) {
			return err
		}
	}
	session.State = "cancelled"
	session.ExpiresAt = time.Now().Add(resumeTTL).UnixMilli()
	return lease.save(ctx, session)
}
func (s *resumeServer) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	ids, err := s.db.ZRangeByScore(ctx, resumePrefix+"expiry", &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(time.Now().UnixMilli(), 10), Count: 100}).Result()
	if err != nil {
		log.Printf("Resumable cleanup: %v", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if err := s.cleanupOne(ctx, id); err != nil {
			log.Printf("Resumable cleanup: %v", err)
			// Move failed jobs behind other due sessions without shortening a renewed session.
			retryCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			if retryErr := s.db.ZAddArgs(retryCtx, resumePrefix+"expiry", redis.ZAddArgs{XX: true, GT: true, Members: []redis.Z{{Score: float64(time.Now().Add(2 * time.Minute).UnixMilli()), Member: id}}}).Err(); retryErr != nil {
				log.Printf("Resumable cleanup backoff: %v", retryErr)
			}
			stop()
		}
	}
}
func (s *resumeServer) cleanupOne(ctx context.Context, id string) error {
	lease, err := s.lock(ctx, id)
	if err != nil {
		return err
	}
	defer lease.release()
	session, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	if session != nil {
		if session.ExpiresAt > time.Now().UnixMilli() {
			return nil
		}
		if session.State == "completing" {
			return s.complete(ctx, lease, session)
		}
		if session.State != "completed" && session.State != "cancelled" {
			if err := s.abort(ctx, lease, session); err != nil {
				return err
			}
		}
	}
	_, err = s.db.Eval(ctx, `if redis.call('GET',KEYS[1]) ~= ARGV[1] then return 0 end redis.call('DEL',KEYS[2]) redis.call('ZREM',KEYS[3],ARGV[2]) return 1`, []string{resumePrefix + id + ":lock", resumePrefix + id, resumePrefix + "expiry"}, lease.token, id).Result()
	return err
}

// Multipart metadata is fixed at initialization. LastModified is assigned at
// completion, so it starts the requested download lifetime.
func applyResumableExpiration(head *s3.HeadObjectOutput) {
	if aws.StringValue(head.Metadata["Resumable"]) != "true" || head.LastModified == nil {
		return
	}
	seconds, err := strconv.ParseInt(aws.StringValue(head.Metadata["Expirationseconds"]), 10, 64)
	if err == nil && seconds > 0 {
		head.Metadata["Expirationtime"] = aws.String(head.LastModified.Add(time.Duration(seconds) * time.Second).Format(time.RFC3339))
	}
}
