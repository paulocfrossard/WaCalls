import { describe, expect, it } from "vitest";
import {
  ALERT_SOURCES,
  LEVEL_RANK,
  PAYLOAD_ERROR_NAME,
  SPARK_BUCKETS,
  classifyPollError,
  compactFields,
  copyAllJson,
  buildDiagnosticsText,
  buildSummaryText,
  derivePollState,
  eventCause,
  filterEvents,
  fingerprint,
  formatCause,
  groupEvents,
  hintFor,
  limitGroups,
  matchesDigestMode,
  normalizeLevel,
  normalizeMessage,
  parsePayload,
  parseTimestamp,
  toServerEvent,
  volumeFields,
  type DebugEvent,
} from "./debug-log";

const ev = (o: Partial<DebugEvent> = {}): DebugEvent => ({
  id: o.id ?? "l1",
  origin: o.origin ?? "local",
  ...(o.seq !== undefined ? { seq: o.seq } : {}),
  ts: o.ts ?? 1000,
  source: o.source ?? "client:gum",
  level: o.level ?? "info",
  msg: o.msg ?? "event",
  ...(o.fields ? { fields: o.fields } : {}),
});

describe("normalizeMessage — volatile data is scrubbed deterministically", () => {
  it("collapses call ids, digits, URLs, UUIDs and timestamps", () => {
    expect(normalizeMessage("call 12345 failed")).toBe("call <n> failed");
    expect(normalizeMessage("GET https://example.com/a?b=1")).toBe("GET <url>");
    expect(normalizeMessage("at 2026-01-02T03:04:05Z")).toBe("at <ts>");
    expect(normalizeMessage("id 550e8400-e29b-41d4-a716-446655440000")).toBe("id <uuid>");
    expect(normalizeMessage("   two   spaces   ")).toBe("two spaces");
  });

  it("keeps distinct text distinct", () => {
    expect(normalizeMessage("mic denied")).not.toBe(normalizeMessage("mic busy"));
  });
});

describe("fingerprint — anti-collision across origin/level/kind/source", () => {
  it("volatile fields do not split a group", () => {
    const a = ev({ msg: "failed call 111", fields: { call_id: "a" } });
    const b = ev({ msg: "failed call 999", fields: { call_id: "b" } });
    expect(fingerprint(a)).toBe(fingerprint(b));
  });

  it("origin, source and kind split a group; level is tracked as max severity instead", () => {
    const a = ev({ msg: "failed call 111" });
    expect(fingerprint({ ...a, origin: "server" })).not.toBe(fingerprint(a));
    expect(fingerprint({ ...a, source: "downlink" })).not.toBe(fingerprint(a));
    expect(fingerprint({ ...a, fields: { err: "E1" } })).not.toBe(fingerprint(a));
    expect(fingerprint({ ...a, level: "warn" })).toBe(fingerprint(a));
  });

  it("cause ignores call ids, call mode splits by call id, message mode by raw text", () => {
    const a = ev({ msg: "same", fields: { call_id: "A" } });
    const b = ev({ msg: "different", fields: { call_id: "A" } });
    const c = ev({ msg: "same", fields: { call_id: "B" } });
    expect(fingerprint(a)).toBe(fingerprint(c));
    expect(fingerprint(a, "call")).toBe(fingerprint(b, "call"));
    expect(fingerprint(a, "call")).not.toBe(fingerprint(c, "call"));
    expect(fingerprint(a, "message")).not.toBe(fingerprint(b, "message"));
  });
});

describe("normalizeLevel — unknown levels never collapse into info", () => {
  it("raises fatal/critical/unknown to the max severity", () => {
    expect(normalizeLevel("fatal")).toBe("error");
    expect(normalizeLevel("critical")).toBe("error");
    expect(normalizeLevel("something-new")).toBe("error");
    expect(normalizeLevel(undefined)).toBe("info");
    expect(normalizeLevel("warn")).toBe("warn");
  });
});

