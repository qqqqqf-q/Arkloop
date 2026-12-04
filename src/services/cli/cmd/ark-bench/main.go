// ark-bench 在进程内启动 desktop 后端，经 CLI 的 runner 链路并发执行 run，
// 采样 SQLite 写令牌统计，输出错误率、耗时与锁竞争报告。
// LLM 由 flowmock 回放，provider 指向 -llm-base-url。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	desktopruntime "arkloop/services/desktop/runtime"
	"arkloop/services/shared/database/sqlitepgx"
	"arkloop/services/shared/desktop"
)

type options struct {
	runs        int
	concurrency int
	workers     int
	prompt      string
	persona     string
	runTimeout  time.Duration
	llmBaseURL  string
	llmAPIKey   string
	llmModel    string
	apiPort     int
	workDir     string
	keep        bool
	reportPath  string
	sampleEvery time.Duration
	verbose     bool
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	opts, err := parseFlags(os.Args[1:])
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cleanup, err := isolateEnv(&opts)
	if err != nil {
		return err
	}
	defer cleanup()

	runtimeCtx, cancelRuntime := context.WithCancel(ctx)
	runtimeErr := make(chan error, 1)
	go func() {
		runtimeErr <- desktopruntime.Run(runtimeCtx, desktopruntime.Options{Component: "ark-bench", Quiet: !opts.verbose})
	}()
	defer func() {
		cancelRuntime()
		<-runtimeErr
	}()

	if err := waitReady(ctx, runtimeErr); err != nil {
		return err
	}
	executor, ok := desktop.GetSharedSQLiteWriteExecutor().(*sqlitepgx.SerialWriteExecutor)
	if !ok {
		return errors.New("shared sqlite write executor is not SerialWriteExecutor")
	}

	report, err := runBench(ctx, opts, executor)
	if err != nil {
		return err
	}
	return writeReport(report, opts.reportPath, os.Stdout)
}

func parseFlags(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("ark-bench", flag.ContinueOnError)
	fs.IntVar(&o.runs, "n", 100, "total runs")
	fs.IntVar(&o.concurrency, "c", 8, "concurrent clients")
	fs.IntVar(&o.workers, "worker-concurrency", 0, "desktop worker concurrency, 0 follows -c (max 32)")
	fs.StringVar(&o.prompt, "prompt", "先用 todo_write 记两条待办，然后用一句话介绍 SQLite。", "prompt for every run, must match corpus.ndjson")
	fs.StringVar(&o.persona, "persona", "", "persona_id")
	fs.DurationVar(&o.runTimeout, "run-timeout", 3*time.Minute, "per-run timeout")
	fs.StringVar(&o.llmBaseURL, "llm-base-url", "http://127.0.0.1:8787/v1", "OpenAI-compatible base URL")
	fs.StringVar(&o.llmAPIKey, "llm-api-key", "fm-bench-instant", "API key sent to the LLM endpoint")
	fs.StringVar(&o.llmModel, "llm-model", "DeepSeek/deepseek-flash", "model name, must match corpus.ndjson")
	fs.IntVar(&o.apiPort, "api-port", 0, "local api port, 0 picks a free port")
	fs.StringVar(&o.workDir, "work-dir", "", "isolated HOME/data dir, empty creates a temp dir")
	fs.BoolVar(&o.keep, "keep", false, "keep the temp work dir")
	fs.StringVar(&o.reportPath, "report", "", "write JSON report to this path")
	fs.DurationVar(&o.sampleEvery, "sample", time.Second, "write lock sampling interval")
	fs.BoolVar(&o.verbose, "verbose", false, "show runtime logs")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if o.runs <= 0 || o.concurrency <= 0 {
		return o, errors.New("-n and -c must be positive")
	}
	if o.workers <= 0 {
		o.workers = min(o.concurrency, 32)
	}
	return o, nil
}

// isolateEnv 把 HOME 与数据目录指到独立目录：desktop runtime 会写 ~/.arkloop 下的 token 与端口文件，
// 不隔离会覆盖本机正在使用的 desktop。
func isolateEnv(o *options) (func(), error) {
	dir := o.workDir
	created := false
	if dir == "" {
		tmp, err := os.MkdirTemp("", "ark-bench-")
		if err != nil {
			return nil, err
		}
		dir, created = tmp, true
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	o.workDir = dir
	if o.apiPort == 0 {
		port, err := freePort()
		if err != nil {
			return nil, err
		}
		o.apiPort = port
	}
	env := map[string]string{
		"HOME":                                    dir,
		"ARKLOOP_DATA_DIR":                        filepath.Join(dir, ".arkloop"),
		"ARKLOOP_API_GO_ADDR":                     net.JoinHostPort("127.0.0.1", strconv.Itoa(o.apiPort)),
		"ARKLOOP_DESKTOP_WORKER_CONCURRENCY":      strconv.Itoa(o.workers),
		"ARKLOOP_MAX_CONCURRENT_RUNS_PER_ACCOUNT": strconv.Itoa(max(o.concurrency*2, 10)),
	}
	for k, v := range env {
		if err := os.Setenv(k, v); err != nil {
			return nil, err
		}
	}
	if os.Getenv("ARKLOOP_PERSONAS_ROOT") == "" {
		if root := findUp("src", "personas"); root != "" {
			_ = os.Setenv("ARKLOOP_PERSONAS_ROOT", root)
		}
	}
	return func() {
		if created && !o.keep {
			_ = os.RemoveAll(dir)
		}
	}, nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func findUp(parts ...string) string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		candidate := filepath.Join(append([]string{dir}, parts...)...)
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func waitReady(ctx context.Context, runtimeErr <-chan error) error {
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ready := make(chan error, 1)
	go func() { ready <- desktop.WaitAPIReady(waitCtx) }()
	select {
	case err := <-ready:
		return err
	case err := <-runtimeErr:
		if err == nil {
			err = errors.New("desktop runtime exited before ready")
		}
		return err
	}
}

func writeReport(r report, path string, out io.Writer) error {
	printSummary(out, r)
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}
