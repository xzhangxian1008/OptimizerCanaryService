package index_advisor

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Exercise QueryContext, Scan and errors returned after partial reads.
type sampleDB struct {
	driver.Conn
	results   map[string]driver.Rows
	queries   []string
	commands  []string
	memoryRow []driver.Value
	memoryErr error
	setErr    error
}

func (db *sampleDB) Driver() driver.Driver                        { return nil }
func (db *sampleDB) Connect(context.Context) (driver.Conn, error) { return db, nil }
func (db *sampleDB) Close() error                                 { return nil }
func (db *sampleDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	db.commands = append(db.commands, query)
	if query == tidbMemoryQuery {
		if db.memoryErr != nil {
			return nil, db.memoryErr
		}
		row := db.memoryRow
		if row == nil {
			row = []driver.Value{int64(4 << 30), int64(3435973836), int64(1 << 30)}
		}
		return &sampleRows{width: 3, rows: [][]driver.Value{row}}, nil
	}
	db.queries = append(db.queries, query)
	rows, ok := db.results[query]
	if !ok {
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
	return rows, nil
}

func (db *sampleDB) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	db.commands = append(db.commands, query)
	return driver.RowsAffected(0), db.setErr
}

type sampleRows struct {
	width int
	rows  [][]driver.Value
	err   error
}

func (r *sampleRows) Columns() []string { return make([]string, r.width) }
func (r *sampleRows) Close() error      { return nil }
func (r *sampleRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

func TestCollectSamples(t *testing.T) {
	failure := errors.New("read failed")
	for _, tc := range []struct {
		name    string
		slowErr error
	}{
		{"all sources", nil},
		{"discard incomplete optional source", &mysql.MySQLError{Number: 1146}},
		{"continue on other read errors", failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &sampleDB{results: map[string]driver.Rows{
				currentSummaryQuery: &sampleRows{width: 11, rows: [][]driver.Value{
					{"app", "old", "select stale", 2, 99, 0, 0, "tidb-1", "10:00", "10:01", "app.t"},
					{"app", "a", "select current", 3, 30, 100, 1, "tidb-2", "10:00", "10:05", "app.t"},
					{"app", "b", "select other", 1, 1, 0, 0, "", "10:00", "10:04", "app.t"},
				}},
				historySummaryQuery: &sampleRows{width: 11, rows: [][]driver.Value{
					{"APP", "A", "select history", 4, 40, 200, 2, "tidb-1", "10:00", "10:01", "app.t"},
					{"app", "a", "select earlier", 5, 50, 100, 1, "tidb-1", "10:00", "10:00", "app.t"},
					{"app", "a", "select skipped", 6, 60, 0, 0, "tidb-2", "10:00", "10:09", "mysql.user"},
					{"app", "a", "select oldest", 6, 60, 100, 1, "", "10:00", "09:30", "app.t"},
				}},
				slowQueryQuery(""): &sampleRows{width: 5, err: tc.slowErr, rows: [][]driver.Value{
					{"app", "a", "select z", 0.5, "10:06"},
					{"app", "a", "select a", 0.25, "10:06"},
					{"app", "c", "select slow", 0.125, "10:05"},
				}},
			}}
			if tc.slowErr != nil {
				// Fail after at least one full batch has already been aggregated.
				slow := source.results[slowQueryQuery("")].(*sampleRows)
				slow.rows = slices.Repeat(slow.rows, sampleBatchSize/len(slow.rows)+1)
			}
			db := sql.OpenDB(source)
			defer db.Close()
			core, logs := observer.New(zap.InfoLevel)
			got, err := NewSQLRecommendIndexRepository(db, zap.New(core)).newCollector().collect(context.Background())
			wantQueries := []string{slowQueryQuery(""), currentSummaryQuery, historySummaryQuery}
			if !slices.Equal(source.queries, wantQueries) {
				t.Fatalf("unexpected query order: %v", source.queries)
			}
			if err != nil {
				t.Fatal(err)
			}
			entries := logs.FilterMessage("index recommendation SQL collection complete").All()
			if len(entries) != 1 {
				t.Fatalf("expected one collection summary, got %d", len(entries))
			}
			fields := entries[0].ContextMap()
			var slowCount any = int64(3)
			total := int64(9)
			if tc.slowErr != nil {
				slowCount = "collection failed"
				total = 6
				warnings := logs.FilterMessage("failed to collect SQL samples").All()
				if len(warnings) != 1 || warnings[0].Level != zap.WarnLevel || warnings[0].ContextMap()["source"] != slowSource {
					t.Fatalf("unexpected warnings: %v", warnings)
				}
			}
			if fields["total"] != total || fields["cluster_slow_query"] != slowCount ||
				fields["cluster_statements_summary"] != int64(3) || fields["cluster_statements_summary_history"] != int64(3) ||
				fields["sql_count_after_aggregated"] != int64(len(got)) || fields["stopped_by_memory_watermark"] != false {
				t.Fatalf("unexpected collection summary: %v", fields)
			}
			if tc.slowErr != nil {
				if len(got) != 2 || got[1].Digest != "b" || got[0].ExecCount != 18 || got[0].ExecTime != 180 ||
					got[0].SQL != "select current" || got[0].Source != "cluster_statements_summary" {
					t.Fatalf("unexpected summary fallback: %+v", got)
				}
				return
			}
			if len(got) != 3 || got[0].Digest != "A" || got[1].Digest != "c" || got[2].Digest != "b" {
				t.Fatalf("unexpected candidates: %+v", got)
			}
			a := got[0]
			if a.ExecCount != 20 || a.ExecTime != 750_000_180 ||
				a.SQL != "select a" || a.Source != "cluster_slow_query" ||
				a.AvgMem != 110 || a.AvgRequestUnitRead != 1.1 {
				t.Fatalf("unexpected aggregate: %+v", a)
			}
		})
	}
}

