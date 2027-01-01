# Reference

[Back to README](../README.md)

## Configuration

UUIDs must be unique and use lowercase canonical form. Removing a check deletes its state.
Intervals measure elapsed time. Cron defaults to `UTC` and accepts IANA zones such as `Europe/London`; `Local` is rejected.
`depends_on_regions` is metadata for external alert routing, not built-in inhibition.

`description` is optional plain text, including multiple lines with YAML `|`. HTML and Markdown are not rendered.
It appears on hover or keyboard focus over the check name and below the name on its detail page.
Changing it reloads without resetting check state or ping history.

`public_url` accepts an HTTP(S) origin without a subpath, credentials, query, or fragment.
CLI overrides: `-config` (default `config.yml`) and `-listen` (default `:8000`).
Invalid YAML reloads keep the previous configuration active. Environment changes require a restart.

## Cron

Five fields: minute, hour, day-of-month, month, day-of-week.
Each accepts `*` or a single number; minutes and hours also accept `*/N` (maximum step 60 and 24 respectively).
Sunday is `0` or `7`. At least one of day-of-month and day-of-week must be `*`. Other syntax is rejected.

```text
*/15 * * * *   # Every 15 minutes
0 2 * * *      # Daily at 02:00
```

Schedules must occur every calendar year; February 29 schedules are rejected.
During DST changes, fixed minute/hour schedules use only the first occurrence of a repeated time;
wildcard schedules can run in both occurrences. Nonexistent local times are skipped.

## Webhooks

Set `notify: true` on the checks to notify on failure and recovery.
The webhook requires `name` and `url`. Only `webhook.url` supports `${VARIABLE}` expansion;
missing or empty variables are rejected. Omit `body` for default JSON, or use a Go template with the `json` helper.

Discord example:

```yaml
webhook:
  name: discord
  url: "${DISCORD_WEBHOOK_URL}"
  body: |
    {"content": {{ json .message }}, "allowed_mentions": {"parse": []}}
```

Use a Discord URL ending in `?wait=true`. Temporary delivery errors retry automatically;
persistent errors appear on the check page. Timeouts or restarts can result in duplicate notifications.

## Ping API

GET, HEAD, and POST support `/ping/<uuid>` with these suffixes:

| Suffix | Meaning |
| --- | --- |
| none or `/0` | Success |
| `/start` | Execution started |
| `/fail` or `/1`–`/255` | Failure |
| `/log` | Log only |

HEAD records a ping too. `/start` and `/log` do not refresh the success deadline.
Use `rid=<uuid>` to correlate start and completion; run IDs must be lowercase canonical UUIDs.
Limits: 128 checks, 20 recent events per check, and 8192 bytes per body (`Ping-Body-Limit`). Longer bodies are truncated.
The check detail page shows these recent pings newest first, with execution duration and expandable logs/run IDs.
This is an in-memory ping history, cleared on restart; it does not record deadline transitions or webhook deliveries.
Reload the page manually to see new pings and updated statuses; no updates are fetched in the background.

Grace applies both to missed successes and unfinished executions. Explicit failures act immediately.
Paused checks ignore pings for state changes; unpausing starts a new observation period.

### Keep the job exit status

With `./job && curl -f ...`, the scheduler gets curl's exit status after a successful job.
If the server keeps returning `503`, curl exits with 22 after retries. Appending `|| true`
to the whole command would also hide a real job failure.

For success-only reporting, set `PING_URL` to the check's direct `/ping/<uuid>` URL.
Use curl with `--retry-connrefused` support (added in 7.52.0). Replace `./job` with the
executable and its arguments in this standalone script.

```sh
#!/bin/sh
./job || exit "$?"

if ! status=$(curl -q -fsS -m 10 --retry 5 --retry-connrefused \
    -o /dev/null -w '%{http_code}' "$PING_URL") || [ "$status" != 200 ]; then
    echo "Job succeeded, monitoring ping unconfirmed" >&2
fi
exit 0
```