describe("groupEvents — count invariant and representative fields", () => {
  it("sum(count) === events.length for a mixed window", () => {
    const events = [
      ev({ id: "1", ts: 1000, msg: "mic denied call 111" }),
      ev({ id: "2", ts: 2000, msg: "mic denied call 222" }),
      ev({ id: "3", ts: 3000, msg: "mic denied call 999" }),
      ev({ id: "4", ts: 4000, msg: "relay filtered call 7" }),
      ev({ id: "5", ts: 5000, level: "warn", source: "dup-detector", msg: "echo" }),
    ];
    const groups = groupEvents(events);
    expect(groups.reduce((n, g) => n + g.count, 0)).toBe(events.length);
    const mic = groups.find((g) => g.first.msg.includes("mic denied"));
    expect(mic?.count).toBe(3);
    expect(mic?.first.ts).toBe(1000);
    expect(mic?.last.ts).toBe(3000);
  });

  it("tracks first/last, max severity and union of call ids", () => {
    const groups = groupEvents([
      ev({ id: "1", ts: 1000, level: "warn", msg: "x", fields: { call_id: "A" } }),
      ev({ id: "2", ts: 3000, level: "error", msg: "x", fields: { callId: "B" } }),
      ev({ id: "3", ts: 2000, level: "info", msg: "x", fields: { call_id: "A" } }),
      ev({ id: "4", ts: 4000, seq: 99, level: "info", msg: "x", fields: { call_id: "B" } }),
    ]);
    const g = groups[0];
    expect(g.level).toBe("error");
    expect(g.severity).toBe(LEVEL_RANK.error);
    expect(g.first.ts).toBe(1000);
    expect(g.last.ts).toBe(4000);
    expect(g.seq).toBe(99);
    expect([...g.callIds].sort()).toEqual(["A", "B"]);
    expect(g.windowMs).toBe(3000);
  });

  it("sorts by severity, lastTs, count then seq (not by ts first)", () => {
    const groups = groupEvents([
      ev({ id: "1", ts: 9000, seq: 1, level: "info", msg: "low" }),
      ev({ id: "2", ts: 1000, seq: 2, level: "error", msg: "high" }),
      ev({ id: "3", ts: 8000, seq: 3, level: "warn", msg: "mid" }),
    ]);
    expect(groups.map((g) => g.level)).toEqual(["error", "warn", "info"]);
    expect(groups[0].lastTs).toBe(1000);
    expect(groups[1].lastTs).toBe(8000);
    expect(groups[2].lastTs).toBe(9000);
  });

  it("produces no groups and no error for an empty window", () => {
    expect(groupEvents([])).toEqual([]);
  });
});

describe("rate + sparkline — derived from the visible window", () => {
  it("computes rate/min and 12 buckets whose sum equals count", () => {
    const events = [
      ev({ id: "1", ts: 0, msg: "x" }),
      ev({ id: "2", ts: 15000, msg: "x" }),
      ev({ id: "3", ts: 30000, msg: "x" }),
    ];
    const g = groupEvents(events)[0];
    expect(g.count).toBe(3);
    expect(g.windowMs).toBe(30000);
    expect(g.ratePerMin).toBeCloseTo(6);
    expect(g.buckets).toHaveLength(SPARK_BUCKETS);
    expect(g.buckets.reduce((n, b) => n + b, 0)).toBe(3);
    expect(g.buckets[0]).toBe(1);
    expect(g.buckets[11]).toBe(1);
  });

  it("collapses a zero-width window into one burst bucket", () => {
    const g = groupEvents([ev({ ts: 1000, msg: "burst" })])[0];
    expect(g.windowMs).toBe(0);
    expect(g.ratePerMin).toBe(1);
    expect(g.buckets[SPARK_BUCKETS - 1]).toBe(1);
  });
});

describe("cap — presentation-only, no source events lost", () => {
  it("limits rendered groups to 50 while grouping keeps every event", () => {
    const events = Array.from({ length: 60 }, (_, i) => ev({ id: `l${i}`, ts: i * 10, msg: `m${i}` }));
    const groups = groupEvents(events);
    expect(groups).toHaveLength(60);
    expect(groups.reduce((n, g) => n + g.count, 0)).toBe(60);
    expect(limitGroups(groups, 50)).toHaveLength(50);
  });
});

describe("digest modes + alert signals", () => {
  it("errors / warnings / all map to severity thresholds", () => {
    const groups = groupEvents([
      ev({ id: "1", level: "info", msg: "i" }),
      ev({ id: "2", level: "warn", source: "dup-detector", msg: "w" }),
      ev({ id: "3", level: "error", msg: "e" }),
    ]);
    expect(groups.filter((g) => matchesDigestMode(g, "errors"))).toHaveLength(1);
    expect(groups.filter((g) => matchesDigestMode(g, "warnings"))).toHaveLength(2);
    expect(groups.filter((g) => matchesDigestMode(g, "all"))).toHaveLength(3);
    const signals = groups.filter((g) => ALERT_SOURCES.has(g.source) && g.severity >= LEVEL_RANK.warn);
    expect(signals).toHaveLength(1);
  });

  it("filterEvents keeps source/callId/query semantics shared by both modes", () => {
    const events = [
      ev({ id: "1", source: "uplink", msg: "rtp", fields: { call_id: "AA1" } }),
      ev({ id: "2", source: "client:gum", msg: "permission", fields: { callId: "BB2" } }),
    ];
    expect(filterEvents(events, { source: "uplink", levelMin: 0, callId: "", query: "" })).toHaveLength(1);
    expect(filterEvents(events, { source: "all", levelMin: 0, callId: "bb", query: "" })).toHaveLength(1);
    expect(filterEvents(events, { source: "all", levelMin: 0, callId: "", query: "permission" })).toHaveLength(1);
  });
});

