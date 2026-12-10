package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/xzhangxian1008/OptimizerCanaryService/diagnosis"
	"github.com/xzhangxian1008/OptimizerCanaryService/diagnosis/compare"
	"github.com/xzhangxian1008/OptimizerCanaryService/diagnosis/index_advisor"
	"go.uber.org/zap"
)

const (
	httpReadTimeout  = 10 * time.Second
	httpWriteTimeout = 60 * time.Second
)

func main() {
	mode := flag.String("mode", "service", "startup mode: service, job, or prepare")
	httpAddress := flag.String("http-addr", "", "HTTP listen address in host:port form (service mode)")
	dsn := flag.String("dsn", "", "TiDB DSN (job and prepare modes)")
	logLevel := flag.String("log-level", "info", "log level: debug, info, warn, or error")
	prepareOptions := registerPrepareFlags(flag.CommandLine)
	jobOptions := registerJobFlags(flag.CommandLine)
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "usage:\n")
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "  %s [-mode service] -http-addr <host:port>\n", os.Args[0])
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "  %s -mode job -dsn <TiDB DSN> -job-type <compare|recommend-index> (-job-output <path> | -job-output-remote-dir <s3://bucket/prefix> [-job-output <name>]) [-job-max-execution <duration>] [-recommend-index-sql-column <query|in_memory_original_query>]\n", os.Args[0])
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "  %s -mode prepare -dsn <TiDB DSN> [-prepare-schema <schema>] [-prepare-concurrency <n>] [-prepare-duration <duration>]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(1)
	}
	level, err := zap.ParseAtomicLevel(*logLevel)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "invalid -log-level %q: %v\n", *logLevel, err)
		os.Exit(1)
	}
	loggerConfig := zap.NewDevelopmentConfig()
	loggerConfig.Level = level
	logger, err := loggerConfig.Build()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()
	shutdownCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch *mode {
	case "job":
		jobOptions.dsn = *dsn
		if err := runJob(shutdownCtx, *jobOptions, logger); err != nil {
			logger.Error("diagnostic job failed", zap.Error(err))
			os.Exit(1)
		}
		return
	case "prepare":
		prepareOptions.dsn = *dsn
		if err := runPrepare(shutdownCtx, *prepareOptions, logger); err != nil {
			logger.Error("prepare TiDB test data", zap.Error(err))
			os.Exit(1)
		}
		return
	case "service":
		if *httpAddress == "" {
			flag.Usage()
			os.Exit(1)
		}
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unsupported mode %q\n", *mode)
		flag.Usage()
		os.Exit(1)
	}

	connections := diagnosis.NewConnectionManager(logger)
	defer connections.Close()

	validator := diagnosis.NewValidator(connections)
	handler := diagnosis.NewHandler(validator, logger)
	connectionHandler := diagnosis.NewConnectionHandler(connections, logger)
	compareHandler := compare.NewCompareHandler(connections, logger)
	recommendIndexHandler := index_advisor.NewRecommendIndexHandler(connections, logger)

	mux := http.NewServeMux()
	mux.Handle("POST /validate", handler)
	mux.Handle("GET /compare", compareHandler)
	mux.Handle("GET /recommend-index", recommendIndexHandler)
	mux.Handle("POST /test/connect", connectionHandler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
	})

	server := &http.Server{
		Addr:              *httpAddress,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-shutdownCtx.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			logger.Error("shut down HTTP server", zap.Error(err))
		}
	}()

	logger.Info("Diagnostic Service started", zap.String("address", *httpAddress))
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("serve HTTP", zap.Error(err))
		os.Exit(1)
	}
}
