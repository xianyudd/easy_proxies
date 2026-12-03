# Pool Allocation and Instance Lifetime

## Guarantees

Derived from EP-05: build one pool per node without allocating unused random state; keep random scheduling safe under concurrent requests; signal cancellation for retired or failed sing-box instances without canceling the manager; reject unsupported uTLS fingerprints before starting an instance.

| Check | Command or fixture | Before | After |
| --- | --- | --- | --- |
| Single-member construction stays below the local 1 KiB/op allocation budget | `go test ./internal/outbound/pool -run '^$' -bench '^BenchmarkNewSingleMemberPool$' -benchmem` | 5,912 B/op, 9 allocs/op | 456 B/op, 7 allocs/op |
| Random selection under eight concurrent callers returns only eligible candidates | `go test -race ./internal/outbound/pool -run '^TestSelectMemberRandomConcurrent$'` | Existing behavior retained | Pass (also exercised in the full package race run) |
| Outbound context is canceled on successful close or constructor error, but the parent stays active | `go test ./internal/boxmgr -run '^TestNewBoxRecoverCancelsInstanceContext$' -v` | Both cases failed: `abandoned instance did not cancel its outbound context` | Both pass using the real sing-box constructor |
| Canceling an instance does not turn a healthy node into a failed startup probe | `go test ./internal/outbound/pool -run '^TestCanceledStartupProbeKeepsNodeHealth$'` | The canceled dial set `Available:false` and recorded `context canceled` as a failure | Pass in 30 runs |
| An unsupported fingerprint is skipped for a subscription node, rejects a node with a local-source reference, and rejects `upstream_proxy` without echoing the fingerprint value | `go test ./internal/builder -run '^TestBuildRejectsUnsupportedUTLSBeforeConstruction$' -v` | All three assertions failed: invalid options reached sing-box or the configuration was accepted | All three pass; a supported outbound is retained |

## Isolated Comparison

Go 1.26.10, six production build tags, 200 synthetic nodes with only loopback networking, hybrid mode with GeoIP and Android routing, 10 reloads with unchanged configuration. After the last reload, wait 3 seconds, call `debug.FreeOSMemory`, and sample live heap after GC and RSS from `smaps_rollup`.

| Metric | Baseline | Both changes |
| --- | ---: | ---: |
| Live heap at startup | 4.79 MiB | 3.83 MiB |
| Live heap after ten reloads and reclamation | 20.68 MiB | 14.11 MiB |
| RSS after ten reloads and reclamation | 69.16 MiB | 59.41 MiB |
| Goroutines at the final sample | 259 | 259 |

This is a short, controlled comparison, not a production estimate. It does not exercise real traffic or background refresh and quality jobs. The cancellation regression proves the ownership signal is sent, not that every dependency immediately exits or that the production RSS is resolved. The RNG-only comparison reached 14.18 MiB live heap, so the measured heap reduction is primarily attributable to removing per-pool random state.

## Failed-Constructor Comparison

Start with 200 valid loopback-only nodes, including 10 AnyTLS nodes placed before the first invalid outbound. Perform three reloads with the same 200 valid nodes plus 21 nodes with an unsupported uTLS fingerprint. Each failed construction removes one outbound before retrying. After the last reload, wait 40 seconds, call `debug.FreeOSMemory`, and record `runtime.MemStats.HeapAlloc`, a heap profile, and goroutine stacks.

| Metric | Baseline | Both changes |
| --- | ---: | ---: |
| Live heap at startup | 4.90 MiB | 3.85 MiB |
| Live heap after three reloads and reclamation | 74.70 MiB | 4.76 MiB |
| AnyTLS cleanup goroutines after reclamation | 640 | 10 |
| Log observer goroutines after reclamation | 64 | 64 |

The baseline retains 630 extra AnyTLS cleanup goroutines (`3 x 21 x 10`). When an outbound constructor fails, `sing-box.New` returns an error without a box to close. AnyTLS clients constructed earlier have already started idle-session cleanup loops. Each loop retains its client and associated outbound state and checks cancellation after sleeping. Giving each attempt its own cancellable context lets the abandoned loops exit on their next check. In a separate single-reload baseline control, replacing the AnyTLS nodes with SOCKS5 left 5.07 MiB of live heap and no AnyTLS cleanup loops. Moving the AnyTLS nodes later in the outbound list also reduced retention, because fewer failed attempts reached those constructors. The per-reload cost depends on outbound order. This comparison predates fingerprint validation and intentionally exercises the constructor retry path that remains for other errors.

In the settled baseline heap profile, `inuse_space` attributed about 10.8 MiB directly to dialer allocations, 8.9 MiB to DNS cache structures, 5.5 MiB to TLS clients, and 5.2 MiB to listeners. These are allocation sites, not a reference graph. The goroutine stacks, cancellation test, and SOCKS5 control establish the retention mechanism. The patch does not prevent the rebuilds or stop the separate log observers: even after the baseline manager closed and its parent context was canceled, 63 log observers remained, with roughly 0.25 MiB attributed to associated allocations in that sample.

