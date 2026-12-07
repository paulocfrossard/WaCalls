/**
 * ---------------------------------------------------------------------------
 * Local (browser-side) debug log ring — client counterpart of the backend
 * `GET /api/debug/logs` ring buffer (`internal/voip/logbuf`).
 * ---------------------------------------------------------------------------
 *
 * The DEBUG page merges two sources of truth in one timeline:
 *
 *   origin "server"  — polled from the backend (sources: uplink, downlink,
 *                      relay-filter, srtp, bridge, dup-detector, session)
 *   origin "local"   — pushed from browser code through `debugLog()`, every
 *                      entry gets the `client:` prefix (client:gum, client:dc,
 *                      client:uplink, client:downlink, client:plc,
 *                      client:monitor, client:sink, client:audio) so it can
 *                      never be confused with a server source of the same
 *                      name (e.g. local `uplink` vs server `uplink`).
 *
 * `debugLog` only writes to the ring — existing `console.*` calls elsewhere in
 * the app are kept as-is (no double console output, no removed logs).
 */

export type DebugLevel = "debug" | "info" | "warn" | "error";
export type DebugOrigin = "local" | "server";

/** One log entry, shared by the local ring and the polled server ring. */
export type DebugEvent = {
  /** Stable React key: `l<n>` local, `s<seq>` server. */
  id: string;
  origin: DebugOrigin;
  /** Backend ring cursor (server events only). */
  seq?: number;
  /** Epoch milliseconds. */
  ts: number;
  source: string;
  level: DebugLevel;
  msg: string;
  fields?: Record<string, unknown>;
};

export const CLIENT_SOURCE_PREFIX = "client:";
export const LOCAL_RING_SIZE = 500;

/** Sources emitted by the backend (chips on the DEBUG page). */
export const SERVER_SOURCES = [
  "uplink",
  "downlink",
  "relay-filter",
  "srtp",
  "bridge",
  "dup-detector",
  "session",
] as const;

/** Sources that signal duplicated audio / echo / loop problems. */
export const ALERT_SOURCES = new Set(["dup-detector", "srtp", "relay-filter"]);

export const LEVEL_RANK: Record<DebugLevel, number> = { debug: 0, info: 1, warn: 2, error: 3 };

export const isDebugLevel = (v: unknown): v is DebugLevel =>
  v === "debug" || v === "info" || v === "warn" || v === "error";

/* -------------------------------------------------------------------------- */
/* Ring                                                                        */
/* -------------------------------------------------------------------------- */

let localCounter = 0;
let ring: DebugEvent[] = [];
let version = 0;
let cached: DebugEvent[] = [];
let cachedVersion = -1;
const listeners = new Set<() => void>();
let notifyTimer: ReturnType<typeof setTimeout> | null = null;

/** Coalesce change notifications so a chatty ring cannot thrash React. */
const scheduleNotify = (): void => {
  if (notifyTimer !== null) return;
  const schedule = typeof window !== "undefined" ? window.setTimeout.bind(window) : setTimeout;
  notifyTimer = schedule(() => {
    notifyTimer = null;
    for (const l of listeners) l();
  }, 200);
};

/**
 * Make `fields` JSON-safe and bounded: drops cycles, binary blobs, class
 * instances and deep nesting instead of throwing while serialising.
 */
const sanitize = (value: unknown, depth = 0): unknown => {
  if (value === null || value === undefined) return value ?? null;
  const t = typeof value;
  if (t === "string" || t === "number" || t === "boolean") return value;
  if (t === "bigint") return `${value as bigint}n`;
  if (t === "function" || t === "symbol") return String(value);
  if (value instanceof Error) return { name: value.name, message: value.message };
  if (value instanceof Date) return value.toISOString();
  if (ArrayBuffer.isView(value)) return `[${(value as ArrayBufferView).byteLength} bytes]`;
  if (value instanceof ArrayBuffer) return `[${value.byteLength} bytes]`;
  if (depth >= 5) return "[depth-limit]";
  if (Array.isArray(value)) return value.slice(0, 50).map((v) => sanitize(v, depth + 1));
  if (t === "object") {
    const out: Record<string, unknown> = {};
    let n = 0;
    for (const [k, v] of Object.entries(value as Record<string, unknown>)) {
      if (n >= 50) {
        out["…"] = "truncated";
        break;
      }
      out[k] = sanitize(v, depth + 1);
      n += 1;
    }
    return out;
  }
  return String(value);
};

