import { SdkRequestError, WaCallsClient } from "wacalls-sdk";
import { getClientId } from "@/lib/client-id";
import { getToken, useAuth } from "@/stores/auth";
import { useDevices } from "@/stores/devices";
import { BASE_URL_STORAGE_KEY, resolveBaseUrl, withBase } from "@/lib/base";

/**
 * The app's single WaCallsClient instance — sole owner of SSE, REST call
 * actions, WebRTC/media and the downlink <audio>. Base URL comes from
 * resolveBaseUrl() (in-memory session override (storage failure) →
 * localStorage → VITE_WACALLS_BASE_URL → "") and can be retargeted at runtime
 * from the settings panel. The persisted client id is reused (X-Client-Id +
 * SSE clientId).
 *
 * Auth is NOT read from build-time env: the session token lives in memory in
 * the auth store and is pushed into the SDK for REST `Authorization: Bearer`.
 * The SSE stream never carries the session token: it authenticates with a
 * short-lived single-use ticket fetched per (re)connect, or the HttpOnly
 * cookie when ticket acquisition fails.
 */
export const sdkClient = new WaCallsClient({
  baseUrl: resolveBaseUrl(),
  clientId: getClientId(),
  // Ticket is the ONLY SSE credential: no apiKey is ever appended to the
  // events URL (API keys stay REST-only). On failure the SDK falls back to the
  // HttpOnly cookie with no query credential.
  ticketProvider: async () => {
    const r = await fetch(withBase("/api/auth/sse-ticket"), { method: "POST", credentials: "include" });
    if (!r.ok) throw new Error("sse ticket");
    return (await r.json()).ticket;
  },
});

// Seed with the persisted token, then follow auth changes (login/logout).
sdkClient.setToken(getToken());

useAuth.subscribe((state, prev) => {
  if (state.token === prev.token) return;
  sdkClient.setToken(getToken());
  // A fresh login must reopen the stream even if it was never opened (or was
  // closed by a previous logout); connect() is idempotent.
  if (getToken() !== null) sdkClient.connect();
});

export function reconfigureSdk(baseUrl: string): void {
  sdkClient.setBaseUrl(baseUrl);
}

/**
 * Extracts the machine-readable `code` from an SdkRequestError body
 * ({"error":"...","code":"operator_busy"}). Returns undefined for non-SDK
 * errors or bodies without a code — callers must then fall back to `status`.
 */
export function sdkErrorCode(err: unknown): string | undefined {
  if (!(err instanceof SdkRequestError)) return undefined;
  try {
    const parsed = JSON.parse(err.body) as { code?: unknown };
    return typeof parsed.code === "string" ? parsed.code : undefined;
  } catch {
    return undefined;
  }
}

if (typeof window !== "undefined") {
  window.addEventListener("storage", (e) => {
    if (e.storageArea !== localStorage) return;
    if (e.key !== null && e.key !== BASE_URL_STORAGE_KEY) return;
    reconfigureSdk(resolveBaseUrl());
  });

  // End the active call server-side when the tab is closed/navigated away,
  // instead of waiting for the ICE timeout. disconnect() fires a keepalive
  // DELETE for the owned call before local teardown.
  window.addEventListener("pagehide", (e) => {
    // Skip bfcache transitions: the page may be restored, and disconnect()
    // permanently stops the client. A real unload has persisted === false.
    if (e.persisted) return;
    // No unload-time API distinguishes a reload from a tab close (the
    // Navigation Timing entry describes how THIS document was loaded, not
    // why it is unloading), so the hold-vs-end decision is made from the
    // local leg instead: a call WITH a browser leg is left to the server's
    // grace window — the refreshed page re-attaches via resumeCall and a
    // closed tab simply expires the window. Only legless calls
    // (starting/ringing races, which have no grace path) are ended here
    // with the keepalive DELETE so they cannot orphan.
    if (sdkClient.activeCallId !== null) return;
    sdkClient.disconnect();
  });
  window.addEventListener("pageshow", (e) => {
    // Restored from bfcache: the frozen EventSource may be dead, so force a
    // fresh stream (without tearing down the active call).
    if (e.persisted) sdkClient.reconnectStream();
  });
}

// Keep the SDK's device selection in sync with the devices store: micId applies
// to the next call opened; outId also re-routes the active downlink immediately.
useDevices.subscribe((state, prev) => {
  if (state.micId !== prev.micId) sdkClient.setMicId(state.micId);
  if (state.outId !== prev.outId) sdkClient.setOutId(state.outId);
});