describe("parseTimestamp — invalid clocks never reshuffle the timeline", () => {
  it("maps bad input to 0 and keeps valid rows in order", () => {
    expect(parseTimestamp("not-a-date")).toBe(0);
    expect(parseTimestamp(undefined)).toBe(0);
    expect(parseTimestamp(1_700_000_000)).toBe(1_700_000_000_000);
    const raw = [
      { seq: 1, ts: 2000, source: "uplink", level: "error", msg: "a" },
      { seq: 2, ts: "bogus", source: "uplink", level: "warn", msg: "b" },
      { seq: 3, ts: 1000, source: "uplink", level: "info", msg: "c" },
    ];
    const ids = raw
      .map(toServerEvent)
      .filter((e): e is DebugEvent => e !== null)
      .sort((a, b) => a.ts - b.ts || (a.seq ?? 0) - (b.seq ?? 0))
      .map((e) => e.id);
    expect(ids).toEqual(["s2", "s3", "s1"]);
  });

  it("raises fatal/critical from the ring to max severity", () => {
    expect(toServerEvent({ seq: 1, ts: 0, msg: "x", level: "fatal" })?.level).toBe("error");
    expect(toServerEvent({ seq: 2, ts: 0, msg: "x", level: "nonsense" })?.level).toBe("error");
  });

  it("parsePayload throws a typed, classifiable error", () => {
    expect(() => parsePayload({ nope: true })).toThrow();
    try {
      parsePayload({ nope: true });
    } catch (err) {
      expect(classifyPollError(err).kind).toBe("payload");
    }
  });
});

describe("exports — Copy tudo stays byte-identical to the current iso format", () => {
  it("injects iso and preserves the original event shape", () => {
    const event = ev({ id: "l1", ts: 0, level: "error", source: "uplink", msg: "x", fields: { a: 1 } });
    const expected = JSON.stringify(
      [{ id: "l1", origin: "local", ts: 0, source: "uplink", level: "error", msg: "x", fields: { a: 1 }, iso: "1970-01-01T00:00:00.000Z" }],
      null,
      2,
    );
    expect(copyAllJson([event])).toBe(expected);
    expect(copyAllJson([ev({ id: "l2", ts: Number.NaN })])).toContain('"iso"');
  });

  it("summary and diagnostics put the typed cause on the first line", () => {
    const groups = groupEvents([
      ev({ level: "error", source: "uplink", msg: "x", fields: { name: "ApiError", status: 503 } }),
    ]);
    const totals = { matched: 1, buffered: 1 };
    const summary = buildSummaryText(groups, "errors", totals);
    expect(summary.split("\n")[1]).toContain("[ERROR] uplink");
    expect(summary).toContain("http:503");
    expect(summary).toContain("×1");
    const diagnostics = buildDiagnosticsText({
      poll: derivePollState({ backend: "ok", lastError: null, lastOkAt: 1, emptyPolls: 0, now: 2, events: 1 }),
      groups,
      mode: "errors",
      totals,
      signals: 0,
      flag: "v2",
    });
    expect(diagnostics).toContain("flag=v2");
    expect(diagnostics).toContain("estado: ok");
    expect(diagnostics.split("\n")[5]).toContain("http:503");
    expect(formatCause(groups[0].cause)).toBe("http:503");
  });
});

