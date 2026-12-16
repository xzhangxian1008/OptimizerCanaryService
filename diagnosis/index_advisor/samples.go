package index_advisor

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	"go.uber.org/zap"
)

const (
	sampleBatchSize     = 1000
	sampleBatchMaxBytes = 8 * 1024 * 1024 // SQL text only, in bytes.
)

const (
	slowSource    = "cluster_slow_query"
	currentSource = "cluster_statements_summary"
	historySource = "cluster_statements_summary_history"
)

type sourceCount struct {
	rows   int
	failed bool
}

func (s sourceCount) field(name string) zap.Field {
	if s.failed {
		return zap.String(name, "collection failed")
	}
	return zap.Int(name, s.rows)
}

const DefaultSlowQuerySQLColumn = "in_memory_original_query"

// NormalizeSlowQuerySQLColumn returns a supported slow-query SQL column.
// Unknown and empty values intentionally fall back to the historical default.
func NormalizeSlowQuerySQLColumn(column string) string {
	switch strings.ToLower(strings.TrimSpace(column)) {
	case "query":
		return "query"
	case DefaultSlowQuerySQLColumn:
		return DefaultSlowQuerySQLColumn
	default:
		return DefaultSlowQuerySQLColumn
	}
}

func IsSupportedSlowQuerySQLColumn(column string) bool {
	column = strings.ToLower(strings.TrimSpace(column))
	return column == "" || column == "query" || column == DefaultSlowQuerySQLColumn
}

// Fetch individual summary rows and aggregate in Go. Aggregation in the
// statement summary query can return incomplete results on affected versions:
// https://github.com/pingcap/tidb/issues/71913.
const summaryColumns = `SELECT COALESCE(schema_name, ''), digest, query_sample_text,
       COALESCE(exec_count, 0), COALESCE(sum_latency, 0),
       COALESCE(avg_mem, 0), COALESCE(avg_request_unit_read, 0),
       COALESCE(instance, ''), COALESCE(CAST(summary_begin_time AS CHAR), ''),
       COALESCE(CAST(last_seen AS CHAR), ''), COALESCE(table_names, '')
FROM `

const summaryFilter = `
WHERE LOWER(stmt_type) = 'select'
  AND query_sample_text IS NOT NULL AND query_sample_text <> ''
  AND digest IS NOT NULL AND digest <> ''
  AND sample_user IS NOT NULL AND sample_user <> ''`

const currentSummaryQuery = summaryColumns + `information_schema.cluster_statements_summary` + summaryFilter
const historySummaryQuery = summaryColumns + `information_schema.cluster_statements_summary_history` + summaryFilter + `
  AND summary_end_time > DATE_SUB(NOW(), INTERVAL 24 HOUR)`

// Slow query rows contain an unredacted statement in the configured SQL
// column. Unlike statement summaries, they do not expose TABLE_NAMES, so the
// index advisor itself is responsible for rejecting any statement it cannot
// explain or recommend an index for.
func slowQueryQuery(sqlColumn string) string {
	column := NormalizeSlowQuerySQLColumn(sqlColumn)
	return fmt.Sprintf(`SELECT COALESCE(db, ''), COALESCE(digest, ''),
       COALESCE(%s, ''), COALESCE(query_time, 0),
       COALESCE(CAST(time AS CHAR), '')
FROM information_schema.cluster_slow_query
WHERE is_internal = FALSE
  AND %s IS NOT NULL
  AND %s <> ''`, column, column, column)
}

func (r *SQLRecommendIndexRepository) newCollector() *sampleCollector {
	// A negative argument reads the Go memory limit without changing it.
	limit, source := collectionMemoryLimit(os.DirFS("/"), debug.SetMemoryLimit(-1))
	collector := newSampleCollector(r, limit, processMemoryBytes)
	if source == "fallback" {
		r.logger.Warn("no process memory limit detected; assuming 4 GiB for SQL collection",
			zap.Uint64("limit_bytes", limit), zap.Uint64("watermark_bytes", collector.watermark))
	} else {
		r.logger.Info("index recommendation memory budget", zap.String("source", source),
			zap.Uint64("limit_bytes", limit), zap.Uint64("watermark_bytes", collector.watermark))
	}

	return collector
}

