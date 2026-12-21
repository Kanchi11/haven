import { useEffect, useState, type PointerEvent } from "react";
import { api, type MetricsPoint, type MetricsReport, type SLIReport } from "../../api";
import { useAsync } from "../../hooks";
import { Empty, ErrorNote, Loading, NeedsRole, isForbidden } from "../../components/ui";

const windows = ["15m", "1h", "6h"] as const;

const clock = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
const fmt = {
  rps: (v: number) => (v >= 100 ? v.toFixed(0) : v.toFixed(1)) + "/s",
  pct: (v: number) => (v * 100).toFixed(v > 0 && v < 0.01 ? 2 : 1) + "%",
  ms: (v: number) => (v >= 1000 ? (v / 1000).toFixed(2) + " s" : v.toFixed(v < 10 ? 1 : 0) + " ms"),
};

export function Metrics({ app }: { app: string }) {
  const [win, setWin] = useState<(typeof windows)[number]>("1h");
  const report = useAsync(`metrics/${app}/${win}`, () => api.metrics(app, win));
  const { reload } = report;
  useEffect(() => {
    const t = setInterval(reload, 10_000); // routers report every 5 s; the series moves in 10 s steps
    return () => clearInterval(t);
  }, [reload]);

  if (isForbidden(report.error)) return <NeedsRole what="its metrics" />;
  const r = report.data;
  return (
    <div className="stack">
      <div className="row" role="group" aria-label="Time range">
        {windows.map((w) => (
          <button key={w} className={w === win ? "" : "link"} aria-pressed={w === win} onClick={() => setWin(w)}>
            Last {w}
          </button>
        ))}
      </div>
      <ErrorNote error={report.error} />
      {!r && report.loading && <Loading />}
      {r && r.totals.requests === 0 && <Empty>No requests in the last {win}. Charts appear once the app gets traffic.</Empty>}
      {r && r.totals.requests > 0 && <Report r={r} />}
      {r && <p className="muted">History: {r.history}.</p>}
    </div>
  );
}

