package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	"github.com/felixge/httpsnoop"
	"github.com/gabriel-vasile/mimetype"
	"github.com/redis/go-redis/v9"
)

type configResponse struct {
	StatsEnabled           bool  `json:"statsEnabled"`
	StatsRefreshSeconds    int   `json:"statsRefreshSeconds"`
	MaxAgeForMultiDownload int64 `json:"maxAgeForMultiDownload"`
	MaxUploadSize          int64 `json:"maxUploadSize"`
	MaxAge                 int64 `json:"maxAge"`
	NeedPassword           bool  `json:"needPassword"`
	Resumable              bool  `json:"resumable"`
	ResumableThreshold     int64 `json:"resumableThreshold"`
	EnableDedup            bool  `json:"enableDedup"`
}

var (
	s3Client                *s3.S3
	uploader                *s3manager.Uploader
	bucketName              string
	maxUploadSize           int64
	maxAge                  int64
	maxAgeForMultiDownload  int64
	enableShortURL          bool
	allowLifetimeOverMaxAge bool
	password                string
	shortURLService         string
	port                    string
	disableCleanup          bool
	uploadRateLimit         int64
	uploadRateLimitWindow   int64
	trustProxyHeaders       bool
	uploadLimiter           *rateLimiter
	statsBackend            *redisStatsStore
	statsConfig             statsSettings
	statsRecorder           *asyncStatsRecorder
	enableDedup             bool
	dedupUploadEnabled      bool
	dedupSecret             string
	dedupCoordinator        *redisDedupCoordinator
	cleanupInterval         time.Duration
	cleanupBatchSize        int64
	cleanupWorkers          int
)

//go:embed public/*
var embeddedStaticFiles embed.FS

