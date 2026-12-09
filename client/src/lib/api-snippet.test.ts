import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { clearBaseUrl, persistBaseUrl } from "./base";
import { buildApiSnippet } from "./api-snippet";
import type { SnippetCredential } from "./api-snippet";

const env: SnippetCredential = { mode: "env" };

const opts = (overrides: Partial<Parameters<typeof buildApiSnippet>[0]> = {}) => ({
  sid: "session-1",
  target: "session-detail" as const,
  format: "curl" as const,
  credential: env,
  ...overrides,
});

describe("buildApiSnippet — detail", () => {
  it("curl uses absolute URL, GET and the default env variable", () => {
    const s = buildApiSnippet(opts({ baseUrl: "https://api.example.com/root/" }));
    expect(s.split("\n")[0]).toContain("https://api.example.com/root/api/sessions/session-1");
    expect(s).toContain("curl -X GET");
    expect(s).toContain('-H "Authorization: Bearer $WACALLS_API_KEY"');
    expect(s).not.toContain("X-Client-Id");
  });

  it("fetch uses method GET and process.env, never an inlined token", () => {
    const s = buildApiSnippet(opts({ format: "fetch", baseUrl: "https://api.example.com" }));
    expect(s).toContain('await fetch("https://api.example.com/api/sessions/session-1"');
    expect(s).toContain('method: "GET"');
    expect(s).toContain("Authorization: `Bearer ${process.env.WACALLS_API_KEY}`");
    expect(s).not.toContain("Bearer $WACALLS_API_KEY");
  });
});

describe("buildApiSnippet — sid encoding and URL hygiene", () => {
  it("encodes sid special characters", () => {
    const sid = "a/b c?&d#e";
    const expected = encodeURIComponent(sid);
    expect(expected).toBe("a%2Fb%20c%3F%26d%23e");
    for (const format of ["curl", "fetch"] as const) {
      const s = buildApiSnippet(opts({ sid, format, baseUrl: "https://api.example.com" }));
      expect(s).toContain(`/api/sessions/${expected}`);
      expect(s).not.toContain(`/api/sessions/${sid}`);
    }
  });

  it("never puts the credential in the URL", () => {
    for (const format of ["curl", "fetch"] as const) {
      const s = buildApiSnippet(opts({
        format,
        baseUrl: "https://api.example.com",
        credential: { mode: "env", variable: "MY_SECRET_TOKEN" },
      }));
      const firstLine = s.split("\n")[0];
      expect(firstLine).not.toContain("Bearer");
      expect(firstLine).not.toContain("$");
      expect(firstLine).not.toContain("process.env");
      expect(firstLine).not.toMatch(/[?&](token|apiKey|api_key|key)=/i);
      expect(s).toContain("MY_SECRET_TOKEN");
    }
  });
});

describe("buildApiSnippet — start call", () => {
  it("curl posts JSON body and escapes double quotes in phone", () => {
    const s = buildApiSnippet(opts({
      target: "start-call",
      phone: 'a"b',
      baseUrl: "https://api.example.com",
    }));
    expect(s).toContain("curl -X POST");
    expect(s).toContain("/api/sessions/session-1/calls");
    expect(s).toContain('--data \'{"phone":"a\\"b"}\'');
    expect(s).toContain('-H "Authorization: Bearer $WACALLS_API_KEY" \\');
  });

  it("curl escapes single quotes in phone", () => {
    const s = buildApiSnippet(opts({ target: "start-call", phone: "O'Neil" }));
    expect(s).toContain("O'\\''Neil");
  });

  it("fetch posts a JSON.stringify body with correctly escaped phone", () => {
    const s = buildApiSnippet(opts({
      target: "start-call",
      format: "fetch",
      phone: 'a"b\\c\nline',
      baseUrl: "https://api.example.com",
    }));
    expect(s).toContain('method: "POST"');
    expect(s).toContain('body: JSON.stringify({ phone: "a\\"b\\\\c\\nline" })');
    expect(s).not.toContain("body: JSON.stringify({ phone: \"a\"b");
  });

  it("emits an empty phone placeholder when none is given", () => {
    const s = buildApiSnippet(opts({ target: "start-call" }));
    expect(s).toContain('{"phone":""}');
  });
});

