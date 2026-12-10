// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"
)

type objectStore interface {
	verifyBucket(context.Context) error
	put(context.Context, string, io.Reader, int64) (string, error)
	get(context.Context, string, string) (io.ReadCloser, error)
}

type s3Store struct {
	client               *minio.Client
	bucket               string
	retention            time.Duration
	minimumReadRetention time.Duration
}

func newS3Store(directory string, profile configuration) (*s3Store, error) {
	endpoint, err := url.Parse(profile.S3Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		profile.S3Bucket == "" || profile.S3Region == "" {
		return nil, errors.New("backup profile requires an HTTPS S3 endpoint, region, and bucket")
	}
	accessKey, err := os.ReadFile(filepath.Join(directory, "s3-access-key"))
	if err != nil {
		return nil, fmt.Errorf("read backup access key: %w", err)
	}
	secretKey, err := os.ReadFile(filepath.Join(directory, "s3-secret-key"))
	if err != nil {
		return nil, fmt.Errorf("read backup secret key: %w", err)
	}
	access, secret := strings.TrimSpace(string(accessKey)), strings.TrimSpace(string(secretKey))
	if access == "" || secret == "" {
		return nil, errors.New("backup credentials are empty")
	}
	roots, err := trustRoots(filepath.Join(directory, "s3-ca.crt"))
	if err != nil {
		return nil, err
	}
	transport, err := minio.DefaultTransport(true)
	if err != nil {
		return nil, err
	}
	transport.TLSClientConfig.RootCAs = roots
	client, err := minio.New(endpoint.Host, &minio.Options{
		Creds: credentials.NewStaticV4(access, secret, ""), Secure: true,
		Region: profile.S3Region, BucketLookup: minio.BucketLookupPath,
		Transport: pinnedS3Transport{transport: transport, host: endpoint.Host},
	})
	if err != nil {
		return nil, errors.New("invalid S3 backup endpoint")
	}
	client.SetAppInfo("dspo-mlmd-maintenance", "")
	return &s3Store{client: client, bucket: profile.S3Bucket, retention: time.Duration(profile.RetentionSeconds) * time.Second}, nil
}

func (s *s3Store) verifyBucket(ctx context.Context) error {
	versioning, err := s.client.GetBucketVersioning(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("verify backup bucket versioning: %w", err)
	}
	if !versioning.Enabled() {
		return errors.New("backup bucket versioning is disabled")
	}
	lock, _, _, _, err := s.client.GetObjectLockConfig(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("verify backup bucket Object Lock: %w", err)
	}
	if lock != "Enabled" {
		return errors.New("backup bucket Object Lock is disabled")
	}
	return nil
}

func (s *s3Store) put(ctx context.Context, key string, reader io.Reader, size int64) (string, error) {
	opts := minio.PutObjectOptions{
		ContentType: "application/octet-stream", Mode: minio.Compliance,
		RetainUntilDate:      time.Now().UTC().Add(s.retention),
		ServerSideEncryption: encrypt.NewSSE(), PartSize: 32 * 1024 * 1024,
	}
	if size >= 0 {
		opts.DisableMultipart = true
		opts.SetMatchETagExcept("*")
	}
	info, err := s.client.PutObject(ctx, s.bucket, key, reader, size, opts)
	if err != nil {
		return "", fmt.Errorf("store immutable artifact: %w", err)
	}
	if info.VersionID == "" || info.VersionID == "null" {
		return "", errors.New("backup storage returned no immutable version")
	}
	return info.VersionID, nil
}

func (s *s3Store) get(ctx context.Context, key, version string) (io.ReadCloser, error) {
	mode, until, err := s.client.GetObjectRetention(ctx, s.bucket, key, version)
	if err != nil || mode == nil || *mode != minio.Compliance || until == nil || !until.After(time.Now().Add(s.minimumReadRetention)) {
		return nil, errors.New("could not verify artifact retention")
	}
	object, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{VersionID: version})
	if err != nil {
		return nil, err
	}
	info, err := object.Stat()
	if err != nil {
		object.Close()
		return nil, err
	}
	if info.Metadata.Get("X-Amz-Server-Side-Encryption") != "AES256" {
		object.Close()
		return nil, errors.New("backup storage did not verify artifact encryption")
	}
	return object, nil
}

// Refuse redirects before handing a request to the HTTP transport. A
// redirect response must be returned to the S3 client as an error.
type pinnedS3Transport struct {
	transport http.RoundTripper
	host      string
}

func (p pinnedS3Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != p.host || req.URL.Scheme != "https" {
		return nil, errors.New("S3 request left the approved HTTPS endpoint")
	}
	return p.transport.RoundTrip(req)
}
