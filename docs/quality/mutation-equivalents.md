# Mutation equivalents

Gremlins mutants that no test can kill, with the reason. Source: monthly run
46801505866 (2026-12-02, dev/v1.0 at 8e8fb8fc), re-checked against run
47454012585 (13469549). The metrics, mcp, pool, banner and auth lines are
from the first run. The edge lines were re-keyed on 2026-12-06 to dev/v1.0 at
b36167d9. The docker, server and adapter lines were re-keyed on
2026-12-06 to the current code at bf635f42 (integ/maint-2026-12-06). Match by
code, not number. Nothing reads this file: `scripts/ci/mutation-gate.sh` only
compares a report's efficacy and coverage to per-package floors. Everything else
listed in those runs is killed by the `*_mutation_survivors_test.go` file in its
package, or was removed by a no-behaviour refactor described in the commit that
made it.

Floors are unchanged. Nothing here lowers one, and the real re-measure is the
next CI Gremlins run.

## Why a mutant is unkillable

- **Constant or var initializer (NC).** Go's coverage profile has no block for a
  package-level `const` or `var` initializer, so Gremlins reports its mutants
  as not covered whatever the tests assert. Where a test pins the value it is
  for the value's sake, not to clear the mutant.
- **Same value at the boundary.** `>` against `>=` where both sides produce the
  same result at the edge (a clamp to a cap, a `max`/`min` of equal values).
  Where a refactor to `min`/`max` could remove the branch it was removed;
  these are the ones left.
- **Capacity hint.** `make(T, 0, n+1)` against `n-1` or `n*1`. Only the initial
  capacity changes, never the contents.
- **Exact clock equality.** A boundary that only differs when two clock reads
  return the identical instant. Real clocks do not, and the code has no seam to
  freeze both reads.
- **Hardware or OS state.** A guard that needs a syscall result the test host
  cannot produce.

## edge

| Location | Mutant | Why |
| --- | --- | --- |
| client.go:51, 58, 70, 84, 90, 103, 126, 134 | ARITHMETIC_BASE | const/var initializers (`maxReadSize`, `maxResponseBody`, `writeWait`, `streamStallTimeout`, `minStableConnection`, `maxRequestBodyStream`, `maxStreamedRequestBodyBytes`, `requestBodyStreamIdleTimeout`) |
| client.go:2838, 2874, 2875, 2878 | ARITHMETIC_BASE | health and ops server timeout fields in a composite literal and var block (`ReadHeaderTimeout`, `opsReadTimeout`, `opsIdleTimeout`, `opsWriteIdleTimeout`), no coverage block |
| tunnel.go:423, 470 | ARITHMETIC_BASE | `time.After(50 * time.Millisecond)` retry delay inside a select. A mutated delay only changes how long a failing write waits before the next of 10 attempts, and no test can observe that without a sleep over 100ms |
| tunnel.go:685 | CONDITIONALS_BOUNDARY | `demux != nil && n > 0` against `n >= 0`. A zero-length read decodes to zero bytes and the output is identical |
| tunnel.go:877 | CONDITIONALS_BOUNDARY | `count < maxExecSessions` inside a `sync.Map.Range`. The early stop only skips counting past the limit, and the function's boolean is `count >= maxExecSessions` either way |
| client.go:626 | CONDITIONALS_BOUNDARY | `i < 0` against `<= 0` in `controllerWebSocketURL`. An index of 0 means the URL starts with `://`, so the scheme is empty, hits the default case and returns `wsURL` unchanged, the same as the early return |
| client.go:1044 | CONDITIONALS_NEGATION | `ctx.Err() != nil` against `== nil` where `connect` picks `closeForShutdown` or `closeWebSocket` at teardown. On cancel the `context.AfterFunc` already runs the same `OnceFunc`, and `readPump` stays blocked in `ReadMessage` until that callback closes the socket, so the teardown call is never first. Off cancel, the loop only ends on a read error: the peer is gone, or gorilla has already written its own close frame (1002, 1009) or the peer's close was echoed, so a second `WriteControl` returns `ErrCloseSent`. The one exception is the read-deadline expiry, which has a 60 s floor (`readDeadline`) that no test can wait out |

## docker

| Location | Mutant | Why |
| --- | --- | --- |
| client.go:136, 141, 352 | ARITHMETIC_BASE | const initializers (`defaultDialTimeout`, `idleConnTimeout`, `maxDockerErrorBodyBytes`) |
| compose.go:27, 188; compose_project.go:33 | ARITHMETIC_BASE | `composeStopGrace`, `maxComposeOutputBytes`, `maxComposeFileBytes` initializers |
| compose_procgroup.go:20; compose_procgroup_linux.go:24, 26 | ARITHMETIC_BASE | `composeWaitDelaySlack`, `composeGroupReapTimeout`, `composeGroupProbeInterval` initializers |
| deadline.go:22, 26 | ARITHMETIC_BASE | `MaxRequestTimeout`, `stopTimeoutMargin` initializers |
| compose_procgroup_other.go:37, 42, 44 | NEGATION, ARITHMETIC_BASE | non-Linux build of the process group wrapper. It is not compiled into the Linux test binary the run measures |
| compose.go `validateRequest` `make(map[string]string, len(req.Files)+1)`, `prepareStackWrites` `make(map[string]string, len(relPaths)+1)`; compose_registry_config.go `make([]string, 0, 3*len(dockerHubAliases)+1)` and `make(map[string]json.RawMessage, len(op.passthrough)+3)` | ARITHMETIC_BASE | Capacity hints. A negative map hint is treated as zero, and `dockerHubAliases` isn't empty, so the slice capacity stays positive. The slice hint in `buildEnv`, `len(parent)+2`, is not here: a negative slice capacity panics, and `TestBuildEnvWithEmptyProcessEnvironment` kills it |
| compose_registry_config.go:151 | CONDITIONALS_BOUNDARY | `from < len(lower)` against `<=` in `registryHostSpellings`. At `from == len(lower)` `bytes.Index` of the non-empty needle returns -1 and the loop breaks, so the same spellings are found |
| events.go:181 | CONDITIONALS_BOUNDARY | `time.Since(connectedAt) > 30s`, exact clock equality |
| health_probe.go:48 | CONDITIONALS_BOUNDARY | `time.Since(p.at) < ttl`, exact clock equality |

The cap comparisons in `compose.go` (logs tail), `compose_project.go` (name prefix), `events.go` (backoff) and `deadline.go` are `min`/`max` now, so their old boundary rows are gone.