func (c *sampleCollector) collect(ctx context.Context) ([]recommendIndexSample, error) {
	start := c.usage()
	groups, err := c.collectGroups(ctx)
	if err != nil {
		return nil, err
	}
	samples := groups.sorted()
	end := c.usage()
	peak := max(start, c.peakBytes, end)
	const mib = 1 << 20
	c.logger.Info("index recommendation SQL collection complete",
		zap.Int("total", c.slow.rows+c.current.rows+c.history.rows),
		c.slow.field(slowSource),
		c.current.field(currentSource),
		c.history.field(historySource),
		zap.Int("sql_count_after_aggregated", len(samples)),
		zap.Float64("memory_start_mib", float64(start)/mib),
		zap.Float64("memory_end_mib", float64(end)/mib),
		zap.Float64("memory_peak_mib", float64(peak)/mib),
		zap.Float64("memory_peak_increase_mib", float64(peak-start)/mib),
		zap.Bool("stopped_by_memory_watermark", c.stopped))
	return samples, nil
}

// A source timeout or read failure discards that source only. Cancellation
// of the enclosing job or HTTP request still stops the entire operation.
func (c *sampleCollector) collectSource(ctx context.Context, name string, count *sourceCount, query string,
	scan func(*sql.Rows, *recommendIndexSample) (bool, error), consume func([]recommendIndexSample)) error {
	err := c.readSamples(ctx, query, scan, func(batch []recommendIndexSample) {
		count.rows += len(batch)
		consume(batch)
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		c.logger.Warn("failed to collect SQL samples", zap.String("source", name), zap.Error(err))
		*count = sourceCount{failed: true}
	}
	return nil
}

func (c *sampleCollector) collectGroups(ctx context.Context) (sampleGroups, error) {
	slow := make(sampleGroups)
	err := c.collectSource(ctx, slowSource, &c.slow, slowQueryQuery(c.slowQuerySQLColumn), scanSlowQuery, func(batch []recommendIndexSample) {
		for _, sample := range batch {
			slow.add(sample)
		}
	})
	if err != nil {
		return nil, err
	}
	if c.slow.failed {
		slow = nil
	}
	if c.stopped {
		return slow, nil
	}
	groups := make(sampleGroups)
	if err := c.readSummaries(ctx, groups); err != nil {
		return nil, err
	}
	// Read slow queries first, but keep summary metadata and tie-breaking
	// precedence when both sources contain the same schema and digest.
	for key, sample := range slow {
		groups.mergeGroup(key, sample)
	}
	return groups, nil
}

func (c *sampleCollector) readSummaries(ctx context.Context, groups sampleGroups) error {
	current := newCurrentSummaries()
	err := c.collectSource(ctx, currentSource, &c.current, currentSummaryQuery, scanSummary, func(batch []recommendIndexSample) {
		for _, sample := range batch {
			current.add(sample)
		}
	})
	if err != nil {
		return err
	}
	if c.current.failed {
		current = newCurrentSummaries()
	}

	// Defer discarding overlapping windows until history succeeds. A late
	// error must leave the full current snapshot available for fallback.
	overlap := make(map[summaryWindow]struct{})
	err = c.collectSource(ctx, historySource, &c.history, historySummaryQuery, scanSummary, func(batch []recommendIndexSample) {
		for _, sample := range batch {
			window := summaryWindow{sample.Instance, sample.WindowStart}
			if window.instance != "" && window.start != "" && current.byWindow[window] != nil {
				overlap[window] = struct{}{}
			}
			sample.Source = historySource
			groups.add(sample)
		}
	})
	if err != nil {
		return err
	}
	if c.history.failed {
		clear(groups)
	} else {
		for window := range overlap {
			current.discard(window)
		}
	}
	for _, sample := range current.ordered {
		if sample != nil {
			groups.mergeGroup(sample.key(), sample)
		}
	}
	return nil
}

// readSamples reuses the batch buffer. consume must not retain the slice or
// pointers into it. Only rows accepted by scan count towards the batch size.
func (c *sampleCollector) readSamples(ctx context.Context, query string,
	scan func(*sql.Rows, *recommendIndexSample) (bool, error), consume func([]recommendIndexSample)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.checkMemory() {
		return nil
	}
	queryCtx, cancel := context.WithTimeout(ctx, recommendIndexQueryTimeout)
	defer cancel()

	conn, err := c.db.Conn(queryCtx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if restore := c.setCollectionQuota(queryCtx, conn); restore != nil {
		defer restore()
	}
	rows, err := conn.QueryContext(queryCtx, query)
	if err != nil {
		return err
	}
	defer rows.Close()

	batch := make([]recommendIndexSample, 0, sampleBatchSize)
	sqlBytes := 0

	flush := func() {
		consume(batch)
		clear(batch)
		batch = batch[:0]
		sqlBytes = 0
	}

	var sample recommendIndexSample
	for rows.Next() {
		sample = recommendIndexSample{}
		ok, err := scan(rows, &sample)
		if err != nil {
			return err
		}

		if ok {
			batch = append(batch, sample)
			sqlBytes += len(sample.SQL)
		}
		full := len(batch) == sampleBatchSize || sqlBytes >= sampleBatchMaxBytes
		if full {
			flush()
		}

		if c.checkAfterScan(&sample, full) {
			// Cancel only this query before closing rows. Recommendations
			// still need the parent context and any unfinished batch.
			cancel()
			if len(batch) > 0 {
				flush()
			}
			return ctx.Err()
		}
	}

	if err := rows.Err(); err != nil {
		return err
	}

	if len(batch) > 0 {
		flush()
	}
	return nil
}

func scanSummary(rows *sql.Rows, sample *recommendIndexSample) (bool, error) {
	var tableNames string
	if err := rows.Scan(&sample.Schema, &sample.Digest, &sample.SQL, &sample.ExecCount,
		&sample.ExecTime, &sample.AvgMem, &sample.AvgRequestUnitRead, &sample.Instance,
		&sample.WindowStart, &sample.LastSeen, &tableNames); err != nil {
		return false, fmt.Errorf("scan SELECT statement: %w", err)
	}
	// QUERY_SAMPLE_TEXT may be truncated; TiDB does not expose a reliable
	// truncation marker here. Syntax errors are handled by the advisor.
	return strings.TrimSpace(sample.SQL) != "" && hasOnlyUserTables(tableNames), nil
}

func scanSlowQuery(rows *sql.Rows, sample *recommendIndexSample) (bool, error) {
	var queryTime float64
	if err := rows.Scan(&sample.Schema, &sample.Digest, &sample.SQL, &queryTime, &sample.LastSeen); err != nil {
		return false, fmt.Errorf("scan slow query statement: %w", err)
	}
	// Convert seconds to nanoseconds to match statement-summary SUM_LATENCY.
	if queryTime > 0 {
		sample.ExecTime = uint64(queryTime * 1e9)
	}
	// Each row in CLUSTER_SLOW_QUERY is one slow-log execution.
	sample.ExecCount = 1
	sample.Source = slowSource
	return strings.TrimSpace(sample.SQL) != "", nil
}

// TABLE_NAMES lists fully qualified tables, including tables in nested queries.
// A query without a table cannot benefit from an index recommendation.
func hasOnlyUserTables(tableNames string) bool {
	if strings.TrimSpace(tableNames) == "" {
		return false
	}
	for _, table := range strings.Split(tableNames, ",") {
		schema, name, ok := strings.Cut(strings.TrimSpace(table), ".")
		if !ok || strings.TrimSpace(schema) == "" || strings.TrimSpace(name) == "" {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(schema)) {
		case "information_schema", "performance_schema", "metrics_schema", "inspection_schema", "mysql", "sys":
			return false
		}
	}
	return true
}

type summaryWindow struct {
	instance string
	start    string
}

// Keep one aggregate per window and SQL key. First-seen order preserves the
// original schema and digest spelling even when instances are interleaved.
type currentSummaries struct {
	byWindow map[summaryWindow]map[recommendIndexSampleKey]int
	ordered  []*recommendIndexSample
}

func newCurrentSummaries() *currentSummaries {
	return &currentSummaries{byWindow: make(map[summaryWindow]map[recommendIndexSampleKey]int)}
}

func (c *currentSummaries) add(sample recommendIndexSample) {
	sample.Source = currentSource
	window := summaryWindow{sample.Instance, sample.WindowStart}
	index := c.byWindow[window]
	if index == nil {
		index = make(map[recommendIndexSampleKey]int)
		c.byWindow[window] = index
	}
	key := sample.key()
	if i, ok := index[key]; ok {
		c.ordered[i].merge(sample)
		return
	}
	index[key] = len(c.ordered)
	first := sample
	c.ordered = append(c.ordered, &first)
}

func (c *currentSummaries) discard(window summaryWindow) {
	for _, i := range c.byWindow[window] {
		c.ordered[i] = nil
	}
	delete(c.byWindow, window)
}
