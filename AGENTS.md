# TallyMCP Engineering Guidelines (`AGENTS.md`)

## Priority #0 — NEVER HANG TALLYPRIME

**Preventing TallyPrime / Tally ERP 9 from hanging, freezing, or crashing is the single highest priority in this repository.**

TallyPrime's embedded XML server (`localhost:9000`) runs inside a **single-threaded C++ desktop application** that shares its main event loop and company data lock with the Windows GUI (keyboard, mouse, voucher entry, screen repaint). Every change to TallyMCP must treat Tally as a fragile, single-threaded resource and obey every invariant below without exception:

### Mandatory Anti-Hang Invariants

1. **Strict Single-Flight Execution (Zero Parallel Queries — Ever)**
   - Every outbound HTTP request to Tally MUST acquire `Client.querySem` (capacity `1`).
   - **No background goroutine, `/health` handler, tray poller, or helper may bypass `querySem`** to fire a parallel request into Tally.
   - `IsRunning()` MUST return cached state without probing Tally whenever `querySem` is held or during a post-timeout recovery pause, and MUST acquire `querySem` non-blockingly before probing when idle.
   - The HTTP transport MUST enforce `MaxConnsPerHost: 1` as a defense-in-depth socket cap.

2. **Disable HTTP Keep-Alives Against Tally (`Connection: close`)**
   - TallyPrime's port `9000` HTTP listener stalls on persistent/reused keep-alive sockets.
   - Always keep `DisableKeepAlives: true`, `MaxIdleConns: 0`, `MaxIdleConnsPerHost: -1` on Tally's `http.Transport`, and set `req.Close = true` on every outbound request to Tally.

3. **Rate Limit & Give Tally's Windows UI Breathing Room (`tallyPacer`)**
   - Never fire back-to-back queries without pacing. Every dispatch MUST pass through `tallyPacer.Wait(ctx)` (honoring `ctx.Done()`):
     - **Minimum inter-query spacing (`throttle_ms`, default `200ms`):** applied lazily before the *next* request so single isolated calls pay `0ms` extra latency while bursts leave Windows UI frames free.
     - **Adaptive proportional cooldown (`adaptive_cooldown_max_ms`, default `3000ms`):** after slow queries, pause `25%` of execution duration (capped at `3s`) so the accountant's UI stays responsive.
     - **Sustained RPM cap (`max_requests_per_minute`, default `60`):** sliding-window cap preventing runaway sync loops or agent bursts from saturating Tally.
     - **Escalating post-timeout recovery pause (`timeout_cooldown_ms`, default `5000ms`, scaling `1x → 2x → 3x` up to `15s`):** when a query times out, TallyPrime **does not abort** the in-flight C++ TDL query; pausing before the next dispatch prevents retry pile-ups and freeze spirals.

4. **NEVER Auto-Retry Timed-Out Queries**
   - Disconnecting an HTTP client does not cancel Tally's running TDL evaluation.
   - Automatic retries are ONLY permitted for `autoStart` on genuine connection-refused errors (`isConnectionRefused`), NEVER on `TALLY_QUERY_TIMEOUT` or `TALLY_QUEUE_TIMEOUT`.

5. **Keep TDL Queries Strictly Lean & Pushed Down**
   - Push date ranges (`SVFROMDATE` / `SVTODATE`), incremental cursors (`$$Number:$AlterID > N`), and parent filters (`<CHILDOF>`) into Tally's TDL query.
   - **Avoid wildcard `.*` dumps on high-volume sub-collections** (especially `AllLedgerEntries.*`, `AllInventoryEntries.*`, `BillAllocations.*`). Explicitly list only the exact fields unmarshaled by Go structs so Tally doesn't serialize dozens of unused internal/audit/UDF sub-objects.
   - Never export unbounded full-company voucher histories unless explicitly requested; log a warning when `entity_type=vouchers` has neither date bounds nor `since_alter_id > 0`.

6. **Cache Aggressively, Coalesce Concurrent Misses, Invalidate on Writes**
   - Master data (`companies`, `groups`, `ledgers`, `stock_items`) uses `MemoryCache` + `Singleflight`.
   - `tally_sync_delta` caches sorted snapshots (`syncSnapshotCache`, bounded by entry count and bytes, 3 min TTL) so paginated `offset > 0` calls never re-run the TDL query, and caches company GUID metadata across sync phases (`offset == 0` forces a refresh; any mutating XML invalidates immediately).

7. **Pre-Flight XML & TDL Validation (Prevent C++ Core Crashes)**
   - Every outgoing XML payload MUST pass `ValidateAndSanitizeTallyXML` before leaving TallyMCP. Malformed XML, unbalanced quotes/parens, `==` operators, `$$Abs:$Amount`, or undefined `<FILTER>` names can crash or hang Tally's C++ core with `"Can not understand, bad formula"`.

8. **Accurate Error Classification & 1ERP Compatibility**
   - Never conflate a slow/busy Tally query with Tally being closed. Classify via `TallyError`:
     - `TALLY_UNREACHABLE` (`phase=dial`): connection refused or TCP dial timeout (must NOT contain `"timed out"` / `"deadline exceeded"` so 1ERP does not split date windows when Tally is closed).
     - `TALLY_QUERY_TIMEOUT` (`phase=awaiting_headers` | `reading_body`): Tally is reachable, query timed out — MUST preserve `"timed out"` or `"deadline exceeded"` so 1ERP's adaptive window splitting (`14d → 7d → 3d → 1d`) triggers automatically.
     - `TALLY_QUEUE_TIMEOUT` (`phase=queue`): waited behind another in-flight request or pacer cooldown — include `held_by`/`held_for` and preserve `"timed out"`.
     - `TALLY_COMPANY_NOT_LOADED` / `TALLY_XML_ERROR`: include a concise single-line truncated snippet.
   - Keep `dial_timeout_seconds` short (`5s`) and `sync_timeout_seconds` (`120s`) below 1ERP's `180s` WebSocket relay cap.

## Verification Checklist

Before considering any change complete, always run:

```bash
go test -race -count=1 ./...
go vet ./...
go build ./...
```

Any change touching `internal/tally/client.go`, `internal/tally/pacer.go`, `internal/tally/launcher.go`, or `internal/tally/sync_delta.go` must include unit tests verifying serialization, pacing/cooldowns, transport settings, and error classification.
