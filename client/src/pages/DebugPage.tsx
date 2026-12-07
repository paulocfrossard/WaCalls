import {
  memo,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
} from "react";
import { Activity, Copy, RefreshCw, Terminal, TriangleAlert, X } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ApiError, apiFetch } from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  ALERT_SOURCES,
  DIGEST_FLAG_KEY,
  FIELD_PRIORITY,
  LEVEL_RANK,
  MAX_GROUPS,
  SERVER_SOURCES,
  SPARK_BUCKETS,
  buildDiagnosticsText,
  buildSummaryText,
  callIdOf,
  compactFields,
  copyAllJson,
  derivePollState,
  filterEvents,
  formatAbsolute,
  formatCause,
  formatRelative,
  getDebugLogSnapshot,
  groupEvents,
  hintFor,
  limitGroups,
  matchesDigestMode,
  parsePayload,
  stringifyFields,
  subscribeDebugLog,
  volumeFields,
  type CauseKind,
  type DebugEvent,
  type DigestMode,
  type ErrorGroup,
  type GroupBy,
  type PollState,
} from "@/lib/debug-log";
import { useUi } from "@/stores/ui";

/* -------------------------------------------------------------------------- *
 * Tuning
 * -------------------------------------------------------------------------- */

const POLL_MS = 1500; // 1–2 s auto-poll while the panel is open
const PAGE_LIMIT = 100; // ?limit= per request
const MAX_BURST = 20; // requests per tick while catching up with the ring
const FETCH_TIMEOUT_MS = 5000;
const MAX_ROWS = 500; // render budget (newest N) — legacy view only
const MAX_SERVER_EVENTS = 1500; // bounded client-side copy of the ~2000 ring
const STALE_MS = 15000; // no successful poll for this long ⇒ stale health
const EMPTY_POLLS_RING_DISABLED = 3; // consecutive successful empty polls

type SourceFilter = "all" | "client" | (typeof SERVER_SOURCES)[number];
type LevelFilter = "all" | "info" | "warn" | "error";
type ViewVersion = "v1" | "v2";

const LEVEL_CHIPS: { key: LevelFilter; label: string; min: number }[] = [
  { key: "all", label: "todos", min: 0 },
  { key: "info", label: "info+", min: 1 },
  { key: "warn", label: "warn+", min: 2 },
  { key: "error", label: "error", min: 3 },
];

const MODE_CHIPS: { key: DigestMode; label: string; shortcut: string }[] = [
  { key: "errors", label: "Erros", shortcut: "E" },
  { key: "warnings", label: "Avisos+", shortcut: "W" },
  { key: "all", label: "Tudo", shortcut: "A" },
];

/* -------------------------------------------------------------------------- *
 * Small formatting helpers (presentation only)
 * -------------------------------------------------------------------------- */

/** Cause is always typed — never guessed from `msg` text (see `formatCause`). */
const CONSEQUENCE: Record<CauseKind, string> = {
  http: "resposta HTTP sem dados de áudio",
  auth: "sessão sem autorização — verificar login",
  timeout: "tempo limite antes da resposta",
  abort: "requisição cancelada",
  payload: "resposta inválida do endpoint de debug",
  generic: "origem sem causa tipada",
};

const formatDuration = (ms: number): string =>
  ms < 1000 ? `${Math.round(ms)}ms` : `${(ms / 1000).toFixed(1)}s`;

const formatFieldValue = (value: unknown): string => {
  if (value === null) return "null";
  if (typeof value === "object") {
    try {
      return JSON.stringify(value);
    } catch {
      return "[unserializable]";
    }
  }
  return String(value);
};

/** Normalise the priority constant before looking up field order. */
const toKeyList = (value: readonly string[] | ReadonlySet<string>): readonly string[] =>
  Array.isArray(value) ? value : Array.from(value);

const SPARK_GLYPHS = ["▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"] as const;

const sparkline = (buckets: readonly number[], slots: number): string => {
  const value = buckets.slice(0, slots);
  const max = Math.max(1, ...value);
  const out: string[] = [];
  for (let i = 0; i < slots; i += 1) {
    const n = value[i] ?? 0;
    const idx = Math.min(
      SPARK_GLYPHS.length - 1,
      Math.round((n / max) * (SPARK_GLYPHS.length - 1)),
    );
    out.push(SPARK_GLYPHS[idx] ?? "▁");
  }
  return out.join("");
};

