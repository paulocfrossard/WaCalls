import { absoluteApiUrl, normalizeBaseUrl } from "./base";

export type SnippetFormat = "curl" | "fetch";
export type SnippetTarget = "session-detail" | "start-call";
/** Only environment-variable credentials are supported in this stage. */
export type SnippetCredential = { mode: "env"; variable?: string };

export type BuildApiSnippetOptions = {
  sid: string;
  target: SnippetTarget;
  format: SnippetFormat;
  credential: SnippetCredential;
  /** Optional override; when omitted the panel/localStorage/build base is resolved at call time. */
  baseUrl?: string;
  phone?: string;
  clientId?: string;
};

const DEFAULT_VARIABLE = "WACALLS_API_KEY";
const ENV_NAME = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** POSIX single-quote escaping — keeps `$`, backticks and quotes literal in shell. */
const shellQuote = (value: string): string => `'${value.replace(/'/g, "'\\''")}'`;

const envVariable = (credential: SnippetCredential): string => {
  if (credential.mode !== "env") throw new Error("Unsupported credential mode");
  const name = credential.variable?.trim() || DEFAULT_VARIABLE;
  if (!ENV_NAME.test(name)) throw new Error(`Invalid environment variable name: ${name}`);
  return name;
};

/**
 * Resolve the base used in the snippet. With no override this calls
 * absoluteApiUrl() at build time, so panel edits are reflected immediately.
 */
const resolveAbsoluteBase = (baseUrl?: string): string => {
  if (baseUrl === undefined) return absoluteApiUrl();
  const normalized = normalizeBaseUrl(baseUrl);
  if (!normalized.ok || !normalized.value) return absoluteApiUrl();
  if (/^https?:\/\//i.test(normalized.value)) return normalized.value;
  // Path-only override: resolve against the current origin without prefixing
  // the configured base a second time.
  const origin = typeof window !== "undefined" ? window.location.origin : "";
  if (!origin) return normalized.value;
  return normalized.value.startsWith("/")
    ? `${origin}${normalized.value}`
    : `${origin}/${normalized.value}`;
};

/**
 * Build a copy-pasteable API example. The credential is NEVER inlined: both
 * formats reference an environment variable by name only.
 */
export function buildApiSnippet(o: BuildApiSnippetOptions): string {
  const sid = o.sid?.trim() ?? "";
  if (!sid) throw new Error("session id is required");
  if (o.target !== "session-detail" && o.target !== "start-call") {
    throw new Error(`Unsupported snippet target: ${String(o.target)}`);
  }
  if (o.format !== "curl" && o.format !== "fetch") {
    throw new Error(`Unsupported snippet format: ${String(o.format)}`);
  }

  const variable = envVariable(o.credential);
  const base = resolveAbsoluteBase(o.baseUrl);
  const endpoint =
    o.target === "session-detail"
      ? `/api/sessions/${encodeURIComponent(sid)}`
      : `/api/sessions/${encodeURIComponent(sid)}/calls`;
  const url = `${base}${endpoint}`;
  const method = o.target === "session-detail" ? "GET" : "POST";
  const phoneLiteral = JSON.stringify(o.phone ?? "");
  const clientId = o.clientId?.trim() ?? "";

  if (o.format === "curl") {
    const lines = [
      `curl -X ${method} ${shellQuote(url)} \\`,
      `  -H 'Content-Type: application/json' \\`,
      clientId ? `  -H ${shellQuote(`X-Client-Id: ${clientId}`)} \\` : "",
      `  -H "Authorization: Bearer $${variable}"`,
    ];
    if (o.target === "start-call") {
      lines[lines.length - 1] += " \\";
      lines.push(`  --data ${shellQuote(`{"phone":${phoneLiteral}}`)}`);
    }
    return lines.filter(Boolean).join("\n");
  }

  const lines = [
    `const response = await fetch(${JSON.stringify(url)}, {`,
    `  method: ${JSON.stringify(method)},`,
    `  headers: {`,
    `    "Content-Type": "application/json",`,
  ];
  if (clientId) lines.push(`    "X-Client-Id": ${JSON.stringify(clientId)},`);
  lines.push(
    `    Authorization: \`Bearer \${process.env.${variable}}\`,`,
    `  },`,
  );
  if (o.target === "start-call") {
    lines.push(`  body: JSON.stringify({ phone: ${phoneLiteral} }),`);
  }
  lines.push(`});`, `const data = await response.json();`, `console.log(data);`);
  return lines.join("\n");
}