func init() {
	rand.Seed(time.Now().UnixNano())

	// 读取环境变量
	maxUploadSize = parseInt64(os.Getenv("MAX_UPLOAD_SIZE"), 5368709120)
	maxAge = parseInt64(os.Getenv("MAX_AGE"), 3600)
	maxAgeForMultiDownload = parseInt64(os.Getenv("MAX_AGE_FOR_MULTIDOWNLOAD"), 86400)
	enableShortURL = os.Getenv("ENABLE_SHORT_URL") == "true"
	allowLifetimeOverMaxAge = os.Getenv("ALLOW_LIFETIME_OVER_MAX_AGE") == "true"
	enableDedup = strings.EqualFold(os.Getenv("ENABLE_DEDUP"), "true")
	dedupSecret = strings.TrimSpace(os.Getenv("DEDUP_SECRET"))
	cleanupInterval = time.Duration(parseInt64(os.Getenv("CLEANUP_INTERVAL_SECONDS"), int64(defaultCleanupInterval/time.Second))) * time.Second
	cleanupBatchSize = parseInt64(os.Getenv("CLEANUP_BATCH_SIZE"), defaultCleanupBatchSize)
	cleanupWorkers = int(parseInt64(os.Getenv("CLEANUP_CONCURRENCY"), defaultCleanupWorkers))
	if cleanupInterval <= 0 {
		cleanupInterval = defaultCleanupInterval
	}
	if cleanupBatchSize <= 0 {
		cleanupBatchSize = defaultCleanupBatchSize
	}
	if cleanupWorkers <= 0 {
		cleanupWorkers = defaultCleanupWorkers
	}
	password = os.Getenv("PASSWORD")
	shortURLService = os.Getenv("SHORT_URL_SERVICE")
	if shortURLService == "" {
		shortURLService = "https://suosuo.de/short"
	}
	port = os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}

	if envNoCleanup := os.Getenv("NO_CLEANUP"); envNoCleanup != "" {
		disableCleanup = envNoCleanup == "1" || strings.EqualFold(envNoCleanup, "true")
	}

	// 上传限流配置（0 = 禁用）
	uploadRateLimit = parseInt64(os.Getenv("UPLOAD_RATE_LIMIT"), 10)
	uploadRateLimitWindow = parseInt64(os.Getenv("UPLOAD_RATE_LIMIT_WINDOW"), 60)
	// 裸跑无反代时应设为 false，防止伪造代理头绕过限流
	trustProxyHeaders = !strings.EqualFold(os.Getenv("TRUST_PROXY_HEADERS"), "false")
	if uploadRateLimit > 0 && uploadRateLimitWindow > 0 {
		uploadLimiter = newRateLimiter(int(uploadRateLimit), time.Duration(uploadRateLimitWindow)*time.Second)
	}

	redisURL := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if redisURL != "" {
		if err := validateRedisPrefixes(os.Getenv("STATS_REDIS_PREFIX"), os.Getenv("DEDUP_REDIS_PREFIX")); err != nil {
			log.Fatal(err)
		}
	}
	var redisClient redis.UniversalClient
	if redisURL != "" {
		coordinator, err := newRedisDedupCoordinatorFromURL(
			redisURL,
			os.Getenv("DEDUP_REDIS_PREFIX"),
			time.Duration(parseInt64(os.Getenv("DEDUP_LOCK_TTL_SECONDS"), int64(defaultDedupLockTTL/time.Second)))*time.Second,
			time.Duration(parseInt64(os.Getenv("DEDUP_LOCK_WAIT_SECONDS"), int64(defaultDedupLockWait/time.Second)))*time.Second,
			time.Duration(parseInt64(os.Getenv("DEDUP_BLOB_GRACE_SECONDS"), int64(defaultDedupBlobGrace/time.Second)))*time.Second,
		)
		if err == nil {
			pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = coordinator.client.Ping(pingCtx).Err()
			cancel()
			if err != nil {
				err = fmt.Errorf("PING Redis for deduplication: %w", err)
			}
		}
		if err != nil {
			if enableDedup {
				log.Fatalf("ENABLE_DEDUP=true requires valid, reachable Redis: %v", err)
			}
			log.Printf("Dedup cleanup coordination unavailable: %v", err)
		} else {
			dedupCoordinator = coordinator
			redisClient = coordinator.client
		}
	} else if enableDedup {
		log.Fatal("ENABLE_DEDUP=true requires REDIS_URL")
	} else {
		log.Printf("Dedup coordination disabled: REDIS_URL is empty")
	}
	var configErr error
	statsConfig, configErr = readStatsSettings()
	if configErr != nil {
		log.Fatal(configErr)
	}
	if redisURL == "" {
		if statsConfig.enabled && os.Getenv("STATS_ENABLED") != "" {
			log.Fatal("STATS_ENABLED=true requires REDIS_URL")
		}
		statsConfig.enabled = false
	}
	if statsConfig.enabled {
		if redisClient != nil {
			statsBackend = newRedisStatsStore(redisClient, os.Getenv("STATS_REDIS_PREFIX"))
		} else {
			statsBackend, configErr = newRedisStatsStoreFromURL(redisURL, os.Getenv("STATS_REDIS_PREFIX"))
			if configErr != nil {
				log.Fatal("Invalid REDIS_URL for statistics")
			}
		}
	}
	if enableDedup {
		if len([]byte(dedupSecret)) < 32 {
			log.Fatal("ENABLE_DEDUP=true requires DEDUP_SECRET with at least 32 bytes")
		}
		if dedupCoordinator == nil {
			log.Fatal("ENABLE_DEDUP=true requires reachable Redis coordination")
		}
		dedupUploadEnabled = true
	}

	log.Printf("BashUpload Go server initialized")
	log.Printf("Max upload size: %s", formatBytes(maxUploadSize))
	log.Printf("Max age: %ds", maxAge)
	if uploadLimiter != nil {
		log.Printf("Upload rate limit: %d requests per %ds per IP", uploadRateLimit, uploadRateLimitWindow)
	} else {
		log.Printf("Upload rate limit: disabled")
	}
	log.Printf("Expiration upload deduplication: %t", dedupUploadEnabled)
}

// Web, cleanup and reconcile must use the same bucket and addressing mode.
func storageConfig() (*aws.Config, string, error) {
	endpoint := strings.TrimSpace(os.Getenv("S3_ENDPOINT"))
	region := strings.TrimSpace(os.Getenv("S3_REGION"))
	if endpoint == "" {
		account := strings.TrimSpace(os.Getenv("R2_ACCOUNT_ID"))
		if account == "" || strings.ContainsAny(account, "/:@?#") {
			return nil, "", errors.New("set S3_ENDPOINT or a valid R2_ACCOUNT_ID")
		}
		endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", account)
		if region == "" {
			region = "auto"
		}
	} else if region == "" {
		region = "us-east-1"
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
		return nil, "", errors.New("invalid S3_ENDPOINT: use an HTTP(S) URL without credentials, query or fragment")
	}
	var pathStyle bool
	if raw := strings.TrimSpace(os.Getenv("S3_FORCE_PATH_STYLE")); raw != "" {
		pathStyle, err = strconv.ParseBool(raw)
		if err != nil {
			return nil, "", errors.New("S3_FORCE_PATH_STYLE must be true or false")
		}
	}
	bucket := strings.TrimSpace(os.Getenv("S3_BUCKET_NAME"))
	if bucket == "" {
		bucket = strings.TrimSpace(os.Getenv("R2_BUCKET_NAME"))
	}
	if bucket == "" {
		return nil, "", errors.New("set S3_BUCKET_NAME or R2_BUCKET_NAME")
	}
	id, secret, token := os.Getenv("S3_ACCESS_KEY_ID"), os.Getenv("S3_SECRET_ACCESS_KEY"), os.Getenv("S3_SESSION_TOKEN")
	// Never pair a partially configured S3 credential with a legacy R2 secret.
	if id == "" && secret == "" && token == "" {
		id, secret = os.Getenv("R2_ACCESS_KEY_ID"), os.Getenv("R2_SECRET_ACCESS_KEY")
	}
	if id == "" || secret == "" {
		return nil, "", errors.New("set both S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY (or both legacy R2 keys)")
	}
	return &aws.Config{
		Region:           aws.String(region),
		Endpoint:         aws.String(strings.TrimRight(endpoint, "/")),
		S3ForcePathStyle: aws.Bool(pathStyle),
		Credentials:      credentials.NewStaticCredentials(id, secret, token),
	}, bucket, nil
}