const writeClipboard = async (text: string, success: string): Promise<void> => {
  try {
    await navigator.clipboard.writeText(text);
    toast.success(success);
  } catch {
    toast.error("Clipboard unavailable — copy blocked by the browser");
  }
};

/* -------------------------------------------------------------------------- *
 * Presentational bits
 * -------------------------------------------------------------------------- */

const Chip = ({
  active,
  alert,
  shortcut,
  onClick,
  children,
}: {
  active: boolean;
  alert?: boolean;
  shortcut?: string;
  onClick: () => void;
  children: ReactNode;
}) => (
  <button
    type="button"
    aria-pressed={active}
    aria-keyshortcuts={shortcut}
    onClick={onClick}
    className={cn(
      "rounded-full border px-2.5 py-1 text-[11px] font-medium transition-colors motion-reduce:transition-none",
      "focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background",
      active
        ? "border-primary bg-primary text-primary-foreground"
        : alert
          ? "border-orange-500/50 bg-background text-orange-700 dark:text-orange-400"
          : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-accent-foreground",
    )}
  >
    {children}
  </button>
);

/** warn/error rows are highlighted by a border + tint AND their text badge. */
const levelBadge: Record<DebugEvent["level"], string> = {
  debug: "border-border bg-muted text-foreground",
  info: "border-sky-500/40 bg-sky-500/10 text-sky-700 dark:text-sky-400",
  warn: "border-amber-500/50 bg-amber-500/10 text-amber-700 dark:text-amber-400",
  error: "border-red-500/50 bg-red-500/10 text-red-700 dark:text-red-400",
};

const rowTone: Record<DebugEvent["level"], string> = {
  debug: "border-l-border",
  info: "border-l-border",
  warn: "border-l-amber-500 bg-amber-500/5",
  error: "border-l-red-500 bg-red-500/5",
};

/* --- legacy (v1) raw row --------------------------------------------------- */

const LogRow = ({ ev, now }: { ev: DebugEvent; now: number }) => {
  const absolute = formatAbsolute(ev.ts);
  const fieldsJson = ev.fields ? stringifyFields(ev.fields) : "";
  const alert = ALERT_SOURCES.has(ev.source);

  return (
    <li className={cn("flex flex-wrap items-start gap-x-3 gap-y-1 border-l-2 px-2 py-1.5", rowTone[ev.level])}>
      <time
        dateTime={new Date(ev.ts).toISOString()}
        title={absolute}
        className="w-[3.75rem] shrink-0 font-mono text-[11px] tabular-nums text-muted-foreground"
      >
        {formatRelative(ev.ts, now)}
        <span className="sr-only"> ({absolute})</span>
      </time>
      <span
        className={cn(
          "w-[3.25rem] shrink-0 rounded border px-1 text-center text-[10px] font-semibold uppercase tracking-wide",
          levelBadge[ev.level],
        )}
      >
        {ev.level}
      </span>
      <span
        title={alert ? "Signal for duplicated audio / echo / loop" : ev.source}
        className={cn(
          "inline-flex shrink-0 items-center gap-1 font-mono text-[11px]",
          ev.origin === "local" && "text-foreground/80",
          alert && "text-orange-700 dark:text-orange-400",
        )}
      >
        {alert && <TriangleAlert className="h-3 w-3" aria-hidden="true" />}
        {alert && <span className="sr-only">possible duplicate or echo signal: </span>}
        {ev.source}
      </span>
      <span className="min-w-0 flex-1 break-words text-xs leading-5">
        {ev.msg}
        {fieldsJson && (
          <span title={fieldsJson} className="mt-0.5 block truncate font-mono text-[11px] text-muted-foreground">
            {fieldsJson}
          </span>
        )}
      </span>
    </li>
  );
};

/* --- digest (v2) group row ------------------------------------------------- */

