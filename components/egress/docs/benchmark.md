# Egress benchmark

**Prerequisites**: Docker, `curl` on the host. Domains: [`tests/hostname.txt`](../tests/hostname.txt) (one hostname per line; `#` and blank lines ignored). Run from `components/egress` or adjust paths.

---

## 1. `bench-dns-nft.sh`

**Compares**: plain **`curl`** container (**baseline**) → egress **`dns`** → egress **`dns+nft`**. Prints **Req/s**, **Avg**, **P50**, **P99**; percentages are vs **baseline**.

### Run

```bash
cd components/egress
./tests/bench-dns-nft.sh
```

Builds `opensandbox/egress:local` unless you set **`IMG=...`**. Optional: **`BENCH_SAMPLE_SIZE=n`** to use `n` random domains.

### View results

- **Terminal**: summary table at end.
- **Host `/tmp`**: `bench-e2e-baseline-total.txt`, `bench-e2e-dns-total.txt`, `bench-e2e-dns+nft-total.txt` (one **`time_total`** per line); `bench-e2e-{mode}-namelookup.txt`, `bench-e2e-{mode}-wall.txt`.

---

## 2. `bench-mitm-overhead.sh`

**Compares**: **`dns+nft`** without MITM vs **`dns+nft` + transparent mitmproxy**. Default **`BENCH_SCENARIOS=short,download`** — **`short`** = many HTTPS **HEAD**s; **`download`** = parallel **GET** to **`BENCH_DOWNLOAD_URL`** (default Cloudflare `__down` ~20 MiB).

### Run

```bash
cd components/egress
./tests/bench-mitm-overhead.sh
```

**`SKIP_BUILD=1`** skips image build; **`IMG`** is at the top of the script. One scenario only, e.g. **`BENCH_SCENARIOS=short`** or **`=download`**.

### View results

- **Terminal**: tables per scenario (latency / throughput vs no-MITM), plus **`E2E latency loss (avg time_total)`** in **ms/request** and **%**.
- **Host `/tmp`**:
  - Latency artifacts: `bench-mitm-*-short-*.txt`, `*-download-*.tsv`, `*-wall.txt`, etc.
  - **Container metrics** (always written): `bench-mitm-docker-stats-dns_nft.tsv`, `bench-mitm-docker-stats-dns_nft_mitm.tsv` — `unix_ts`, **`/proc/loadavg`** (load1/5/15, …), **`docker stats`** (CPUPerc, MemUsage, …). *`loadavg` inside the container often tracks the host; use for relative trends.*

---

## 3. Reference baselines (example runs)

Illustrative only — **same machine, same script**, not a SLA. **MITM** row = **`dns+nft` + transparent mitm**.

### `BENCH_SCENARIOS=download` (parallel GET, ~20 MiB, 4 streams, 1 round, 1 s sampling)

| Metric | `dns+nft` | + mitm |
|--------|-----------|--------|
| **CPUPerc** (docker) | Mostly **~2–5%**, max **~5.6%** | Often **~5–11%**, max **~10.9%** |
| **MemUsage** | **~9–18 MiB** | **~68–91 MiB** |
| **load1** | Up to **~0.23** | Spike **~0.66**, then **~0.4–0.6** |

**Takeaway**: ~**2×** peak CPU% and ~**5×** RSS vs no MITM in this trace.

### `BENCH_SCENARIOS=short` (HEAD storm; **sparse** rows if the phase is short)

Run profile (sample): `10 rounds × 40 URLs × 1 inflight = 400 requests`.

| Metric | `dns+nft` | + mitm |
|--------|-----------|--------|
| **Req/s** | **3.64** | **1.90** (**-47.6%**) |
| **Avg latency (time_total)** | **0.315 s** | **0.605 s** (**+91.9%**) |
| **P50 latency** | **0.136 s** | **0.143 s** (**+5.2%**) |
| **P99 latency** | **1.439 s** | **10.006 s** (**+595.2%**) |
| **E2E latency loss (avg)** | baseline | **+289.88 ms/request (+91.95%)** |

| Metric | `dns+nft` | + mitm |
|--------|-----------|--------|
| **CPUPerc** | Hot sample **~132%** | Hot sample **~232%** |
| **MemUsage** | **~6–10 MiB** | **~58–88 MiB** |

**`CPUPerc` > 100%** on multi-core is normal (container can use more than one core-equivalent per Docker’s metric).

**Takeaway**: this sample shows clear request-side overhead from transparent MITM, about **+289.88 ms/request** on average with throughput dropping to about half. `P50` is close to baseline while `P99` grows sharply, indicating tail-latency amplification. With only **40 requests**, tail metrics are timing-sensitive; use more rounds or more domains for stable P99.