const sanitizeFields = (fields: Record<string, unknown>): Record<string, unknown> =>
  sanitize(fields) as Record<string, unknown>;

/** Normalised `{name, message}` view of anything throwable. */
export const errFields = (err: unknown): Record<string, unknown> => {
  if (err instanceof Error) return { name: err.name, message: err.message };
  if (typeof err === "object" && err !== null && !Array.isArray(err)) {
    return sanitizeFields(err as Record<string, unknown>);
  }
  return { error: String(err) };
};

const push = (source: string, level: DebugLevel, msg: string, fields?: Record<string, unknown>): void => {
  const ev: DebugEvent = {
    id: `l${(localCounter += 1)}`,
    origin: "local",
    ts: Date.now(),
    source: source.startsWith(CLIENT_SOURCE_PREFIX) ? source : `${CLIENT_SOURCE_PREFIX}${source}`,
    level,
    msg,
    ...(fields ? { fields: sanitizeFields(fields) } : {}),
  };
  ring.push(ev);
  if (ring.length > LOCAL_RING_SIZE) ring.splice(0, ring.length - LOCAL_RING_SIZE);
  version += 1;
  scheduleNotify();
};

/**
 * Append one local event to the ring.
 *
 * @param source bare subsystem name (`gum`, `dc`, `uplink`, `monitor`, …);
 *               the `client:` prefix is applied automatically.
 */
export const debugLog = (
  source: string,
  level: DebugLevel,
  msg: string,
  fields?: Record<string, unknown>,
): void => {
  push(source, level, msg, fields);
};

/* -------------------------------------------------------------------------- */
/* Rate-limited logging (2/s per key)                                          */
/* -------------------------------------------------------------------------- */

type RateBucket = { at: number; count: number; bytes: number };
const rateBuckets = new Map<string, RateBucket>();

/**
 * Emit at most one entry per `intervalMs` (default 500 ms ⇒ 2/s) for `key`;
 * the activity in between is folded into the emitted entry as
 * `{bytes, msgs, windowMs}` plus any `extra` fields from the caller (values
 * from the frame that triggered the emission). Used by the dc.send /
 * dc.onmessage hot paths so they cannot flood the ring.
 */
export const debugLogRate = (opts: {
  key: string;
  source: string;
  level: DebugLevel;
  msg: string;
  bytes?: number;
  intervalMs?: number;
  extra?: Record<string, unknown>;
}): void => {
  const intervalMs = opts.intervalMs ?? 500;
  const bytes = opts.bytes ?? 0;
  const now = Date.now();
  const bucket = rateBuckets.get(opts.key);
  if (!bucket) {
    rateBuckets.set(opts.key, { at: now, count: 0, bytes: 0 });
    push(opts.source, opts.level, opts.msg, { ...opts.extra, bytes, msgs: 1, windowMs: 0 });
    return;
  }
  bucket.count += 1;
  bucket.bytes += bytes;
  if (now - bucket.at < intervalMs) return;
  const fields = { ...opts.extra, bytes: bucket.bytes, msgs: bucket.count, windowMs: now - bucket.at };
  bucket.at = now;
  bucket.count = 0;
  bucket.bytes = 0;
  push(opts.source, opts.level, opts.msg, fields);
};

/* -------------------------------------------------------------------------- */
/* Store (useSyncExternalStore)                                                */
/* -------------------------------------------------------------------------- */

/** Subscribe to local ring changes (notifications are coalesced ~200 ms). */
export const subscribeDebugLog = (listener: () => void): (() => void) => {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
};