## server

| Location | Mutant | Why |
| --- | --- | --- |
| http.go:82, 1100; middleware.go:543, 544, 1120 | ARITHMETIC_BASE | const/var initializers (`maxHijackBodyBytes`, `defaultHijackHalfCloseIdle`, `overBudgetReadFloor`, `overBudgetReadCeil`, `authBodyReadDeadline`) |
| argon2.go:253 | NEGATION | `ConstantTimeCompare(...) == 1` on the second cache check inside a slow slot. Reaching it needs another request to prime the verifier between the first check and the slot acquire, which no test can sequence without a seam in production code |
| middleware.go:325, 351, 674, 698, 823 | CONDITIONALS_BOUNDARY | `now.Sub(firstFail) > window` (325, 674), `time.Since(firstFail) > window` (698) and `time.Since(firstFail) <= window` (351, 823), exact clock equality against the real clock. The overflow window check (754, in `overflowWindowOpen` at 753) takes `now` as a parameter, so `TestOverflowWindowOpenKeepsWindowAtExactBoundary` kills it |
| middleware.go:763, 768 | CONDITIONALS_BOUNDARY | `Equal(c.window) && compares > 0`. The count cannot be zero while the window still matches, so the boundary is unreachable |
| middleware.go:995 | CONDITIONALS_BOUNDARY | `r.ContentLength < limit` against `<=` in `preAuthBodyWant`. At `ContentLength == limit` the function returns the declared length or the limit, which are the same number |
| middleware.go:1032, 1047 | CONDITIONALS_BOUNDARY | `total < 0` against `<= 0` in `preAuthBodyFits` and `beginPreAuthBody`. `poolTotalLocked` swaps a zero budget for the default, so `total` is never 0 here |
| middleware.go:1858 | CONDITIONALS_BOUNDARY | `len(auth) > 7` against `>= 7`. A header of exactly the word Bearer and one space trims to an empty token, which is what the non-matching path returns too |
| middleware.go:1105 | CONDITIONALS_BOUNDARY | `read <= held` against `<` in `grow`, the re-check under the pool lock. It only differs if `held` rose to exactly `read` between the lock-free check and the lock. `grow` has one production caller, `preAuthBodyReader.Read`, which runs sequentially per body, and only `grow` raises `held` (`release` zeroes it, and a released charge returns false first), so `held` can't change in that gap and the mutant is unreachable |
| middleware.go:1115 | CONDITIONALS_BOUNDARY | `target > read` against `>=` in `grow`. At equality the second `tryAddLocked(read-held)` repeats the call that just failed with the same amount under the same lock, so it fails again |
| argon2.go:145 | CONDITIONALS_BOUNDARY | `len(p.Hash) > MaxUint32`, needs a 4 GiB input |

## metrics

| Location | Mutant | Why |
| --- | --- | --- |
| collector.go:77, 80 | ARITHMETIC_BASE | `dataRootTimeout`, `dataRootRetryInterval` initializers |
| collector.go:378 | CONDITIONALS_BOUNDARY | `blockSize <= 0` in `collectDisk` needs a statfs that reports a zero block size |

## mcp

| Location | Mutant | Why |
| --- | --- | --- |
| mcp.go:48-52, 58, 59 | ARITHMETIC_BASE, INVERT_NEGATIVES | JSON-RPC error code constants |

## pool

| Location | Mutant | Why |
| --- | --- | --- |
| buffer.go:13 | ARITHMETIC_BASE | `StreamBufferSize` const initializer. A test asserts it is 32 KiB |

## sandbox

Source: run 48957729154 (Linux, Landlock ABI 8, first measured run of
`internal/sandbox`): 28 killed, 4 lived, 6 not covered. The three `Probe`
survivors (`errno != 0 || int(r) < 1`) are killed by
`TestProbeReadsTheKernelVersionResult`, which feeds the `landlockVersionSyscall`
seam ENOSYS, EOPNOTSUPP, 0, 1, 2, 9, 1000 and a result that wraps negative.
`sandbox_linux.go:55` (skipped-path report) is now the `reportSkipped` helper,
killed by `TestReportSkipped`, and `closeInheritedFDs` is killed by
`TestCloseInheritedFDsMarksEverythingFromThreeUp` and
`TestCloseInheritedFDsFailsClosed` through the `closeRange` seam.

| Location | Mutant | Why |
| --- | --- | --- |
| rights.go:61 | CONDITIONALS_BOUNDARY | `abi > maxKnownABI` against `>=` in `handledAccessFS`. At `abi == maxKnownABI` the clamp assigns the value it already holds |
| sandbox_linux.go:63 | CONDITIONALS_NEGATION | `closeInheritedFDs()` error check in `RestrictAndExecReport`. `TestRestrictAndExecReportsAndClosesBeforeExec` injects a `closeRange` failure and checks that exec never runs |
| sandbox_linux.go:129 | CONDITIONALS_NEGATION | `landlock_restrict_self` `errno != 0` in `restrictThread`. `TestRestrictThreadKernelFailures` injects `EPERM` into `landlockRestrictSelf` and checks that the failure is returned |
| pool buffer.go:13 | ARITHMETIC_BASE | Listed in the same run's report, but it is `internal/pool`'s `StreamBufferSize` initializer, already recorded in the pool section above |

## adapter

| Location | Mutant | Why |
| --- | --- | --- |
| drydock/adapter.go:42, 54, 55; drydock/sse.go:26 | ARITHMETIC_BASE | const/var initializers (`maxContainerLogBytes`, `followLogWindow`, `followLogGrace`, `sseHeartbeatInterval`) |
| drydock/adapter.go:651 | CONDITIONALS_BOUNDARY | `len(pending[idx]) > 0` against `>= 0`, appending zero bytes builds the same output |
| drydock/adapter.go:691 | CONDITIONALS_BOUNDARY | `i < utf8.UTFMax` against `<=` in `incompleteUTF8Suffix`. With four bytes in the tail a UTF-8 lead byte is always a full rune or invalid, which `FullRune` also reports as full, so the extra pass returns 0 like the loop exit |

## banner

None left after the `centerArt` refactor.

## auth

Source: run 47454012585 (Gremlins, default mutators, 37 LIVED and 6 NOT COVERED
at 13469549). Line numbers are from that run; match by code. The rest of that
run's survivors are killed by `internal/auth/*_mutation_survivors_test.go`.