Only the ping is retried. Allow time for up to six attempts (10 seconds each) plus backoff
in the job's time limit. A redirect can pass `curl -f`, so the script checks for HTTP 200.
An unreachable service also triggers the warning. In Kubernetes, if all Pods fail
[readiness](#metrics-and-health), the Service may have no ready endpoint to answer the request.

HTTP 200 confirms that PostgreSQL committed the state transaction. If the server cannot confirm
the commit, it returns `503`. There is no queue. After reconnecting or restarting, the server
restores committed state. A missing success can still trigger an alert even when the job exited 0.
If only the commit response was lost, retrying can record a second success at a later time.
`rid` correlates events and does not deduplicate retries.

## Metrics and health

`hc_check_up` has `name`, `unique_key`, and `depends_on_regions` labels.
Only `down` maps to 0; other states map to 1.
With a nonempty `HC_METRICS_KEY`, `/metrics` requires `Authorization: Bearer <HC_METRICS_KEY>`.

- `/healthz`: process liveness, independent of PostgreSQL.
- `/api/v3/status/`: database readiness; returns `503` during an outage.
- `/metrics`: returns `503` during a database outage.

## Runtime

Application logs use one JSON object per line on stderr. `HC_LOG_LEVEL` sets the minimum severity:
`debug`, `info` (default), `warn`, or `error` (case-insensitive). Invalid values prevent startup.
Changes require a restart.

Accepted pings emit `INFO` after the state transaction succeeds, including the check name,
dashboard key, event kind, resulting status, and exit code when supplied.
Use `HC_PING_LOGS` to choose their content (case-insensitive; invalid values prevent startup):

- `off`: do not emit accepted-ping records.
- `metadata` (default): emit the fields listed above without the ping body or run ID.
- `full`: also emit `event_id`, `event_time`, `body`, `truncated`, and, when available,
  `rid` and `duration_ns` (execution duration in nanoseconds). The body and truncation flag
  match the dashboard event, including the 8192-byte body limit.

`full` sends the submitted body and run ID to the log collector; they may contain sensitive data.
Ping URLs, ping UUIDs and authorization headers are not added to records. Submitted bodies or run IDs
can themselves contain sensitive values. A `fail` ping is still an `INFO` record; its `kind` and exit code describe the failure.
Successful configuration reloads emit `WARN`; reload, storage, and server errors emit `ERROR`.
`HC_LOG_LEVEL=warn` suppresses accepted-ping records in all modes while retaining reloads and errors.
An external collector can forward container logs to VictoriaLogs; the application does not send logs directly.

Allow two persistent PostgreSQL sessions per process, one for state and sender ownership and
one for `LISTEN`. Transaction-mode connection poolers are unsupported. During overlap a standby
uses `NOTIFY` in the same transaction as each state change. Notifications wake the sender to read
committed state. They carry no check data.

The sender wakes for local changes, peer notifications, deadlines and retries. It rechecks state
at least every 30 seconds when idle. A detected listener disconnect logs an error and switches to
one-second polling until the listener reconnects. A silent connection failure can delay peer updates
until the next recheck, and a failure that clears before then can go unreported.

The container reads configuration as UID 65532. Mount the configuration directory for reloads;
Kubernetes ConfigMap mounts must not use `subPath`.

## Rolling upgrades

For the first upgrade from a release without `LISTEN` and `NOTIFY`, stop the old process before
starting the new one (Kubernetes `Recreate`). Older workers cannot wake the new sender. Allow
for a brief outage and keep ping retries enabled.

Keep one replica. For later compatible image updates, two processes can briefly share the same database
and identical parsed configuration. Start the replacement, wait for `/api/v3/status/` to return 200,
then send SIGTERM to the old process and let it exit. In Kubernetes, use `RollingUpdate` with
`maxSurge: 1` and `maxUnavailable: 0`. Keep client retries for connection failures during routing changes.

Never overlap incompatible schemas or releases requiring exclusive database access. Downgrades are unsupported.
Change configuration separately while one process is running. During overlap a different configuration
fails startup or reload, and the watcher retries a rejected reload after the other process exits.

Both instances serialize updates on the PostgreSQL runtime row, reading committed state before each operation.
They use the PostgreSQL clock for ping times, deadlines, execution durations and webhook retries.
Only the session holding the webhook lock sends notifications. On shutdown the sender finishes its
current request and retries saving the result once if the database connection failed.
An idle standby checks for sender lock availability every second.
If the sender loses its database session during an HTTP request, another worker can retry the
pending notification even while the original request is in flight. Notifications can be duplicated or
arrive out of order. When successful `down` and `up` deliveries overlap, the worker sends the current
status again to the same recipient. This can repeat a notification the recipient already received.

## Testing

To test the [shell example](#keep-the-job-exit-status), run it with `sh -e` against a disposable
local instance with an active check. Substitute `sh -c 'exit 42'` for `./job` and expect
exit 42 with no ping.
With `true`, expect exit 0 and a recorded success. Disconnect the instance from PostgreSQL
and repeat with `true`. Expect exit 0 with a warning after retries. Reconnect and verify that
the last success time is unchanged. Repeat with an unused local port to test connection refusal.

The browser regression test requires `agent-browser` with Chromium installed:

```sh
HC_TEST_BROWSER=1 go test ./tests/e2e -run TestDashboardManualRefreshBrowser -v
```

It exercises the real HTTP handler and Content Security Policy, driving interval
callbacks manually. It verifies that statuses and history change only after a manual
reload, with no background requests, and covers saved preferences, tooltips, mobile
card navigation, escaped logs, and configuration changes. The default Go suite skips
this opt-in browser test.

PostgreSQL integration tests require a disposable local database named `hc_test`; they reset application data:

```sh
HC_TEST_POSTGRES=1 DB_HOST=127.0.0.1 DB_PORT=15432 DB_NAME=hc_test \
  DB_USER=hc_test DB_PASSWORD=local-test DB_SSLMODE=disable go test -race ./...
```

See the [compatibility harness](../tests/compatibility/README.md) for Ping API and cron comparisons with upstream Healthchecks.