func main() {
	config, bucket, err := storageConfig()
	if err != nil {
		log.Fatal(err)
	}
	bucketName = bucket
	s3Client = s3.New(session.Must(session.NewSession(config)))
	uploader = s3manager.NewUploaderWithClient(s3Client)
	log.Printf("S3 bucket: %s, region: %s, path style: %t", bucketName, aws.StringValue(config.Region), aws.BoolValue(config.S3ForcePathStyle))

	object := statsObject{client: s3Client, bucket: bucketName, key: statsConfig.key}
	archiver := statsArchiver{store: statsBackend, object: object, cfg: statsConfig}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "cleanup":
			loop := len(os.Args) == 3 && os.Args[2] == "--loop"
			if len(os.Args) > 3 || (len(os.Args) == 3 && !loop) {
				log.Fatal("usage: bashupload cleanup [--loop]")
			}
			if loop {
				stopMetrics := startMetrics()
				defer stopMetrics()
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if statsConfig.enabled {
				if loop {
					go archiver.run(ctx)
				} else if err := archiver.once(ctx); err != nil {
					log.Fatal(err)
				}
			}
			if err := runCleanupService(ctx, loop); err != nil {
				log.Fatal(err)
			}
			return
		case "reconcile":
			os.Exit(runReconcileCommand(os.Args[2:]))
		}
	}

	stopMetrics := startMetrics()
	defer stopMetrics()
	if err := initResumable(); err != nil {
		log.Fatal(err)
	}

	if statsConfig.enabled {
		statsRecorder = newAsyncStatsRecorder(statsBackend, statsConfig.flush)
	}
	serverCtx, stopServer := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopServer()
	// 启动定时清理任务
	if disableCleanup {
		log.Printf("Scheduled cleanup disabled via NO_CLEANUP")
	} else {
		if statsConfig.enabled {
			go archiver.run(serverCtx)
		}
		go func() {
			select {
			case <-serverCtx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			_ = runCleanupService(serverCtx, true)
		}()
	}

	// 设置路由
	inflight := newInflightTracker()
	http.HandleFunc("/", trackInflight(inflight, handleRequest))
	http.HandleFunc("/api/config", handleConfig)
	http.Handle("/api/stats", &statsAPIHandler{object: object, cfg: statsConfig, now: time.Now})
	http.HandleFunc("/api/uploads", trackInflight(inflight, handleResumable))
	http.HandleFunc("/api/uploads/", trackInflight(inflight, handleResumable))
	http.HandleFunc("/short", trackInflight(inflight, handleShort))
	http.HandleFunc("/short/", trackInflight(inflight, handleShort))

	server := &http.Server{Addr: ":" + port, Handler: appMetrics.instrument(http.DefaultServeMux)}
	// shutdownDone closes only after in-flight handlers have finished and the
	// statistics recorder has been drained. main must not drain on its own:
	// ListenAndServe returns as soon as Shutdown closes the listener, so draining
	// there would race handlers that are still completing transfers.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-serverCtx.Done()
		gracefulShutdown(server, statsRecorder, inflight, httpShutdownTimeout, httpStragglerTimeout, statsDrainTimeout)
	}()

	log.Printf("Server starting on port %s", port)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("HTTP server failed: %v", err)
		// The listener never served traffic, so Shutdown returns at once and the
		// recorder is still drained before exit.
		stopServer()
		<-shutdownDone
		return
	}
	<-shutdownDone
}