describe("buildApiSnippet — client id and custom variable", () => {
  it("adds advisory X-Client-Id only when supplied", () => {
    const curl = buildApiSnippet(opts({ baseUrl: "https://api.example.com", clientId: "c-123" }));
    expect(curl).toContain("-H 'X-Client-Id: c-123'");
    const fetchSnippet = buildApiSnippet(opts({
      format: "fetch",
      baseUrl: "https://api.example.com",
      clientId: 'a"b',
    }));
    expect(fetchSnippet).toContain('"X-Client-Id": "a\\"b"');
  });

  it("shell-quotes the client id in curl", () => {
    const s = buildApiSnippet(opts({ baseUrl: "https://api.example.com", clientId: "O'Neil" }));
    expect(s).toContain("-H 'X-Client-Id: O'\\''Neil'");
  });

  it("uses a custom environment variable name in both formats", () => {
    const credential: SnippetCredential = { mode: "env", variable: "WACALLS_TEST_KEY" };
    expect(buildApiSnippet(opts({ credential }))).toContain("Bearer $WACALLS_TEST_KEY");
    expect(buildApiSnippet(opts({ credential, format: "fetch" })))
      .toContain("${process.env.WACALLS_TEST_KEY}");
  });
});

describe("buildApiSnippet — base resolution at call time", () => {
  beforeEach(() => {
    clearBaseUrl();
    localStorage.clear();
    vi.unstubAllEnvs();
  });
  afterEach(() => {
    clearBaseUrl();
    localStorage.clear();
    vi.unstubAllEnvs();
  });

  it("resolves the configured base when no override is passed", () => {
    persistBaseUrl("/service-endpoint-wacalls");
    const s = buildApiSnippet(opts());
    expect(s).toContain("/service-endpoint-wacalls/api/sessions/session-1");
  });

  it("picks up a panel change on the next call (no caching)", () => {
    persistBaseUrl("/first");
    expect(buildApiSnippet(opts())).toContain("/first/api/sessions/session-1");
    persistBaseUrl("/second");
    expect(buildApiSnippet(opts())).toContain("/second/api/sessions/session-1");
  });

  it("resolves a path override against the current origin", () => {
    const s = buildApiSnippet(opts({ baseUrl: "/svc" }));
    expect(s).toContain(`${window.location.origin}/svc/api/sessions/session-1`);
  });

  it("falls back to the configured base for an invalid override", () => {
    vi.stubEnv("VITE_WACALLS_BASE_URL", "/from-env");
    const s = buildApiSnippet(opts({ baseUrl: "javascript:alert(1)" }));
    expect(s).toContain("/from-env/api/sessions/session-1");
    expect(s).not.toContain("javascript:");
  });
});

describe("buildApiSnippet — error cases", () => {
  it("rejects an empty sid", () => {
    expect(() => buildApiSnippet(opts({ sid: "  " }))).toThrow(/session id is required/);
  });

  it("rejects unsafe env variable names", () => {
    for (const variable of ["1BAD", "BAD-NAME", "A;rm -rf /", "A.B"]) {
      expect(() => buildApiSnippet(opts({ credential: { mode: "env", variable } })))
        .toThrow(/Invalid environment variable name/);
    }
    // An empty/whitespace name falls back to the documented default.
    expect(buildApiSnippet(opts({ credential: { mode: "env", variable: "  " } })))
      .toContain("$WACALLS_API_KEY");
  });

  it("rejects unsupported target, format and credential mode", () => {
    expect(() => buildApiSnippet(opts({ target: "nope" as never }))).toThrow(/Unsupported snippet target/);
    expect(() => buildApiSnippet(opts({ format: "powershell" as never }))).toThrow(/Unsupported snippet format/);
    expect(() => buildApiSnippet(opts({ credential: { mode: "raw" } as never })))
      .toThrow(/Unsupported credential mode/);
  });
});