## Deployment Observation

After restarting the previous build, one scheduled refresh reused cached subscription nodes and succeeded after 21 failed constructions. See the sampled memory below. A restart can reclaim memory by itself; measurements across a restart cannot isolate a patch's effect.

| Second-refresh sample | RSS | Anonymous PSS | File-backed PSS | Go reserved (Clash API) | Tracked connections |
| --- | ---: | ---: | ---: | ---: | ---: |
| Last before refresh | 108.57 MiB | 88.62 MiB | 19.93 MiB | 83.20 MiB | 0 |
| First after completion | 114.81 MiB | 90.46 MiB | 24.34 MiB | 85.95 MiB | 0 |
| Highest RSS sampled in the first minute | 154.65 MiB | 130.27 MiB | 24.37 MiB | Unavailable | Unavailable |
| About six minutes later | 135.80 MiB | 110.86 MiB | 24.93 MiB | 106.56 MiB | 0 |
| About ten minutes later | 139.98 MiB | 114.97 MiB | 25.00 MiB | 111.66 MiB | 0 |

RSS measures resident pages, and the Clash API reports Go runtime memory retained from the OS for the heap and stacks, including unused heap space. Neither measures how many objects are still referenced. The ten-minute offset includes about 26.35 MiB of anonymous PSS and 5.07 MiB of file-backed PSS. There is no production heap profile to attribute that offset to specific objects. The isolated test establishes one retention bug triggered by the same kind of failed construction. It does not account for the whole production footprint or show that the ten-minute offset is permanent.

### First scheduled refresh after the fix

The refresh completed without an API-reported error. Logs recorded one completed reload, 21 unsupported fingerprints skipped before construction, and zero matching constructor failures. All 53 samples were from the same process; no refresh or GC was forced. Log observer cleanup, accepted connection shutdown, and expired cache eviction were not changed in this rollout.

| Sample | RSS | Anonymous PSS | Swap | Anonymous PSS + Swap | Go retained |
| --- | ---: | ---: | ---: | ---: | ---: |
| Before refresh | 63.53 MiB | 45.55 MiB | 13.50 MiB | 59.05 MiB | 52.40 MiB |
| First sample after completion | 63.98 MiB | 40.16 MiB | 10.88 MiB | 51.03 MiB | 45.08 MiB |
| Highest sampled RSS in the first minute after completion | 66.16 MiB | 42.26 MiB | 10.82 MiB | 53.08 MiB | 46.62 MiB |
| About 16 minutes after completion | 46.03 MiB | 31.26 MiB | 15.95 MiB | 47.20 MiB | 40.34 MiB |

Swap was higher in the final sample, but anonymous PSS plus Swap and Go retained memory were both lower than before refresh. This single cycle did not raise the observed memory baseline. The Clash API reported zero tracked connections in the samples, so the result does not establish behavior under traffic or across repeated refreshes.

## Reproducing the EP-06A Baseline

The opt-in fixture `TestMemoryReloadBaseline` (in `internal/boxmgr/memory_baseline_test.go`) starts a real manager with 200 synthetic loopback nodes, including 10 AnyTLS nodes. It uses a temporary config path and rejects namespaces with a non-loopback interface. Run each sample in a fresh process and network namespace; Ubuntu/WSL must permit unprivileged user/network namespaces. The test reports `MEMORY_BASELINE` JSON with cumulative allocation during the work window, post-GC heap before and after work, reload duration, and remaining AnyTLS workers and log observers. After work, it waits 32 seconds for the pinned AnyTLS worker's 30-second cleanup interval before collecting. It skips by default.

Use Go 1.26.10 and the production tags; the example requires `ip`, `unshare`, and a cached dependency set when run offline:

```sh
export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOMAXPROCS=2 CGO_ENABLED=0
tags='with_utls with_quic with_grpc with_wireguard with_gvisor with_clash_api'
out=$(mktemp -d)
go test -c -tags "$tags" -p 2 -o "$out/boxmgr.test" ./internal/boxmgr
sample() {
  EP_MEMORY_BASELINE="$1" EP_MEMORY_IDLE_DURATION="${2:-}" \
    unshare --user --map-root-user --net sh -ec '
      ip link set lo up
      exec "$1" -test.run "^TestMemoryReloadBaseline$" -test.v -test.timeout=295s
    ' sh "$out/boxmgr.test"
}
sample reload > "$out/reload.log"
duration=$(perl -ne 'print $1,"s" if /^MEMORY_BASELINE .*"work_seconds":([0-9]+(?:\.[0-9]+)?)/' "$out/reload.log")
sample idle "$duration" > "$out/idle.log"
sample invalid-config > "$out/invalid-config.log"
```