The 2026-12-09 run at e3688568 left 15 LIVED mutants here. Every row below was re-read
against the current code and still holds; the other one, enroll.go:517 (`err == nil`
against `!=` before the sync in `appendLockedLine`), is killed by
`TestAppendLockedLine_WriteFailureSkipsSync`.

| Location | Mutant | Why |
| --- | --- | --- |
| siglock.go:23; enroll.go:25, 30; replay_marks.go:26, 34; rotation.go:37 | ARITHMETIC_BASE | const/var initializers (`maxSignatureLocksBytes`, `maxEnrollmentBodyBytes`, `enrollmentBodyReadDeadline`, `maxReplayMarksBytes`, `replayMarksRetryAfter`, `maxRotationStateBytes`). Exact-size tests pin the caps for their own sake, but Gremlins reports the mutants not covered regardless |
| nonce.go:184 | CONDITIONALS_BOUNDARY | `now.Sub(seen) > l.ttl` in `expired` against `>=`. The line above returns false unless the wall clock is strictly past `seen+ttl`, and with no elapsed hook `Sub` is that same wall difference unless a real clock step separates the two readings, which no test can produce |
| nonce.go:205 | ARITHMETIC_BASE | `l.ttl / 2` against `l.ttl * 2` in the cleanup interval. A TTL under 5 s clamps to 10 s either way, and telling 30 s from 120 s apart takes a wait longer than any test should sleep |
| nonce.go:206 | CONDITIONALS_BOUNDARY | `interval < 10*time.Second` against `<=`. At exactly 10 s both give 10 s |
| replay_marks.go:121 | CONDITIONALS_BOUNDARY | `file.Window > m.window` against `>=`, both leave the same window |
| replay_marks.go:246 | CONDITIONALS_BOUNDARY | `ts > m.durable[key]` against `>=` in `needSync`. The write path re-checks `ts <= m.durable[key]` under the lock and returns, so the only difference is one extra lock round trip |
| replay_marks.go:255 | CONDITIONALS_BOUNDARY | `ts <= m.durable[key]` against `<` in the re-check under the write lock. `needSync` already required `ts > durable`, so the two only differ if another goroutine raises `durable[key]` to exactly `ts` between the unlock and the lock, which no test can sequence without a seam in production code |
| replay_marks.go:263, 267 | CONDITIONALS_BOUNDARY | `d > v` and `padded > snap[key]` against `>=`. At equality the assignment writes the value already there |
| replay_marks.go:336 | CONDITIONALS_BOUNDARY | `v > top` against `>=` when finding the highest mark, same value either way |
| rotation.go:235, 257 | ARITHMETIC_BASE | `make` capacity hints (`len(...)+1`, `len(roots)+len(rotations)`). A negative hint is treated as zero, and the contents never change |
| siglock.go:321 | CONDITIONALS_BOUNDARY | `out[i].KeyID < out[j].KeyID` against `<=` in `List`. The keys come from a map, so no two compare equal |
| keys.go:246 | CONDITIONALS_BOUNDARY | `len(parts) > 2` against `>= 2` in `parseKeyLine`. A line of exactly two fields has `parts[2:]` empty, so the comment is the empty string either way |
| verify.go:498 | CONDITIONALS_BOUNDARY | `skew < 0` against `<= 0`. Negating zero is zero |

## Advisory mutators: auth, server and the rest

Source: advisory run 47854383780 (the six default-off mutators) at c2e345b7, for `auth`, `server`, `config`, `mcp`, `audit`, `banner`, `generic`, `metrics` and `cmd/portwing`. Line numbers are from that run; match by code. The rest of that run's survivors in these packages are killed by the new tests next to each file's existing tests.

| Location | Mutant | Why |
| --- | --- | --- |
| auth rotation.go:277 | INVERT_LOOPCTRL | `continue` against `break` on an empty key in `overlayRotationKeys`. `Current` is validated to 32 bytes just above, so only the last element, `Pending`, can be empty, and ending the inner loop there is the same as running out of elements |
| auth replay_marks.go:300 | INVERT_LOOPCTRL | `break` against `continue` in `flush` once `dirty` is set. The loop only sets `dirty` and the flag is already true, so the remaining iterations change nothing |
| banner tty_unix.go:42 | INVERT_BITWISE | `fi.Mode()&os.ModeCharDevice == 0` against `\|`. The mutant skips the early return for files and pipes, and `TIOCGWINSZ` on those fails with `ENOTTY`, which returns 0 on the next lines. The early return is a shortcut, not a different answer |
| config agentid.go:90 | INVERT_LOGICAL | `errors.Is(err, ErrStateUnavailable) && id != ""` against `\|\|`. `LoadOrCreateAgentID` returns a non-empty ID only together with `ErrStateUnavailable`, so the two operands always agree |
| config origins.go `OriginAllowlist.Admits` | CONDITIONALS_NEGATION | `len(a.allowed) == 0` in the early return. With no allowed origins the full path refuses the same Origin and returns the same offending value, so the gate only skips the parse |
| mcp mcp.go:497 | INVERT_LOGICAL | `err != nil \|\| fields == nil` in `validRPCError` against `&&`. A decode into `map[string]json.RawMessage` that errors always leaves the map nil, so whenever the left side is true so is the right |
| mcp mcp.go:526 | INVERT_LOOPCTRL | `continue` against `break` in `firstNonSpace`. `break` inside a `switch` leaves only the switch, so the loop carries on exactly as with `continue` |
| portwing main.go:314 | INVERT_LOGICAL | `ok && isCharDevice(f)` against `\|\|` in `runHashToken`. A nil or non-character-device file takes `readSecretLine`, which sees `ENOTTY` from the termios call and falls back to the same prompt and plain read |
| server http.go:1582 | INVERT_LOOPCTRL | `continue` against `break` after a failed container refresh. `break` leaves the `select`, nothing follows it in the `for`, and the next tick starts the loop again |
| audit ring.go:83 | INVERT_LOGICAL | `sameDenial` was replaced by the `denialKey` struct comparison (`keyOf`), so the `&&` chain no longer exists |

## audit

Source: run 47454012585 (7 lived). Two are killed in `mutation_survivors_test.go`, two were loop bounds in the old O(n) scan inside `removeOldestPreAuthLocked`, which 8d0b0224 replaced with an O(1) slot queue, so they no longer exist.