CPU/memory trend remains consistent: peak CPU sample **~1.8×** (**232/132**), and RSS is much higher with mitmdump. For denser host/container telemetry, use longer runs or **`BENCH_DOCKER_STATS_INTERVAL=0.5`**.

## 4. Subject revision publication and worker baseline

These opt-in benchmarks measure the Python publication owner and the Go subject drain. Run them serially in Linux with the egress CI versions (Go 1.26.11 and Python 3.10) and the locked Python dependencies. Use the same CPU quota, memory limit, architecture, versions, and workload when comparing changes.

```bash
cd components/egress
egress_bench_venv="$(mktemp -d)"
python3.10 -m venv "$egress_bench_venv"
. "$egress_bench_venv/bin/activate"
python3 -m pip install -r requirements-mitmproxy.txt

python3 tests/bench_subject_revision.py --repeats 5 > subject-python.jsonl
SUBJECT_BENCH_SIZES=2,4096 go test -tags subjectbench ./internal/fastsandbox \
  -run '^TestSubjectBaselineQueueShape$' -bench '^BenchmarkSubjectEnqueue$' \
  -benchmem -benchtime=200ms -count=3
go test -tags subjectbench -run '^$' -bench '^BenchmarkSubjectRecordSnapshot$' -benchtime=100ms -count=5 ./internal/fastsandbox
go test -tags subjectbench -run '^$' -bench 'BenchmarkSubjectWorkerIPC$' -benchtime=1x -count=5 -timeout=60m ./internal/fastsandbox
SUBJECT_BENCH_SIZES=2 go test -tags subjectbench ./internal/fastsandbox -run '^$' \
  -bench '^BenchmarkSubjectReconcileBlocking$/^N=2$/^B=16$' \
  -benchtime=100x -count=3 -timeout=10m
```

Use `--gil-switch-seconds .001` or `.05` for a GIL switch-interval sensitivity run with the same reader workload. The default keeps the interpreter setting unchanged.

The default matrix is 1, 256, 1024, 2048, and 4096 subjects and 1, 16, and 256 bindings. `SUBJECT_BENCH_SIZES=1,256` narrows Go runs; `--subjects 1,256 --bindings 1,16` narrows Python runs. Worker benchmarks use a real Unix socket, the production Python receiver with TLS registries, and the production Go drain. Registration/setup and producer enqueue time are excluded from install throughput. Every subject receives a B-binding snapshot in the measured worker batch. The N=1 reconciliation case uses two subjects to measure interference.

Python setup uses real lifecycle registration and active-empty snapshots, with publication batched outside timing. Each subject has one source address and an empty connection registry; only the changed subject has B bindings. Commit timing excludes prepare/validation; the concurrent-reader workload includes both prepare and commit. `lookup` measures wall time inside a call. `reader_start_gap` also exposes scheduling/GIL pauses between calls; it includes the reader's measurement bookkeeping. Raw JSONL contains each repetition's p50, p99, max, writer CPU time, and operation counts. A background reader's throughput is affected by its timestamp/list bookkeeping. These results do not measure live TLS traffic, nft, persistence, or production request latency.

Count instrumentation is separate from latency timing. `--counts-only --assert-max-visits 0 --assert-max-publishes 1` checks incremental publication: no full entry-table traversal and at most one registry publication per operation. Default unit tests additionally count entry/source point accesses and teardown selection with unrelated live clients. These bounds are independent of total subject count; snapshot compilation and closing the selected subject’s own connections still depend on that subject’s bindings and connections. The tagged Go queue-shape test checks that coalescing preserves other subjects and FIFO position. Compare `BenchmarkSubjectEnqueue` results in `ns/op`, `B/op`, and `allocs/op` to measure append and coalescing costs at each queue size.

`BenchmarkSubjectReconcileBlocking` uses pre-registered subjects A and B. It drops one successful commit reply for A, then holds A's next readback for 250 ms outside the receiver's shared lock. The benchmark checks that B cannot complete before release and that B acknowledges the current iteration's snapshot after release. `other-wait-ns/op` averages the time from confirmed readback blocking to B's ACK and excludes the preceding retry delay. `b-ack-p50-ns` and `b-ack-p99-ns` are nearest-rank percentiles from B's enqueue time to the wake of its own ACK waiter, including time held behind A and B's own installation. Each run reports its independent sample count as `b-ack-samples` (100 with the command above).

Record host/container load, CPU throttling, and RSS alongside measurements. Go `ns/op` for worker batches is per batch; use `install-ns/op` and `installs/s` for per-subject comparisons.
