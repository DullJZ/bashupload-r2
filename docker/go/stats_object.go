package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3iface"
)

const maxStatsObjectBytes = 4 << 20

var errStatsConflict = errors.New("stats object write conflict")

type statsObject struct {
	client      s3iface.S3API
	bucket, key string
}

func isStatsObjectKey(key string) bool {
	return strings.HasPrefix(key, "meta") && strings.HasSuffix(key, ".json") && !strings.Contains(key, "/")
}

// Only a single strong, quoted ETag may be used for replacement, never '*'.
func validStatsETag(tag string) bool {
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for _, c := range tag[1 : len(tag)-1] {
		if c <= ' ' || c == '"' || c == 127 {
			return false
		}
	}
	return true
}

func (s statsObject) load(ctx context.Context) ([]byte, string, error) {
	// R2 may weaken the ETag when compressing JSON. If-Match needs the original representation.
	out, err := s.client.GetObjectWithContext(ctx, &s3.GetObjectInput{
		Bucket: &s.bucket, Key: &s.key,
	}, request.WithSetRequestHeaders(map[string]string{"Accept-Encoding": "identity"}))
	if err != nil {
		var failure awserr.RequestFailure
		if errors.As(err, &failure) {
			if failure.StatusCode() == http.StatusNotFound {
				switch failure.Code() {
				case s3.ErrCodeNoSuchKey, "NotFound", "":
					return nil, "", nil
				}
			}
		} else {
			var apiErr awserr.Error
			if errors.As(err, &apiErr) && apiErr.Code() == s3.ErrCodeNoSuchKey {
				return nil, "", nil
			}
		}
		return nil, "", err
	}
	defer out.Body.Close()
	tag := aws.StringValue(out.ETag)
	if !validStatsETag(tag) {
		return nil, "", errors.New("missing or invalid stats object ETag")
	}
	data, err := io.ReadAll(io.LimitReader(out.Body, maxStatsObjectBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxStatsObjectBytes {
		return nil, "", errors.New("stats object exceeds 4 MiB")
	}
	return data, tag, nil
}

func (s statsObject) save(ctx context.Context, data []byte, etag string) error {
	if len(data) > maxStatsObjectBytes {
		return errors.New("stats object exceeds 4 MiB")
	}
	header, value := "If-None-Match", "*"
	if etag != "" {
		if !validStatsETag(etag) {
			return errors.New("invalid stats object ETag")
		}
		header, value = "If-Match", etag
	}
	_, err := s.client.PutObjectWithContext(ctx, &s3.PutObjectInput{
		Bucket: &s.bucket, Key: &s.key, Body: bytes.NewReader(data), ContentType: aws.String("application/json"),
	}, request.WithSetRequestHeaders(map[string]string{header: value}))
	var failure awserr.RequestFailure
	if errors.As(err, &failure) && (failure.StatusCode() == http.StatusPreconditionFailed || failure.StatusCode() == http.StatusConflict) {
		return fmt.Errorf("%w: %w", errStatsConflict, err)
	}
	return err
}

func (s statsObject) verifyConditions(ctx context.Context) (err error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	// Use the bucket's default private ACL; R2 does not support ACL headers.
	s.key = fmt.Sprintf("meta-probe-%x.json", nonce)
	if err := s.save(ctx, []byte(`{}`), ""); err != nil {
		return fmt.Errorf("create stats probe: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, deleteErr := s.client.DeleteObjectWithContext(cleanup, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &s.key}); deleteErr != nil {
			err = errors.Join(err, fmt.Errorf("delete stats probe %s: %w", s.key, deleteErr))
		}
	}()
	for _, tag := range []string{"", fmt.Sprintf(`"%x"`, nonce)} {
		if putErr := s.save(ctx, []byte(`false`), tag); putErr == nil {
			return fmt.Errorf("storage ignored stats write condition (ETag %q)", tag)
		} else if !errors.Is(putErr, errStatsConflict) {
			return putErr
		}
	}
	data, tag, err := s.load(ctx)
	if err != nil {
		return err
	}
	if string(data) != `{}` {
		return errors.New("stats probe missing or changed after rejected writes")
	}
	return s.save(ctx, []byte(`true`), tag)
}
