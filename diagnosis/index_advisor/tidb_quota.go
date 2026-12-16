package index_advisor

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"time"

	"go.uber.org/zap"
)

const tidbMemoryQuery = "SELECT MEMORY_TOTAL, MEMORY_LIMIT, @@SESSION.tidb_mem_quota_query FROM information_schema.memory_usage"
const tidbQuotaPercent = 70

// Read the diagnostic server's memory on the same connection as the source
// query. This budget is independent of the collector's own Go memory limit.
func (c *sampleCollector) setCollectionQuota(ctx context.Context, conn *sql.Conn) func() {
	var total, limit, previous int64
	err := conn.QueryRowContext(ctx, tidbMemoryQuery).Scan(&total, &limit, &previous)
	if err != nil || (total <= 0 && limit <= 0) {
		c.logger.Warn("cannot determine TiDB memory; using existing session quota",
			zap.Error(err), zap.Int64("memory_total", total), zap.Int64("memory_limit", limit))
		return nil
	}
	budget := total
	if budget <= 0 {
		budget = limit
	}
	quota := budget/100*tidbQuotaPercent + budget%100*tidbQuotaPercent/100
	if quota == previous {
		return nil
	}
	set := func(ctx context.Context, bytes int64) error {
		_, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION tidb_mem_quota_query = %d", bytes))
		return err
	}
	if err := set(ctx, quota); err != nil {
		c.logger.Warn("cannot set TiDB memory quota; using existing session quota",
			zap.Int64("quota_bytes", quota), zap.Error(err))
		return nil
	}
	c.logger.Info("configured TiDB collection query memory quota",
		zap.Int64("memory_total", total), zap.Int64("memory_limit", limit),
		zap.Int64("tidb_mem_quota_query", quota))
	return func() {
		// The source query may have timed out. Do not return a changed
		// session to the pool if restoring its original quota fails.
		resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := set(resetCtx, previous); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			c.logger.Warn("cannot restore TiDB session quota; discarding connection", zap.Error(err))
		}
	}
}