describe("composed presentation pipeline — invariant on the real filtered window", () => {
  it("sum(count) === filtered.length and cap never drops an input event", () => {
    const events = [
      ...Array.from({ length: 30 }, (_, i) =>
        ev({ id: `e${i}`, seq: i + 1, ts: 1000 + i, level: "error", source: "uplink", msg: ["alpha", "beta", "gamma"][i % 3] }),
      ),
      ev({ id: "w", seq: 31, ts: 2000, level: "warn", source: "dup-detector", msg: "echo" }),
      ev({ id: "i", seq: 32, ts: 3000, level: "info", source: "session", msg: "ok" }),
    ];
    const filtered = filterEvents(events, { source: "all", levelMin: 0, callId: "", query: "" });
    const allGroups = groupEvents(filtered, "cause");
    expect(filtered).toHaveLength(events.length);
    expect(allGroups.reduce((n, g) => n + g.count, 0)).toBe(filtered.length);
    const groups = allGroups.filter((g) => matchesDigestMode(g, "errors"));
    const capped = limitGroups(groups, 50);
    expect(groups.reduce((n, g) => n + g.count, 0)).toBe(30);
    expect(capped.reduce((n, g) => n + g.count, 0)).toBe(30);
    expect(buildSummaryText(capped, "errors", { matched: 30, buffered: events.length })).toContain(
      "30 eventos em 3 grupos",
    );
  });
});

describe("typed causes — never inferred from message text", () => {
  it("untyped text stays approximate even when it mentions statuses", () => {
    expect(eventCause(ev({ msg: "HTTP 500 timeout auth 401", fields: {} }))).toEqual({
      kind: "generic",
      approx: true,
    });
    expect(eventCause(ev({ msg: "http 500", fields: { name: "ApiError", status: 500 } }))).toEqual({
      kind: "http",
      value: 500,
      approx: false,
    });
    expect(eventCause(ev({ msg: "x", fields: { name: "ApiError", status: 401 } })).kind).toBe("auth");
    expect(eventCause(ev({ msg: "x", fields: { name: "AbortError" } })).kind).toBe("abort");
    expect(eventCause(ev({ msg: "x", fields: { name: PAYLOAD_ERROR_NAME } })).kind).toBe("payload");
  });

  it("classifies poll errors by status/name, not message", () => {
    const api = Object.assign(new Error("request failed"), { name: "ApiError", status: 503 });
    expect(classifyPollError(api)).toEqual({ kind: "http", value: 503, approx: false });
    const auth = Object.assign(new Error("request failed"), { name: "ApiError", status: 401 });
    expect(classifyPollError(auth).kind).toBe("auth");
    const abort = new DOMException("aborted", "AbortError");
    expect(classifyPollError(abort)).toMatchObject({ kind: "timeout", approx: false });
    expect(classifyPollError(new Error("HTTP 500"))).toEqual({ kind: "generic", approx: true });
  });
});

describe("poll health strip", () => {
  it("exposes ring-disabled as an explicit approximate status", () => {
    const s = derivePollState({
      backend: "ok",
      lastError: null,
      lastOkAt: 1000,
      emptyPolls: 3,
      now: 5000,
      events: 0,
    });
    expect(s.status).toBe("ring-disabled");
    expect(s.cause?.approx).toBe(true);
    expect(s.label).toContain("-debug-log");
    expect(
      derivePollState({
        backend: "ok",
        lastError: null,
        lastOkAt: 1000,
        emptyPolls: 2,
        emptyPollThreshold: 2,
        now: 5000,
        events: 0,
      }).status,
    ).toBe("ring-disabled");
  });

  it("maps expired, timeout and generic failures to distinct states", () => {
    expect(
      derivePollState({ backend: "expired", lastError: null, lastOkAt: 0, emptyPolls: 0, now: 1, events: 0 }).status,
    ).toBe("expired");
    expect(
      derivePollState({
        backend: "waiting",
        lastError: new DOMException("stop", "AbortError"),
        lastOkAt: 0,
        emptyPolls: 0,
        now: 1,
        events: 0,
      }).status,
    ).toBe("stale");
    expect(
      derivePollState({ backend: "unknown", lastError: null, lastOkAt: null, emptyPolls: 0, now: 1, events: 0 }).status,
    ).toBe("degraded");
  });
});

describe("collapsed fields and source hints", () => {
  it("prioritises call_id/err/status and groups volume counters separately", () => {
    const fields = {
      noise: "z",
      status: 500,
      call_id: "C1",
      msgs: 12,
      windowMs: 500,
      bytes: 2048,
      err: "boom",
    };
    expect(compactFields(fields).map((f) => f.key)).toEqual(["call_id", "err", "status", "noise"]);
    expect(volumeFields(fields)).toBe("msgs=12 · windowMs=500 · bytes=2048");
    expect(hintFor("dup-detector")).toContain("áudio duplicado");
    expect(hintFor("client:gum")).toBeTruthy();
  });
});