// gracefulShutdown stops the HTTP server and waits for in-flight handlers before
// draining statistics. Draining in the other order would drop counters recorded
// by a transfer that completes during the shutdown window.
func gracefulShutdown(server *http.Server, recorder *asyncStatsRecorder, inflight *inflightTracker, shutdownTimeout, stragglerTimeout, drainTimeout time.Duration) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		// Shutdown gives up at the deadline while handlers may still be running.
		// They record transfers when they finish, so wait for them before
		// draining; otherwise their counters are dropped as "ignored after
		// shutdown". Abandoning them after stragglerTimeout is deliberate: a
		// stuck handler must not block process exit forever.
		log.Printf("HTTP server shutdown failed: %v; waiting up to %s for in-flight handlers", err, stragglerTimeout)
		if !inflight.wait(stragglerTimeout) {
			log.Printf("Statistics may omit %d transfer(s) still in flight at exit", inflight.count())
		}
	}
	if err := closeStatsRecorder(recorder, drainTimeout); err != nil {
		log.Printf("Statistics shutdown incomplete: %v", err)
	}
}

// inflightTracker counts request handlers so shutdown can wait for the ones that
// outlive Server.Shutdown's deadline.
type inflightTracker struct {
	mu     sync.Mutex
	cond   *sync.Cond
	active int
}

func newInflightTracker() *inflightTracker {
	tracker := &inflightTracker{}
	tracker.cond = sync.NewCond(&tracker.mu)
	return tracker
}

func (t *inflightTracker) begin() {
	t.mu.Lock()
	t.active++
	t.mu.Unlock()
}

func (t *inflightTracker) end() {
	t.mu.Lock()
	if t.active > 0 {
		t.active--
	}
	if t.active == 0 {
		t.cond.Broadcast()
	}
	t.mu.Unlock()
}

func (t *inflightTracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// wait blocks until every handler has returned or the timeout elapses, reporting
// whether the handlers finished in time.
func (t *inflightTracker) wait(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() {
		t.mu.Lock()
		t.cond.Broadcast()
		t.mu.Unlock()
	})
	defer timer.Stop()

	t.mu.Lock()
	defer t.mu.Unlock()
	for t.active > 0 && time.Now().Before(deadline) {
		t.cond.Wait()
	}
	return t.active == 0
}

func closeStatsRecorder(recorder *asyncStatsRecorder, timeout time.Duration) error {
	if recorder == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return recorder.Close(ctx)
}

func parseReconcileMode(args []string) (bool, int) {
	if len(args) != 1 || (args[0] != "--dry-run" && args[0] != "--apply") {
		return false, 2
	}
	return args[0] == "--apply", 0
}

func runReconcileCommand(args []string) int {
	apply, parseCode := parseReconcileMode(args)
	if parseCode != 0 {
		fmt.Fprintln(os.Stderr, "usage: bashupload reconcile [--dry-run | --apply]")
		return parseCode
	}
	if dedupCoordinator == nil {
		log.Print("reconcile requires REDIS_URL and a reachable Redis instance")
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var lock *dedupLock
	if apply {
		acquired, err := dedupCoordinator.acquireWait(ctx, cleanupGlobalLockName, reconcileLockWait)
		if err != nil {
			log.Printf("reconcile could not acquire the global cleanup lock: %v", err)
			return 1
		}
		lock = acquired
		defer lock.Release(context.Background())
	}

	blobs, err := listObjectKeys(ctx, "b/")
	if err != nil {
		log.Printf("reconcile failed to list blobs: %v", err)
		return 1
	}
	if apply && lock != nil && lock.Lost() {
		log.Print("reconcile aborted because the global cleanup lock was lost")
		return 1
	}

	report, err := reconcileDedupState(ctx, time.Now().UTC(), blobs, apply)
	if err != nil {
		log.Printf("reconcile failed: %v", err)
		return 1
	}

	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		log.Printf("reconcile report encode failed: %v", err)
		return 1
	}
	return 0
}

func setUploadCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "PUT, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Expiration-Seconds, X-Content-SHA256")
}

// trackInflight keeps shutdown aware of handlers that outlive Server.Shutdown's
// deadline, because those handlers still record transfer statistics on return.
func trackInflight(tracker *inflightTracker, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tracker.begin()
		defer tracker.end()
		handler(w, r)
	}
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	config := configResponse{
		StatsEnabled:           statsConfig.enabled,
		StatsRefreshSeconds:    int(statsConfig.refresh / time.Second),
		MaxAgeForMultiDownload: maxAgeForMultiDownload,
		MaxUploadSize:          maxUploadSize,
		MaxAge:                 maxAge,
		NeedPassword:           password != "",
		EnableDedup:            dedupUploadEnabled,
		Resumable:              resumable != nil,
		ResumableThreshold:     32 << 20,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	json.NewEncoder(w).Encode(config)
}