The rows this section held have been removed since. `http_export.go:35`
(`len(rawCursor) > 0`), the `limit < n` clamps in `records` and
`recordsAfterLocked`, the watermark comparison in `exportAfterChecked` and both
`i < len(value)` guards in the `boundField` cut walk are gone: the code now
reads `rawCursor[0]`, uses `min`/`max` or has no guard. The `http_export.go`
`i >= 0` row for `parseCursor` is gone because
`TestParseCursorRejectsLeadingSeparatorWithSyntaxError` kills that mutant. What
remains in audit is listed under run 51670793095.

## Advisory mutators: edge, adapter, docker

Source: advisory (non-gating) mutators from run 47854383780. 35 lived in these three packages: 17 are killed by new tests (`advisory_survivors_test.go` in edge, docker and adapter/drydock, `containers_advisory_test.go` in adapter), 18 are recorded here.

| Location | Mutant | Why |
| --- | --- | --- |
| edge/client.go:1256, 1264, 1272, 1300, 1312, 1320, 1328, 1336, 1343, 1353, 1366, 1379, 1388 | INVERT_LOOPCTRL | Every one is a `continue` inside a `case` of the `switch env.Type` in `readPump`. As a `break` it leaves the switch instead of the loop, and nothing follows the switch in the loop body, so the next iteration starts the same way |
| edge/client.go:2201, 2209 | INVERT_LOOPCTRL | A `continue` inside `case <-pollTicker.C` of the `select` in the `writePump` poll goroutine. As a `break` it leaves the select, and nothing follows the select in the loop body, so the loop goes round again either way |
| edge/tunnel.go:632 | INVERT_LOOPCTRL | `break` against `continue` in `execDemuxer.decode` when the header is still incomplete. The header copy takes `min(room, len(chunk)-r)` bytes, so an incomplete header means `r == len(chunk)` and the loop condition ends it anyway |
| edge/client.go:759 | INVERT_LOGICAL | `errors.Is(err, websocket.ErrBadHandshake) && resp != nil` as `\|\|`. gorilla's `DialContext` only returns a non-nil response alongside `ErrBadHandshake`, so no dial produces a 404 response with any other error |
| docker/compose_procgroup_linux.go:167 | INVERT_LOOPCTRL | `continue` against `break` on a non-numeric `/proc` entry in `liveGroupMembers`. `ReadDir` sorts by name and every PID name sorts before any letter-led entry such as `cpuinfo`, so no PID follows the first non-numeric one |
| docker/compose_registry_config.go:507 | INVERT_LOOPCTRL | `break` against `continue` when scanning `op.auths` for a key that normalizes to the supplied server. With one matching key both pick it. With several, the original takes the first in map order and the mutant the last, and Go randomizes that order, so a test sees one random match either way |

## Run 48475118635 (dev/v1.0 at 45df3130)

Source: the 2026-12-10 Gremlins run, gating and advisory legs. Line numbers are
from that run; match by code. Rows from the sections above that only moved to
a new line (the const initializers in `edge/client.go`, `edge/tunnel.go`,
`auth`, `docker`, `mcp.go`, `pool` and `drydock`, the `make` capacity hints in
`auth/rotation.go` and `docker`, and the boundary and loop-control rows in
`auth`, `audit`, `edge` and `server`) were re-checked and still hold. The rest of that
run's new survivors are killed by the `*_mutation_survivors_test.go` files in
each package.

One more kind of unkillable mutant shows up in this run:

- **Case expression (NC).** A `case` expression sits outside the coverage
  profile, as `siglock.go` notes, so Gremlins reports its mutants as not
  covered however well the tests pin the behaviour. Where a refactor to an
  `if` would have cleared them the code was left alone, because this change is
  tests only.

| Location | Mutant | Why |
| --- | --- | --- |
| auth keys.go:293, 295, 297 | CONDITIONALS_NEGATION, INVERT_BITWISE, INVERT_LOGICAL | The `case mode&0o004 != 0:` family in `validateCredentialPermissions`. Case expressions (NC). the permission tests in `keys_test.go` and `secretfile_test.go` pin each refusal |
| auth verify.go:167, 178, 181 | INVERT_BITWISE | The `case errors.As(err, &x):` lines of `RejectionDetail`. Case expressions (NC) |
| edge capability_switch.go:39, 41 | CONDITIONALS_NEGATION, INVERT_LOGICAL | The `case` expressions in `disabledCapabilityFor`. Case expressions (NC); `capability_switch_test.go` pins both paths |
| edge tunnel.go:450 | INVERT_BITWISE | The `&` of `&resizeOp{...}` in a `case session.inbox <- ...:` send. Case expression (NC) |
| edge client.go:2523, 2567 | INVERT_ASSIGNMENTS, REMOVE_SELF_ASSIGNMENTS | `s.bytes -= size` in the `default` of the enqueue select. It runs only when the channel is full although `len(ch)` was under the bulk limit a few lines earlier, which needs a control frame to fill the headroom in that gap. No single-goroutine test can get there |
| edge client.go:2991; proxy_connect.go:23; tunnel.go:34, 35, 601 | INVERT_BITWISE | `<<` shifts in const initializers (`opsWriteChunk`, `maxConnectResponseBytes`, `execInputFrameLimit`, `execInputQueuedLimit`, `execMaxFrameBytes`), no coverage block |
| edge client.go:61, 77 | INVERT_BITWISE | `maxOutboundQueuedBytes` and `bulkQueuedBytesLimit` initializers |
| edge stream_encode.go:17 | ARITHMETIC_BASE | The `need` capacity hint in `appendStreamMessage`. `append` grows past a short hint and a negative `make` capacity can't happen with these operands, so only the allocation changes |
| edge stream_encode.go:46:8, 46:20 | CONDITIONALS_BOUNDARY | `c < 0x20` against `<= 0x20` and `c >= 0x7f` against `> 0x7f` in `appendJSONString`. A space and DEL need no escaping, so the `json.Marshal` fallback writes the same bytes the direct path does |
| auth verify.go:205, 226 | ARITHMETIC_BASE | `make([]byte, 0, ...)` capacity hints for the signed message |
| docker events.go:235 | CONDITIONALS_BOUNDARY | `n > es.cursor` against `>=`. At equality the assignment writes the value already there |
| docker compose.go:418 | INVERT_BITWISE | The `ctx.Err()` check right after `lockStack`. `lockStack` returns the context error itself when cancellation and a free slot are ready together, so this one only fires if the context ends in the few instructions between the two |
| drydock replay.go:75 | CONDITIONALS_BOUNDARY | `drop > 0` against `>= 0` in `evictLocked`. Clearing and reslicing zero entries changes nothing |
| drydock replay.go:133, 145 | CONDITIONALS_BOUNDARY | `seq > r.delivered` and `r.entries[i].seq > r.delivered` against `>=`. At equality the assignment writes the value already there |
| drydock replay.go:23, 24; sse.go:27 | INVERT_BITWISE, ARITHMETIC_BASE | `defaultReplayMaxBytes`, `defaultReplayMaxAge`, `sseHeartbeatInterval` initializers |
| drydock sse.go:443 | INVERT_LOOPCTRL | `continue` against `break` in the `default` of the select in `broadcastFrame`. `break` leaves only the select and nothing follows it in the loop body |
| config config.go:312 | INVERT_LOGICAL | `drydockURL != "" && (tlsCert != "" \|\| tlsKey != "")` with `&&` for the inner `\|\|`. The check above it already refuses exactly one of the two being set, so they are both set or both empty here |
| server role.go:145 | INVERT_BITWISE | `maxRedactedBody` initializer |
| server role.go:165, 210, 213 | INVERT_NEGATIVES, ARITHMETIC_BASE, CONDITIONALS_BOUNDARY, CONDITIONALS_NEGATION | The read buffer size hint in `redactEnv` and `readRedactBody`. A hint of 0, 1 or the wrong sign only changes the buffer's starting capacity, and the read loop regrows it, so the redacted bytes are the same |
| server role.go:268 | INVERT_LOOPCTRL | `break` against `continue` after rewriting a matched `Config` or `ContainerConfig` key. The two names differ, so the key can't match the second one, and the loop ends there anyway |
| server middleware.go:904, 907, 970, 1004 | INVERT_BITWISE | `maxSignedBodyBytes`, `maxSignedComposeBodyBytes`, `defaultPreAuthBodyBudget`, `preAuthBodyGrant` initializers |
| metrics runtime_prom.go:326, 329 | REMOVE_SELF_ASSIGNMENTS, ARITHMETIC_BASE | The `b.Grow` size hint in `WriteContainerPrometheus`. Only the builder's initial capacity changes, never what it holds |
| mcp mcp.go:96 | INVERT_BITWISE | `maxLogBytes` initializer |
| docker logs.go:20 | INVERT_BITWISE | `maxLogFrameSize` initializer |
| docker compose_procgroup_other.go:30 | INVERT_BITWISE | non-Linux build of the process group wrapper, not compiled into the measured test binary |