/** Immutable snapshot — reference only changes when the ring changes. */
export const getDebugLogSnapshot = (): DebugEvent[] => {
  if (cachedVersion !== version) {
    cached = ring.slice();
    cachedVersion = version;
  }
  return cached;
};

/* -------------------------------------------------------------------------- */
/* Digest — presentation-only grouping helpers                                */
/* -------------------------------------------------------------------------- *
 * These helpers never deduplicate, rate-limit or reinterpret events: they only
 * shape the events already collected by the local ring / server polling into a
 * readable digest. Every input event lands in exactly one group, so the
 * invariant `sum(group.count) === events.length` always holds. Cause is read
 * from typed fields only — never inferred from `msg` substrings.
 * -------------------------------------------------------------------------- */

export type DigestMode = "errors" | "warnings" | "all";
export type GroupBy = "cause" | "call" | "message";
export type CauseKind = "http" | "auth" | "timeout" | "abort" | "payload" | "generic";
export type EventCause = { kind: CauseKind; value?: string | number; approx: boolean };

/** Budgets are defined once here and referenced by the page's Tuning block. */
export const MAX_GROUPS = 50;
export const SPARK_BUCKETS = 12;
export const DIGEST_FLAG_KEY = "wacalls.debug.digest";
export const PAYLOAD_ERROR_NAME = "DebugPayloadError";

/** Display order for collapsed fields; volume counters get their own line. */
export const FIELD_PRIORITY = [
  "call_id",
  "callId",
  "err",
  "name",
  "status",
  "gap_ms",
  "relay",
  "reason",
] as const;
export const VOLUME_FIELDS = ["msgs", "windowMs", "bytes"] as const;

export type ErrorGroup = {
  /** `origin|level|source|kind|normalizeMessage(msg)|discriminator` */
  key: string;
  /** Max severity across members (not the first member's level). */
  level: DebugLevel;
  severity: number;
  source: string;
  kind: string;
  origin: DebugOrigin;
  cause: EventCause;
  count: number;
  first: DebugEvent;
  last: DebugEvent;
  firstTs: number;
  lastTs: number;
  /** Stable ordering key: `seq` (int64), never `ts` (clocks collide). */
  seq: number;
  callIds: readonly string[];
  fields: Readonly<Record<string, unknown>>;
  windowMs: number;
  /** Derived from the visible window only; the ring already rate-limits. */
  ratePerMin: number;
  /** SPARK_BUCKETS counts across the visible window (oldest → newest). */
  buckets: readonly number[];
};

const FIELD_INDEX = new Map<string, number>(FIELD_PRIORITY.map((k, i) => [k, i]));
const VOLUME_SET = new Set<string>(VOLUME_FIELDS);

const asText = (v: unknown): string | undefined => {
  if (typeof v === "string" && v.length > 0) return v;
  if (typeof v === "number" && Number.isFinite(v)) return String(v);
  if (typeof v === "bigint") return String(v);
  return undefined;
};

