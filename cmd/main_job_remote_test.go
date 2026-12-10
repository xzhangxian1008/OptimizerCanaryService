package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// Exercise the actual SDK HTTP request without cloud credentials or a live bucket.
type uploadedJobObject struct {
	path, content, contentType, authorization string
}

func fakeRemoteJobStorage(t *testing.T, fail func(string) bool) (string, func() []uploadedJobObject) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_PROFILE", "")
	var mu sync.Mutex
	var objects []uploadedJobObject
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut {
			t.Errorf("unexpected S3 request: %s %s: %v", r.Method, r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		objects = append(objects, uploadedJobObject{r.URL.Path, string(body), r.Header.Get("Content-Type"), r.Header.Get("Authorization")})
		mu.Unlock()
		if fail != nil && fail(r.URL.Path) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return "s3://test-bucket/reports/nested/?region=us-west-2&endpoint=" + url.QueryEscape(server.URL), func() []uploadedJobObject {
		mu.Lock()
		defer mu.Unlock()
		return append([]uploadedJobObject(nil), objects...)
	}
}

func TestRemoteJobFlag(t *testing.T) {
	flags := flag.NewFlagSet("job", flag.ContinueOnError)
	options := registerJobFlags(flags)
	if err := flags.Parse([]string{"-job-output-remote-dir", "s3://bucket/prefix"}); err != nil || options.remoteDir != "s3://bucket/prefix" {
		t.Fatalf("remote flag: %+v, %v", options, err)
	}
}

func TestFormatRemoteJobTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 10, 13, 44, 0, 0, time.UTC)
	for _, tc := range []struct {
		offset int
		want   string
	}{
		{0, "2026_12_10_13_44_utc0"},
		{8 * 3600, "2026_12_10_21_44_utc_plus8"},
		{-8 * 3600, "2026_12_10_05_44_utc_neg8"},
		{5*3600 + 30*60, "2026_12_10_19_14_utc_plus5_30"},
		{-3*3600 - 30*60, "2026_12_10_10_14_utc_neg3_30"},
		{45 * 60, "2026_12_10_14_29_utc_plus0_45"},
	} {
		if got := formatRemoteJobTimestamp(now.In(time.FixedZone("test", tc.offset))); got != tc.want {
			t.Errorf("offset %d: expected %s, got %s", tc.offset, tc.want, got)
		}
	}
}

func TestRemoteJobFilename(t *testing.T) {
	uri, _ := fakeRemoteJobStorage(t, nil)
	for _, kind := range []string{"compare", "recommend-index"} {
		t.Run(kind, func(t *testing.T) {
			before := formatRemoteJobTimestamp(time.Now())
			remote, err := newRemoteJobOutput(context.Background(), jobOptions{
				diagnosticType: kind, remoteDir: uri,
			})
			after := formatRemoteJobTimestamp(time.Now())
			if err != nil {
				t.Fatal(err)
			}
			pattern := regexp.MustCompile(`^reports/nested/` + regexp.QuoteMeta(kind) + `_(` + regexp.QuoteMeta(before) + `|` + regexp.QuoteMeta(after) + `)_[0-9a-f]{6}\.md$`)
			match := pattern.FindStringSubmatch(remote.reportKey)
			if match == nil {
				t.Fatalf("unexpected report name: %s", remote.reportKey)
			}
			if want := strings.TrimSuffix(remote.reportKey, ".md") + ".error.txt"; remote.errorKey != want {
				t.Fatalf("expected error name %s, got %s", want, remote.errorKey)
			}
		})
	}
}

func TestRemoteJobExplicitFilename(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "custom.md")
	for _, tc := range []struct {
		name, errorName string
	}{
		{"custom.md", "custom.error.txt"},
		{"custom", "custom.error.txt"},
		{"custom.txt", "custom.error.txt"},
		{"subdir/custom.md", "subdir/custom.error.txt"},
		{" custom.md", " custom.error.txt"},
		{localPath, strings.TrimSuffix(localPath, ".md") + ".error.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri, objects := fakeRemoteJobStorage(t, nil)
			options := jobOptions{diagnosticType: "compare", remoteDir: uri, output: tc.name}
			for i := 0; i < 2; i++ {
				if err := executeJob(context.Background(), options, &fakeJobDiagnostics{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := executeJob(context.Background(), options, &fakeJobDiagnostics{err: errors.New("diagnosis failed")}); err == nil {
				t.Fatal("expected diagnosis failure")
			}
			got := objects()
			prefix := "/test-bucket/reports/nested/"
			if len(got) != 3 || got[0].path != prefix+tc.name || got[1].path != prefix+tc.name || got[2].path != prefix+tc.errorName {
				t.Fatalf("unexpected uploaded object names: %+v", got)
			}
		})
	}
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("unexpected local report file: %v", err)
	}
}