func handleShort(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setUploadCORS(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == "PUT" || r.Method == "POST" {
		handleUpload(w, r, true)
	} else {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func handleRequest(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	if r.Method == http.MethodOptions {
		setUploadCORS(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	switch r.Method {
	case "GET":
		if path == "/" {
			handleRoot(w, r)
		} else {
			// 静态文件或下载文件
			handleGetFile(w, r)
		}
	case "PUT", "POST":
		handleUpload(w, r, false)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	userAgent := r.Header.Get("User-Agent")
	if strings.Contains(strings.ToLower(userAgent), "curl") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, `bashupload.app - 一次性文件分享服务 | One-time File Sharing Service

使用方法 Usage:
  curl bashupload.app -T file.txt                    # 上传文件 / Upload file
  curl bashupload.app -d "text content"              # 上传文本 / Upload text (saved as .txt)
  curl bashupload.app/short -T file.txt              # 返回短链接 / Short URL
  curl -H "X-Expiration-Seconds: 3600" bashupload.app -T file.txt   # 设置有效期 / Set expiration time

特性 Features:
  • 文件只能下载一次 / Files can only be downloaded once (默认 default)
  • 可以设置有效期 / Can set expiration time for multiple downloads
  • 下载后自动删除 / Auto-delete after download or expiration
  • 保护隐私安全 / Privacy protection

有效期示例 Expiration Examples:
  • 3600 秒 (1小时) / 3600s (1 hour)
  • 7200 秒 (2小时) / 7200s (2 hours)
  • 86400 秒 (24小时) / 86400s (24 hours)
`)
	} else {
		http.Redirect(w, r, "/index.html", http.StatusFound)
	}
}

func handleGetFile(w http.ResponseWriter, r *http.Request) {
	fileName := strings.TrimPrefix(r.URL.Path, "/")

	// 静态文件处理
	staticFiles := []string{"index.html", "style.css", "upload.js", "resumable.js"}
	for _, sf := range staticFiles {
		if fileName == sf {
			serveStaticFile(w, r, fileName)
			return
		}
	}

	// 密码检查
	if password != "" && !checkPassword(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="Password Required"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if strings.HasPrefix(fileName, "a/") {
		downloadAlias(w, r, fileName)
		return
	}
	if isStatsObjectKey(fileName) || strings.HasPrefix(fileName, "b/") || strings.HasPrefix(fileName, "t/") {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	// 从 R2 下载文件
	downloadFile(w, r, fileName)
}

func serveStaticFile(w http.ResponseWriter, r *http.Request, fileName string) {
	filePath := "public/" + fileName
	data, err := embeddedStaticFiles.ReadFile(filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	mtype := mimetype.Lookup(fileName)
	if mtype != nil {
		w.Header().Set("Content-Type", mtype.String())
	}

	reader := bytes.NewReader(data)
	http.ServeContent(w, r, fileName, time.Now(), reader)
}

// Keep uploaded documents isolated from the site's IndexedDB upload tokens.
func setDownloadSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func downloadFile(w http.ResponseWriter, r *http.Request, fileName string) {
	if isStatsObjectKey(fileName) {
		http.NotFound(w, r)
		return
	}
	// 获取文件元数据
	headInput := &s3.HeadObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(fileName),
	}

	headOutput, err := s3Client.HeadObject(headInput)
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	// 检查是否是一次性下载
	isOneTime := true
	if headOutput.Metadata["Onetime"] != nil {
		isOneTime = *headOutput.Metadata["Onetime"] == "true"
	}

	// 检查过期时间
	applyResumableExpiration(headOutput)
	if headOutput.Metadata["Expirationtime"] != nil {
		expirationTime, err := time.Parse(time.RFC3339, *headOutput.Metadata["Expirationtime"])
		if err == nil {
			lastModified := time.Now()
			if headOutput.LastModified != nil {
				lastModified = *headOutput.LastModified
			}
			expirationTime = capExpirationTime(expirationTime, headOutput.Metadata, lastModified)
		}
		if err == nil && time.Now().After(expirationTime) {
			// 文件已过期，删除
			deleteInput := &s3.DeleteObjectInput{
				Bucket: aws.String(bucketName),
				Key:    aws.String(fileName),
			}
			s3Client.DeleteObject(deleteInput)
			log.Printf("[Expired Download] Deleted expired file: %s", fileName)
			http.Error(w, "File not found (expired)", http.StatusNotFound)
			return
		}
	}

	// 获取文件内容
	getInput := &s3.GetObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(fileName),
	}

	getOutput, err := s3Client.GetObject(getInput)
	if err != nil {
		http.Error(w, "Error downloading file", http.StatusInternalServerError)
		return
	}
	defer getOutput.Body.Close()

	// 设置响应头
	contentType := "application/octet-stream"
	if mtype := mimetype.Lookup(fileName); mtype != nil {
		contentType = mtype.String()
	} else if headOutput.ContentType != nil {
		contentType = *headOutput.ContentType
	}

	setDownloadSecurityHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	if isOneTime {
		w.Header().Set("X-One-Time-Download", "true")
	} else {
		w.Header().Set("X-Expiration-Download", "true")
		if headOutput.Metadata["Expirationtime"] != nil {
			w.Header().Set("X-Expiration-Time", *headOutput.Metadata["Expirationtime"])
		}
	}

	// 流式传输文件
	expectedBytes := int64(-1)
	if getOutput.ContentLength != nil {
		expectedBytes = *getOutput.ContentLength
	} else if headOutput.ContentLength != nil {
		expectedBytes = *headOutput.ContentLength
	}
	if downloadedBytes, copyErr := copyDownloadWithStats(w, getOutput.Body, expectedBytes, statsRecorder, time.Now); copyErr != nil {
		log.Printf("[Download] key=%s interrupted after %s: %v", fileName, formatBytes(downloadedBytes), copyErr)
	}

	// 一次性下载模式：异步删除文件
	if isOneTime {
		go func() {
			time.Sleep(100 * time.Millisecond)
			deleteInput := &s3.DeleteObjectInput{
				Bucket: aws.String(bucketName),
				Key:    aws.String(fileName),
			}
			_, err := s3Client.DeleteObject(deleteInput)
			if err != nil {
				log.Printf("[One-Time Download] Failed to delete file %s: %v", fileName, err)
			} else {
				log.Printf("[One-Time Download] Deleted file: %s", fileName)
			}
		}()
	}
}

func handleUpload(w http.ResponseWriter, r *http.Request, forceShortURL bool) {
	setUploadCORS(w)
	// 上传限流：单 IP 固定窗口计数
	if uploadLimiter != nil {
		clientIP := getClientIP(r)
		if allowed, retryAfter := uploadLimiter.Allow(clientIP); !allowed {
			log.Printf("[Rate Limit] Blocked upload from ip=%s", clientIP)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprintf(w, "Upload rate limit exceeded, please retry after %d seconds.\n上传过于频繁，请在 %d 秒后重试。\n", retryAfter, retryAfter)
			return
		}
	}

	// 密码检查
	if password != "" && !checkPassword(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	defer r.Body.Close()

	// 检查文件大小
	contentLength := r.ContentLength
	if contentLength > maxUploadSize {
		http.Error(w, fmt.Sprintf("Upload failed: file too large. Max size is %s.", formatBytes(maxUploadSize)), http.StatusRequestEntityTooLarge)
		return
	}
	// MaxBytesReader needs the original server writer to close oversized HTTP/1 requests.
	limitedBody := http.MaxBytesReader(httpsnoop.Unwrap(w), r.Body, maxUploadSize)
	declaredSHA := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-SHA256")))
	if declaredSHA != "" && !isValidSHA256Hex(declaredSHA) {
		http.Error(w, "Invalid X-Content-SHA256; expected 64 hexadecimal characters.", http.StatusBadRequest)
		return
	}

	// 获取过期时间
	expirationHeader := r.Header.Get("X-Expiration-Seconds")
	var expirationTime *time.Time
	var expirationSeconds int64
	hasExpiration := false
	expirationLimited := false

	if expirationHeader != "" {
		expSec, err := strconv.ParseInt(expirationHeader, 10, 64)
		if err == nil && expSec > 0 {
			hasExpiration = true
			expirationSeconds = expSec
			// 服务端强制限制有效期上限，防止绕过前端设置超长有效期
			if !allowLifetimeOverMaxAge && expirationSeconds > maxAgeForMultiDownload {
				expirationSeconds = maxAgeForMultiDownload
				expirationLimited = true
			}
			expTime := time.Now().Add(time.Duration(expirationSeconds) * time.Second)
			expirationTime = &expTime
		}
	}

	// 生成文件名
	randomID := generateRandomID()
	contentType := r.Header.Get("Content-Type")

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	var ext string
	// 如果是 POST 请求（curl -d），强制使用 .txt 扩展名和 text/plain content-type
	if r.Method == "POST" {
		contentType = "text/plain; charset=utf-8"
		ext = ".txt"
	} else {
		// PUT 请求：使用 mimetype 根据 Content-Type 获取扩展名
		baseContentType := sanitizeContentType(contentType)
		ext = determineExtension(baseContentType)
		if ext == "" {
			ext = determineExtension(contentType)
		}
		if ext == "" && baseContentType == "application/octet-stream" {
			ext = ".bin"
		}
		if baseContentType != "" {
			contentType = baseContentType
		}
	}

	fileName := randomID + ext
	for isStatsObjectKey(fileName) {
		fileName = generateRandomID() + ext
	}

	// 准备元数据
	metadata := map[string]*string{
		"Uploadtime": aws.String(time.Now().Format(time.RFC3339)),
	}

	if hasExpiration {
		metadata["Onetime"] = aws.String("false")
		metadata["Expirationtime"] = aws.String(expirationTime.Format(time.RFC3339))
		metadata["Expirationseconds"] = aws.String(strconv.FormatInt(expirationSeconds, 10))
	} else {
		metadata["Onetime"] = aws.String("true")
	}

	if dedupUploadEnabled && hasExpiration {
		handleDedupUpload(w, r, limitedBody, declaredSHA, contentType, metadata, expirationSeconds, expirationLimited, forceShortURL)
		return
	}

	// 上传到 R2 (使用流式上传，不需要将整个文件加载到内存)
	counter := &byteCounter{}
	var bodyReader io.Reader = io.TeeReader(limitedBody, counter)
	var declaredHasher hash.Hash
	if declaredSHA != "" {
		declaredHasher = sha256.New()
		bodyReader = io.TeeReader(limitedBody, io.MultiWriter(counter, declaredHasher))
	}

	uploadInput := &s3manager.UploadInput{
		Bucket:      aws.String(bucketName),
		Key:         aws.String(fileName),
		Body:        bodyReader,
		ContentType: aws.String(contentType),
		Metadata:    metadata,
	}

	_, err := uploader.Upload(uploadInput)
	if err != nil {
		if isRequestBodyTooLarge(err) {
			http.Error(w, fmt.Sprintf("Upload failed: file too large. Max size is %s.", formatBytes(maxUploadSize)), http.StatusRequestEntityTooLarge)
			return
		}

		log.Printf("Upload error: %v", err)
		http.Error(w, fmt.Sprintf("Upload failed: %v", err), http.StatusInternalServerError)
		return
	}
	if declaredHasher != nil && hex.EncodeToString(declaredHasher.Sum(nil)) != declaredSHA {
		deleteObject(fileName)
		http.Error(w, "SHA-256 mismatch; uploaded content does not match X-Content-SHA256.", http.StatusConflict)
		return
	}

	uploadedBytes := counter.Total()
	clientIP := getClientIP(r)
	log.Printf("[Upload] key=%s size=%s ip=%s oneTime=%t", fileName, formatBytes(uploadedBytes), clientIP, !hasExpiration)

	// 生成文件 URL
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	fileURL := fmt.Sprintf("%s://%s/%s", scheme, r.Host, fileName)

	// 生成短链接
	if forceShortURL || enableShortURL {
		shortURL, err := generateShortURL(fileURL)
		if err == nil && shortURL != "" {
			fileURL = shortURL
			log.Printf("Generated short URL: %s", fileURL)
		} else if err != nil {
			log.Printf("Failed to generate short URL: %v", err)
		}
	}

	// 生成响应文本
	var responseText string
	if hasExpiration {
		hours := expirationSeconds / 3600
		minutes := (expirationSeconds % 3600) / 60
		var expirationString string
		if hours > 0 {
			expirationString = fmt.Sprintf("%d小时", hours)
			if minutes > 0 {
				expirationString += fmt.Sprintf("%d分钟", minutes)
			}
		} else {
			expirationString = fmt.Sprintf("%d分钟", minutes)
		}
		responseText = fmt.Sprintf("\n\n%s\n\n🕐 注意：此文件将在 %s 后过期，期间可以多次下载。\n   Note: This file will expire after %s and can be downloaded multiple times.\n", fileURL, expirationString, expirationString)
		if expirationLimited {
			responseText += fmt.Sprintf("⚠️  请求的有效期超过服务器上限，已调整为 %s。\n   Requested expiration exceeded the server limit and was reduced to %s.\n", expirationString, expirationString)
		}
	} else {
		responseText = fmt.Sprintf("\n\n%s\n\n⚠️  注意：此文件只能下载一次，下载后将自动删除！\n   Note: This file can only be downloaded once!\n", fileURL)
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if hasExpiration {
		w.Header().Set("X-One-Time-Upload", "false")
	} else {
		w.Header().Set("X-One-Time-Upload", "true")
	}
	recordUploadTransfer(statsRecorder, uploadedBytes, time.Now())
	w.WriteHeader(http.StatusOK)

	fmt.Fprint(w, responseText)
}

func generateShortURL(longURL string) (string, error) {
	base64URL := base64.StdEncoding.EncodeToString([]byte(longURL))
	data := url.Values{}
	data.Set("longUrl", base64URL)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).PostForm(shortURLService, data)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("short URL service returned status %d", resp.StatusCode)
	}

	var result struct {
		Code     int    `json:"Code"`
		ShortURL string `json:"ShortUrl"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	if result.Code == 1 && result.ShortURL != "" {
		return result.ShortURL, nil
	}

	return "", fmt.Errorf("invalid response from short URL service")
}

func checkPassword(r *http.Request) bool {
	if password == "" {
		return true
	}

	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return false
	}

	if strings.HasPrefix(authHeader, "Basic ") {
		encoded := strings.TrimPrefix(authHeader, "Basic ")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return false
		}
		parts := strings.SplitN(string(decoded), ":", 2)
		if len(parts) == 2 {
			return parts[1] == password
		}
	}

	return authHeader == password
}

func generateRandomID() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	result := make([]byte, 6)
	for i := range result {
		result[i] = chars[rand.Intn(len(chars))]
	}
	return string(result)
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%dB", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	sizes := []string{"B", "KB", "MB", "GB", "TB"}
	return fmt.Sprintf("%.2f%s", float64(bytes)/float64(div), sizes[exp+1])
}

// capExpirationTime 按上传时间 + MAX_AGE_FOR_MULTIDOWNLOAD 强制封顶，
// 用于兜底处理限制调整前上传的超长有效期文件
func capExpirationTime(expireAt time.Time, metadata map[string]*string, lastModified time.Time) time.Time {
	if allowLifetimeOverMaxAge {
		return expireAt
	}
	uploadTime := lastModified
	if metadata["Uploadtime"] != nil {
		if t, err := time.Parse(time.RFC3339, *metadata["Uploadtime"]); err == nil {
			uploadTime = t
		}
	}
	capAt := uploadTime.Add(time.Duration(maxAgeForMultiDownload) * time.Second)
	if capAt.Before(expireAt) {
		return capAt
	}
	return expireAt
}

func parseInt64(s string, defaultValue int64) int64 {
	if s == "" {
		return defaultValue
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return defaultValue
	}
	return val
}

func sanitizeContentType(contentType string) string {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return ""
	}

	if mediaType, _, err := mime.ParseMediaType(ct); err == nil {
		return mediaType
	}

	if idx := strings.Index(ct, ";"); idx != -1 {
		return strings.TrimSpace(ct[:idx])
	}

	return ct
}

func determineExtension(contentType string) string {
	if contentType == "" {
		return ""
	}

	if exts, err := mime.ExtensionsByType(contentType); err == nil && len(exts) > 0 {
		return exts[0]
	}

	if m := mimetype.Lookup(contentType); m != nil {
		return m.Extension()
	}

	return ""
}

type byteCounter struct {
	total int64
}

func (c *byteCounter) Write(p []byte) (int, error) {
	c.total += int64(len(p))
	return len(p), nil
}

func (c *byteCounter) Total() int64 {
	return c.total
}

func isRequestBodyTooLarge(err error) bool {
	if err == nil {
		return false
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return true
	}

	if awsErr, ok := err.(awserr.Error); ok {
		return isRequestBodyTooLarge(awsErr.OrigErr())
	}

	return false
}

func getClientIP(r *http.Request) string {
	// X-Real-IP 由 nginx sidecar 以覆盖方式设置，比追加式的 X-Forwarded-For 更可信；
	// 无反代直接暴露时应设 TRUST_PROXY_HEADERS=false，仅使用连接地址
	if trustProxyHeaders {
		if realIP := r.Header.Get("X-Real-IP"); realIP != "" {
			return realIP
		}

		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if len(parts) > 0 {
				if ip := strings.TrimSpace(parts[0]); ip != "" {
					return ip
				}
			}
		}
	}

	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && ip != "" {
		return ip
	}

	return r.RemoteAddr
}

type rateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	entries map[string]*rateLimitEntry
}

type rateLimitEntry struct {
	count       int
	windowStart time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	rl := &rateLimiter{
		limit:   limit,
		window:  window,
		entries: make(map[string]*rateLimitEntry),
	}
	go rl.cleanupLoop()
	return rl
}

// Allow 报告该 IP 当前窗口内是否还可上传；拒绝时返回距窗口重置的秒数
func (rl *rateLimiter) Allow(ip string) (bool, int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	entry, ok := rl.entries[ip]
	if !ok || now.Sub(entry.windowStart) >= rl.window {
		rl.entries[ip] = &rateLimitEntry{count: 1, windowStart: now}
		return true, 0
	}

	if entry.count >= rl.limit {
		retryAfter := int((rl.window - now.Sub(entry.windowStart) + time.Second - 1) / time.Second)
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, retryAfter
	}

	entry.count++
	return true, 0
}

// 定期清理过期窗口条目，防止 map 无限增长
func (rl *rateLimiter) cleanupLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		now := time.Now()
		rl.mu.Lock()
		for ip, entry := range rl.entries {
			if now.Sub(entry.windowStart) >= rl.window {
				delete(rl.entries, ip)
			}
		}
		rl.mu.Unlock()
	}
}