/** Deterministic volatile-data scrub: IDs, digits, URLs and timestamps. */
export const normalizeMessage = (msg: string): string =>
  msg
    .trim()
    .replace(/\s+/g, " ")
    .replace(/\b(?:https?|wss?):\/\/[^\s"'<>]+/gi, "<url>")
    .replace(/\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?Z?\b/g, "<ts>")
    .replace(/\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/gi, "<uuid>")
    .replace(/\b0x[0-9a-f]+\b/gi, "<hex>")
    .replace(/\b[\w.\-]+@[\w.\-]+\.\w+(?:\/[\w.\-]+)?\b/g, "<jid>")
    .replace(/\b\d+\b/g, "<n>");

/** Typed discriminator with a safe fallback — never a message classification. */
export const eventKind = (ev: DebugEvent): string => {
  const f = ev.fields;
  if (!f) return "generic";
  const err = asText(f.err);
  if (err) return `err:${normalizeMessage(err)}`;
  const reason = asText(f.reason);
  if (reason) return `reason:${normalizeMessage(reason)}`;
  const name = asText(f.name);
  if (name) return `name:${normalizeMessage(name)}`;
  const status = asText(f.status);
  if (status) return `http:${status}`;
  const code = asText(f.code);
  if (code) return `code:${code}`;
  return "generic";
};

/**
 * `fatal`/`critical` (and any unrecognised non-empty level) are raised to the
 * max severity instead of falling through to `info` and vanishing in filters.
 * Missing/empty level stays `info`: absence of a signal is not a signal.
 */
export const normalizeLevel = (v: unknown): DebugLevel => {
  if (isDebugLevel(v)) return v;
  if (v === undefined || v === null || v === "") return "info";
  return "error";
};

/**
 * Anti-collision key: origin + source + kind + normalised message. Level is
 * deliberately NOT part of the key: one cause may escalate warn → error and
 * must stay a single group whose severity is the max (I33). `call` groups all
 * causes of one call; `message` additionally splits by the raw message.
 */
export const fingerprint = (ev: DebugEvent, by: GroupBy = "cause"): string => {
  const head = [ev.origin, ev.source];
  if (by === "call") return [...head, `call:${callIdOf(ev.fields) ?? "-"}`].join("|");
  const body = [eventKind(ev), normalizeMessage(ev.msg)];
  return [...head, ...body, by === "message" ? ev.msg.trim() : ""].join("|");
};

const parseStatus = (v: unknown): number | undefined => {
  if (typeof v === "number" && Number.isFinite(v)) return v;
  if (typeof v === "string" && /^\d{3}$/.test(v)) return Number(v);
  return undefined;
};

/** Cause from typed fields only; untyped causes are explicitly approximate. */
export const eventCause = (ev: DebugEvent): EventCause => {
  const f = ev.fields ?? {};
  const name = asText(f.name);
  const status = parseStatus(f.status);
  if (name === PAYLOAD_ERROR_NAME || asText(f.kind) === "payload") {
    return { kind: "payload", value: name ?? "payload", approx: false };
  }
  if (name === "ApiError" || status !== undefined) {
    if (status === 401 || status === 403) return { kind: "auth", value: status ?? name, approx: false };
    return { kind: "http", value: status ?? name ?? "ApiError", approx: false };
  }
  if (name === "AbortError") return { kind: "abort", value: name, approx: false };
  if (name === "TimeoutError" || f.timeout === true) {
    return { kind: "timeout", value: name ?? "timeout", approx: false };
  }
  return { kind: "generic", approx: true };
};

export const formatCause = (cause: EventCause): string => {
  const base = cause.kind + (cause.value === undefined ? "" : `:${cause.value}`);
  return cause.approx ? `${base} (aproximada)` : base;
};

/** 12 buckets over [firstTs, lastTs]; a collapsed/zero window goes to the last. */
export const sparklineBuckets = (
  events: readonly DebugEvent[],
  buckets = SPARK_BUCKETS,
): readonly number[] => {
  const n = Math.max(1, Math.min(64, Math.floor(buckets)));
  const out = Array.from({ length: n }, () => 0);
  if (events.length === 0) return out;
  let min = Infinity;
  let max = -Infinity;
  for (const ev of events) {
    const ts = Number.isFinite(ev.ts) ? ev.ts : 0;
    if (ts < min) min = ts;
    if (ts > max) max = ts;
  }
  if (!Number.isFinite(min) || !Number.isFinite(max) || max <= min) {
    out[n - 1] += events.length;
    return out;
  }
  const span = max - min;
  for (const ev of events) {
    const ts = Number.isFinite(ev.ts) ? ev.ts : 0;
    const i = Math.min(n - 1, Math.max(0, Math.floor(((ts - min) / span) * n)));
    out[i] += 1;
  }
  return out;
};

/** Group by cause fingerprint. Presentation-only: no event is dropped or merged away. */
export const groupEvents = (events: readonly DebugEvent[], by: GroupBy = "cause"): ErrorGroup[] => {
  const membersByKey = new Map<string, DebugEvent[]>();
  for (const ev of events) {
    const key = fingerprint(ev, by);
    const list = membersByKey.get(key);
    if (list) list.push(ev);
    else membersByKey.set(key, [ev]);
  }

  const groups: ErrorGroup[] = [];
  for (const [key, members] of membersByKey) {
    const seed = members[0];
    let level: DebugLevel = seed.level;
    let severity = LEVEL_RANK[seed.level];
    let first = seed;
    let last = seed;
    let firstTs = seed.ts;
    let lastTs = seed.ts;
    let seq = seed.seq ?? 0;
    const callIds: string[] = [];
    const seenCalls = new Set<string>();
    for (const ev of members) {
      const rank = LEVEL_RANK[ev.level];
      if (rank > severity) {
        severity = rank;
        level = ev.level;
      }
      if (ev.ts < firstTs) {
        first = ev;
        firstTs = ev.ts;
      }
      if (ev.ts >= lastTs) {
        last = ev;
        lastTs = ev.ts;
      }
      seq = Math.max(seq, ev.seq ?? 0);
      const cid = callIdOf(ev.fields);
      if (cid && !seenCalls.has(cid)) {
        seenCalls.add(cid);
        callIds.push(cid);
      }
    }
    const windowMs = Math.max(0, lastTs - firstTs);
    groups.push({
      key,
      level,
      severity,
      source: last.source,
      kind: eventKind(last),
      origin: last.origin,
      cause: members.map(eventCause).find((c) => !c.approx) ?? eventCause(last),
      count: members.length,
      first,
      last,
      firstTs,
      lastTs,
      seq,
      callIds,
      fields: last.fields ?? {},
      windowMs,
      ratePerMin: windowMs > 0 ? (members.length * 60000) / windowMs : members.length,
      buckets: sparklineBuckets(members),
    });
  }
  groups.sort(
    (a, b) =>
      b.severity - a.severity ||
      b.lastTs - a.lastTs ||
      b.count - a.count ||
      b.seq - a.seq ||
      a.key.localeCompare(b.key),
  );
  return groups;
};

export const limitGroups = (groups: readonly ErrorGroup[], cap = MAX_GROUPS): ErrorGroup[] =>
  groups.slice(0, Math.max(0, cap));

export const matchesDigestMode = (g: ErrorGroup, mode: DigestMode): boolean => {
  if (mode === "all") return true;
  if (mode === "warnings") return g.severity >= LEVEL_RANK.warn;
  return g.severity >= LEVEL_RANK.error;
};

/** Shared filter pipeline (source / level / call id / free-text) for both modes. */
export const matchesSource = (filter: string, source: string): boolean => {
  if (filter === "all" || !filter) return true;
  if (filter === "client") return source.startsWith(CLIENT_SOURCE_PREFIX);
  return (
    source === filter ||
    source.startsWith(`${filter}-`) ||
    source === `${CLIENT_SOURCE_PREFIX}${filter}` ||
    source.startsWith(`${CLIENT_SOURCE_PREFIX}${filter}-`)
  );
};

export const filterEvents = (
  events: readonly DebugEvent[],
  f: { source: string; levelMin: number; callId: string; query: string },
): DebugEvent[] => {
  const q = f.query.trim().toLowerCase();
  const cid = f.callId.trim().toLowerCase();
  return events.filter((ev) => {
    if (!matchesSource(f.source, ev.source)) return false;
    if (LEVEL_RANK[ev.level] < f.levelMin) return false;
    if (cid) {
      const row = callIdOf(ev.fields);
      if (!row || !row.toLowerCase().includes(cid)) return false;
    }
    if (!q) return true;
    const haystack = `${ev.source} ${ev.msg} ${ev.fields ? stringifyFields(ev.fields) : ""}`.toLowerCase();
    return haystack.includes(q);
  });
};

const shortValue = (v: unknown): string => {
  if (v === null || v === undefined) return "—";
  if (typeof v === "string") return v.length > 160 ? `${v.slice(0, 160)}…` : v;
  if (typeof v === "number" || typeof v === "boolean" || typeof v === "bigint") return String(v);
  const json = stringifyFields(v as Record<string, unknown>);
  return json.length > 160 ? `${json.slice(0, 160)}…` : json;
};

/** Collapsed `chave=valor` fields in priority order; volume fields excluded. */
export const compactFields = (
  fields: Readonly<Record<string, unknown>> | undefined,
  limit = 6,
): readonly { key: string; value: string }[] => {
  if (!fields) return [];
  const keys = Object.keys(fields)
    .filter((k) => !VOLUME_SET.has(k))
    .sort(
      (a, b) =>
        (FIELD_INDEX.get(a) ?? Number.MAX_SAFE_INTEGER) - (FIELD_INDEX.get(b) ?? Number.MAX_SAFE_INTEGER) ||
        a.localeCompare(b),
    );
  return keys.slice(0, Math.max(0, limit)).map((k) => ({ key: k, value: shortValue(fields[k]) }));
};

export const volumeFields = (fields: Readonly<Record<string, unknown>> | undefined): string => {
  if (!fields) return "";
  return VOLUME_FIELDS.filter((k) => fields[k] !== undefined)
    .map((k) => `${k}=${shortValue(fields[k])}`)
    .join(" · ");
};

/** Visible text tips by source — not tooltips, never message-based inference. */
export const SOURCE_HINTS: Readonly<Record<string, string>> = {
  "dup-detector": "Sinal de áudio duplicado/eco: compare uplink e downlink e revise roteamento do mic.",
  srtp: "Falha SRTP: verifique fingerprint DTLS e configuração de descriptografia do relay.",
  "relay-filter": "Relay filtrou um candidato: revise ACL e candidatos ICE.",
  uplink: "Áudio de subida: compare client:uplink e bytes enviados.",
  downlink: "Áudio de descida: verifique jitter e sink de decodificação.",
  bridge: "Ponte de mídia: revise o pareamento da sessão.",
  session: "Ciclo da sessão: revise ticket e pareamento.",
  client: "Registro local do navegador: revise permissão de mic e estado do dispositivo.",
};

export const hintFor = (source: string): string => {
  if (source.startsWith(CLIENT_SOURCE_PREFIX)) {
    const bare = source.slice(CLIENT_SOURCE_PREFIX.length);
    return SOURCE_HINTS[bare] ?? SOURCE_HINTS["client"] ?? "";
  }
  return SOURCE_HINTS[source] ?? "";
};

/* -------------------------------------------------------------------------- */
/* Poll health + exports                                                       */
/* -------------------------------------------------------------------------- */

export type PollStatus = "ok" | "stale" | "degraded" | "fail" | "expired" | "ring-disabled";
export type PollState = {
  status: PollStatus;
  cause: EventCause | null;
  sinceTs: number | null;
  events: number;
  label: string;
};

/** Typed classification: ApiError.status, AbortError and payload errors only. */
export const classifyPollError = (err: unknown): EventCause => {
  if (typeof err !== "object" || err === null) return { kind: "generic", approx: true };
  // Structural, not `instanceof Error`: jsdom DOMException does not inherit
  // Error, and a plain Error("HTTP 500") carries no typed status at all.
  const o = err as { name?: unknown; status?: unknown };
  const name = typeof o.name === "string" ? o.name : undefined;
  const status = parseStatus(o.status);
  if (name === "ApiError" || status !== undefined) {
    if (status === 401 || status === 403) return { kind: "auth", value: status ?? name, approx: false };
    return { kind: "http", value: status ?? name ?? "ApiError", approx: false };
  }
  if (name === "AbortError" || name === "TimeoutError") {
    return { kind: "timeout", value: name, approx: false };
  }
  if (name === PAYLOAD_ERROR_NAME) return { kind: "payload", value: name, approx: false };
  return { kind: "generic", approx: true };
};

export const derivePollState = (i: {
  backend: "unknown" | "ok" | "waiting" | "expired";
  lastError: unknown;
  lastOkAt: number | null;
  emptyPolls: number;
  now: number;
  events: number;
  /** Supplied by the page's Tuning block so thresholds live in one place. */
  staleMs?: number;
  emptyPollThreshold?: number;
}): PollState => {
  const staleMs = i.staleMs ?? 15000;
  const threshold = i.emptyPollThreshold ?? 3;
  const base = { sinceTs: i.lastOkAt, events: i.events };
  if (i.backend === "expired") {
    return { ...base, status: "expired", cause: { kind: "auth", value: 401, approx: false }, label: "sessão expirada — redirecionando" };
  }
  if (i.lastError !== null && i.lastError !== undefined) {
    const cause = classifyPollError(i.lastError);
    const status: PollStatus =
      cause.kind === "auth"
        ? "expired"
        : cause.kind === "timeout" || cause.kind === "abort"
          ? "stale"
          : cause.kind === "http" && (cause.value === 404 || (typeof cause.value === "number" && cause.value < 500))
            ? "degraded"
            : "fail";
    const label =
      status === "expired"
        ? "sessão expirada — redirecionando"
        : status === "stale"
          ? "backend lento / timeout"
          : status === "degraded"
            ? `aguardando backend (${formatCause(cause)})`
            : `falha no backend (${formatCause(cause)})`;
    return { ...base, status, cause, label };
  }
  if (i.backend === "ok") {
    if (i.emptyPolls >= threshold) {
      return {
        ...base,
        status: "ring-disabled",
        cause: { kind: "generic", value: "no-events", approx: true },
        label: `sem eventos em ${threshold} consultas — ring pode estar desabilitado (-debug-log)`,
      };
    }
    return { ...base, status: "ok", cause: null, label: `backend ok · ${i.events} eventos` };
  }
  if (i.lastOkAt !== null && i.now - i.lastOkAt > staleMs) {
    return {
      ...base,
      status: "stale",
      cause: { kind: "generic", value: "no-recent-ok", approx: true },
      label: "backend instável — sem resposta recente",
    };
  }
  return {
    ...base,
    status: "degraded",
    cause: { kind: "generic", approx: true },
    label: "aguardando backend",
  };
};

/** Valid timestamps keep the exact old `iso` string; bad clocks degrade safely. */
const isoOf = (ts: number): string => {
  const d = new Date(ts);
  return Number.isFinite(ts) && !Number.isNaN(d.getTime()) ? d.toISOString() : "1970-01-01T00:00:00.000Z";
};

/** Current Copy format, byte-for-byte: `{...ev, iso}` with 2-space indentation. */
export const copyAllJson = (events: readonly DebugEvent[]): string =>
  JSON.stringify(
    events.map((ev) => ({ ...ev, iso: isoOf(ev.ts) })),
    null,
    2,
  );

const groupLine = (g: ErrorGroup): string =>
  `[${g.level.toUpperCase()}] ${g.source} · ${formatCause(g.cause)} · ×${g.count} · ` +
  `${g.ratePerMin.toFixed(1)}/min · ${g.windowMs}ms · ${g.callIds.length} calls`;

export const buildSummaryText = (
  groups: readonly ErrorGroup[],
  mode: DigestMode,
  totals: { matched: number; buffered: number },
): string => [
  `Digest · modo=${mode} · ${totals.matched} eventos em ${groups.length} grupos · ${totals.buffered} em buffer`,
  ...groups.map(groupLine),
].join("\n");

export const buildDiagnosticsText = (i: {
  poll: PollState;
  groups: readonly ErrorGroup[];
  mode: DigestMode;
  totals: { matched: number; buffered: number };
  signals: number;
  flag: string;
}): string => [
  `Diagnóstico WaCalls · flag=${i.flag}`,
  `estado: ${i.poll.status}${i.poll.cause ? ` · causa=${formatCause(i.poll.cause)}` : ""} · ${i.poll.label}`,
  `sinais (warn/ALERT_SOURCES): ${i.signals}`,
  `eventos: ${i.totals.matched} filtrados / ${i.totals.buffered} em buffer · ${i.groups.length} grupos visíveis`,
  `modo: ${i.mode}`,
  ...i.groups.slice(0, MAX_GROUPS).map(groupLine),
  `dica: ${[...new Set(i.groups.map((g) => hintFor(g.source)).filter(Boolean))].join(" | ") || "—"}`,
].join("\n");

/* -------------------------------------------------------------------------- */
/* Pure event/time utilities (moved here from the page so they are testable)  */
/* -------------------------------------------------------------------------- */

const pad = (n: number, w = 2): string => String(n).padStart(w, "0");

export const formatAbsolute = (ts: number): string => {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return "—";
  return (
    `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}.${pad(d.getMilliseconds(), 3)}`
  );
};

/** Compact relative age; callers pair it with an sr-only absolute timestamp. */
export const formatRelative = (ts: number, now: number): string => {
  const delta = now - ts;
  const abs = Math.abs(delta) / 1000;
  const sign = delta < 0 ? "+" : "";
  if (abs < 1) return "now";
  if (abs < 60) return `${sign}${Math.floor(abs)}s`;
  if (abs < 3600) return `${sign}${Math.floor(abs / 60)}m`;
  if (abs < 86400) return `${sign}${Math.floor(abs / 3600)}h`;
  return `${sign}${Math.floor(abs / 86400)}d`;
};

/**
 * Invalid timestamps map to 0, not `Date.now()`: a bad clock must never jump
 * an event to the head of the timeline or reshuffle valid rows.
 */
export const parseTimestamp = (ts: unknown): number => {
  if (typeof ts === "number" && Number.isFinite(ts)) return ts < 1e12 ? Math.round(ts * 1000) : ts;
  if (typeof ts === "string") {
    const parsed = Date.parse(ts);
    if (!Number.isNaN(parsed)) return parsed;
  }
  return 0;
};

export const stringifyFields = (fields: Record<string, unknown>): string => {
  try {
    return JSON.stringify(fields);
  } catch {
    return "[unserializable]";
  }
};

/** Server uses snake_case, client camelCase; a non-empty snake wins. */
export const callIdOf = (fields: Record<string, unknown> | undefined): string | undefined => {
  if (!fields) return undefined;
  const snake = fields.call_id;
  if (typeof snake === "string" && snake) return snake;
  const camel = fields.callId;
  return typeof camel === "string" && camel ? camel : undefined;
};

/** Map one backend ring event (`internal/voip/logbuf.Event`) to a DebugEvent. */
export const toServerEvent = (raw: unknown): DebugEvent | null => {
  if (typeof raw !== "object" || raw === null) return null;
  const e = raw as Record<string, unknown>;
  if (typeof e.seq !== "number" || !Number.isFinite(e.seq)) return null;
  if (typeof e.msg !== "string") return null;
  const fields =
    typeof e.fields === "object" && e.fields !== null && !Array.isArray(e.fields)
      ? (e.fields as Record<string, unknown>)
      : undefined;
  return {
    id: `s${e.seq}`,
    origin: "server",
    seq: e.seq,
    ts: parseTimestamp(e.ts),
    source: typeof e.source === "string" && e.source.length > 0 ? e.source : "session",
    level: normalizeLevel(e.level),
    msg: e.msg,
    ...(fields ? { fields } : {}),
  };
};

const payloadError = (message: string): Error =>
  Object.assign(new Error(message), { name: PAYLOAD_ERROR_NAME });

export const parsePayload = (
  data: unknown,
): { events: DebugEvent[]; nextSeq: number | null } => {
  if (typeof data !== "object" || data === null) throw payloadError("unexpected payload");
  const d = data as { events?: unknown; nextSeq?: unknown };
  if (!Array.isArray(d.events)) throw payloadError("unexpected payload");
  const events = d.events
    .map(toServerEvent)
    .filter((e): e is DebugEvent => e !== null);
  const nextSeq = typeof d.nextSeq === "number" && Number.isFinite(d.nextSeq) ? d.nextSeq : null;
  return { events, nextSeq };
};