function Report({ r }: { r: MetricsReport }) {
  const last = [...r.points].reverse().find((p) => p.requests > 0);
  return (
    <>
      {r.alerts.length > 0 && (
        <div className="error" role="alert">
          {r.alerts.map((a) => (
            <div key={a.sli + a.rule}>
              {a.sli === "availability" ? "Too many requests are failing" : "Too many requests are slow"}: the error budget is
              burning {a.burn_rate.toFixed(1)}× too fast ({a.rule} alert, since {clock(a.since)}).
            </div>
          ))}
        </div>
      )}
      <div className="slos">
        <SLOCard title="Availability" sli={r.slis.availability} what={`${fmt.pct(r.slo.availability)} of requests succeed`} />
        <SLOCard
          title="Latency"
          sli={r.slis.latency}
          what={`${fmt.pct(r.slo.latency_target)} answer within ${fmt.ms(r.slo.latency_ms)}`}
        />
      </div>
      <div className="charts">
        <Chart title="Requests" points={r.points} value={(p) => p.rps} format={fmt.rps} now={last?.rps} />
        <Chart
          title="Failed requests"
          points={r.points}
          value={(p) => (p.requests > 0 ? p.error_rate : undefined)}
          format={fmt.pct}
          now={last?.error_rate}
          target={1 - r.slo.availability}
          targetLabel="budget"
        />
        <Chart
          title="Latency p99"
          points={r.points}
          value={(p) => p.p99_ms}
          format={fmt.ms}
          now={last?.p99_ms}
          target={r.slo.latency_ms}
          targetLabel="objective"
        />
      </div>
      <details>
        <summary>Table</summary>
        <table>
          <thead>
            <tr>
              <th scope="col">Time</th>
              <th scope="col">Requests/s</th>
              <th scope="col">Failed</th>
              <th scope="col">p50</th>
              <th scope="col">p95</th>
              <th scope="col">p99</th>
            </tr>
          </thead>
          <tbody>
            {r.points.map((p) => (
              <tr key={p.t}>
                <td>{clock(p.t)}</td>
                <td>{fmt.rps(p.rps)}</td>
                <td>{p.requests ? fmt.pct(p.error_rate) : "–"}</td>
                <td>{p.p50_ms !== undefined ? fmt.ms(p.p50_ms) : "–"}</td>
                <td>{p.p95_ms !== undefined ? fmt.ms(p.p95_ms) : "–"}</td>
                <td>{p.p99_ms !== undefined ? fmt.ms(p.p99_ms) : "–"}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </>
  );
}

function SLOCard({ title, sli, what }: { title: string; sli: SLIReport; what: string }) {
  const met = sli.actual === undefined || sli.actual >= sli.objective;
  const burn = sli.burn_rates["1h"] ?? 0;
  return (
    <section className="slo" aria-label={`${title} objective`}>
      <h3>{title}</h3>
      <div className="muted">Objective: {what}</div>
      <div>
        <span className={met ? "status-ok" : "status-bad"}>{met ? "Met" : "Missed"}</span>{" "}
        {sli.actual !== undefined && <>· now {fmt.pct(sli.actual)} of {sli.total.toLocaleString()} requests</>}
      </div>
      <div className="muted">
        Budget burn over the last hour: {burn.toFixed(1)}× {burn > 1 ? "(faster than the objective allows)" : ""}
      </div>
    </section>
  );
}

const W = 300;
const H = 120;
const PAD = { top: 8, right: 8, bottom: 18, left: 0 };

type ChartProps = {
  title: string;
  points: MetricsPoint[];
  value: (p: MetricsPoint) => number | undefined;
  format: (v: number) => string;
  now?: number;
  target?: number;
  targetLabel?: string;
};

// Chart is a single-series line: no legend (the title names it), one
// recessive gridline at the top value, gaps where there is no data, a dashed
// line for the objective, and a crosshair with the value under the pointer.
export function Chart({ title, points, value, format, now, target, targetLabel }: ChartProps) {
  const [hover, setHover] = useState<number | null>(null);
  const vals = points.map(value);
  const top = niceMax(Math.max(0, ...vals.map((v) => v ?? 0), target ?? 0));
  const x = (i: number) => PAD.left + (i / Math.max(points.length - 1, 1)) * (W - PAD.left - PAD.right);
  const y = (v: number) => PAD.top + (1 - v / top) * (H - PAD.top - PAD.bottom);
  let d = "";
  let pen = false;
  vals.forEach((v, i) => {
    if (v === undefined) {
      pen = false;
      return;
    }
    d += `${pen ? "L" : "M"}${x(i).toFixed(1)},${y(v).toFixed(1)}`;
    pen = true;
  });
  // A value with no neighbour has no line to draw: show it as a dot.
  const lone = vals.flatMap((v, i) =>
    v !== undefined && vals[i - 1] === undefined && vals[i + 1] === undefined ? [{ i, v }] : [],
  );
  const onMove = (e: PointerEvent<SVGSVGElement>) => {
    const box = e.currentTarget.getBoundingClientRect();
    const i = Math.round(((e.clientX - box.left) / box.width) * (points.length - 1));
    setHover(Math.min(points.length - 1, Math.max(0, i)));
  };
  const hv = hover !== null ? vals[hover] : undefined;
  const hp = hover !== null ? points[hover] : undefined;
  const first = points.at(0);
  const lastPoint = points.at(-1);
  return (
    <figure className="chart" style={{ margin: 0 }}>
      <h3>{title}</h3>
      <div className="now">{now !== undefined ? format(now) : "–"}</div>
      <svg
        viewBox={`0 0 ${W} ${H}`}
        preserveAspectRatio="none"
        role="img"
        aria-label={`${title} over time; the table below lists every value`}
        onPointerMove={onMove}
        onPointerLeave={() => setHover(null)}
      >
        <line className="grid" x1={0} x2={W} y1={y(top)} y2={y(top)} vectorEffect="non-scaling-stroke" />
        <line className="grid" x1={0} x2={W} y1={y(0)} y2={y(0)} vectorEffect="non-scaling-stroke" />
        {target !== undefined && (
          <line className="target" x1={0} x2={W} y1={y(target)} y2={y(target)} vectorEffect="non-scaling-stroke" />
        )}
        <path className="series" d={d} vectorEffect="non-scaling-stroke" />
        {lone.map(({ i, v }) => (
          <circle key={i} className="marker" cx={x(i)} cy={y(v)} r={3} vectorEffect="non-scaling-stroke" />
        ))}
        {hover !== null && (
          <line className="cross" x1={x(hover)} x2={x(hover)} y1={PAD.top} y2={H - PAD.bottom} vectorEffect="non-scaling-stroke" />
        )}
        {hover !== null && hv !== undefined && <circle className="marker" cx={x(hover)} cy={y(hv)} r={4} vectorEffect="non-scaling-stroke" />}
      </svg>
      <div className="row muted" style={{ justifyContent: "space-between", fontSize: "0.75rem", flexWrap: "nowrap" }}>
        <span>{first ? clock(first.t) : ""}</span>
        <span>{lastPoint ? clock(lastPoint.t) : ""}</span>
      </div>
      <div className="muted" style={{ fontSize: "0.75rem" }}>
        Top line {format(top)}
        {target !== undefined && ` · dashed line: ${targetLabel} ${format(target)}`}
      </div>
      {hover !== null && (
        <div className="tip" style={{ left: `clamp(0.5rem, ${(x(hover) / W) * 100}% - 3rem, calc(100% - 9rem))` }}>
          {hp ? clock(hp.t) : ""} · {hv !== undefined ? format(hv) : "no requests"}
        </div>
      )}
    </figure>
  );
}

// niceMax rounds up to 1, 2 or 5 times a power of ten, so the top gridline
// reads as a round number.
export function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 5, 10]) if (v <= m * p) return m * p;
  return 10 * p;
}