func TestCurrentSummariesAggregateWithinWindow(t *testing.T) {
	current := newCurrentSummaries()
	row := recommendIndexSample{
		Sample: Sample{Schema: "app", SQL: "select 1"}, Digest: "A",
		Instance: "tidb-1", WindowStart: "10:00", LastSeen: "10:01", ExecCount: 1, ExecTime: 3,
	}
	current.add(row)
	row.SQL, row.LastSeen, row.Digest = "select 2", "10:02", "a"
	for range 999 {
		current.add(row)
	}
	if len(current.ordered) != 1 {
		t.Fatalf("retained %d groups for one window and digest", len(current.ordered))
	}
	got := current.ordered[0]
	if got.ExecCount != 1000 || got.ExecTime != 3000 || got.SQL != "select 2" || got.Source != "cluster_statements_summary" {
		t.Fatalf("unexpected aggregate: %+v", got)
	}

	row.Instance = "tidb-2"
	current.add(row)
	row.Instance, row.WindowStart = "tidb-1", "10:30"
	current.add(row)
	current.discard(summaryWindow{"tidb-1", "10:00"})
	if len(current.ordered) != 3 || current.ordered[0] != nil || current.ordered[1].ExecCount != 1 || current.ordered[2].ExecCount != 1 {
		t.Fatalf("unexpected groups after window rollover: %+v", current.ordered)
	}
}