`reload` performs ten normal reloads with the same effective config. `idle` preserves the running instance for the measured work duration; it does not simulate a real subscription fetch or a no-op commit. `invalid-config` performs three reloads with the same 21 unsupported fingerprints added. For the three-build comparison, use `go test -c -overlay ...` with file contents from `3c34c03`: replace only `internal/builder/builder.go` for the prevalidation-off build; also replace `internal/boxmgr/manager.go`, `internal/boxmgr/manager_recover_test.go`, and `internal/outbound/pool/pool.go` for the historical build. Use the same fixture from the worktree for all three. Compare validation skips and constructor retries from each synthetic log separately from elapsed time. Retain results locally, not production profiles or node data in Git.

### Matched comparison with unsupported fingerprints

Three independent runs per build, with three successful reloads per run. Allocation is the work-window `TotalAlloc` delta; heap is `HeapAlloc` after the settling wait and GC. Figures are medians, with min–max ranges in brackets. This fixture has a different protocol mix and sampling setup from the earlier profile run; compare the builds within this table.

| Build | Work-window allocation | Settled heap | Constructor retries | AnyTLS cleanup workers | Log observers |
| --- | ---: | ---: | ---: | ---: | ---: |
| Historical | 180.28 MiB [180.21–180.38] | 56.31 MiB [56.31–56.32] | 63 | 640 | 64 |
| Cancellation + pool RNG change | 177.06 MiB [176.97–177.07] | 3.71 MiB [3.71–3.73] | 63 | 10 | 64 |
| Same changes + fingerprint prevalidation | 25.80 MiB [25.80–25.80] | 3.22 MiB [3.22–3.22] | 0 | 10 | 1 |

The middle and current builds differ only in fingerprint prevalidation. Prevalidation reduces work-window allocation by 85.43% in this fixture and skips all 63 invalid items before construction. One remaining log observer belongs to the active instance; this result does not establish cleanup for other constructor errors. The historical-to-middle comparison includes the RNG change as well as cancellation. The tests had no real proxy traffic. Wall time varied across runs, and concurrent benchmark processes used separate network namespaces but shared the host; do not extrapolate a production latency or RSS reduction from these numbers.

### Normal reload versus keeping the instance running

Three matched pairs on the current build. Each reload sample completed ten normal reloads with unchanged config; each idle sample kept the instance running for the corresponding work-window duration. Both used the same settling wait and GC. Figures are medians, with min–max ranges in brackets.

| Mode | Work-window allocation | Settled heap | AnyTLS cleanup workers | Log observers |
| --- | ---: | ---: | ---: | ---: |
| Idle | 160 bytes [160–480] | 3.13 MiB [3.12–3.13] | 10 | 1 |
| Ten normal reloads | 87.15 MiB [87.14–87.16] | 3.33 MiB [3.33–3.33] | 10 | 1 |

Each normal reload accounts for about 8.7 MiB of cumulative allocation in this fixture. The settled heap difference was approximately 0.20 MiB, with no excess AnyTLS workers or log observers in these samples. Idle is a control: a future no-op subscription commit will still have fetch, comparison and persistence costs. No production behavior or production collection settings were changed for these tests.

## Wider Checks

- `go test -short -p 4 -json ./...`: 528 top-level tests passed; one live ECH test skipped.
- `go test -race -p 2 ./internal/boxmgr ./internal/outbound/pool` and `go vet -p 4 ./internal/boxmgr ./internal/outbound/pool`: passed.
- Production-tagged Go CLI build passed without deployment. No frontend files changed; no browser tests run.
- `go test -p 2 -coverprofile=... ./internal/boxmgr ./internal/outbound/pool`: 53.2% aggregate package statement coverage, below 80%; `newBoxRecover` is fully covered. The package total includes unchanged proxy forwarding and management paths.
- Final rollout candidate: `go test -short -p 3 ./...`, race checks and `go vet` for `./internal/builder ./internal/boxmgr ./internal/outbound/pool`, the targeted tests under `with_utls with_quic with_grpc with_wireguard with_gvisor with_clash_api`, the static Linux/amd64 build with those tags, and `git diff --check` passed. Package statement coverage was 52.8% in builder, 62.4% in boxmgr, and 30.6% in pool; the two fingerprint entry points each reached 100% statement coverage. No Git checkpoints were created.
- EP-06A fixture: `go test -short -count=1 -p 2 ./...`, the equivalent short run for boxmgr, builder and pool with the six production tags, and `go vet -p 2` for boxmgr with those tags passed. The opt-in fixture also passed all 15 final trial processes. Earlier harness attempts hit test or fixed-window time limits and were excluded from the comparisons.
