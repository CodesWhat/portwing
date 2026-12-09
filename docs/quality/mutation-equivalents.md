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
| tunnel.go:681 | CONDITIONALS_BOUNDARY | `demux != nil && n > 0` against `n >= 0`. A zero-length read decodes to zero bytes and the output is identical |
| tunnel.go:873 | CONDITIONALS_BOUNDARY | `count < maxExecSessions` inside a `sync.Map.Range`. The early stop only skips counting past the limit, and the function's boolean is `count >= maxExecSessions` either way |
| client.go:618 | CONDITIONALS_BOUNDARY | `i < 0` against `<= 0` in `controllerWebSocketURL`. An index of 0 means the URL starts with `://`, so the scheme is empty, hits the default case and returns `wsURL` unchanged, the same as the early return |
| client.go:1036 | CONDITIONALS_NEGATION | `ctx.Err() != nil` against `== nil` where `connect` picks `closeForShutdown` or `closeWebSocket` at teardown. On cancel the `context.AfterFunc` already runs the same `OnceFunc`, and `readPump` stays blocked in `ReadMessage` until that callback closes the socket, so the teardown call is never first. Off cancel, the loop only ends on a read error: the peer is gone, or gorilla has already written its own close frame (1002, 1009) or the peer's close was echoed, so a second `WriteControl` returns `ErrCloseSent`. The one exception is the read-deadline expiry, which has a 60 s floor (`readDeadline`) that no test can wait out |

## docker

| Location | Mutant | Why |
| --- | --- | --- |
| client.go:136, 141, 352 | ARITHMETIC_BASE | const initializers (`defaultDialTimeout`, `idleConnTimeout`, `maxDockerErrorBodyBytes`) |
| compose.go:27, 188; compose_project.go:33 | ARITHMETIC_BASE | `composeStopGrace`, `maxComposeOutputBytes`, `maxComposeFileBytes` initializers |
| compose_procgroup.go:20; compose_procgroup_linux.go:24, 26 | ARITHMETIC_BASE | `composeWaitDelaySlack`, `composeGroupReapTimeout`, `composeGroupProbeInterval` initializers |
| deadline.go:22, 26 | ARITHMETIC_BASE | `MaxRequestTimeout`, `stopTimeoutMargin` initializers |
| compose_procgroup_other.go:37, 42, 44 | NEGATION, ARITHMETIC_BASE | non-Linux build of the process group wrapper. It is not compiled into the Linux test binary the run measures |
| compose.go:574, 788; compose_registry_config.go:92, 338 | ARITHMETIC_BASE | `make` map capacity hints. A negative map hint is treated as zero. The slice hint in `buildEnv` (compose.go:1299) is not here: a negative slice capacity panics, and `TestBuildEnvWithEmptyProcessEnvironment` kills it |
| compose_registry_config.go:150 | CONDITIONALS_BOUNDARY | `from < len(lower)` against `<=` in `registryHostSpellings`. At `from == len(lower)` `bytes.Index` of the non-empty needle returns -1 and the loop breaks, so the same spellings are found |
| events.go:99 | CONDITIONALS_BOUNDARY | `time.Since(connectedAt) > 30s`, exact clock equality |
| health_probe.go:48 | CONDITIONALS_BOUNDARY | `time.Since(p.at) < ttl`, exact clock equality |

The cap comparisons in `compose.go` (logs tail), `compose_project.go` (name prefix), `events.go` (backoff) and `deadline.go` are `min`/`max` now, so their old boundary rows are gone.

## server

| Location | Mutant | Why |
| --- | --- | --- |
| http.go:82, 1100; middleware.go:543, 544, 1120 | ARITHMETIC_BASE | const/var initializers (`maxHijackBodyBytes`, `defaultHijackHalfCloseIdle`, `overBudgetReadFloor`, `overBudgetReadCeil`, `authBodyReadDeadline`) |
| argon2.go:253 | NEGATION | `ConstantTimeCompare(...) == 1` on the second cache check inside a slow slot. Reaching it needs another request to prime the verifier between the first check and the slot acquire, which no test can sequence without a seam in production code |
| middleware.go:322, 348, 627, 651, 776 | CONDITIONALS_BOUNDARY | `now.Sub(firstFail) > window` and `time.Since(firstFail) <= window`, exact clock equality against the real clock. The overflow window check (707) takes `now` as a parameter, so `TestOverflowWindowOpenKeepsWindowAtExactBoundary` kills it |
| middleware.go:763, 768 | CONDITIONALS_BOUNDARY | `Equal(c.window) && compares > 0`. The count cannot be zero while the window still matches, so the boundary is unreachable |
| middleware.go:948 | CONDITIONALS_BOUNDARY | `r.ContentLength < limit` against `<=` in `preAuthBodyWant`. At `ContentLength == limit` the function returns the declared length or the limit, which are the same number |
| middleware.go:985, 1000 | CONDITIONALS_BOUNDARY | `total < 0` against `<= 0` in `preAuthBodyFits` and `beginPreAuthBody`. `poolTotalLocked` swaps a zero budget for the default, so `total` is never 0 here |
| middleware.go:1794 | CONDITIONALS_BOUNDARY | `len(auth) > 7` against `>= 7`. A header of exactly the word Bearer and one space trims to an empty token, which is what the non-matching path returns too |
| middleware.go:1058 | CONDITIONALS_BOUNDARY | `read <= held` against `<` in `grow`, the re-check under the pool lock. It only differs when another goroutine raised `held` to exactly `read` between the lock-free check and the lock, and the fall-through then charges `target - held` and still returns true. No test can sequence that without a seam in production code |
| middleware.go:1068 | CONDITIONALS_BOUNDARY | `target > read` against `>=` in `grow`. At equality the second `tryAddLocked(read-held)` repeats the call that just failed with the same amount under the same lock, so it fails again |
| argon2.go:149 | CONDITIONALS_BOUNDARY | `len(p.Hash) > MaxUint32`, needs a 4 GiB input |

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

