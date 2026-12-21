# Benchmarks

Measured with `haven-load` (`cmd/haven-load`). Each table says where it ran; numbers from different machines are not comparable.

## Router overhead, 2026-12-17

**Setup.** One 2-CPU Linux VM running everything at once: the load tester, the router (`--route` to two backends, no login wall, no rate limit) and two tiny Go backends that return 22 bytes. Every process competes for the same two CPUs, so these are lower bounds for the router.

| Test | Throughput | p50 | p90 | p99 | p99.9 | Errors |
| --- | --- | --- | --- | --- | --- | --- |
| One backend directly, closed loop, 32 connections | 29,913/s | 0.89 ms | 1.95 ms | 5.33 ms | 7.81 ms | 0 |
| Through the router, closed loop, 32 connections | 8,409/s | 3.59 ms | 6.27 ms | 9.89 ms | 17.72 ms | 0 |
| Through the router, open loop at 2,000/s | 2,000/s | 0.73 ms | 1.69 ms | 4.36 ms | 7.87 ms | 0 |
| Through the router, open loop at 5,000/s | 5,000/s | 0.77 ms | 3.04 ms | 7.64 ms | 10.51 ms | 0 |

**Reading it.**
- Flat out on two shared CPUs the router forwards about 8,400 requests a second. Each request crosses two network hops instead of one and the router, tester and backends share the CPUs, so it is roughly a quarter of the direct rate.
- At a steady 5,000 requests a second, 99% of requests finish within 7.6 ms, including the router.
- Closed-loop numbers mix latency with queueing: 32 connections sending as fast as answers come back keep every queue full, so p50 is higher than at a fixed 5,000/s. The open-loop rows are what a user at that traffic level would see.

## Why open loop

A closed-loop tester waits for each answer before sending the next request. When the server stalls, it stops sending, so the stall produces one slow sample instead of the many slow requests real users would have sent during it, and the tail looks better than it is (coordinated omission). `haven-load -rate N` sends on a fixed schedule and measures each request from when it was due. `TestOpenLoopCountsTheStall` checks this: a single 500 ms stall raises the open-loop p99 above 200 ms while the closed-loop p99 stays under 100 ms.

## Next

- The same tests on the AWS instance, with the tester on a separate machine (M5.5).
- Profiles (`pprof`) of the router at its limit, to find what each request costs.
- Wake-up after sleep: measured separately in [ADR 0008](adr/0008-scale-to-zero.md): about 0.2 s for a Flask app, 1–4 ms for a static site.

## Cost of measuring every request (M5.5)

Same machine and method as the router benchmark above: a static app, 32 connections, 15 s, through the router with request metrics on.

| | Requests/s | p50 | p99 |
| --- | --- | --- | --- |
| Before metrics | 8,409 | | 9.89 ms |
| With metrics | 8,778 | 3.42 ms | 9.41 ms |

The difference is within run-to-run noise: measuring adds no visible cost.
