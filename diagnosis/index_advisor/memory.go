package index_advisor

import (
	"io/fs"
	"math"
	"os"
	"path"
	"runtime/metrics"
	"strconv"
	"strings"

	"go.uber.org/zap"
)

const fallbackMemoryLimit = 4 << 30 // 4 GiB

// Use the smallest available ceiling. An unset GOMEMLIMIT is MaxInt64.
func collectionMemoryLimit(root fs.FS, goLimit int64) (uint64, string) {
	var limit uint64
	var source string
	consider := func(n uint64, name string) {
		if n > 0 && n < math.MaxInt64 && (limit == 0 || n < limit) {
			limit, source = n, name
		}
	}
	if goLimit > 0 {
		consider(uint64(goLimit), "GOMEMLIMIT")
	}
	info, _ := fs.ReadFile(root, "proc/meminfo")
	for line := range strings.SplitSeq(string(info), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, _ := strconv.ParseUint(fields[1], 10, 64)
				consider(kb*1024, "MemTotal")
			}
			break
		}
	}

	// Containers may expose their own cgroup at the mount root, or a nested
	// path. A parent can impose a lower limit than the process's own group.
	v2, v1 := "/", "/"
	data, _ := fs.ReadFile(root, "proc/self/cgroup")
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		if fields[1] == "" {
			v2 = fields[2]
		} else if strings.Contains(","+fields[1]+",", ",memory,") {
			v1 = fields[2]
		}
	}
	check := func(mount, group, file string) {
		for dir := path.Clean("/" + group); ; dir = path.Dir(dir) {
			name := path.Join(mount, dir, file)
			if data, err := fs.ReadFile(root, name); err == nil {
				if n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
					consider(n, name)
				}
			}
			if dir == "/" {
				break
			}
		}
	}
	check("sys/fs/cgroup", v2, "memory.max")
	check("sys/fs/cgroup/memory", v1, "memory.limit_in_bytes")
	if limit == 0 {
		return fallbackMemoryLimit, "fallback"
	}
	return limit, source
}

func processMemoryBytes() uint64 {
	// The second field is resident pages for this process, excluding the
	// diagnostic TiDB sidecar and other processes on the host.
	if data, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) >= 2 {
			if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil && pages > 0 {
				return pages * uint64(os.Getpagesize())
			}
		}
	}
	// Without procfs, approximate resident usage with Go-managed memory.
	s := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64() - s[1].Value.Uint64()
}

const memoryWatermarkPercent = 80

// Each recommendation request owns its monitor. Once tripped, never resume
// collection, even if the next GC reduces the resident set.
type sampleCollector struct {
	*SQLRecommendIndexRepository
	watermark uint64
	usage     func() uint64
	stopped   bool
	peakBytes uint64

	// Accepted rows before window deduplication and digest aggregation.
	slow, current, history sourceCount

	// Counters since the last measurement, including filtered rows.
	headroom     uint64
	scannedRows  int
	scannedBytes uint64
}

func newSampleCollector(r *SQLRecommendIndexRepository, limit uint64, usage func() uint64) *sampleCollector {
	return &sampleCollector{
		SQLRecommendIndexRepository: r,
		watermark:                   limit/100*memoryWatermarkPercent + limit%100*memoryWatermarkPercent/100,
		usage:                       usage,
	}
}

func (c *sampleCollector) checkMemory() bool {
	if c.stopped || c.watermark == 0 {
		return c.stopped
	}
	used := c.usage()
	c.peakBytes = max(c.peakBytes, used)
	if used > c.watermark {
		c.stopped = true
		c.logger.Warn("stop SQL collection at memory watermark; continue with collected samples",
			zap.Uint64("used_bytes", used), zap.Uint64("watermark_bytes", c.watermark))
	} else {
		c.headroom = c.watermark - used
		c.scannedRows, c.scannedBytes = 0, 0
	}
	return c.stopped
}

// Use decoded bytes to schedule extra checks near the watermark. Only a
// measurement can stop collection, since earlier rows may already be freed.
func (c *sampleCollector) checkAfterScan(sample *recommendIndexSample, flushed bool) bool {
	if c.watermark == 0 {
		return false
	}
	c.scannedRows++
	c.scannedBytes += uint64(len(sample.SQL) + len(sample.Schema) + len(sample.Digest) +
		len(sample.Instance) + len(sample.WindowStart) + len(sample.LastSeen))
	if flushed || c.scannedRows >= sampleBatchSize || c.scannedBytes >= sampleBatchMaxBytes || c.scannedBytes > c.headroom {
		return c.checkMemory()
	}
	return false
}
