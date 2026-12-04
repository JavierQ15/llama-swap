// Pure helpers for the Reglas page, kept out of the component for testing.
import type { AliasRule, ModelStatus, Rules } from "./api";

export const KIND_LABELS: Record<string, string> = {
  llm: "LLM",
  tts: "TTS",
  stt: "STT",
  embedding: "Embeddings",
  other: "Otro",
};

export const HEALTH_PROBE_LABELS: Record<string, string> = {
  chat: "Chat (1 token)",
  completion: "Completion (1 token)",
  embedding: "Embedding",
  tts: "Síntesis corta",
  stt: "Transcribir silencio",
  http: "GET a ruta",
  none: "Sin comprobación",
};

export const STRATEGY_LABELS: Record<string, string> = {
  warm: "warm: el primero ya cargado",
  fit: "fit: el que cabe sin desalojar",
  pin: "pin: siempre el primero",
  spillover: "spillover: repartir carga",
};

/** Deep copy so edits never touch the loaded rules. */
export function cloneRules(r: Rules): Rules {
  return JSON.parse(JSON.stringify(r)) as Rules;
}

/** True when the edited rules differ from the loaded ones. */
export function rulesChanged(a: Rules, b: Rules): boolean {
  const strip = (r: Rules) => ({ ...r, revision: "", configPath: "" });
  return JSON.stringify(strip(a)) !== JSON.stringify(strip(b));
}

/** Seconds as "1 h 05 min", "4 min 07 s" or "12 s". */
export function formatSeconds(total: number): string {
  if (!Number.isFinite(total) || total < 0) return "";
  const s = Math.floor(total);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  if (h > 0) return `${h} h ${String(m).padStart(2, "0")} min`;
  if (m > 0) return `${m} min ${String(sec).padStart(2, "0")} s`;
  return `${sec} s`;
}

export function formatGiB(v: number): string {
  return `${v.toFixed(1)} GiB`;
}

export interface StateView {
  label: string;
  tone: "ok" | "busy" | "warn" | "idle" | "bad";
}

/** Live state of a model in words, admission phase first. */
export function describeState(m: ModelStatus): StateView {
  switch (m.phase) {
    case "en_cola":
      return { label: "En cola de carga", tone: "warn" };
    case "esperando_memoria":
      return { label: "Esperando memoria", tone: "warn" };
    case "cargando":
      return { label: "Cargando", tone: "busy" };
    case "comprobando":
      return { label: "Comprobando inferencia", tone: "busy" };
  }
  switch (m.state) {
    case "ready":
      return { label: m.inflight > 0 ? `Cargado (${m.inflight} en curso)` : "Cargado", tone: "ok" };
    case "starting":
      return { label: "Cargando", tone: "busy" };
    case "stopping":
      return { label: "Parando", tone: "warn" };
    case "shutdown":
      return { label: "Apagado", tone: "bad" };
    default:
      return { label: "Parado", tone: "idle" };
  }
}

export function describeHealth(state: string): StateView {
  switch (state) {
    case "ok":
      return { label: "Responde", tone: "ok" };
    case "fallando":
      return { label: "Fallando", tone: "warn" };
    case "fallido":
      return { label: "Fallido", tone: "bad" };
    case "desactivada":
      return { label: "Desactivada", tone: "idle" };
    default:
      return { label: "Sin comprobar", tone: "idle" };
  }
}

/** Problems the server would reject, shown before saving. */
export function validateRules(r: Rules): string[] {
  const errors: string[] = [];
  const models = new Set(r.models.map((m) => m.id));
  for (const m of r.models) {
    if (m.ttl < 0 || m.memoryGiB < 0 || m.evictCost < 0) errors.push(`${m.id}: valores negativos`);
    if (!Number.isInteger(m.ttl) || !Number.isInteger(m.memoryGiB) || !Number.isInteger(m.evictCost) || !Number.isInteger(m.priority)) {
      errors.push(`${m.id}: usa números enteros`);
    }
  }
  if (r.poolTotal > 0) {
    const fixed = r.models.filter((m) => m.fixed).reduce((sum, m) => sum + m.memoryGiB, 0);
    if (fixed > r.poolTotal) {
      errors.push(`Los modelos fijos declaran ${fixed} GiB y el pool ${r.memoryPool} tiene ${r.poolTotal}`);
    }
  }
  const ids = new Set<string>();
  for (const a of r.aliases) {
    const id = a.id.trim();
    if (!id) errors.push("Hay un alias sin nombre");
    else if (ids.has(id)) errors.push(`Alias repetido: ${id}`);
    else if (models.has(id)) errors.push(`El alias ${id} se llama como un modelo`);
    ids.add(id);
    if (a.targets.length === 0) errors.push(`El alias ${id || "(sin nombre)"} no tiene modelos`);
    if (a.strategy === "fit" && r.router !== "capacity") errors.push(`El alias ${id}: fit necesita el router capacity`);
    for (const t of a.targets) if (!models.has(t)) errors.push(`El alias ${id} apunta a ${t}, que no existe`);
  }
  return errors;
}

/** Moves item i of list by delta, returning a new list. */
export function move<T>(list: T[], i: number, delta: number): T[] {
  const j = i + delta;
  if (i < 0 || i >= list.length || j < 0 || j >= list.length) return list;
  const out = list.slice();
  [out[i], out[j]] = [out[j], out[i]];
  return out;
}

/** Keeps fixedOrder in sync with the fixed flags. */
export function syncFixedOrder(r: Rules): string[] {
  const fixed = new Set(r.models.filter((m) => m.fixed).map((m) => m.id));
  const order = r.fixedOrder.filter((id) => fixed.has(id));
  for (const m of r.models) if (m.fixed && !order.includes(m.id)) order.push(m.id);
  return order;
}

export function newAlias(existing: AliasRule[]): AliasRule {
  let n = existing.length + 1;
  let id = `local-${n}`;
  const taken = new Set(existing.map((a) => a.id));
  while (taken.has(id)) id = `local-${++n}`;
  return { id, strategy: "warm", targets: [], noEvict: false };
}