const GroupRow = memo(function GroupRow({ group }: { group: ErrorGroup }) {
  const absolute = formatAbsolute(group.lastTs);
  const buckets = group.buckets.slice(0, SPARK_BUCKETS);
  const spark = sparkline(buckets, SPARK_BUCKETS);
  const maxBucket = Math.max(1, ...buckets);
  const priority = toKeyList(FIELD_PRIORITY);
  // `compactFields` already emits FIELD_PRIORITY order; the sort keeps it
  // explicit for readers without reimplementing the helper's rules.
  const fields = compactFields(group.fields)
    .slice()
    .sort((a, b) => {
      const ai = priority.indexOf(a.key);
      const bi = priority.indexOf(b.key);
      return (ai < 0 ? priority.length : ai) - (bi < 0 ? priority.length : bi);
    });
  const volume = volumeFields(group.fields);
  const calls = group.callIds.length;
  const cause = formatCause(group.cause);

  return (
    <li className={cn("rounded-md border border-l-2 px-3 py-2 text-sm", rowTone[group.level])}>
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
        <span
          className={cn(
            "shrink-0 rounded border px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide",
            levelBadge[group.level],
          )}
        >
          {group.level}
        </span>
        <span className="font-mono text-[11px] text-foreground">{group.source}</span>
        <span className="text-foreground">{cause}</span>
        <span className="font-mono tabular-nums">×{group.count}</span>
        <span className="font-mono tabular-nums">{group.ratePerMin.toFixed(1)}/min</span>
        <span className="font-mono tabular-nums">janela {formatDuration(group.windowMs)}</span>
        <span className="text-muted-foreground">
          {calls} {calls === 1 ? "call" : "calls"}
        </span>
        <time
          dateTime={new Date(group.lastTs).toISOString()}
          className="ml-auto font-mono text-[11px] text-muted-foreground"
        >
          <span className="sr-only">último evento em </span>
          {absolute}
        </time>
      </div>

      {/* Cause → consequence: indentation/structure, never opacity (contrast). */}
      <div className="ml-3 mt-1 border-l-2 border-border pl-3 text-xs leading-5 text-foreground">
        <span className="font-medium">{cause}</span>
        <span aria-hidden="true"> → </span>
        <span>{CONSEQUENCE[group.cause.kind]}</span>
      </div>

      <div className="mt-1 flex flex-wrap items-center gap-2 text-[11px] text-foreground">
        <span
          role="img"
          aria-label={`taxa ${group.ratePerMin.toFixed(1)} por minuto; ${SPARK_BUCKETS} buckets: ${buckets.join(", ")}; máximo ${maxBucket}`}
          className="font-mono tabular-nums tracking-widest"
        >
          {spark}
        </span>
        <span className="text-muted-foreground">{hintFor(group.source)}</span>
      </div>

      <details className="mt-1 text-xs">
        <summary className="w-fit cursor-pointer rounded text-foreground underline decoration-dotted underline-offset-2 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
          detalhes
        </summary>
        {fields.length > 0 && (
          <dl className="ml-3 mt-1 space-y-0.5 border-l-2 border-border pl-3 font-mono text-[11px] text-foreground">
            {fields.map((field) => (
              <div key={field.key}>
                <dt className="sr-only">{field.key}</dt>
                <dd className="inline">
                  {field.key}={formatFieldValue(field.value)}
                </dd>
              </div>
            ))}
          </dl>
        )}
        {volume && (
          <p className="ml-3 mt-1 border-l-2 border-border pl-3 font-mono text-[11px] text-foreground">
            volume: {volume}
          </p>
        )}
      </details>
    </li>
  );
});

/* -------------------------------------------------------------------------- *
 * Page
 * -------------------------------------------------------------------------- */

