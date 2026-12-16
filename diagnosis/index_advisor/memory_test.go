package index_advisor

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"math"
	"slices"
	"testing"
	"testing/fstest"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestCollectionMemoryLimit(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		name    string
		files   map[string]string
		goLimit int64
		want    uint64
	}{
		{"v2 parent", map[string]string{
			"proc/self/cgroup":                 "0::/pod/job\n",
			"sys/fs/cgroup/pod/job/memory.max": "max\n",
			"sys/fs/cgroup/pod/memory.max":     "4294967296\n",
		}, math.MaxInt64, 4 * gib},
		{"v2 mount root", map[string]string{
			"sys/fs/cgroup/memory.max": "2147483648",
		}, 3 * gib, 2 * gib},
		{"v1 memory controller", map[string]string{
			"proc/self/cgroup": "2:cpu:/user\n3:memory:/pod/job\n",
			"sys/fs/cgroup/memory/pod/job/memory.limit_in_bytes": "1073741824",
		}, math.MaxInt64, gib},
		{"runtime limit", map[string]string{"sys/fs/cgroup/memory.max": "4294967296"}, 3 * gib, 3 * gib},
		{"unlimited container", map[string]string{"sys/fs/cgroup/memory.max": "max"}, math.MaxInt64, 8 * gib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fstest.MapFS{"proc/meminfo": {Data: []byte("MemTotal: 8388608 kB\n")}}
			for name, text := range tc.files {
				root[name] = &fstest.MapFile{Data: []byte(text)}
			}
			got, source := collectionMemoryLimit(root, tc.goLimit)
			if got != tc.want {
				t.Fatalf("limit %d from %s, want %d", got, source, tc.want)
			}
		})
	}
}

func TestCollectionMemoryFallback(t *testing.T) {
	limit, source := collectionMemoryLimit(fstest.MapFS{}, math.MaxInt64)
	if limit != 4<<30 || source != "fallback" {
		t.Fatalf("unexpected fallback: %d from %s", limit, source)
	}
	repo := NewSQLRecommendIndexRepository(nil, zap.NewNop())
	collector := newSampleCollector(repo, limit, func() uint64 { return 3500 << 20 })
	if collector.watermark != 3_435_973_836 || !collector.checkMemory() {
		t.Fatalf("expected active 80%% watermark, got %d", collector.watermark)
	}
}

func TestCollectionStopsAtMemoryWatermark(t *testing.T) {
	queries := []string{slowQueryQuery(""), currentSummaryQuery, historySummaryQuery}
	for _, tc := range []struct {
		name   string
		stopAt int // Number of queries opened before exceeding the threshold.
	}{
		{"before first source", 0},
		{"mid slow query", 1},
		{"mid current", 2},
		{"mid history", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slow := &sampleRows{width: 5, rows: [][]driver.Value{{"app", "a", "select slow", 0.1, "10:00"}}}
			current := &sampleRows{width: 11, rows: [][]driver.Value{{"app", "b", "select current", 1, 2, 0, 0, "tidb", "10:00", "10:01", "app.t"}}}
			history := &sampleRows{width: 11, rows: [][]driver.Value{{"app", "c", "select history", 1, 1, 0, 0, "tidb", "09:00", "09:03", "app.t"}}}
			rows := []*sampleRows{slow, current, history}
			if tc.stopAt > 0 {
				last := rows[tc.stopAt-1]
				last.rows = append(last.rows, last.rows[0])
			}
			source := &sampleDB{results: map[string]driver.Rows{queries[0]: slow, queries[1]: current, queries[2]: history}}
			db := sql.OpenDB(source)
			defer db.Close()
			repo := NewSQLRecommendIndexRepository(db, zap.NewNop())
			// Exactly 80% is allowed. Cross after scanning one row in the
			// target source, before the batch fills.
			collector := newSampleCollector(repo, 1000, func() uint64 {
				if len(source.queries) == tc.stopAt && (tc.stopAt == 0 || len(rows[tc.stopAt-1].rows) == 1) {
					return 801
				}
				return 800
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got, err := collector.collect(ctx)
			if err != nil || !collector.stopped || ctx.Err() != nil || !slices.Equal(source.queries, queries[:tc.stopAt]) {
				t.Fatalf("collection err=%v stopped=%v parent=%v queries=%d", err, collector.stopped, ctx.Err(), len(source.queries))
			}
			if len(got) != tc.stopAt || tc.stopAt > 0 && len(rows[tc.stopAt-1].rows) != 1 {
				t.Fatalf("unexpected candidates: %+v", got)
			}
			runner := &fakeRecommendationRunner{}
			if _, err := recommendSamples(ctx, got, runner, zap.NewNop()); err != nil || !slices.Equal(runner.calls, []string{"select slow", "select current", "select history"}[:tc.stopAt]) {
				t.Fatalf("recommendations err=%v calls=%v", err, runner.calls)
			}
		})
	}
}

func TestCollectionMemoryAfterBatch(t *testing.T) {
	slow := &sampleRows{width: 5, rows: slices.Repeat([][]driver.Value{{"app", "a", "select slow", 0.1, "10:00"}}, sampleBatchSize+1)}
	source := &sampleDB{results: map[string]driver.Rows{slowQueryQuery(""): slow}}
	db := sql.OpenDB(source)
	defer db.Close()
	core, logs := observer.New(zap.InfoLevel)
	repo := NewSQLRecommendIndexRepository(db, zap.New(core))
	peakSeen := false
	collector := newSampleCollector(repo, 4<<30, func() uint64 {
		if len(slow.rows) == 1 && !peakSeen {
			peakSeen = true
			return 3500 << 20
		}
		return 1 << 30
	})
	got, err := collector.collect(context.Background())
	if err != nil || len(got) != 1 || got[0].ExecCount != sampleBatchSize || len(slow.rows) != 1 || len(source.queries) != 1 {
		t.Fatalf("unexpected batch at watermark: %+v, %v", got, err)
	}
	entries := logs.FilterMessage("index recommendation SQL collection complete").All()
	if len(entries) != 1 {
		t.Fatalf("expected one summary after early stop, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["memory_start_mib"] != 1024.0 || fields["memory_end_mib"] != 1024.0 ||
		fields["memory_peak_mib"] != 3500.0 || fields["memory_peak_increase_mib"] != 2476.0 ||
		fields["stopped_by_memory_watermark"] != true || fields["total"] != int64(sampleBatchSize) ||
		fields["cluster_slow_query"] != int64(sampleBatchSize) || fields["sql_count_after_aggregated"] != int64(1) {
		t.Fatalf("unexpected early stop summary: %v", fields)
	}
}
