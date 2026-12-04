package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"arkloop/services/cli/internal/apiclient"
	"arkloop/services/cli/internal/runner"
	"arkloop/services/cli/internal/sse"
	"arkloop/services/shared/database/sqlitepgx"
)

const benchProviderName = "bench"

type runRecord struct {
	RunID      string `json:"run_id,omitempty"`
	Status     string `json:"status"`
	DurationMs int64  `json:"duration_ms"`
	ToolCalls  int    `json:"tool_calls"`
	ErrorClass string `json:"error_class,omitempty"`
	Error      string `json:"error,omitempty"`
}

type lockSample struct {
	ElapsedMs int64  `json:"elapsed_ms"`
	Waiting   int64  `json:"waiting"`
	Held      bool   `json:"held"`
	HeldForMs int64  `json:"held_for_ms"`
	Acquired  uint64 `json:"acquired"`
	Busy      uint64 `json:"busy_errors"`
}

type latencySummary struct {
	P50Ms int64 `json:"p50_ms"`
	P95Ms int64 `json:"p95_ms"`
	P99Ms int64 `json:"p99_ms"`
	MaxMs int64 `json:"max_ms"`
}

type report struct {
	StartedAt   time.Time            `json:"started_at"`
	WallMs      int64                `json:"wall_ms"`
	Runs        int                  `json:"runs"`
	Concurrency int                  `json:"concurrency"`
	Workers     int                  `json:"worker_concurrency"`
	Model       string               `json:"model"`
	Completed   int                  `json:"completed"`
	Failed      int                  `json:"failed"`
	ErrorRate   float64              `json:"error_rate"`
	Throughput  float64              `json:"runs_per_sec"`
	Latency     latencySummary       `json:"latency"`
	ToolCalls   int                  `json:"tool_calls"`
	Errors      map[string]int       `json:"errors"`
	WriteLock   sqlitepgx.WriteStats `json:"write_lock"`
	PeakHeldMs  int64                `json:"peak_sampled_held_ms"`
	Samples     []lockSample         `json:"samples"`
	Records     []runRecord          `json:"records"`
}

func runBench(ctx context.Context, o options, executor *sqlitepgx.SerialWriteExecutor) (report, error) {
	client := apiclient.NewClient(fmt.Sprintf("http://127.0.0.1:%d", o.apiPort), os.Getenv("ARKLOOP_DESKTOP_TOKEN"))
	model, err := setupProvider(ctx, client, o)
	if err != nil {
		return report{}, err
	}

	before := executor.Stats()
	started := time.Now()
	sampleCtx, stopSampling := context.WithCancel(ctx)
	samplesCh := make(chan []lockSample, 1)
	go func() { samplesCh <- sampleLocks(sampleCtx, executor, started, o.sampleEvery) }()

	records := executeRuns(ctx, client, o, model)

	stopSampling()
	samples := <-samplesCh
	after := executor.Stats()
	return buildReport(o, model, started, time.Since(started), records, samples, before, after), nil
}

// setupProvider 在隔离库里建一个 OpenAI chat_completions provider，返回 run 用的 model selector。
func setupProvider(ctx context.Context, c *apiclient.Client, o options) (string, error) {
	provider, err := c.CreateLlmProvider(ctx, apiclient.CreateLlmProviderInput{
		Name:          benchProviderName,
		Provider:      "openai",
		APIKey:        o.llmAPIKey,
		BaseURL:       o.llmBaseURL,
		OpenAIAPIMode: "chat_completions",
	})
	if err != nil {
		return "", err
	}
	if err := c.CreateLlmProviderModel(ctx, provider.ID, o.llmModel); err != nil {
		return "", err
	}
	return benchProviderName + "^" + o.llmModel, nil
}

func executeRuns(ctx context.Context, c *apiclient.Client, o options, model string) []runRecord {
	records := make([]runRecord, o.runs)
	var next atomic.Int64
	var done atomic.Int64
	var wg sync.WaitGroup
	for range o.concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= o.runs || ctx.Err() != nil {
					return
				}
				records[i] = executeOne(ctx, c, o, model)
				if n := done.Add(1); n%10 == 0 || int(n) == o.runs {
					fmt.Fprintf(os.Stderr, "\r%d/%d", n, o.runs)
				}
			}
		}()
	}
	wg.Wait()
	fmt.Fprintln(os.Stderr)
	return records[:min(int(done.Load()), o.runs)]
}

func executeOne(ctx context.Context, c *apiclient.Client, o options, model string) runRecord {
	runCtx, cancel := context.WithTimeout(ctx, o.runTimeout)
	defer cancel()
	start := time.Now()
	var errorClass, errorMessage string
	onEvent := func(ev sse.Event) {
		if ev.Type != "run.failed" {
			return
		}
		// SSE 载荷是 {type, error_class, data: {error_class, message}}
		errorClass, _ = ev.Data["error_class"].(string)
		if inner, ok := ev.Data["data"].(map[string]any); ok {
			errorMessage, _ = inner["message"].(string)
		}
	}
	res, err := runner.Execute(runCtx, c, "", o.prompt, apiclient.RunParams{PersonaID: o.persona, Model: model}, onEvent, nil)
	rec := runRecord{DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		rec.Status = "client_error"
		rec.Error = err.Error()
		rec.ErrorClass = classifyClientError(err.Error())
		return rec
	}
	rec.RunID = res.RunID
	rec.Status = res.Status
	rec.ToolCalls = res.ToolCalls
	rec.Error = res.Error
	if rec.Error == "" {
		rec.Error = errorMessage
	}
	rec.ErrorClass = errorClass
	return rec
}