export const DebugPage = () => {
  const setView = useUi((s) => s.setView);

  const [version, setVersion] = useState<ViewVersion>(() => {
    // One read at mount; no sync effect. Default is the new digest view.
    try {
      return typeof localStorage !== "undefined" && localStorage.getItem(DIGEST_FLAG_KEY) === "v1"
        ? "v1"
        : "v2";
    } catch {
      return "v2";
    }
  });
  const [digestMode, setDigestMode] = useState<DigestMode>("errors");
  const [groupBy, setGroupBy] = useState<GroupBy>("cause");
  const [serverEvents, setServerEvents] = useState<DebugEvent[]>([]);
  const [backend, setBackend] = useState<"unknown" | "ok" | "waiting" | "expired">("unknown");
  const [paused, setPaused] = useState(() => typeof document !== "undefined" && document.hidden);
  const [sourceFilter, setSourceFilter] = useState<SourceFilter>("all");
  const [levelFilter, setLevelFilter] = useState<LevelFilter>("all");
  const [query, setQuery] = useState("");
  const [callIdFilter, setCallIdFilter] = useState("");
  const [now, setNow] = useState(() => Date.now());
  const [lastError, setLastError] = useState<unknown>(null);
  const [lastOkAt, setLastOkAt] = useState<number | null>(null);
  const [emptyPolls, setEmptyPolls] = useState(0);
  const [freshCount, setFreshCount] = useState(0);

  const localEvents = useSyncExternalStore(subscribeDebugLog, getDebugLogSnapshot, getDebugLogSnapshot);

  const aliveRef = useRef(true);
  const busyRef = useRef(false);
  const seqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);
  const searchRef = useRef<HTMLInputElement | null>(null);
  const ackKeysRef = useRef<Set<string> | null>(null);
  const ackViewRef = useRef("");

  /* --- polling ----------------------------------------------------------- */

  const pollOnce = useCallback(async (): Promise<number> => {
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    const timer = window.setTimeout(() => ctrl.abort(), FETCH_TIMEOUT_MS);
    try {
      const res = await apiFetch(`/api/debug/logs?since=${seqRef.current}&limit=${PAGE_LIMIT}`, {
        signal: ctrl.signal,
        headers: { Accept: "application/json" },
      });
      if (!res.ok) throw new ApiError(res.status, `HTTP ${res.status}`);
      const { events, nextSeq } = parsePayload(await res.json());
      if (!aliveRef.current) return events.length;

      // Cursor: trust nextSeq; fall back to the last returned seq (and to the
      // current cursor when nothing came back, so a payload without nextSeq
      // can never reset an already-populated list).
      const returned = events.length > 0 ? (events[events.length - 1].seq ?? 0) : seqRef.current;
      const next = nextSeq ?? returned;
      if (next < seqRef.current) {
        // Backend ring restarted (seq reset): drop stale rows, restart cursor.
        setServerEvents([]);
      }
      seqRef.current = next;

      if (events.length > 0) {
        setServerEvents((prev) => {
          const seen = new Set<number>();
          for (const e of prev) if (e.seq !== undefined) seen.add(e.seq);
          const fresh = events.filter((e) => e.seq !== undefined && !seen.has(e.seq));
          if (fresh.length === 0) return prev;
          const mergedEvents = prev.concat(fresh);
          mergedEvents.sort((a, b) => a.ts - b.ts || (a.seq ?? 0) - (b.seq ?? 0));
          return mergedEvents.length > MAX_SERVER_EVENTS
            ? mergedEvents.slice(-MAX_SERVER_EVENTS)
            : mergedEvents;
        });
      }
      setLastOkAt(Date.now());
      setLastError(null);
      setEmptyPolls((count) =>
        events.length === 0 ? Math.min(count + 1, EMPTY_POLLS_RING_DISABLED) : 0,
      );
      setBackend("ok");
      return events.length;
    } catch (err) {
      // Keep the original throwable: `classifyPollError` reads typed fields
      // structurally (a DOMException AbortError is not an `instanceof Error`).
      if (aliveRef.current) setLastError(err);
      // A 401 is the session expiring, not a backend failure: apiFetch has
      // already run hangup/logout and will redirect to the login gate.
      if (err instanceof ApiError && err.status === 401) {
        if (aliveRef.current) setBackend("expired");
        return -1;
      }
      // Endpoint missing, backend down or timeout → degrade gracefully.
      if (aliveRef.current) setBackend("waiting");
      return -1;
    } finally {
      window.clearTimeout(timer);
      if (abortRef.current === ctrl) abortRef.current = null;
    }
  }, []);

  useEffect(() => {
    aliveRef.current = true;
    let stopped = false;
    let timer: number | null = null;

    const tick = async () => {
      if (stopped || busyRef.current || document.hidden) return;
      busyRef.current = true;
      try {
        // Catch up with the ring in one tick (limit=100 per request).
        for (let i = 0; i < MAX_BURST; i += 1) {
          const received = await pollOnce();
          if (stopped || received < 0) break;
          if (received < PAGE_LIMIT) break;
        }
      } finally {
        busyRef.current = false;
      }
    };

    const start = () => {
      if (timer !== null || stopped) return;
      timer = window.setInterval(() => void tick(), POLL_MS);
    };
    const stop = () => {
      if (timer === null) return;
      window.clearInterval(timer);
      timer = null;
    };
    const onVisibility = () => {
      const hidden = document.hidden;
      setPaused(hidden);
      if (hidden) stop();
      else {
        start();
        void tick();
      }
    };

    document.addEventListener("visibilitychange", onVisibility);
    setPaused(document.hidden);
    start();
    void tick();

    return () => {
      stopped = true;
      stop();
      document.removeEventListener("visibilitychange", onVisibility);
      abortRef.current?.abort();
      abortRef.current = null;
      aliveRef.current = false;
    };
  }, [pollOnce]);

  /** Manual retry: resets the empty-poll heuristic and reuses `pollOnce`. */
  const retry = useCallback(() => {
    if (busyRef.current || !aliveRef.current) return;
    abortRef.current?.abort();
    abortRef.current = null;
    busyRef.current = true;
    setEmptyPolls(0);
    setLastError(null);
    void pollOnce().finally(() => {
      busyRef.current = false;
    });
  }, [pollOnce]);

  /* --- relative clock (1 s) ---------------------------------------------- */

  useEffect(() => {
    const t = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(t);
  }, []);

  /* --- merge + filter ----------------------------------------------------- */

  const activeLevel = LEVEL_CHIPS.find((c) => c.key === levelFilter) ?? LEVEL_CHIPS[0];

  const merged = useMemo(() => {
    const all = localEvents.concat(serverEvents);
    all.sort((a, b) => a.ts - b.ts || (a.seq ?? 0) - (b.seq ?? 0));
    return all;
  }, [localEvents, serverEvents]);

  const callIdOptions = useMemo(() => {
    const seen = new Map<string, string>();
    for (const ev of merged) {
      if (!ev.fields) continue;
      const v = callIdOf(ev.fields);
      if (v) seen.set(v.toLowerCase(), v);
    }
    return [...seen.values()].sort();
  }, [merged]);

  const filtered = useMemo(
    () =>
      filterEvents(merged, {
        source: sourceFilter,
        // The legacy Level chips exist only in v1; v2 must not inherit a
        // hidden threshold when the user flips from Clássico to Digest.
        levelMin: version === "v2" ? 0 : activeLevel.min,
        callId: callIdFilter.trim(),
        query: query.trim(),
      }),
    [merged, sourceFilter, version, activeLevel.min, callIdFilter, query],
  );

  const groups = useMemo(
    () =>
      limitGroups(
        groupEvents(filtered, groupBy).filter((g) => matchesDigestMode(g, digestMode)),
        MAX_GROUPS,
      ),
    [filtered, groupBy, digestMode],
  );

  const visible = useMemo(
    () =>
      groups.slice().sort((a, b) =>
        b.severity - a.severity ||
        b.lastTs - a.lastTs ||
        b.count - a.count ||
        b.seq - a.seq,
      ),
    [groups],
  );

  // Signals are counted over ALL merged events: the default "Erros" digest
  // must never hide dup-detector warnings.
  const signals = useMemo(
    () =>
      merged.reduce(
        (n, ev) => n + (ALERT_SOURCES.has(ev.source) && LEVEL_RANK[ev.level] >= LEVEL_RANK.warn ? 1 : 0),
        0,
      ),
    [merged],
  );

  const rows = useMemo(() => {
    const oldest = filtered.length > MAX_ROWS ? filtered.slice(filtered.length - MAX_ROWS) : filtered;
    return oldest.slice().reverse(); // newest first ⇒ no scroll chasing
  }, [filtered]);

  /* --- health + "N novos" ------------------------------------------------- */

  const poll = useMemo<PollState>(
    () =>
      derivePollState({
        backend,
        lastError,
        lastOkAt,
        emptyPolls,
        now,
        events: merged.length,
        staleMs: STALE_MS,
        emptyPollThreshold: EMPTY_POLLS_RING_DISABLED,
      }),
    [backend, lastError, lastOkAt, emptyPolls, now, merged.length],
  );

  useEffect(() => {
    const view = `${sourceFilter}|${callIdFilter}|${query}|${digestMode}|${groupBy}|${version}`;
    const keys = new Set(visible.map((g) => g.key));
    if (ackViewRef.current !== view) {
      // A filter/mode change re-baselines silently: newly-visible groups are
      // not "new events", they were already in the buffered window.
      ackViewRef.current = view;
      ackKeysRef.current = keys;
      setFreshCount(0);
      return;
    }
    if (ackKeysRef.current === null) {
      ackKeysRef.current = keys; // don't count the initial render as new
      return;
    }
    const fresh = visible.reduce((n, g) => n + (ackKeysRef.current?.has(g.key) ? 0 : 1), 0);
    if (fresh > 0) setFreshCount(fresh);
  }, [visible, sourceFilter, callIdFilter, query, digestMode, groupBy, version]);

  const acknowledge = useCallback(() => {
    ackKeysRef.current = new Set(visible.map((g) => g.key));
    setFreshCount(0);
  }, [visible]);

  /* --- exports ------------------------------------------------------------ */

  const totals = useMemo(
    () => ({ matched: filtered.length, buffered: merged.length }),
    [filtered.length, merged.length],
  );

  const copySummary = useCallback(async () => {
    await writeClipboard(
      buildSummaryText(groups, digestMode, totals),
      `Copied ${groups.length} group${groups.length === 1 ? "" : "s"} as summary`,
    );
  }, [groups, digestMode, totals]);

  const copyAll = useCallback(async () => {
    if (filtered.length === 0) return;
    await writeClipboard(
      copyAllJson(filtered),
      `Copied ${filtered.length} event${filtered.length === 1 ? "" : "s"} as JSON`,
    );
  }, [filtered]);

  const copyDiagnostics = useCallback(async () => {
    await writeClipboard(
      buildDiagnosticsText({ poll, groups, mode: digestMode, totals, signals, flag: version }),
      "Copied diagnostics",
    );
  }, [poll, groups, digestMode, totals, signals, version]);

  const switchVersion = (next: ViewVersion) => {
    setVersion(next);
    try {
      localStorage.setItem(DIGEST_FLAG_KEY, next);
    } catch {
      // Storage blocked — the in-memory choice still applies for this session.
    }
  };

  const showSignals = () => {
    if (version === "v2") setDigestMode("warnings");
    else setLevelFilter("warn");
  };

  /* --- shortcuts (v2 only) ------------------------------------------------ */

  useEffect(() => {
    if (version !== "v2") return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
      const target = event.target;
      if (target instanceof HTMLElement) {
        if (target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName)) return;
        // Enter belongs to the focused control (button/link/summary/checkbox)
        // when there is one — a details toggle must not trigger a retry.
        if (
          event.key === "Enter" &&
          target.closest("button, a, summary, option, [role='button'], [role='switch'], [role='checkbox']")
        ) return;
      }
      switch (event.key.toLowerCase()) {
        case "e":
          setDigestMode("errors");
          break;
        case "w":
          setDigestMode("warnings");
          break;
        case "a":
          setDigestMode("all");
          break;
        case "c":
          event.preventDefault();
          void copySummary();
          break;
        case "f":
          event.preventDefault();
          searchRef.current?.focus();
          break;
        case "enter":
          event.preventDefault();
          retry();
          break;
        case "escape":
          setView("app");
          break;
        default:
          return;
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [version, copySummary, retry, setView]);

  /* --- render ------------------------------------------------------------- */

  const pollCause = poll.cause ? formatCause(poll.cause) : null;

  return (
    <section aria-label="Debug logs" className="mx-auto flex max-w-5xl flex-col gap-4">
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h2 className="flex items-center gap-2 text-lg font-semibold tracking-tight">
            <Terminal className="h-4 w-4" aria-hidden="true" />
            Debug
          </h2>
          <p className="text-xs text-muted-foreground">
            Audio trail: seasonal echo (“client hears itself”), duplicated audio and what the mic sends.
            Server ring + local <code className="font-mono">client:*</code> logs, merged by timestamp.
          </p>
        </div>
        <div className="flex flex-wrap shrink-0 items-center gap-2">
          <Button
            variant="outline"
            size="sm"
            onClick={() => void copySummary()}
            disabled={filtered.length === 0}
            aria-keyshortcuts={version === "v2" ? "C" : undefined}
          >
            <Copy className="h-4 w-4" aria-hidden="true" />
            Copiar resumo
          </Button>
          <Button
            variant="outline"
            size="sm"
            onClick={() => void copyAll()}
            disabled={filtered.length === 0}
            aria-label="Copiar tudo em JSON (pode conter dados sensíveis)"
            title="Copia todos os eventos filtrados em JSON — pode conter dados sensíveis"
          >
            <Copy className="h-4 w-4" aria-hidden="true" />
            Copiar tudo
          </Button>
          <Button variant="outline" size="sm" onClick={() => void copyDiagnostics()}>
            <Copy className="h-4 w-4" aria-hidden="true" />
            Copiar diagnóstico
          </Button>
          <Button
            variant="secondary"
            size="sm"
            aria-pressed={version === "v2"}
            onClick={() => switchVersion(version === "v2" ? "v1" : "v2")}
            aria-label={`Modo: ${version === "v2" ? "Digest" : "Clássico"} — alternar visualização`}
          >
            Modo: {version === "v2" ? "Digest" : "Clássico"}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            onClick={() => setView("app")}
            aria-label="Close debug panel"
            aria-keyshortcuts={version === "v2" ? "Escape" : undefined}
          >
            <X className="h-4 w-4" aria-hidden="true" />
            Close
          </Button>
        </div>
      </header>

      {/* Health strip — shared by both views. */}
      <div className="flex flex-wrap items-center gap-2 text-[11px]">
        <span
          role="status"
          className={cn(
            "inline-flex flex-wrap items-center gap-1 rounded-full border px-2 py-0.5 font-medium",
            poll.status === "ok"
              ? "border-primary/40 bg-primary/10 text-primary"
              : poll.status === "expired" || poll.status === "fail"
                ? "border-destructive/50 bg-destructive/10 text-destructive"
                : "border-amber-500/50 bg-amber-500/10 text-amber-700 dark:text-amber-400",
          )}
        >
          <Activity className="h-3 w-3" aria-hidden="true" />
          {poll.label}
          {pollCause && !poll.label.includes(pollCause) && (
            <span className="font-mono">({pollCause})</span>
          )}
          <span className="sr-only">staleness após {STALE_MS / 1000}s sem resposta</span>
        </span>
        <button
          type="button"
          onClick={showSignals}
          aria-label={`${signals} sinais de áudio duplicado/eco — mostrar avisos`}
          className={cn(
            "inline-flex items-center gap-1 rounded-full border px-2 py-0.5 font-medium transition-colors motion-reduce:transition-none",
            "focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background",
            signals > 0
              ? "border-orange-500/50 bg-background text-orange-700 hover:bg-accent dark:text-orange-400"
              : "border-border bg-background text-muted-foreground hover:bg-accent",
          )}
        >
          <TriangleAlert className="h-3 w-3" aria-hidden="true" />
          {signals} sinais
        </button>
        <Button
          variant="ghost"
          size="sm"
          className="h-7 px-2 text-[11px]"
          onClick={retry}
          aria-keyshortcuts={version === "v2" ? "Enter" : undefined}
          title="Nova tentativa imediata (Enter)"
        >
          <RefreshCw className="h-3 w-3" aria-hidden="true" />
          Tentar agora
        </Button>
        <span className="rounded-full border border-border px-2 py-0.5 font-medium text-muted-foreground">
          local {localEvents.length}
        </span>
        {paused && (
          <span className="rounded-full border border-border px-2 py-0.5 font-medium text-muted-foreground">
            polling paused (tab hidden)
          </span>
        )}
        <span className="text-muted-foreground">
          showing {version === "v2" ? visible.length : rows.length} of {filtered.length} matching ·{" "}
          {merged.length} buffered
        </span>
      </div>

      {/* Shared filters (source / call id / search) — identical in v1 and v2. */}
      <div className="space-y-2" role="group" aria-label="Log filters">
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="mr-1 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
            Source
          </span>
          <Chip active={sourceFilter === "all"} onClick={() => setSourceFilter("all")}>
            TODOS
          </Chip>
          {SERVER_SOURCES.map((s) => (
            <Chip key={s} active={sourceFilter === s} alert={ALERT_SOURCES.has(s)} onClick={() => setSourceFilter(s)}>
              {s}
            </Chip>
          ))}
          <Chip active={sourceFilter === "client"} onClick={() => setSourceFilter("client")}>
            client:*
          </Chip>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <label htmlFor="debug-log-callid" className="mr-1 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
            Call ID
          </label>
          <Input
            id="debug-log-callid"
            list="debug-call-ids"
            value={callIdFilter}
            onChange={(e) => setCallIdFilter(e.target.value)}
            placeholder="call_id / callId…"
            className="h-8 w-full max-w-64 text-xs sm:w-64"
          />
          <datalist id="debug-call-ids">
            {callIdOptions.map((id) => (
              <option key={id} value={id} />
            ))}
          </datalist>
        </div>

        {version === "v1" && (
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="mr-1 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
              Level
            </span>
            {LEVEL_CHIPS.map((c) => (
              <Chip key={c.key} active={levelFilter === c.key} onClick={() => setLevelFilter(c.key)}>
                {c.label}
              </Chip>
            ))}
            <p className="ml-2 text-[11px] text-muted-foreground">
              Level filter: {activeLevel.min === 0 ? "all levels" : `${activeLevel.label} and above`}
            </p>
          </div>
        )}

        <div className="flex flex-wrap items-center gap-1.5">
          {version === "v2" && (
            <>
              <span className="mr-1 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
                Modo
              </span>
              {MODE_CHIPS.map((chip) => (
                <Chip
                  key={chip.key}
                  active={digestMode === chip.key}
                  shortcut={chip.shortcut}
                  onClick={() => setDigestMode(chip.key)}
                >
                  {chip.label}
                  <span className="ml-1 font-mono text-[9px]">{chip.shortcut}</span>
                </Chip>
              ))}
              <span className="ml-3 mr-1 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
                Separar por
              </span>
              <Chip active={groupBy === "cause"} onClick={() => setGroupBy("cause")}>
                causa
              </Chip>
              <Chip active={groupBy === "call"} onClick={() => setGroupBy("call")}>
                call_id
              </Chip>
              <Chip active={groupBy === "message"} onClick={() => setGroupBy("message")}>
                mensagem crua
              </Chip>
            </>
          )}
          <div className="ml-auto flex min-w-0 items-center gap-2">
            <label htmlFor="debug-log-search" className="sr-only">
              Search message and fields
            </label>
            <Input
              ref={searchRef}
              id="debug-log-search"
              type="search"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Search msg / fields…"
              aria-keyshortcuts={version === "v2" ? "F" : undefined}
              className="h-8 w-full max-w-56 text-xs sm:w-56"
            />
          </div>
        </div>
      </div>

      {/* --- v2: digest ---------------------------------------------------- */}

      {version === "v2" && (
        <>
          <p className="text-[11px] text-muted-foreground">
            Digest · até {MAX_GROUPS} grupos · {SPARK_BUCKETS} buckets · janela visível · sem nova rede ·
            staleness {STALE_MS / 1000}s
          </p>
          {freshCount > 0 && (
            <Button
              variant="secondary"
              size="sm"
              className="w-fit"
              onClick={acknowledge}
              aria-label={`${freshCount} novos grupos desde a última confirmação — confirmar`}
            >
              {freshCount} novos
            </Button>
          )}
          {visible.length > 0 && (
            <ol
              role="log"
              aria-live="off"
              aria-label="Digest de erros, mais recente primeiro"
              className="max-h-[65vh] space-y-1 overflow-y-auto rounded-md bg-card"
            >
              {visible.map((group) => (
                <GroupRow key={group.key} group={group} />
              ))}
            </ol>
          )}
          {visible.length === 0 && (
            <p className="rounded-md border border-dashed px-3 py-6 text-center text-sm text-muted-foreground">
              {merged.length === 0
                ? poll.status === "ring-disabled" || poll.status === "stale"
                  ? poll.label
                  : backend === "waiting"
                    ? "Aguardando backend — no server events yet; local client:* events appear here as soon as they happen."
                    : "No events yet — open a call to see what the mic sends."
                : "No events match the current filters."}
            </p>
          )}
        </>
      )}

      {/* --- v1: untouched raw-log rendering ------------------------------- */}

      {version === "v1" && (
        <>
          {rows.length > 0 && (
            <ol
              role="log"
              aria-live="off"
              aria-label="Debug events, newest first"
              className="max-h-[65vh] divide-y overflow-y-auto rounded-md border bg-card"
            >
              {rows.map((ev) => (
                <LogRow key={ev.id} ev={ev} now={now} />
              ))}
            </ol>
          )}

          {rows.length === 0 && (
            <p className="rounded-md border border-dashed px-3 py-6 text-center text-sm text-muted-foreground">
              {merged.length === 0
                ? backend === "waiting"
                  ? "Aguardando backend — no server events yet; local client:* events appear here as soon as they happen."
                  : "No events yet — open a call to see what the mic sends."
                : "No events match the current filters."}
            </p>
          )}

          {filtered.length > MAX_ROWS && (
            <p role="status" className="text-xs text-amber-700 dark:text-amber-400">
              Rendering the {MAX_ROWS} most recent lines of {filtered.length} — narrow the filters to reach older
              entries (full list is still exported by Copy).
            </p>
          )}
        </>
      )}
    </section>
  );
};
