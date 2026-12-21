# ADR 0010: Autoscaling on request rate

- **Status:** accepted (M5.6, first part)
- **Date:** 2026-12-21

## Decision

Routers already report activity every 5 s for scale to zero (ADR 0008); they now report how many requests each app had. The control plane keeps about a minute of these reports per app and measures the rate over the last 30 s. Reports from several routers add up, so the rate is the app's total however many routers there are.

An app with autoscaling (`haven autoscale APP --min 1 --max 5 --target 50`) gets `ceil(rate / target)` copies, kept between min and max, recomputed every 5 s. The result only changes the app's desired copies; the scheduler places and retires copies as for any change (ADR 0007), and each change is written to the audit log with its reason.

- **Up at once:** more copies as soon as the rate calls for them.
- **Down slowly:** never below the highest number any decision in the last minute asked for. A dip of a few seconds does not remove copies that are needed again a moment later (the same rule as the Kubernetes autoscaler's scale-down stabilisation window).
- **No fight with people:** while autoscaling is on, `haven scale` is refused; turning it off leaves the copies as they are.
- **Asleep apps** are left to scale to zero; an app being deployed is left alone until the deploy ends.

## Measured

One machine, the real programs, an app with min 1, max 4, target 50 requests/s per copy, then 150 requests/s for 60 s through the router:

| Time | Rate seen | Copies |
| --- | --- | --- |
| 20 s | 87/s | 1 → 2 |
| 30 s | 137/s | 2 → 3 |
| 61 s (traffic stops) | falling to 0 by 96 s | 3, held |
| 132 s / 142 s | 0 | 3 → 2 → 1 |

All 9,001 requests answered 200 while copies were added (p99 3.6 ms).

## Trade-offs

- The 30 s rate window makes the scaler steady but slow to react: three copies took 30 s to arrive. Shorter windows react faster and flap more; the window is a setting (`Config.RateWindow`).
- Request rate is a proxy for load. CPU or in-flight requests per copy would be better signals for apps whose requests vary a lot in cost; they need agents to report per-copy load (later).