## Run 48569165898 (dev/v1.0 at 0ce48f8d)

Source: the 2026-12-10 Gremlins run, gating and advisory legs. 105 distinct
LIVED mutants. 104 were already recorded above and only moved to a new line;
those rows are re-keyed to the current dev/v1.0 lines. The `edge/client.go`
`readPump` loop-control row gained one more `continue` of the same shape (13
now). The one new survivor was `unix.WEXITED|unix.WNOWAIT` in `waitLeaderExit`,
killed by `TestWaitLeaderExitBlocksWhileTheLeaderRuns`: the mutant passes no
`WEXITED`, so `Waitid` fails with `EINVAL` and the leader looks gone while it
runs.

## Rehearsal run 49438700006 (rehearsal/v110-1213 at 9e0effe8)

Source: the 2026-12-15 [Gremlins run](https://github.com/CodesWhat/portwing/actions/runs/49438700006).
Across `internal/edge`, `internal/ops`, `internal/audit` and
`internal/server`, 28 LIVED mutants, none in `ops`. Line
numbers are from that run; match by code. Twenty-one were already recorded above
and only moved: `http_export.go:35`, `ring.go` `exportAfterChecked` and
`records` (audit); `argon2.go:145`, `preAuthBodyWant`, `preAuthBodyFits`,
`beginPreAuthBody`, `grow`, the `Bearer` length check and the `redactEnv` and
`readRedactBody` size hints (server); `controllerWebSocketURL`, the `connect`
teardown, `appendJSONString`, `execDemuxer` and `execSlotsFullLocked` (edge).
Two more sit in the `boundField` cut loop and are recorded separately.
The last five are unkillable and recorded here, and the `limit < n` in
`recordsAfterLocked` joined the `records` row in the audit table.

The audit rows named in that paragraph have been removed since, including the
`first: -1` row, whose initializer is gone. See run 51670793095.

| Location | Mutant | Why |
| --- | --- | --- |
| server http.go:103, 105 | CONDITIONALS_BOUNDARY (103), CONDITIONALS_NEGATION (103, 105) | `case limit <= 0` and `case limit == 1` in `readonlyStreamShare`. Go's coverage profile has no block for a tagless `switch` case expression (only for the case bodies), so Gremlins reports them NOT COVERED although `TestReadonlyStreamShare` drives both limits and pins the result |
| server http.go:1238 | ARITHMETIC_BASE | `var hijackHandshakeTimeout = defaultHijackHandshakeTimeout`, a package-level var initializer (NC). Tests override the var for their own timing, but the initializer has no coverage block, so Gremlins reports it NOT COVERED |

## Run 49140069713 (test/mut-compose-docker at 1fb573c6)

Source: the first run of the three `./internal/docker` legs (`docker`,
`docker-compose`, `docker-compose-runtime`). 119 mutants listed: 63 LIVED and
56 NOT COVERED. Every LIVED mutant but the rows below is killed by a
`*_mutation_test.go` file in `internal/docker`, and a few of those files are
Linux-only. Line numbers are from that run; match by code.

Four rows from this run have been removed since, because tests now kill their
mutants: `len(top) < guardMaxLstatPath` in `dotDotAfterSymlink` (see run
51753536248), `lock != nil` in `newComposeOp`
(`TestNewComposeOpClosesTheDirectoryItCannotLock`), `own == ""` in
`recoverOwned` (`TestRecoverOwnedEdges` and
`TestRetryTxnsStopsWhenTheStackCannotBeLocked`) and the `len(...) > 0`
boundaries around the stack update in `Execute`
(`TestExecuteWithNothingToWriteSkipsTheStackUpdate`). Later sections that say
their mutants are rows recorded above include these.

| Location | Mutant | Why |
| --- | --- | --- |
| pool/buffer.go:13 | ARITHMETIC_BASE | `StreamBufferSize` initializer (the pool package, in the same list) |
| client.go:146, 151, 366; compose.go:31, 192; compose_host.go:54, 66; compose_procgroup.go:25; compose_procgroup_linux.go:24, 26; compose_project.go:35; compose_sandbox_run.go:473; deadline.go:21, 25 | ARITHMETIC_BASE | const/var initializers (`defaultDialTimeout`, `idleConnTimeout`, `maxDockerErrorBodyBytes`, `composeStopGrace`, `maxComposeOutputBytes`, `testedComposeGoRange`, `composeVersionProbeTimeout`, `composeWaitDelaySlack`, `composeGroupReapTimeout`, `composeGroupProbeInterval`, `maxComposeFileBytes`, `composeStatusDrain`, `MaxRequestTimeout`, `stopTimeoutMargin`) (NC) |
| compose_procgroup_other.go:37, 42, 44, 47 | NEGATION, ARITHMETIC_BASE | non-Linux build of the process group wrapper, not compiled into the Linux test binary the run measures |
| compose_integration_hooks.go:46, 50 | CONDITIONALS_NEGATION | `unguardedPlan` exists only in builds with the `integration` tag, so the measured test binary never contains it |
| compose_guard.go:420, 422, 467, 469, 594, 595, 597, 815, 840 | CONDITIONALS_NEGATION, CONDITIONALS_BOUNDARY | `case` expressions in `selectEnvFiles`, `selectComposeFiles`, `checkOpenedFiles` and `checkBuild` (NC). The tests in `compose_guard_*_test.go` pin each branch |
| compose_host.go:277, 280; compose_load.go:105, 250, 252; compose_sandbox_run.go:142, 211; compose_sandbox.go:841; compose_txn.go:784, 1823, 1893, 1895, 1929; compose.go:1367, 1369 | CONDITIONALS_NEGATION, CONDITIONALS_BOUNDARY | `case` expressions (NC) |
| compose_sandbox.go:814 | ARITHMETIC_BASE | The `sandbox.DebugEnv+"="` operand of a `case` expression (NC) |
| compose_sandbox_run.go:525 | ARITHMETIC_BASE | `"its status pipe could not be read: " + err.Error()` is string concatenation. `-` does not compile on strings, so there is no mutant to run |
| compose.go:1211 | ARITHMETIC_BASE | `make(map, len(relPaths)+1)` capacity hint |
| compose_registry_config.go:151; events.go:181, 235; health_probe.go:48 | CONDITIONALS_BOUNDARY | Already recorded in the docker table and the run 48475118635 table above (`registryHostSpellings` `from < len(lower)`, `time.Since(connectedAt) > 30s`, `n > es.cursor`, `time.Since(p.at) < ttl`) |

Run 49159242871 also listed compose_sandbox_run.go:441, 517, compose_sandbox.go:113,
808, 975, compose_load.go:334, compose_txn.go:1012, 1417, compose.go:1413, 1599 and
compose_guard.go:605. None is an equivalent: tests in `internal/docker` kill
each one, most of them in `compose_survivors_mutation_test.go`, and the map capacity hints at compose.go:988 and
compose_registry_config.go:339 are recorded in the docker table above.

## docker-compose-runtime, run 49259991448 (rehearsal f97818ee)

The leg measured 95.43% mutator coverage against a 95.59 floor: 559 killed, 5
lived, 27 not covered. Fourteen of the not-covered mutants were `case`
conditions of tagless switches in `compose_txn.go` (the `Lstat` result in the
stack-file staging, `planRecovery`, `recoverTxn`, `noteUnlocked` and
`settleJournalless`). Go's coverage has no block for a `case` line, so those
read as not covered whatever the tests do. The switches are now `if` / `else
if` chains or early-return `if`s with the same behaviour, and the conditions
sit in covered blocks. The other 13 are the ones recorded above: initializers,
the non-Linux process group, and the `case` lines in `compose_sandbox.go` and
`compose_sandbox_run.go`.

The five survivors: `compose_txn.go` `hashPinnedFile` (`+1` on the read limit,
`>` against `>=`), `hashBackup` (`+1` on the read limit) and `persistApplying`
(`State != txnRollingBack`) are killed by `compose_txn_boundary_mutation_test.go`.

This section also recorded two equivalents in the code that grouped several
changes of one file: the capacity hints on the per-chain slices and
`planRecovery`'s `pos > 0`. The journal's `validate()` refuses a file listed
twice, so that code is gone. `pos > 0` in `planRecovery` now marks one change
and both of its boundary mutants are killed.

## Run 49376094857 (rehearsal/v110-1213 at 61d3977b)

All three docker legs passed. 22 lived. Four of the five in
`compose_txn_compat.go` (the v1.10 downgrade read of a v1.11 agent's displaced
names) are killed by `TestCompatDisplacedNumberReadsOnlyPlainDigits` in
`compose_txn_compat_mut_test.go`: `len(digits) > 9` against `>= 9` and the two
digit-range bounds. The `n > cur` negation at 168 is killed by
`TestRecoveryPutsBackTheNewestOfSeveralEntriesOfOneChange`. The rest only moved
to new lines, or are the rows below. `compose_txn_compat.go` has since been
replaced by the displaced-entry code (`compose_txn_displaced*.go`): the digit
test is `TestParseDisplacedReadsOnlyPlainDigits` in
`compose_txn_displaced_mut_test.go`, and the `n > cur` row is recorded for
`restoreStranded` below.

| Location | Mutant | Why |
| --- | --- | --- |
| apipath.go `StripAPIVersion`, `n <= 0` (rehearsal only; this branch tests `n == 0`) | CONDITIONALS_BOUNDARY | `n <= 0` against `< 0`. At `n == 0` the segment is `""`, `isVersionSegment("")` is false, and the path is returned unchanged, the same as the early return |
| compose_txn_retain.go `lockRetainedFile` sleep, `20 * time.Millisecond` | ARITHMETIC_BASE | `/` makes it `Sleep(0)`. The poll spins instead of waiting 20 ms and the lock result is the same, with no clock seam to see the interval |
| compose_txn_retain.go `slices.SortFunc` in the retained-operation sort, `a.seq < b.seq` | CONDITIONALS_BOUNDARY | `<` against `<=`. It sits inside `if a.seq != b.seq`, so equality can't reach it |
| compose_txn.go `boundLog`, `cut > 0` | CONDITIONALS_BOUNDARY | `> 0` against `>= 0`. `StripControl` replaces invalid UTF-8 with U+FFFD first, so `value[0]` is always a rune start and the loop stops at `cut == 0` either way |
| compose_label.go `labelScrubEnv` map, `len(labelScrubEnv)+1` (rehearsal only; this branch has no compose_label.go) | ARITHMETIC_BASE | Map capacity hint. A negative map hint is treated as zero |

Re-keyed rows that still held, same expression as recorded: `compose.go:1024` (map hint, was 988), `compose.go:1247` (was 1211),
`compose_guard.go:747` (was 738), `compose_registry_config.go:154` (was 151) and
`:342` (was 338), `events.go:181` and `:235`, `health_probe.go:48`.

## Run 49422013012 (rehearsal f956a596, feat/compose-stack at bce29975)

All three docker legs passed. The compose files are identical on both refs
except `compose_registry_config.go` (the rehearsal has one more `TrimSpace`,
which moves the rows below it by three lines), so the compose line numbers here
are bce29975's. 23 lived: 3 are new and killed (`sameDirectoryAsRoot` in
`compose.go`, `retainKeptOpDir`'s `stacksDir != ""` in `compose_txn.go`, and
the `streaming.go` `isBare` negation, which only the rehearsal had then), and
the other 20 are rows recorded above that only moved.