## adapter

| Location | Mutant | Why |
| --- | --- | --- |
| drydock/adapter.go:42, 54, 55; drydock/sse.go:26 | ARITHMETIC_BASE | const/var initializers (`maxContainerLogBytes`, `followLogWindow`, `followLogGrace`, `sseHeartbeatInterval`) |
| drydock/adapter.go:628 | CONDITIONALS_BOUNDARY | `len(pending[idx]) > 0` against `>= 0`, appending zero bytes builds the same output |
| drydock/adapter.go:668 | CONDITIONALS_BOUNDARY | `i < utf8.UTFMax` against `<=` in `incompleteUTF8Suffix`. With four bytes in the tail a UTF-8 lead byte is always a full rune or invalid, which `FullRune` also reports as full, so the extra pass returns 0 like the loop exit |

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
| keys.go:181 | CONDITIONALS_BOUNDARY | `len(parts) > 2` against `>= 2` in `parseKeyLine`. A line of exactly two fields has `parts[2:]` empty, so the comment is the empty string either way |
| verify.go:475 | CONDITIONALS_BOUNDARY | `skew < 0` against `<= 0`. Negating zero is zero |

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
| portwing main.go:303 | INVERT_LOGICAL | `ok && isCharDevice(f)` against `\|\|` in `runHashToken`. A nil or non-character-device file takes `readSecretLine`, which sees `ENOTTY` from the termios call and falls back to the same prompt and plain read |
| server http.go:415 | INVERT_LOOPCTRL | `continue` against `break` after a failed SIGHUP reload. `break` leaves the `select`, nothing follows it in the `for`, and both skip the success log |
| server http.go:1449 | INVERT_LOOPCTRL | `continue` against `break` after a failed container refresh. Same shape as above: `break` leaves the `select` and the next tick starts the loop again |
| audit ring.go:83 | INVERT_LOGICAL | `sameDenial` was replaced by the `denialKey` struct comparison (`keyOf`), so the `&&` chain no longer exists |

## audit

Source: run 47454012585 (7 lived). Two are killed in `mutation_survivors_test.go`, two were loop bounds in the old O(n) scan inside `removeOldestPreAuthLocked`, which 8d0b0224 replaced with an O(1) slot queue, so they no longer exist.

| Location | Mutant | Why |
| --- | --- | --- |
| http_export.go:35 | CONDITIONALS_BOUNDARY | `len(rawCursor) > 0` against `>= 0`. A `cursor` key parsed from a URL always carries at least one value, so the empty-slice branch is unreachable |
| http_export.go:124 | CONDITIONALS_BOUNDARY | `i >= 0` against `> 0` in `parseCursor`. A dot at index 0 either fails the empty-epoch check or, with the mutant, fails `ParseUint` on the whole string, so both return an error |
| ring.go:409 | CONDITIONALS_BOUNDARY | `limit < n` against `<=` in `records`. At equality `n = limit` assigns the same value |
| ring.go:353 | CONDITIONALS_BOUNDARY | `out[n-1].Cursor > rb.exported` against `>=` in `exportAfterChecked`. At equality the watermark is assigned the value it already holds |

## Advisory mutators: edge, adapter, docker

Source: advisory (non-gating) mutators from run 47854383780. 35 lived in these three packages: 17 are killed by new tests (`advisory_survivors_test.go` in edge, docker and adapter/drydock, `containers_advisory_test.go` in adapter), 18 are recorded here.

| Location | Mutant | Why |
| --- | --- | --- |
| edge/client.go:1220, 1228, 1256, 1268, 1276, 1284, 1292, 1299, 1309, 1322, 1335, 1344 | INVERT_LOOPCTRL | Every one is a `continue` inside a `case` of the `switch env.Type` in `readPump`. As a `break` it leaves the switch instead of the loop, and nothing follows the switch in the loop body, so the next iteration starts the same way |
| edge/client.go:2161, 2169 | INVERT_LOOPCTRL | A `continue` inside `case <-pollTicker.C` of the `select` in the `writePump` poll goroutine. As a `break` it leaves the select, and nothing follows the select in the loop body, so the loop goes round again either way |
| edge/tunnel.go:628 | INVERT_LOOPCTRL | `break` against `continue` in `execDemuxer.decode` when the header is still incomplete. The header copy takes `min(room, len(chunk)-r)` bytes, so an incomplete header means `r == len(chunk)` and the loop condition ends it anyway |
| edge/client.go:748 | INVERT_LOGICAL | `errors.Is(err, websocket.ErrBadHandshake) && resp != nil` as `\|\|`. gorilla's `DialContext` only returns a non-nil response alongside `ErrBadHandshake`, so no dial produces a 404 response with any other error |
| docker/compose_procgroup_linux.go:167 | INVERT_LOOPCTRL | `continue` against `break` on a non-numeric `/proc` entry in `liveGroupMembers`. `ReadDir` sorts by name and every PID name sorts before any letter-led entry such as `cpuinfo`, so no PID follows the first non-numeric one |
| docker/compose_registry_config.go:507 | INVERT_LOOPCTRL | `break` against `continue` when scanning `op.auths` for a key that normalizes to the supplied server. With one matching key both pick it. With several, the original takes the first in map order and the mutant the last, and Go randomizes that order, so a test sees one random match either way |
