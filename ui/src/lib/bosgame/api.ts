// Client for the fork's /api/bosgame/ endpoints (see internal/bosgame).
import { apiUrl } from "../apiPath";

export interface ModelRule {
  id: string;
  name?: string;
  kind: string;
  fixed: boolean;
  ttl: number;
  memoryGiB: number;
  evictCost: number;
  priority: number;
  health: string;
}

export interface AliasRule {
  id: string;
  name?: string;
  description?: string;
  strategy: string;
  targets: string[];
  noEvict: boolean;
}

export interface ActiveAudio {
  selector: string;
  active: string;
  options: string[];
}

export interface Rules {
  revision: string;
  configPath?: string;
  router: string;
  memoryPool: string;
  poolTotal: number;
  models: ModelRule[];
  fixedOrder: string[];
  aliases: AliasRule[];
  tts?: ActiveAudio;
  stt?: ActiveAudio;
}

export interface Change {
  path: string;
  from: string;
  to: string;
}

export interface ApplyResult {
  ok: boolean;
  changes: Change[];
  revision?: string;
  backup?: string;
  reloading: boolean;
  restarts: string[];
  error?: string;
}

export interface ModelHealth {
  state: string;
  lastCheck?: string;
  lastOK?: string;
  lastError?: string;
  consecutiveFailures: number;
  restarts?: string[];
  restarting: boolean;
}

export interface ModelStatus {
  id: string;
  name?: string;
  kind: string;
  fixed: boolean;
  state: string;
  phase?: string;
  readySince?: string;
  ttl: number;
  unloadInSeconds?: number;
  memoryGiB: number;
  inflight: number;
  health: ModelHealth;
  activeFor?: string[];
}

export interface ServerStatus {
  time: string;
  paused: boolean;
  host: {
    available: boolean;
    error?: string;
    memTotalGiB: number;
    memAvailableGiB: number;
    hasGTT: boolean;
    gttTotalGiB: number;
    gttUsedGiB: number;
    gttFreeGiB: number;
  };
  loads: {
    maxConcurrent: number;
    held: boolean;
    active: { model: string; since: string }[] | null;
    waiting: string[] | null;
  };
  models: ModelStatus[];
  poolTotal: number;
  declaredLoadedGiB: number;
  limits: {
    memoryCheck: boolean;
    minAvailableAfterLoadGiB: number;
    gttReserveGiB: number;
    warmupProbe: boolean;
  };
  health: {
    enabled: boolean;
    intervalSeconds: number;
    failuresBeforeRestart: number;
    maxRestarts: number;
    restartWindowMinutes: number;
  };
}

export interface AuthState {
  tokenConfigured: boolean;
  valid: boolean;
  editable: boolean;
}

const TOKEN_KEY = "bosgame.adminToken";

/** The admin token lives only in this tab's sessionStorage. */
export function loadToken(): string {
  try {
    return sessionStorage.getItem(TOKEN_KEY) ?? "";
  } catch {
    return "";
  }
}

export function saveToken(token: string): void {
  try {
    if (token) sessionStorage.setItem(TOKEN_KEY, token);
    else sessionStorage.removeItem(TOKEN_KEY);
  } catch {
    // storage unavailable: the token is kept in memory by the page
  }
}

export class ApiError extends Error {
  status: number;
  body: unknown;
  constructor(status: number, message: string, body: unknown) {
    super(message);
    this.status = status;
    this.body = body;
  }
}

async function call<T>(method: string, path: string, token?: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {};
  if (token) headers["X-Admin-Token"] = token;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const resp = await fetch(apiUrl(path), {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await resp.text();
  let data: unknown = undefined;
  try {
    data = text ? JSON.parse(text) : undefined;
  } catch {
    data = text;
  }
  if (!resp.ok) {
    let msg = `HTTP ${resp.status}`;
    if (data && typeof data === "object" && "error" in data) msg = String((data as { error: unknown }).error);
    throw new ApiError(resp.status, msg, data);
  }
  return data as T;
}

export const bosgameApi = {
  auth: (token: string) => call<AuthState>("GET", "/api/bosgame/auth", token),
  status: () => call<ServerStatus>("GET", "/api/bosgame/status"),
  rules: () => call<Rules>("GET", "/api/bosgame/rules"),
  validate: (token: string, rules: Rules) => call<ApplyResult>("POST", "/api/bosgame/rules/validate", token, rules),
  save: (token: string, rules: Rules) => call<ApplyResult>("PUT", "/api/bosgame/rules", token, rules),
  reset: (token: string, model: string) =>
    call<{ ok: boolean }>("POST", `/api/bosgame/models/${encodeURIComponent(model)}/reset`, token),
  restart: (token: string, model: string) =>
    call<{ ok: boolean }>("POST", `/api/bosgame/models/${encodeURIComponent(model)}/restart`, token),
};