func TestRemoteJobSuccess(t *testing.T) {
	uri, objects := fakeRemoteJobStorage(t, nil)
	for _, kind := range []string{"compare", "recommend-index"} {
		options := jobOptions{diagnosticType: kind, remoteDir: uri}
		for i := 0; i < 2; i++ {
			err := executeJob(context.Background(), options, &fakeJobDiagnostics{})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	got := objects()
	if len(got) != 4 {
		t.Fatalf("expected four objects, got %+v", got)
	}
	seen := make(map[string]bool)
	for i, obj := range got {
		prefix, content := "compare_", "# Compare"
		if i >= 2 {
			prefix, content = "recommend-index_", "# Index Recommendation Overview"
		}
		if !strings.HasPrefix(obj.path, "/test-bucket/reports/nested/"+prefix) || !strings.HasSuffix(obj.path, ".md") || !strings.Contains(obj.content, content) || obj.contentType != "text/markdown; charset=utf-8" || seen[obj.path] {
			t.Fatalf("unexpected uploaded report %+v", obj)
		}
		if !strings.Contains(obj.authorization, "Credential=test-access-key/") || !strings.Contains(obj.authorization, "/us-west-2/s3/") {
			t.Fatalf("unexpected signing credentials or region: %q", obj.authorization)
		}
		seen[obj.path] = true
	}
}

func TestRemoteJobError(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(context.Context, jobOptions, *zap.Logger, jobReportWriter) error
		want string
	}{
		{"validation", runJobWithWriter, "dsn must not be empty"},
		{"connection", func(ctx context.Context, options jobOptions, logger *zap.Logger, write jobReportWriter) error {
			options.dsn = "invalid-dsn"
			return runJobWithWriter(ctx, options, logger, write)
		}, "connect to diagnostic TiDB"},
		{"diagnosis", func(ctx context.Context, options jobOptions, _ *zap.Logger, write jobReportWriter) error {
			return executeJobWithWriter(ctx, options, &fakeJobDiagnostics{err: errors.New("diagnosis failed")}, write)
		}, "diagnosis failed"},
		{"cancelled", func(ctx context.Context, options jobOptions, _ *zap.Logger, write jobReportWriter) error {
			return executeJobWithWriter(ctx, options, &fakeJobDiagnostics{}, write)
		}, "context canceled"},
		{"timeout", func(ctx context.Context, options jobOptions, _ *zap.Logger, write jobReportWriter) error {
			return executeJobWithWriter(ctx, options, &fakeJobDiagnostics{}, write)
		}, "context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri, objects := fakeRemoteJobStorage(t, nil)
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.name == "timeout" {
				ctx, cancel = context.WithTimeout(context.Background(), -time.Second)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			if tc.name == "cancelled" {
				cancel()
			}
			err := runJobWithOutput(ctx, jobOptions{diagnosticType: "compare", remoteDir: uri}, zap.NewNop(), tc.run)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected job failure %q, got %v", tc.want, err)
			}
			got := objects()
			if len(got) != 1 || !strings.HasPrefix(got[0].path, "/test-bucket/reports/nested/compare_") || !strings.HasSuffix(got[0].path, ".error.txt") || !strings.Contains(got[0].content, tc.want) || got[0].contentType != "text/plain; charset=utf-8" {
				t.Fatalf("unexpected error object: %+v", got)
			}
		})
	}
}

func TestRemoteJobUploadFailure(t *testing.T) {
	for _, failAll := range []bool{false, true} {
		uri, objects := fakeRemoteJobStorage(t, func(key string) bool {
			return failAll || strings.HasSuffix(key, ".md")
		})
		err := runJobWithOutput(context.Background(), jobOptions{diagnosticType: "compare", remoteDir: uri}, zap.NewNop(), func(ctx context.Context, opts jobOptions, _ *zap.Logger, write jobReportWriter) error {
			return executeJobWithWriter(ctx, opts, &fakeJobDiagnostics{}, write)
		})
		if err == nil || !strings.Contains(err.Error(), "write report") || strings.Contains(err.Error(), "upload diagnostic error") != failAll {
			t.Fatalf("unexpected upload failure: %v", err)
		}
		got := objects()
		if len(got) != 2 || !strings.HasSuffix(got[0].path, ".md") || !strings.HasSuffix(got[1].path, ".error.txt") || !strings.Contains(got[1].content, "AccessDenied") || strings.TrimSuffix(got[0].path, ".md") != strings.TrimSuffix(got[1].path, ".error.txt") {
			t.Fatalf("unexpected upload attempts: %+v", got)
		}
	}
}

func TestRemoteJobInvalidURI(t *testing.T) {
	for _, uri := range []string{"https://bucket/prefix", "s3:///prefix", "s3://bucket?access-key=secret", "s3://bucket?endpoint=invalid", "s3://bucket?force-path-style=unknown", "s3://bucket?region=a&region=b", "s3://bucket?unknown=value"} {
		if _, err := newRemoteJobOutput(context.Background(), jobOptions{remoteDir: uri}); err == nil {
			t.Errorf("accepted invalid URI: %s", uri)
		}
	}
}

func TestRemoteJobExplicitCredentials(t *testing.T) {
	uri, objects := fakeRemoteJobStorage(t, nil)
	uri += "&access_key=explicit-access-key&secret_access_key=example+secret&session_token=example-token&force_path_style=true"
	options := jobOptions{diagnosticType: "compare", remoteDir: uri}
	remote, err := newRemoteJobOutput(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(remote.reportURI(), "?") || strings.Contains(remote.errorURI(), "?") {
		t.Fatal("output URI includes query parameters")
	}
	if err := remote.writeReport(context.Background(), "report"); err != nil {
		t.Fatal(err)
	}
	got := objects()
	if len(got) != 1 || !strings.Contains(got[0].authorization, "Credential=explicit-access-key/") {
		t.Fatalf("URI credentials did not override environment credentials: %+v", got)
	}
}
