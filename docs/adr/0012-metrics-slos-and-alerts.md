# ADR 0012: Request metrics, SLOs and burn-rate alerts

- **Status:** accepted (M5.5)
- **Date:** 2026-12-21

## Context

Until now Haven could say whether an app was running, not whether it was working: how many requests it gets, how many fail, how slow they are, and whether that is acceptable. Canary deploys (ADR 0011) compare error rates for a few minutes; owners need the same view all the time, and to be told when something is wrong rather than having to look.

## Options

1. **Run Prometheus, Grafana and Alertmanager next to Haven.** The industry standard, and the right answer at scale, but three more services to run, secure and pay for on a one-machine free-tier deployment, and the console could not show an app's numbers without them.
2. **Built in, compatible with option 1.** Haven measures requests itself, keeps a short history, judges SLOs and shows charts; it also serves the standard Prometheus format, so a team can add Prometheus and Grafana later without changing anything.

## Decision

Option 2.

- **Measured at the router**, the one place every request passes: status class and latency for each app. Latency runs to the app's **response headers**, not the end of the body: a stream or WebSocket can stay open for minutes, and a slow client's download says nothing about the app. Waking a sleeping app counts, because the user waited for it. An app that cannot be reached counts as a failure.
- **Histograms, not averages:** latency goes into fixed buckets (5 ms to 10 s). Bucket counts add up across routers and over time, so percentiles can be computed from merged data; averages cannot be merged that way, and they hide the slow requests users notice.
- **Routers send summaries** (requests, failures, bucket counts per app) with their existing 5-second activity report. The control plane adds them into 10-second slots, six hours per app, in memory: about 1.4 MB per app.
- **Two SLOs per app** (defaults: 99.5% of requests succeed; 99% answer within 500 ms; `haven slo` changes them). The latency threshold must be a bucket bound, so "good" is counted exactly instead of estimated.
- **Multi-window burn-rate alerts** (Google SRE workbook, ch. 5): the burn rate is the share of requests that went wrong divided by the error budget. An alert fires when both a long and a short window burn fast: 14.4× over 1 h and 5 min (2% of a 30-day budget in an hour), or 6× over 6 h and 30 min. The long window shows the problem is real; the short one shows it is still happening, so the alert stops soon after the problem does. Fewer than 20 requests never page anyone. Alerts are written to the audit log (`alert.firing`, `alert.resolved`) and shown in the console and CLI.
- **Trace context:** the router starts a W3C `traceparent` for every request (it does not trust one sent by a client) and returns the trace id as `X-Request-Id`. Failed and very slow requests are logged with it, so a user's "request abc123 failed" can be found. There is no trace store yet.
- **Prometheus endpoints:** the router's `/metrics` on its admin port (requests and latency per app); the control plane's `/metrics` with the internal token (events by action, nodes, copies per app, alerts firing).
- **Where to look:** a Metrics tab in the console (requests/s, failure rate, p99, SLO status, alerts, a table of every value) and `haven metrics APP`.

## Measured

One machine with two shared CPUs, the real programs.

| Check | Result |
| --- | --- |
| Cost of measuring: static app, 32 connections, 15 s | 8,778 requests/s, p99 9.4 ms (8,409/s and 9.9 ms before; within run-to-run noise) |
| Accuracy: 15,000 requests at 100/s to an app where 2% fail and 5% take 600 ms | router and control plane both counted 297 failures, exactly as the load tester saw |
| SLOs on the same run | availability 98.0% (burn 4.0×), latency 95.2% within 500 ms (burn 4.8×); no alert, correctly: both below 6× and 14.4× |
| Alerts (unit test, simulated time) | 10 min at 50% failure fires the fast and slow alerts; the fast one resolves 5 min after recovery, the slow one 30 min after |

## Consequences

- **Percentiles are estimates within a bucket.** In the run above the true p99 was 602 ms; interpolating in the 500–1000 ms bucket gave 896 ms. Counting against the SLO threshold is exact; only the charted p99 is approximate. Finer buckets near common thresholds would narrow it, at the cost of larger reports.
- **Six hours of history, lost on restart or failover.** Enough for charts and for the alert windows, not for a 30-day SLO report. Writing the 10-second slots to Postgres (about 2 MB per app per day) is the next step when it matters; teams that need long history can scrape `/metrics` with Prometheus today.
- **Alerts go to the audit log and the console only.** Sending them out (email, a webhook, Slack) means the control plane calling addresses that users choose, which needs egress controls first (M6).
- The router's admin port now serves app names and traffic; it must stay private (it listens on localhost in the AWS setup).
