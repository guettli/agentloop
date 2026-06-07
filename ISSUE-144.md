## Goal

Add a live, streaming "tail" view of the in-flight run on the issue-detail page. When the issue's `agent.lock` is live, the user sees the agent's narration appear as it is written, with auto-scroll and a Pause toggle. The view is read-only, matches the existing Web UI contract (`internal/webui/data.go:1`), and uses the same on-disk file the post-run parser already consumes (`<metaDir>/run-XXXX/output.json`).

## Endpoint

Add one new authenticated route to `internal/webui/server.go:147`:

```
GET /loop/{name}/issue/{number}/tail   →   text/event-stream
```

The handler:
1. Re-resolves the issue's `metaDir` and the latest run directory via `meta.Store.LatestRunDir()` (mirroring `Data.readIssue` in `internal/webui/data.go:227`).
2. If `agent.lock` is not live (`lock.IsHeldLive`), writes one SSE event `event: idle` and closes — the client uses this to stop reconnecting.
3. Otherwise streams events from a new `tailRunOutput` helper (see below) until the run ends or the request context is cancelled.
4. Sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `X-Accel-Buffering: no`, and calls `http.Flusher.Flush()` after every frame. Refuses the request with `500` if the response writer is not a Flusher (so tests catch misconfiguration).

## Tailer

New file `internal/webui/tail.go` exporting `tailRunOutput(ctx, runDir, lockPath, send) error`. It:
- Opens `runDir/agent.OutputFile`, seeks to start, uses `bufio.Scanner` with the same 32 MiB buffer ceiling as `agent.ParseResult` (`internal/agent/result.go:113`).
- For each complete NDJSON line, parses it into an `rpcMsg` shape (move the unexported `rpcMsg` from `internal/agent/result.go:69` into a new `internal/agent/stream.go` and export it as `agent.Message`, so both parsers share one definition).
- Emits SSE frames classified the same way as `ParseResult`:
  - `event: chunk` `data: {"text": "..."}` — `agent_message_chunk` text content. Like `ParseResult`, drop the accumulated chunk buffer when a `tool_call`/`tool_call_update` arrives, then start fresh. The browser receives the *display-ready* sequence: narration → tool marker → narration → ... → final summary.
  - `event: tool` `data: {"name": "<tool>"}` — `tool_call` / `tool_call_update`; pull the tool name from the params if present, otherwise emit a placeholder.
  - `event: result` `data: {"stopReason":"end_turn","inputTokens":N,"outputTokens":N}` — terminal `result.stopReason`.
  - `event: error` `data: {"message":"...","kind":"..."}` — JSON-RPC error.
- When the scanner's buffered read returns no new line, polls every 500 ms: re-stats the file (continue tailing if it grew), and re-checks `lock.IsHeldLive(lockPath)`. When the lock is stale, drains any remaining bytes, emits `event: end` (with a `reason` field: `success` / `error` / `crashed`, classified by what was seen), and returns.
- Sends `event: ping` `data: keepalive` every 15 s so proxies do not idle-kill the connection.
- Returns as soon as `ctx.Done()` fires so client disconnect ends the goroutine.

## Template

Extend `internal/webui/templates/issue.html:10`:

1. Above the existing "Runs" accordion, render a `<section id="live-tail">` **only when** `.Detail.HasLock` and `.Detail.LockLive` and `.Detail.HasLatestRun`. The block contains:
   - Header: run name, a red "● live" badge, the agent's PID, and two buttons — **Pause** (toggles appending) and **Auto-scroll** (toggles sticky-to-bottom). Both default on.
   - A `<pre id="tail-pre" class="bg-light p-2" style="max-height:60vh; overflow:auto">` for the streamed text.
2. Inline `<script>` (vanilla, no new CDN deps — htmx-sse is unnecessary for one stream):
   - Opens `new EventSource("/loop/{{.LoopName}}/issue/{{.Detail.Number}}/tail")`.
   - On `chunk`: append `data.text`. On `tool`: append a styled line `→ tool: <name>`. On `result`: append `✓ finished (<stopReason>) — N/N tokens`, then close. On `error`: append a red `✗ error: <message>`. On `end` with `reason=crashed`: append a grey `…agent crashed; will be relaunched next tick`.
   - Pause: stop appending. New events are pushed into an in-memory buffer; on resume the buffer is flushed in one append.
   - Auto-scroll: when on, after each append set `tailPre.scrollTop = tailPre.scrollHeight`. Auto-disables if the user manually scrolls up (compare scrollTop+clientHeight against scrollHeight − 8 px).
   - On `end` or `idle`, the script closes the EventSource and triggers `setTimeout(() => location.reload(), 1500)` so the now-finished run shows up in the regular accordion (with parsed result, route, etc.).

The existing Bootstrap CSS already covers the badge and buttons; add only the rule `#tail-pre { white-space: pre-wrap; word-break: break-word; }` to `layout.html`.

## Tests

In `internal/webui/tail_test.go` (new):
- `TestTailRunOutputStreamsParsedEvents` — write a temp `output.json` in stages (handshake, agent_message_chunk×3, tool_call, agent_message_chunk×2, result), with a fake `lock` file that reports live, and verify the helper emits exactly `[chunk, chunk, chunk, tool, chunk, chunk, result, end]` in order. Drive the loop by appending bytes and calling a fake clock; use a channel-fed `send` to assert each event.
- `TestTailStopsWhenLockGoesStale` — same setup but never write `result`; flip the lock-live check to false and assert the helper returns within one poll, emits `end` with `reason=crashed`.
- `TestTailHandlesPartialLine` — write a half-line, run one poll cycle (no event emitted), append the rest with `\n`, run another (emits the chunk).

In `internal/webui/server_test.go`, add `TestIssueTailRequiresAuth` (303 to `/login` for unauthenticated) and `TestIssueTailEmitsIdleWhenNoLiveLock` (issue with no `agent.lock` returns one `event: idle` frame and EOF). Both can use `httptest.NewServer` so the Flusher behaves; existing tests using `httptest.NewRecorder` stay untouched.

## Docs

- Add a one-line entry in `README.md`'s Web UI section noting that an in-flight issue page streams the agent's output live, with pause/auto-scroll.
- Add a short package comment at the top of `internal/webui/tail.go` explaining that it shares the NDJSON parse shape with `internal/agent` and is intentionally read-only.

## Non-goals (this PR)

- No stderr stream — the user asked for progress, not debug logs.
- No "kill this run" or other write actions — Web UI stays read-only per `internal/webui/data.go:1`.
- No history scrubber / jump-to-line — only the current in-flight run is tailed.
- No new CSS framework or JS dep; vanilla `EventSource` and existing Bootstrap classes are sufficient.

## File-by-file change list

- `internal/agent/stream.go` *(new, small)* — move `rpcMsg` here and export as `agent.Message` so both `ParseResult` and the tailer reuse it. `result.go` keeps using it under the new name.
- `internal/webui/tail.go` *(new)* — `tailRunOutput` helper + tiny SSE writer.
- `internal/webui/server.go` — register `GET /loop/{name}/issue/{number}/tail` and its handler (~40 lines).
- `internal/webui/data.go` — small helper `Data.LiveRunDir(loopName, number)` returning `(runDir, lockPath, ok, error)` so the handler does not re-implement the meta plumbing.
- `internal/webui/templates/issue.html` — live-tail section + inline script (~50 lines, gated on `LockLive`).
- `internal/webui/templates/layout.html` — one CSS rule.
- `internal/webui/tail_test.go` *(new)*, `internal/webui/server_test.go` — tests above.
- `README.md` — one-line UI note.
