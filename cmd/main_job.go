package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xzhangxian1008/OptimizerCanaryService/diagnosis"
	"github.com/xzhangxian1008/OptimizerCanaryService/diagnosis/index_advisor"
	"go.uber.org/zap"
)

type jobOptions struct {
	dsn                string
	diagnosticType     string
	output             string
	remoteDir          string
	timeout            time.Duration
	slowQuerySQLColumn string
}

func registerJobFlags(flags *flag.FlagSet) *jobOptions {
	options := &jobOptions{}
	flags.StringVar(&options.diagnosticType, "job-type", "", "diagnosis to run: compare or recommend-index (job mode)")
	flags.StringVar(&options.output, "job-output", "", "local report file path or exact optional remote report name (replaced if it exists; job mode)")
	flags.StringVar(&options.remoteDir, "job-output-remote-dir", "", "remote report directory URI (s3://bucket/prefix); if omitted, write locally (job mode)")
	flags.DurationVar(&options.timeout, "job-max-execution", 0, "cooperative diagnosis timeout; 0 disables the deadline (job mode)")
	flags.StringVar(&options.slowQuerySQLColumn, "recommend-index-sql-column", "", "slow-query SQL column: query or in_memory_original_query (job mode)")
	return options
}

type jobDiagnostics interface {
	Compare(context.Context) (string, error)
	RecommendIndex(context.Context) ([]index_advisor.RecommendIndexResult, error)
}

type jobReportWriter func(context.Context, string) error

func localJobReportWriter(path string) jobReportWriter {
	return func(_ context.Context, report string) error { return writeReport(path, report) }
}

func runJob(ctx context.Context, options jobOptions, logger *zap.Logger) error {
	return runJobWithOutput(ctx, options, logger, runJobWithWriter)
}

func runJobWithOutput(ctx context.Context, options jobOptions, logger *zap.Logger, run func(context.Context, jobOptions, *zap.Logger, jobReportWriter) error) (err error) {
	write := localJobReportWriter(options.output)
	if options.remoteDir != "" {
		// Use a separate bounded context so even a cancelled job can report its error.
		storageCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteErrorUploadTimeout)
		remote, initErr := newRemoteJobOutput(storageCtx, options)
		cancel()
		if initErr != nil {
			return fmt.Errorf("initialize remote job output: %w", initErr)
		}
		write = func(ctx context.Context, report string) error {
			if err := remote.writeReport(ctx, report); err != nil {
				return err
			}
			logger.Info("uploaded diagnostic report", zap.String("uri", remote.reportURI()))
			return nil
		}
		defer func() {
			if err == nil {
				return
			}
			errorCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteErrorUploadTimeout)
			defer cancel()
			if uploadErr := remote.writeError(errorCtx, err); uploadErr != nil {
				err = errors.Join(err, fmt.Errorf("upload diagnostic error: %w", uploadErr))
				return
			}
			logger.Info("uploaded diagnostic error", zap.String("uri", remote.errorURI()))
		}()
	}
	return run(ctx, options, logger, write)
}

func runJobWithWriter(ctx context.Context, options jobOptions, logger *zap.Logger, write jobReportWriter) error {
	if options.diagnosticType != "compare" && options.diagnosticType != "recommend-index" {
		return errors.New("job-type must be compare or recommend-index")
	}
	if options.remoteDir == "" && strings.TrimSpace(options.output) == "" {
		return errors.New("job-output must not be empty")
	}
	if options.timeout < 0 {
		return errors.New("job-max-execution must not be negative")
	}
	if !index_advisor.IsSupportedSlowQuerySQLColumn(options.slowQuerySQLColumn) {
		return errors.New("recommend-index-sql-column must be query or in_memory_original_query")
	}
	if strings.TrimSpace(options.dsn) == "" {
		return errors.New("dsn must not be empty")
	}
	if options.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, options.timeout)
		defer cancel()
	}

	connections := diagnosis.NewConnectionManager(logger)
	defer connections.Close()
	result := connections.Replace(ctx, options.dsn)
	if result.Err != nil {
		return fmt.Errorf("connect to diagnostic TiDB: %w", result.Err)
	}
	if err := executeJobWithWriter(ctx, options, connections, write); err != nil {
		return err
	}
	logger.Info("diagnostic job finished", zap.String("job", options.diagnosticType))
	return nil
}

func executeJob(ctx context.Context, options jobOptions, diagnostics jobDiagnostics) error {
	return runJobWithOutput(ctx, options, zap.NewNop(), func(ctx context.Context, options jobOptions, _ *zap.Logger, write jobReportWriter) error {
		return executeJobWithWriter(ctx, options, diagnostics, write)
	})
}

func executeJobWithWriter(ctx context.Context, options jobOptions, diagnostics jobDiagnostics, write jobReportWriter) error {
	var report string
	var err error
	switch options.diagnosticType {
	case "compare":
		report, err = diagnostics.Compare(ctx)
	case "recommend-index":
		var results []index_advisor.RecommendIndexResult
		if options.slowQuerySQLColumn != "" {
			if configurable, ok := diagnostics.(interface {
				RecommendIndexWithSQLColumn(context.Context, string) ([]index_advisor.RecommendIndexResult, error)
			}); ok {
				results, err = configurable.RecommendIndexWithSQLColumn(ctx, options.slowQuerySQLColumn)
			} else {
				results, err = diagnostics.RecommendIndex(ctx)
			}
		} else {
			results, err = diagnostics.RecommendIndex(ctx)
		}
		if err == nil {
			report = index_advisor.RenderRecommendIndex(results)
		}
	default:
		return errors.New("job-type must be compare or recommend-index")
	}
	if err != nil {
		return fmt.Errorf("run %s diagnosis: %w", options.diagnosticType, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := write(ctx, report); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}

// writeReport replaces path with report. The destination is replaced only after
// the new contents are fully written, so a write failure leaves an existing file unchanged.
func writeReport(path, report string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".report-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, writeErr := tmp.WriteString(report)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
