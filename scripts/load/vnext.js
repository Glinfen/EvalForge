import http from "k6/http";
import { check, sleep } from "k6";
import { Trend, Counter } from "k6/metrics";

const ids = __ENV.ACP_BENCH_IDS.split(",");
const artifact = __ENV.ACP_BENCH_PHASE === "artifact";
const base = __ENV.ACP_BENCH_URL;
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(base)) throw new Error("expected the tracebench loopback fixture");
const latency = new Trend("first_page_ms", true);
const submissions = new Trend("submit_replay_ms", true);
const rows = new Counter("returned_event_rows");
const bytes = new Counter("returned_event_bytes");

export const options = {
  ...(__ENV.ACP_BENCH_SECONDS === "0"
    ? { vus: 1, iterations: 1 }
    : { vus: artifact ? 1 : 5, duration: __ENV.ACP_BENCH_SECONDS + "s" }),
  summaryTrendStats: ["med", "p(95)", "p(99)", "count"],
  thresholds: { checks: ["rate==1"], http_req_failed: ["rate==0"] },
  systemTags: ["method", "status", "name", "expected_response"],
};
function params(name) {
  return { headers: { Authorization: "Bearer " + __ENV.ACP_BENCH_TOKEN }, redirects: 0, tags: { name } };
}
export function setup() {
  if (!__ENV.ACP_BENCH_CLOCK) return null;
  const res = http.get(__ENV.ACP_BENCH_CLOCK, params("sampling_clock"));
  if (res.status !== 200) throw new Error("sampling clock unavailable");
  const w = res.json();
  const seconds = Number(__ENV.ACP_BENCH_SECONDS);
  if (!(w.start < w.end) || (seconds > 0 && w.end - w.start !== seconds * 1000))
    throw new Error("invalid sampling window");
  return w;
}

function inWindow(window, time) {
  return !window || (time >= window.start && time < window.end);
}

export default function (window) {
  if (!inWindow(window, Date.now())) { sleep(0.1); return; }
  if (artifact) {
    const p = params("artifact"); p.responseType = "binary";
    const response = http.get(base + "/api/v2/artifacts/" + __ENV.ACP_BENCH_ARTIFACT, p);
    check(response, { "complete 16 MiB download": r => r.status === 200 && r.body !== null && r.body.byteLength === 16 * 1024 * 1024 });
  } else {
    const id = ids[(__ITER + __VU - 1) % ids.length];
    const readStarted = Date.now();
    const response = http.get(base + "/api/v2/attempts/" + id + "/events?after=0&limit=50", params("first_page"));
    const readEnded = Date.now();
    const page = response.status === 200 ? response.json() : {};
    check(page, { "50 continuous events": p => Array.isArray(p.items) && p.items.length === 50 && p.items.every((e,i) => e.ingest_seq === i + 1) });
    if (inWindow(window, readEnded)) {
      latency.add(readEnded - readStarted);
      rows.add((page.items || []).length); bytes.add(Number(response.headers["Content-Length"]) || unescape(encodeURIComponent(response.body || "")).length);
      const timing = /^acquire;dur=([\d.]+), sql;dur=([\d.]+)$/.exec(response.headers["Server-Timing"] || "");
      if (response.status === 200 && timing) {
        console.log(JSON.stringify({ confirmed_at: new Date(readEnded).toISOString(), total_ms: readEnded - readStarted,
          acquire_ms: Number(timing[1]), sql_ms: Number(timing[2]) }));
      }
    }
    if (__ITER % 10 === 0 && inWindow(window, Date.now())) {
      const p = params("submit_replay"); p.headers["Content-Type"] = "application/json"; p.headers["Idempotency-Key"] = __ENV.ACP_BENCH_KEY;
      const submitStarted = Date.now();
      const replay = http.post(base + "/api/v2/experiments", __ENV.ACP_BENCH_INPUT, p);
      const submitEnded = Date.now();
      if (inWindow(window, submitEnded)) submissions.add(submitEnded - submitStarted);
      check(replay, { "same fake experiment": r => [200,202].includes(r.status) && r.json("experiment_id") === __ENV.ACP_BENCH_EXPERIMENT });
    }
  }
  sleep(1);
}
export function handleSummary(data) {
  const summary = { ...data.metrics };
  if (__ENV.ACP_BENCH_CLOCK) {
    const { start, end } = data.setup_data;
    summary.sample_window = { start: new Date(start).toISOString(), end: new Date(end).toISOString() };
  }
  return { [__ENV.ACP_BENCH_RESULT]: JSON.stringify(summary, null, 2) };
}
