package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const remoteErrorUploadTimeout = 30 * time.Second

type remoteJobOutput struct {
	client    *s3.Client
	bucket    string
	reportKey string
	errorKey  string
}

// Generate a timestamped name only when no explicit report name is supplied.
func newRemoteJobOutput(ctx context.Context, options jobOptions) (*remoteJobOutput, error) {
	// Preserve literal '+' in credentials, as TiDB's ParseRawURL does.
	u, err := url.Parse(strings.ReplaceAll(options.remoteDir, "+", "%2B"))
	if err != nil {
		return nil, errors.New("invalid remote output URI")
	}
	if u.Scheme != "s3" || u.Host == "" || u.User != nil || u.Fragment != "" || u.Port() != "" {
		return nil, errors.New("remote output URI must be s3://bucket/prefix")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("invalid remote output URI query parameters")
	}
	// Accept TiDB's hyphenated and underscore spellings of S3 options.
	params := make(map[string]string, len(query))
	for key, values := range query {
		key = strings.ReplaceAll(strings.ToLower(key), "_", "-")
		if _, exists := params[key]; exists || len(values) != 1 {
			return nil, errors.New("duplicate remote output URI parameter")
		}
		switch key {
		case "region", "endpoint", "access-key", "secret-access-key", "session-token", "force-path-style", "profile", "provider":
			params[key] = values[0]
		default:
			return nil, errors.New("unsupported remote output URI parameter")
		}
	}
	endpoint := params["endpoint"]
	if endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, errors.New("invalid S3 endpoint URL")
		}
	}
	if provider := params["provider"]; provider != "" && provider != "aws" {
		return nil, errors.New("remote S3 provider must be aws or omitted for an S3-compatible endpoint")
	}
	pathStyle := endpoint != "" && params["provider"] != "aws"
	if value, ok := params["force-path-style"]; ok {
		pathStyle, err = strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("force-path-style must be a boolean")
		}
	}
	var configOptions []func(*config.LoadOptions) error
	if region := params["region"]; region != "" {
		configOptions = append(configOptions, config.WithRegion(region))
	}
	if profile := params["profile"]; profile != "" {
		configOptions = append(configOptions, config.WithSharedConfigProfile(profile))
	}
	accessKey, secretKey, token := params["access-key"], params["secret-access-key"], params["session-token"]
	if accessKey != "" || secretKey != "" || token != "" {
		if accessKey == "" || secretKey == "" {
			return nil, errors.New("access-key and secret-access-key must be supplied together")
		}
		configOptions = append(configOptions, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, token)))
	}
	cfg, err := config.LoadDefaultConfig(ctx, configOptions...)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = pathStyle
		// Avoid optional checksum trailers unsupported by some S3-compatible stores.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	name := options.output
	if name == "" {
		stem := options.diagnosticType
		if stem != "compare" && stem != "recommend-index" {
			stem = "job"
		}
		var random [3]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, fmt.Errorf("generate remote report filename: %w", err)
		}
		name = fmt.Sprintf("%s_%s_%s.md", stem, formatRemoteJobTimestamp(time.Now()), hex.EncodeToString(random[:]))
	}
	prefix := path.Clean(strings.Trim(u.Path, "/"))
	if prefix == "." {
		prefix = ""
	} else {
		prefix += "/"
	}
	// Do not clean or rewrite the requested name: S3 keys are not file paths.
	return &remoteJobOutput{
		client:    client,
		bucket:    u.Host,
		reportKey: prefix + name,
		errorKey:  prefix + strings.TrimSuffix(name, path.Ext(name)) + ".error.txt",
	}, nil
}

func formatRemoteJobTimestamp(t time.Time) string {
	timestamp := t.Format("2006_01_02_15_04") + "_utc"
	_, offset := t.Zone()
	if offset == 0 {
		return timestamp + "0"
	}
	sign := "plus"
	if offset < 0 {
		sign = "neg"
		offset = -offset
	}
	timestamp += fmt.Sprintf("_%s%d", sign, offset/3600)
	if offset%3600 != 0 {
		timestamp += fmt.Sprintf("_%02d", offset%3600/60)
		if offset%60 != 0 {
			timestamp += fmt.Sprintf("_%02d", offset%60)
		}
	}
	return timestamp
}

func (r *remoteJobOutput) writeReport(ctx context.Context, report string) error {
	return r.put(ctx, r.reportKey, report, "text/markdown; charset=utf-8")
}

func (r *remoteJobOutput) writeError(ctx context.Context, jobErr error) error {
	return r.put(ctx, r.errorKey, jobErr.Error()+"\n", "text/plain; charset=utf-8")
}

func (r *remoteJobOutput) put(ctx context.Context, key, content, contentType string) error {
	_, err := r.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(r.bucket),
		Key:         aws.String(key),
		Body:        strings.NewReader(content),
		ContentType: aws.String(contentType),
	})
	return err
}

func (r *remoteJobOutput) reportURI() string { return r.uri(r.reportKey) }
func (r *remoteJobOutput) errorURI() string  { return r.uri(r.errorKey) }

func (r *remoteJobOutput) uri(key string) string {
	return (&url.URL{Scheme: "s3", Host: r.bucket, Path: "/" + key}).String()
}