The `docker-compose` leg listed `case` expressions as not covered at new lines.
Each one was flipped by hand and a test failed, except four that survived and
are now pinned by `TestGuardOpenedFilesGrowTheBaseSet` (`compose_guard.go:610`
and `:612`'s `refExtendsFile` operand), `TestLoadRefusalKeepsAMessageAtTheSizeLimit`
(`compose_load.go:252`'s `<=`) and `TestOpenComposeBinaryAcceptsAFileAtTheSizeLimit`
(`compose_host.go:282`'s `>`). They stay NC in the report whatever the tests do.

| Location | Mutant | Why |
| --- | --- | --- |
| compose_guard.go:435, 437, 482, 484, 609, 610, 612, 830, 855, 859; compose_host.go:279, 282; compose_load.go:105, 250, 252; compose.go:1446, 1448 | CONDITIONALS_NEGATION, CONDITIONALS_BOUNDARY | `case` expressions (NC), moved from the lines in the run 49140069713 table. 859 is the `cwd://` Dockerfile case in `checkBuild` (`ctxRef.path == "" && !g.classic`), new in this line |
| apipath.go:59 | CONDITIONALS_NEGATION, CONDITIONALS_BOUNDARY | The character-class `case` in `isVersionSegment`, on the rehearsal only. Case expression (NC) |
| handshake.go:16 | ARITHMETIC_BASE | `HandshakeStageDeadline HandshakeStage = iota + 1` constant initializer, only on the rehearsal at the time |

Re-keyed rows that still held, same expression as recorded: `compose.go:1040`
(was 1024) and `:1270` (was 1247), `compose_guard.go:753`
(was 747), `compose_registry_config.go:154` and `:342` (the rehearsal's lines for
151 and 338 above), `compose_txn.go:1734`, `:1736`, `:1774` and `:1817` (the
`planRecovery` and `boundLog` rows, moved 54 lines by the guard follow-up),
`compose_txn_compat.go:168` (boundary only), `compose_txn_retain.go:94` and
`:203`, `events.go:181` and `:235`, `health_probe.go:48`, and `apipath.go:40`.

## Run 49613262669 (rehearsal/v110-1213 at 97804eb8)

The docker, docker-compose and docker-compose-runtime legs listed 20 LIVED and
63 NOT COVERED. Every one is a row recorded above that only moved, except the
two below. The compose files are identical on 97804eb8 and feat/compose-stack.
`apipath.go`, `client.go`, `deadline.go`, `handshake.go` and `streaming.go` differ
(the rehearsal carries the route perf work), and their rows are the ones
already recorded for the rehearsal.

| Location | Mutant | Why |
| --- | --- | --- |
| compose.go:626 `isCherokee`, `r >= 0x13A0` | CONDITIONALS_BOUNDARY | `>=` against `>`. U+13A0 is the first Cherokee code point and `unicode.ToUpper(0x13A0)` is `0x13A0`, so the mutant sends it down the copy branch and writes the same bytes. The bound is only a cheap pre-filter in front of `unicode.Is` |
| compose_txn_retain.go:41 `txnRetainedLockWait = 10 * time.Second` | ARITHMETIC_BASE | Var initializer inside a `var` block, no coverage block (NC). The tests set the variable through `setDuration`, so none depends on the initial value |

## docker-compose-runtime, run 49758112759 (feat/txn-prevalidation-state at bc17a81f)

The leg measured 97.14% efficacy against its 97.81 floor: 475 killed, 14 lived,
15 not covered, 0 timed out (mutator coverage 97.02%). Nine of the 14 are on the
code of the 12-16 security fixes (f49822e4, 7aefd808, bfa935b8, f433a1d8);
the other five are in `compose_sandbox_owner_linux.go`, which 765d6208 changed
the same day. Five are killed by `compose_txn_runtime_survivors_test.go`, each
confirmed by applying the mutant by hand and watching the test fail:

- `compose_txn_displaced_keep.go:158`, `keptBytes+size > txnMaxKeptBytes`:
  `TestSettleKeepsACopyThatExactlyFillsTheByteBudget`.
- `compose_txn_displaced_keep.go:217`, `count++` in `loadKept`:
  `TestSettleCountsTheCopiesAnEarlierPassKept`.
- `compose_txn_retain.go:304` and `:305`, the `txnMaxJournal+1` read limit and
  the `>` against it in `retainedStack`:
  `TestRetainedStackReadsAJournalOfExactlyTheLimit`.
- `compose_txn_retain.go:354`, `surplus < 0` in `nextPrune`:
  `TestNextPruneTakesTheFirstOfSeveralStacksWithASurplus`.

Four survivors sat in `compose_sandbox_owner_linux.go` (`i < 0` at 48,
`len(fields) < 3` at 52, the two digit bounds at 74), on `parseProcGroupState`
and `groupHasLiveMember`. None is an equivalent. The `)` and field-count bounds
are pinned by `TestParseProcGroupStateAcceptsALeadingParenthesis`, and both digit
bounds by `TestGroupHasLiveMemberInReadsBothEndsOfTheDigitRange`, a fixture proc
tree with an entry named `0` or `9999999`. Those tests are Linux-only.

| Location | Mutant | Why |
| --- | --- | --- |
| compose_txn_displaced.go:431 `restoreStranded`, `n > cur` | CONDITIONALS_BOUNDARY | `>` against `>=` choosing the newest aside of one change. Two names only share an `n` when one is zero-padded (`7` and `07`), and the undo writes `strconv.Itoa`, so no agent makes the pair and which one a tie picks is the directory listing order |
| compose_txn_retain.go:358 `nextPrune`, `surplus >= 0` | CONDITIONALS_BOUNDARY | `>=` against `>`. `surplus` is only 0 when index 0 was the first candidate seen, and then `oldest` is also 0, so falling through to `oldest` returns the same index |

## Run 51432469952 (a3572c0a)

All three Docker legs passed their floors. The two digit bounds in
`groupHasLiveMemberIn` were still alive in this run, and the test named in the
section above now kills both. Seven more survivors weren't recorded above, and
none is an equivalent. `compose_guard_resolve_mutation_test.go`
kills the five in `compose_guard.go` (`loadDir != stackAbs`, `*links > 40`,
`g.real == g.projectDir` in `lstat`, and `g.real != g.projectDir` and the
`filepath.Rel` `err != nil` in `checkOpenedFiles`).
`compose_load_pin_mutation_linux_test.go` kills the two in `validateLoadPlan`
(`pinned != nil` and `path != ""`), which only Linux can observe.

## Run 51670793095 (dev/v1.0 at e7466645)

Source: the audit leg of the 2026-12-24 [Gremlins run](https://github.com/CodesWhat/portwing/actions/runs/51670793095):
38 LIVED and 4 NOT COVERED. This section covers audit only. The line
numbers below are not the run's: they are keyed to f779707a, which refactored
this code after the run. No Gremlins run has measured f779707a. Each row was
checked by applying the mutant by hand: the `internal/audit` tests passed, and
so did a throwaway differential test against the functions as they were before
the refactor.

f779707a removed the code behind these survivors: `http_export.go:35`, the
`first: -1` initializer in `newRing`, the clean-run bulk copy in the cut walk
(`clean`, `cleanRunTrigger` and the second `cleanPrefixLen` call), the
`i < len(value)` loop condition and the guard after the loop, the `i+8 > n`
clamp in `indexLineBreak` (now `min`), the `end <= 0` return in
`cleanPrefixLen` (now `max`), the watermark comparison (now `max`) and both
`limit < n` clamps (now `min`). The `lf == 0` and `lf > 0` pair in
`indexLineBreak` is one `lf >= 0` test now, and tests fail on its `> 0` mutant.

The four NOT COVERED mutants were the `n < 8` and `n <= 32` conditions of a
tagless `switch` in `boundField`, which has no coverage block for a `case` line.
It is an `if` / `else if` chain now and the coverage profile has a block for
each condition. That turns their two boundary mutants into the second and third
rows below.

Survivors that newer tests or f779707a's test case now cover, each confirmed by
applying a mutant by hand: the `o.keyID` and `o.role` checks in
`resolveOptions`, the `lastStart` arithmetic in the cut walk, the `asciiItem`
loop condition and `end > 0` in `cleanPrefixLen`.

| Location | Mutant | Why |
| --- | --- | --- |
| ring.go:364 | CONDITIONALS_BOUNDARY | `n <= limit` against `<` in `boundField`. A value of exactly `limit` bytes goes to `boundFieldSlow`, which returns it through `Sanitize`, the same bytes, or cuts it as before when its escaped form is longer |
| ring.go:365 | CONDITIONALS_BOUNDARY | `n < 8` against `<=`. Eight bytes are scanned one at a time instead of a word at a time, with the same answer |
| ring.go:369 | CONDITIONALS_BOUNDARY | `n <= 32` against `<`. A 32-byte value goes to `indexLineBreak`, with the same answer |
| ring.go:371 | CONDITIONALS_BOUNDARY | `n <= 16` against `<` and `n <= 24` against `<`. At equality the extra word read is in range and covers bytes of the value, so a clean value still returns and any other falls through to the byte scan |
| ring.go:388 | CONDITIONALS_BOUNDARY | `len(value) <= limit` against `<` in `boundFieldSlow`. At equality the value got here because it holds a line break, so its escaped form is over `limit` and both sides cut it |
| ring.go:447 | CONDITIONALS_BOUNDARY | `n > len(scratch)-utf8.UTFMax` against `>=`. It only moves when the scratch buffer is flushed, not what is written |
| ring.go:512 | CONDITIONALS_BOUNDARY, CONDITIONALS_NEGATION | `len(s) > swarMaxLen` against `>=` and `<=` in `indexLineBreak`. It only chooses between two searches that return the same index at any length |
| ring.go:523, 526 | CONDITIONALS_BOUNDARY | `n < 8` against `<=` and `n <= 32` against `<`. The next search up or down returns the same index |
| ring.go:529 | CONDITIONALS_BOUNDARY | `n > 16` and `n > 24` against `>=`. At equality the extra word read is in range and is the same word as the one at `n-8`, so the answer does not change |

## Run 51753536248 (dev/v1.0 at 05c487a2)

Source: the 2026-12-25 [Gremlins run](https://github.com/CodesWhat/portwing/actions/runs/51753536248).
This section covers `compose_guard.go` and `compose_load.go` only, and records
no equivalent mutant. Line numbers are from that run; match by code.

Two mutants lived and tests now kill both. `err != nil` in `evalSymlinks` is
killed by `TestGuardAcceptsTheRealPathOfAStackUnderALinkedStacksDir`, and
`len(top) < guardMaxLstatPath` in `dotDotAfterSymlink` by
`TestDotDotAfterSymlinkStopsLookingAtThePathLimit`. The second was recorded as
unkillable under run 49140069713 on the grounds that the extra `Lstat` fails.
It doesn't: `g.lstat` walks the stack's `os.Root` one component at a time, so it
can report a link at a 4096-byte path. The skip is still safe because the kernel
refuses to open the whole path.

The NOT COVERED mutants are all `case` expressions. Each was flipped by hand and
an existing test failed. Some are rows recorded above that moved; these are not:

| Location | Mutant | Why |
| --- | --- | --- |
| compose_guard.go:99, 102, 232; compose_load.go:215 | CONDITIONALS_NEGATION | `case` expressions in `markUnread`, `guardComposeInputsPinned` and `guardConfined` (NC). `TestRecoveryDoesNotRestoreWhenTheGuardCouldNotRead`, `TestGuardConfinedPassesTheDrydockEnvFileAndNameError` and `TestExecuteEnvironmentWithoutComposeFiles` fail on them |
