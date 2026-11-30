package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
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

// Like TiDB's Plan Replayer, use a timestamp and random suffix for each run,
// so concurrent jobs and retries never overwrite previous diagnostic results.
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

	name := options.diagnosticType + ".md"
	if options.diagnosticType != "compare" && options.diagnosticType != "recommend-index" {
		name = "job.md"
	}
	if output := strings.TrimSpace(options.output); output != "" {
		name = filepath.Base(output)
		if name == "." || name == ".." || name == string(filepath.Separator) {
			name = "job.md"
		}
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem = "job"
	}
	if ext == "" {
		ext = ".md"
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, fmt.Errorf("generate remote report filename: %w", err)
	}
	stem = fmt.Sprintf("%s_%d_%s", stem, time.Now().UnixNano(), hex.EncodeToString(random[:]))
	prefix := strings.Trim(u.Path, "/")
	return &remoteJobOutput{
		client:    client,
		bucket:    u.Host,
		reportKey: path.Join(prefix, stem+ext),
		errorKey:  path.Join(prefix, stem+".error.txt"),
	}, nil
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
