package objstore

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Settings holds S3-compatible object storage configuration that can be stored
// in PostgreSQL (and included in config backups) or loaded from config/env.
type Settings struct {
	Endpoint       string `json:"endpoint"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix"`
	AccessKey      string `json:"access_key"`
	SecretKey      string `json:"secret_key"`
	PathStyle      bool   `json:"path_style"`
	CreateBucket   bool   `json:"create_bucket"`
	IndexBodyBytes int    `json:"index_body_bytes"`
}

func (s Settings) Normalize() Settings {
	s.Endpoint = strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	s.Region = strings.TrimSpace(s.Region)
	if s.Endpoint != "" && s.Region == "" {
		s.Region = "us-east-1"
	}
	s.Bucket = strings.Trim(strings.TrimSpace(s.Bucket), "/")
	s.Prefix = strings.Trim(strings.TrimSpace(s.Prefix), "/")
	s.AccessKey = strings.TrimSpace(s.AccessKey)
	s.SecretKey = strings.TrimSpace(s.SecretKey)
	if s.IndexBodyBytes < 0 {
		s.IndexBodyBytes = 0
	}
	return s
}

// Configured reports whether object storage is enabled.
func (s Settings) Configured() bool {
	return strings.TrimSpace(s.Endpoint) != "" && strings.TrimSpace(s.Bucket) != ""
}

// Validate checks that either object storage is completely disabled (empty
// endpoint and bucket) or all required fields are valid.
func (s Settings) Validate() error {
	s = s.Normalize()
	if s.Endpoint == "" && s.Bucket == "" {
		return nil
	}
	if s.Endpoint == "" {
		return errors.New("object storage endpoint is required")
	}
	ep := s.Endpoint
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid object storage endpoint %q", s.Endpoint)
	}
	if s.Bucket == "" {
		return errors.New("object storage bucket is required")
	}
	if s.AccessKey == "" || s.SecretKey == "" {
		return errors.New("object storage access_key and secret_key are required")
	}
	return nil
}

// Client builds an S3Client from s. Returns nil, nil when s is not configured.
func (s Settings) Client() (*S3Client, error) {
	s = s.Normalize()
	if !s.Configured() {
		return nil, nil
	}
	return NewS3(Config{
		Endpoint:     s.Endpoint,
		Region:       s.Region,
		Bucket:       s.Bucket,
		Prefix:       s.Prefix,
		AccessKey:    s.AccessKey,
		SecretKey:    s.SecretKey,
		PathStyle:    s.PathStyle,
		CreateBucket: s.CreateBucket,
	})
}
