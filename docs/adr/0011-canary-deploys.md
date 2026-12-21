# ADR 0011: Canary deploys with automatic rollback

- **Status:** accepted (M5.6, second part)
- **Date:** 2026-12-21

## Context

A deploy that starts and answers its health check can still be broken: a bad query, a missing setting, an exception on one page. Haven's rolling deploy (ADR 0007) checks only that copies start, so such a release would take every request until someone noticed. AI-written apps make this more likely, and their owners are less likely to be watching.

## Options

1. **Health checks only** (what we had). Catches releases that crash; misses releases that run and fail requests.
2. **Fixed error threshold:** roll back if the new release fails more than X% of requests. Simple, but it blames the new code when a shared dependency (a database, an outside API) is down and both releases fail.
3. **Canary compared with the serving release:** send a small share of live requests to the new release and compare its error rate with the old one's *on the same traffic at the same time*. Used by Spinnaker/Kayenta, Argo Rollouts and Flagger.

## Decision

Option 3. With a policy (`haven canary APP --steps 10,50 --bake 60s --max-error-increase 0.05`), a deploy:

1. starts enough copies of the new release for the first step's share (at least one) next to the serving release;
2. routers send that percentage of requests to it (a weighted pick before the usual power-of-two-choices pick), and count each release's requests and failures: transport errors and 5xx answers;
3. routers add these counts to the activity report they send every 5 s; the control plane sums them per step and judges them every second;
4. if at least `min_requests` (20) reached the new release and its error rate exceeds the serving release's by more than `max_error_increase` (5 points), the deploy **rolls back**: the new copies stop, the old release keeps all the traffic, and the release, its build log and the audit log say why;
5. otherwise the share steps up after each bake period; after the last step the new release starts at full size and takes over as in an ordinary deploy.

Details:

- **No traffic, no verdict:** if too few requests reach the new release (a quiet app), the step passes and the build log says so. Blocking every deploy of a little-used app would be worse.
- **A canary that dies does not fail requests:** if the new release's copies are ejected (ADR 0005), the router sends their share to the serving release.
- **The first deploy, and a sleeping app,** have nothing to compare with and deploy normally.
- **Failover:** the share is part of the desired state in Postgres. A control plane that takes over mid-canary marks the deploy failed and clears the share, like any interrupted deploy (ADR 0009); the old release keeps serving.
- Outcomes are recorded only while an app has a canary, so the normal path pays nothing.

## Measured

One machine, the real programs (havend, a node agent, the router), `haven-load` at a steady 200 requests/s for 150 s. Policy: steps 10% and 50%, 20 s each.

| Release | What happened |
| --- | --- |
| v2: fails every other request | Rolled back within 6 s of the upload, build included: "failed 50.0% of 50 requests; the serving release 0.0% of 385" |
| v3: healthy | 10%: 364 requests, 0 failed. 50%: 1,767 requests, 0 failed. Live 42 s after upload |

Of 30,001 requests, **34 failed**, all during v2's few seconds at 10%; none while v3 took over. p99 2.5 ms. Without a canary, v2 would have failed half of all requests until someone rolled it back by hand.

## Consequences

- Detection takes up to one report interval (5 s) plus the time to reach `min_requests`; a shorter interval reacts faster at the cost of more reports.
- 5xx answers from the canary reach the users who were sent to it; the router does not retry them, because a request that reached the app may not be safe to repeat (ADR 0005).
- Error rate is the only signal. Latency (a release that answers but slowly) and business metrics are later additions: routers can report latency the same way.
- Each user's requests are split independently, so one person can see both releases during a canary. Sticky assignment (by session) is a later option for apps where that matters.
