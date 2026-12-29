package main

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
)

func TestStorageConfig(t *testing.T) {
	for _, key := range []string{"S3_ENDPOINT", "S3_REGION", "S3_FORCE_PATH_STYLE", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY", "S3_SESSION_TOKEN", "S3_BUCKET_NAME"} {
		t.Setenv(key, "")
	}
	t.Setenv("R2_ACCOUNT_ID", "sample")
	t.Setenv("R2_ACCESS_KEY_ID", "legacy-id")
	t.Setenv("R2_SECRET_ACCESS_KEY", "legacy-secret")
	t.Setenv("R2_BUCKET_NAME", "legacy-bucket")

	t.Run("R2 defaults", func(t *testing.T) {
		cfg, bucket, err := storageConfig()
		if err != nil {
			t.Fatal(err)
		}
		cred, err := cfg.Credentials.Get()
		if err != nil || cred.AccessKeyID != "legacy-id" || bucket != "legacy-bucket" || aws.StringValue(cfg.Region) != "auto" || aws.BoolValue(cfg.S3ForcePathStyle) || aws.StringValue(cfg.Endpoint) != "https://sample.r2.cloudflarestorage.com" {
			t.Fatal("legacy R2 settings changed")
		}
	})
	t.Run("custom endpoint", func(t *testing.T) {
		t.Setenv("R2_ACCOUNT_ID", "")
		t.Setenv("S3_ENDPOINT", "http://storage:9000/")
		t.Setenv("S3_FORCE_PATH_STYLE", "true")
		t.Setenv("S3_ACCESS_KEY_ID", "custom-id")
		t.Setenv("S3_SECRET_ACCESS_KEY", "custom-secret")
		t.Setenv("S3_SESSION_TOKEN", "temporary")
		t.Setenv("S3_BUCKET_NAME", "custom-bucket")
		cfg, bucket, err := storageConfig()
		if err != nil {
			t.Fatal(err)
		}
		cred, err := cfg.Credentials.Get()
		if err != nil || cred.AccessKeyID != "custom-id" || cred.SecretAccessKey != "custom-secret" || cred.SessionToken != "temporary" || bucket != "custom-bucket" || aws.StringValue(cfg.Region) != "us-east-1" || !aws.BoolValue(cfg.S3ForcePathStyle) || aws.StringValue(cfg.Endpoint) != "http://storage:9000" {
			t.Fatal("S3 overrides not applied")
		}
	})
	for key, value := range map[string]string{
		"S3_FORCE_PATH_STYLE": "invalid", "S3_ACCESS_KEY_ID": "partial", "S3_SECRET_ACCESS_KEY": "partial", "S3_SESSION_TOKEN": "partial", "R2_ACCOUNT_ID": "", "R2_BUCKET_NAME": "",
	} {
		t.Run("invalid "+key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, _, err := storageConfig(); err == nil {
				t.Fatal("accepted invalid configuration")
			}
		})
	}
	for _, endpoint := range []string{"storage:9000", "ftp://storage", "https://:9000", "https://user:private@storage", "https://storage?token=private", "https://storage#private"} {
		t.Setenv("S3_ENDPOINT", endpoint)
		if _, _, err := storageConfig(); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid endpoint accepted or secret disclosed")
		}
	}
}