func TestReadSamplesBatchLimits(t *testing.T) {
	half := strings.Repeat("界", sampleBatchMaxBytes/6) + "x"
	oversized := strings.Repeat("x", sampleBatchMaxBytes+1)
	for _, tc := range []struct {
		name string
		sql  []string
		want []int
	}{
		{"empty", nil, nil},
		{"full", slices.Repeat([]string{"select 1"}, 1000), []int{1000}},
		{"filtered rows and tail", append([]string{"  "}, slices.Repeat([]string{"select 1"}, 2001)...), []int{1000, 1000, 1}},
		{"exact byte limit", []string{half, half, "a"}, []int{2, 1}},
		{"cross byte threshold", []string{half, half + "x", "a"}, []int{2, 1}},
		{"oversized row joins current batch", []string{"a", oversized, "b"}, []int{2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := &sampleRows{width: 5}
			for _, query := range tc.sql {
				rows.rows = append(rows.rows, []driver.Value{"app", "a", query, 0.5, "10:00"})
			}
			query := slowQueryQuery("")
			db := sql.OpenDB(&sampleDB{results: map[string]driver.Rows{query: rows}})
			defer db.Close()
			var sizes []int
			var texts []string
			repo := NewSQLRecommendIndexRepository(db, zap.NewNop())
			collector := newSampleCollector(repo, 0, nil)
			err := collector.readSamples(context.Background(), query, scanSlowQuery, func(batch []recommendIndexSample) {
				sizes = append(sizes, len(batch))
				for _, row := range batch {
					texts = append(texts, row.SQL)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sizes, tc.want) {
				t.Fatalf("batch sizes %v, want %v", sizes, tc.want)
			}
			want := slices.DeleteFunc(slices.Clone(tc.sql), func(q string) bool { return strings.TrimSpace(q) == "" })
			if !slices.Equal(texts, want) {
				t.Fatal("SQL lost, reordered or changed")
			}
		})
	}
}

func TestCollectSamplesAcrossBatches(t *testing.T) {
	current := &sampleRows{width: 11}
	history := &sampleRows{width: 11}
	slow := &sampleRows{width: 5}
	for range sampleBatchSize {
		current.rows = append(current.rows, []driver.Value{"app", "old", "select stale", 2, 99, 0, 0, "tidb-1", "10:00", "10:01", "app.t"})
		history.rows = append(history.rows, []driver.Value{"app", "a", "select history", 1, 10, 0, 0, "tidb-2", "10:00", "10:01", "app.t"})
		slow.rows = append(slow.rows, []driver.Value{"app", "a", "select slow", 0.5, "10:06"})
	}
	current.rows = append(current.rows, []driver.Value{"app", "a", "select current", 1, 10, 0, 0, "tidb-3", "10:00", "10:05", "app.t"})
	history.rows = append(history.rows, []driver.Value{"app", "a", "select history", 1, 10, 0, 0, "tidb-1", "10:00", "10:01", "app.t"})
	slow.rows = append(slow.rows, []driver.Value{"app", "a", "select latest", 0.0, "10:07"})
	db := sql.OpenDB(&sampleDB{results: map[string]driver.Rows{currentSummaryQuery: current, historySummaryQuery: history, slowQueryQuery(""): slow}})
	defer db.Close()
	got, err := NewSQLRecommendIndexRepository(db, zap.NewNop()).newCollector().collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SQL != "select latest" || got[0].ExecCount != 2003 || got[0].ExecTime != 500_000_010_020 {
		t.Fatalf("unexpected cross-batch aggregation: %+v", got)
	}
}

func TestOptionalSummarySources(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failed  string
		wantSQL string
	}{
		{"current failed", currentSource, "select history"},
		{"history failed", historySource, "select current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &sampleRows{width: 11, rows: [][]driver.Value{{"app", "a", "select current", 1, 10, 0, 0, "tidb", "10:00", "10:01", "app.t"}}}
			history := &sampleRows{width: 11, rows: [][]driver.Value{{"app", "a", "select history", 1, 20, 0, 0, "tidb", "10:00", "10:02", "app.t"}}}
			failed, success := history, currentSource
			if tc.failed == currentSource {
				failed, success = current, historySource
			}
			failed.rows = slices.Repeat(failed.rows, sampleBatchSize+1)
			failed.err = context.DeadlineExceeded
			source := &sampleDB{results: map[string]driver.Rows{
				slowQueryQuery(""):  &sampleRows{width: 5},
				currentSummaryQuery: current, historySummaryQuery: history,
			}}
			db := sql.OpenDB(source)
			defer db.Close()
			core, logs := observer.New(zap.InfoLevel)
			got, err := NewSQLRecommendIndexRepository(db, zap.New(core)).newCollector().collect(context.Background())
			if err != nil || len(got) != 1 || got[0].SQL != tc.wantSQL || got[0].ExecCount != 1 {
				t.Fatalf("unexpected fallback: %+v, %v", got, err)
			}
			warnings := logs.FilterLevelExact(zap.WarnLevel).All()
			if len(warnings) != 1 || warnings[0].ContextMap()["source"] != tc.failed {
				t.Fatalf("unexpected warnings: %+v", warnings)
			}
			fields := logs.FilterMessage("index recommendation SQL collection complete").All()[0].ContextMap()
			if fields[tc.failed] != "collection failed" || fields[success] != int64(1) || fields[slowSource] != int64(0) || fields["total"] != int64(1) {
				t.Fatalf("unexpected counts: %+v", fields)
			}
		})
	}
}

