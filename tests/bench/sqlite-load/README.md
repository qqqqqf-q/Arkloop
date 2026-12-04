# SQLite 负载压测

flowmock 回放录制好的 LLM 响应（零成本），`ark-bench` 在进程内启动 desktop 后端，经 CLI 的 runner 并发跑 run，采样 SQLite 写令牌。

## 1. 启动 flowmock（OrbStack）

```bash
cd tests/bench/sqlite-load
docker compose up -d --build      # 源码默认取 ~/Documents/flowmock，可用 FLOWMOCK_SRC 覆盖
```

管理界面：http://127.0.0.1:8787 ，admin key 默认 `fm-admin-local`。

| key | 用途 |
| --- | --- |
| `fm-record` | 透传到上游并录制 |
| `fm-bench-instant` | 回放，时序压缩到 0.1%，LLM 不再是瓶颈 |
| `fm-bench-recorded` | 按录制时序回放 |

## 2. 录制（仓库已带 corpus.ndjson，只在需要新录制时执行）

上游是 OpenAI 兼容接口，默认指向宿主机 `127.0.0.1:8317` 的 relay；relay 校验 Host 头，所以 target 显式发送 `UPSTREAM_HOST`。

```bash
UPSTREAM_API_KEY=... docker compose up -d     # key 只进容器环境变量
cd ../../../src/services/cli
go run ./cmd/ark-bench -n 3 -c 1 -run-timeout 4m -llm-api-key fm-record \
  -llm-model DeepSeek/deepseek-flash \
  -prompt "先用 todo_write 记两条待办，然后用一句话介绍 SQLite。"
curl -s -H 'authorization: Bearer fm-admin-local' http://127.0.0.1:8787/api/export > ../../../tests/bench/sqlite-load/corpus.ndjson
docker compose up -d                          # 去掉 key 重启
```

导出时 flowmock 已把 authorization 头替换为 `[redacted]`。

## 3. 压测

```bash
cd src/services/cli
for c in 4 8 16 32; do
  go run ./cmd/ark-bench -n 200 -c $c -report /tmp/bench-c$c.json
done
```

`-prompt` / `-llm-model` 默认值与 corpus.ndjson 的录制一致；改了就要重新录，flowmock 按会话前缀匹配，不一致会退化为随机抽样。

## 报告字段

- `error_rate` / `errors`：run 终态非 completed 的比例，按 `status:error_class` 归类
- `latency`：单个 run 从建 thread 到终态的端到端耗时
- `write_lock.wait`：等待写令牌的时长分布
- `write_lock.hold`：持有写令牌（单次写或整段写事务）的时长分布
- `peak_waiting`：同时排队等写令牌的峰值
- `busy_errors` / `locked_errors`：SQLite 返回 `SQLITE_BUSY` / `SQLITE_LOCKED` 的次数
- `samples`：按 `-sample` 间隔采样的排队数与持有状态

每次运行使用独立临时 HOME 和数据目录，不触碰本机 `~/.arkloop`；`-keep` 保留现场。
