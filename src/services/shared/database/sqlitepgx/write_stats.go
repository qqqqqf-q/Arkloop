package sqlitepgx

import (
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// durationSampleCap 限制每类时长样本的保留数量，超出后按蓄水池抽样替换，内存恒定。
const durationSampleCap = 8192

// WriteStats 是写令牌与 SQLite 锁冲突的累计快照，供压测和诊断读取。
type WriteStats struct {
	Acquired      uint64        `json:"acquired"`
	AcquireFailed uint64        `json:"acquire_failed"`
	Waiting       int64         `json:"waiting"`
	PeakWaiting   int64         `json:"peak_waiting"`
	Held          bool          `json:"held"`
	HeldFor       time.Duration `json:"held_for_ns"`
	Wait          DurationStats `json:"wait"`
	Hold          DurationStats `json:"hold"`
	BusyErrors    uint64        `json:"busy_errors"`
	LockedErrors  uint64        `json:"locked_errors"`
}

type DurationStats struct {
	Count uint64        `json:"count"`
	P50   time.Duration `json:"p50_ns"`
	P95   time.Duration `json:"p95_ns"`
	P99   time.Duration `json:"p99_ns"`
	Max   time.Duration `json:"max_ns"`
}

type durationRecorder struct {
	mu      sync.Mutex
	count   uint64
	max     time.Duration
	samples []time.Duration
	rng     uint64
}

func (r *durationRecorder) add(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	if d > r.max {
		r.max = d
	}
	if len(r.samples) < durationSampleCap {
		r.samples = append(r.samples, d)
		return
	}
	r.rng = r.rng*6364136223846793005 + 1442695040888963407
	if idx := r.rng % r.count; idx < durationSampleCap {
		r.samples[idx] = d
	}
}

func (r *durationRecorder) snapshot() DurationStats {
	r.mu.Lock()
	sorted := append([]time.Duration(nil), r.samples...)
	out := DurationStats{Count: r.count, Max: r.max}
	r.mu.Unlock()
	if len(sorted) == 0 {
		return out
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	out.P50 = percentile(sorted, 0.50)
	out.P95 = percentile(sorted, 0.95)
	out.P99 = percentile(sorted, 0.99)
	return out
}

func percentile(sorted []time.Duration, q float64) time.Duration {
	idx := int(float64(len(sorted)-1) * q)
	return sorted[idx]
}

// SQLite 层的 BUSY/LOCKED 与写令牌无关：读连接、checkpoint 或写令牌之外的写都可能触发，单独计数。
var (
	sqliteBusyErrors   atomic.Uint64
	sqliteLockedErrors atomic.Uint64
)

func recordSQLiteLockError(err error) {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return
	}
	switch se.Code() & 0xff {
	case sqlite3.SQLITE_BUSY:
		sqliteBusyErrors.Add(1)
	case sqlite3.SQLITE_LOCKED:
		sqliteLockedErrors.Add(1)
	}
}