func TestAllSourcesFail(t *testing.T) {
	source := &sampleDB{}
	db := sql.OpenDB(source)
	defer db.Close()
	core, logs := observer.New(zap.InfoLevel)
	repo := NewSQLRecommendIndexRepository(db, zap.New(core))
	got, err := repo.RecommendIndex(context.Background())
	if err != nil || !got.AllSourcesFailed || len(got.Results) != 0 || len(source.queries) != 3 || logs.FilterLevelExact(zap.WarnLevel).Len() != 3 {
		t.Fatalf("unexpected result: %v %v %v", got, err, logs.All())
	}
	fields := logs.FilterMessage("index recommendation SQL collection complete").All()[0].ContextMap()
	if fields[slowSource] != "collection failed" || fields[currentSource] != "collection failed" || fields[historySource] != "collection failed" || fields["total"] != int64(0) || fields["sql_count_after_aggregated"] != int64(0) {
		t.Fatalf("unexpected counts: %v", fields)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := repo.RecommendIndex(ctx); !errors.Is(err, context.Canceled) || len(source.queries) != 3 {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestRecommendationReportCollectionFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oneSuccess bool
	}{
		{"all sources failed", false},
		{"one source returned zero rows", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &sampleDB{results: make(map[string]driver.Rows)}
			if tc.oneSuccess {
				source.results[currentSummaryQuery] = &sampleRows{width: 11}
			}
			db := sql.OpenDB(source)
			defer db.Close()
			logger := zap.NewNop()
			handler := NewRecommendIndexHandler(NewSQLRecommendIndexRepository(db, logger), logger)
			srv := httptest.NewServer(handler)
			defer srv.Close()
			resp, err := srv.Client().Get(srv.URL + "/recommend-index?slow_query_sql_column=query")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/markdown") {
				t.Fatalf("response status=%d, err=%v, body=%s", resp.StatusCode, err, data)
			}
			report := string(data)
			if tc.oneSuccess {
				if report != RenderRecommendIndex(nil) {
					t.Fatalf("unexpected change to empty report: %s", report)
				}
				return
			}
			for _, want := range []string{"SQL collection failed", "information_schema." + slowSource + "`", "information_schema." + currentSource + "`", "information_schema." + historySource + "`"} {
				if !strings.Contains(report, want) {
					t.Fatalf("missing %q in %s", want, report)
				}
			}
			if strings.Contains(report, "<table>") || strings.Contains(report, "unexpected query") {
				t.Fatalf("unexpected report details: %s", report)
			}
		})
	}
}

func TestSourceQuerySessionQuota(t *testing.T) {
	const setQuota = "SET SESSION tidb_mem_quota_query = "
	for _, tc := range []struct {
		name             string
		memory           []driver.Value
		probeErr, setErr error
		quota            string
	}{
		{name: "4 GiB total", quota: "3006477107"},
		{name: "8 GiB total", memory: []driver.Value{int64(8 << 30), int64(0), int64(1 << 30)}, quota: "6012954214"},
		{name: "only server limit available", memory: []driver.Value{int64(0), int64(2 << 30), int64(1 << 30)}, quota: "1503238553"},
		{name: "probe failure", probeErr: errors.New("memory_usage unavailable")},
		{name: "set failure", setErr: errors.New("cannot change quota"), quota: "3006477107"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &sampleDB{memoryRow: tc.memory, memoryErr: tc.probeErr, setErr: tc.setErr,
				results: map[string]driver.Rows{
					slowQueryQuery(""):  &sampleRows{width: 5},
					currentSummaryQuery: &sampleRows{width: 11},
					historySummaryQuery: &sampleRows{width: 11},
				}}
			db := sql.OpenDB(source)
			defer db.Close()
			db.SetMaxOpenConns(1)
			core, logs := observer.New(zap.InfoLevel)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := NewSQLRecommendIndexRepository(db, zap.New(core)).newCollector().collect(ctx); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, q := range []string{slowQueryQuery(""), currentSummaryQuery, historySummaryQuery} {
				want = append(want, tidbMemoryQuery)
				if tc.quota != "" {
					want = append(want, setQuota+tc.quota)
				}
				want = append(want, q)
				if tc.quota != "" && tc.setErr == nil {
					want = append(want, setQuota+"1073741824")
				}
			}
			if !slices.Equal(source.commands, want) {
				t.Fatalf("commands %v, want %v", source.commands, want)
			}
			wantWarnings := 0
			if tc.probeErr != nil || tc.setErr != nil {
				wantWarnings = 3
			}
			if got := logs.FilterLevelExact(zap.WarnLevel).Len(); got != wantWarnings {
				t.Fatalf("got %d warnings, want %d", got, wantWarnings)
			}
		})
	}
}