// classifyClientError 把请求阶段的错误归到能区分锁竞争和超时的类别。
func classifyClientError(msg string) string {
	switch {
	case strings.Contains(msg, "database is locked"), strings.Contains(msg, "SQLITE_BUSY"):
		return "sqlite.busy"
	case strings.Contains(msg, "context deadline exceeded"), strings.Contains(msg, "Client.Timeout"):
		return "client.timeout"
	case strings.Contains(msg, "http 429"):
		return "http.429"
	case strings.Contains(msg, "http 5"):
		return "http.5xx"
	default:
		return "client.other"
	}
}

func sampleLocks(ctx context.Context, e *sqlitepgx.SerialWriteExecutor, started time.Time, every time.Duration) []lockSample {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	out := []lockSample{}
	for {
		select {
		case <-ctx.Done():
			return out
		case <-ticker.C:
			s := e.Stats()
			out = append(out, lockSample{
				ElapsedMs: time.Since(started).Milliseconds(),
				Waiting:   s.Waiting,
				Held:      s.Held,
				HeldForMs: s.HeldFor.Milliseconds(),
				Acquired:  s.Acquired,
				Busy:      s.BusyErrors,
			})
		}
	}
}

func buildReport(o options, model string, started time.Time, wall time.Duration, records []runRecord, samples []lockSample, before, after sqlitepgx.WriteStats) report {
	r := report{
		StartedAt:   started,
		WallMs:      wall.Milliseconds(),
		Runs:        len(records),
		Concurrency: o.concurrency,
		Workers:     o.workers,
		Model:       model,
		Errors:      map[string]int{},
		WriteLock:   after,
		Samples:     samples,
		Records:     records,
	}
	// 写令牌统计是进程累计值；计数类字段扣掉压测前的 setup 写入，分布保留全程。
	r.WriteLock.Acquired -= before.Acquired
	r.WriteLock.AcquireFailed -= before.AcquireFailed
	r.WriteLock.BusyErrors -= before.BusyErrors
	r.WriteLock.LockedErrors -= before.LockedErrors

	durations := make([]int64, 0, len(records))
	for _, rec := range records {
		durations = append(durations, rec.DurationMs)
		r.ToolCalls += rec.ToolCalls
		if rec.Status == "completed" {
			r.Completed++
			continue
		}
		r.Failed++
		key := rec.Status
		if rec.ErrorClass != "" {
			key += ":" + rec.ErrorClass
		}
		r.Errors[key]++
	}
	if len(records) > 0 {
		r.ErrorRate = float64(r.Failed) / float64(len(records))
	}
	if wall > 0 {
		r.Throughput = float64(r.Completed) / wall.Seconds()
	}
	r.Latency = summarize(durations)
	for _, s := range samples {
		r.PeakHeldMs = max(r.PeakHeldMs, s.HeldForMs)
	}
	return r
}

func summarize(values []int64) latencySummary {
	if len(values) == 0 {
		return latencySummary{}
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	at := func(q float64) int64 { return sorted[int(float64(len(sorted)-1)*q)] }
	return latencySummary{P50Ms: at(0.50), P95Ms: at(0.95), P99Ms: at(0.99), MaxMs: sorted[len(sorted)-1]}
}

func printSummary(w io.Writer, r report) {
	ms := func(d time.Duration) string { return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000) }
	fmt.Fprintf(w, "runs=%d c=%d workers=%d model=%s wall=%.1fs\n", r.Runs, r.Concurrency, r.Workers, r.Model, float64(r.WallMs)/1000)
	fmt.Fprintf(w, "completed=%d failed=%d error_rate=%.2f%% throughput=%.2f runs/s tool_calls=%d\n",
		r.Completed, r.Failed, r.ErrorRate*100, r.Throughput, r.ToolCalls)
	fmt.Fprintf(w, "run latency     p50=%dms p95=%dms p99=%dms max=%dms\n", r.Latency.P50Ms, r.Latency.P95Ms, r.Latency.P99Ms, r.Latency.MaxMs)
	wl := r.WriteLock
	fmt.Fprintf(w, "write lock wait p50=%s p95=%s p99=%s max=%s n=%d\n", ms(wl.Wait.P50), ms(wl.Wait.P95), ms(wl.Wait.P99), ms(wl.Wait.Max), wl.Wait.Count)
	fmt.Fprintf(w, "write lock hold p50=%s p95=%s p99=%s max=%s n=%d\n", ms(wl.Hold.P50), ms(wl.Hold.P95), ms(wl.Hold.P99), ms(wl.Hold.Max), wl.Hold.Count)
	fmt.Fprintf(w, "acquired=%d acquire_failed=%d peak_waiting=%d peak_sampled_held=%dms sqlite_busy=%d sqlite_locked=%d\n",
		wl.Acquired, wl.AcquireFailed, wl.PeakWaiting, r.PeakHeldMs, wl.BusyErrors, wl.LockedErrors)
	if len(r.Errors) == 0 {
		return
	}
	keys := make([]string, 0, len(r.Errors))
	for k := range r.Errors {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return r.Errors[keys[i]] > r.Errors[keys[j]] })
	fmt.Fprintln(w, "errors:")
	for _, k := range keys {
		fmt.Fprintf(w, "  %5d  %s\n", r.Errors[k], k)
	}
	for _, rec := range r.Records {
		if rec.Status != "completed" && rec.Error != "" {
			fmt.Fprintf(w, "first error: %s\n", truncate(rec.Error, 300))
			return
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
