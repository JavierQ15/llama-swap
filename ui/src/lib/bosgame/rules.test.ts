import { describe, expect, it } from "vitest";
import type { ModelStatus, Rules } from "./api";
import {
  cloneRules,
  describeHealth,
  describeState,
  formatSeconds,
  move,
  newAlias,
  rulesChanged,
  syncFixedOrder,
  validateRules,
} from "./rules";

function sample(): Rules {
  return {
    revision: "abc",
    router: "capacity",
    memoryPool: "mem_gib",
    poolTotal: 100,
    fixedOrder: ["qwen36"],
    models: [
      { id: "qwen36", kind: "llm", fixed: true, ttl: 0, memoryGiB: 40, evictCost: 10, priority: 0, health: "chat" },
      { id: "qwen38", kind: "llm", fixed: false, ttl: 600, memoryGiB: 30, evictCost: 1, priority: 0, health: "chat" },
    ],
    aliases: [{ id: "local-exclusivo", strategy: "warm", targets: ["qwen36", "qwen38"], noEvict: false }],
  };
}

describe("bosgame rules helpers", () => {
  it("detects edits but ignores the revision", () => {
    const a = sample();
    const b = cloneRules(a);
    b.revision = "zzz";
    expect(rulesChanged(a, b)).toBe(false);
    b.models[1].ttl = 300;
    expect(rulesChanged(a, b)).toBe(true);
    expect(a.models[1].ttl).toBe(600);
  });

  it("formats seconds in Spanish units", () => {
    expect(formatSeconds(12)).toBe("12 s");
    expect(formatSeconds(247)).toBe("4 min 07 s");
    expect(formatSeconds(3900)).toBe("1 h 05 min");
    expect(formatSeconds(-1)).toBe("");
  });

  it("describes load phases before process states", () => {
    const base = { id: "a", kind: "llm", fixed: false, ttl: 0, memoryGiB: 0, inflight: 0, health: { state: "ok", consecutiveFailures: 0, restarting: false } };
    expect(describeState({ ...base, state: "stopped", phase: "en_cola" } as ModelStatus).label).toBe("En cola de carga");
    expect(describeState({ ...base, state: "ready" } as ModelStatus).tone).toBe("ok");
    expect(describeState({ ...base, state: "ready", inflight: 2 } as ModelStatus).label).toContain("2 en curso");
    expect(describeState({ ...base, state: "stopped" } as ModelStatus).label).toBe("Parado");
    expect(describeHealth("fallido").tone).toBe("bad");
  });

  it("validates like the server", () => {
    const r = sample();
    expect(validateRules(r)).toEqual([]);
    r.models[1].fixed = true;
    r.models[1].memoryGiB = 70;
    r.aliases.push({ id: "qwen38", strategy: "fit", targets: [], noEvict: false });
    r.aliases.push({ id: "x", strategy: "warm", targets: ["nada"], noEvict: false });
    const errors = validateRules(r).join("\n");
    expect(errors).toContain("fijos declaran 110 GiB");
    expect(errors).toContain("se llama como un modelo");
    expect(errors).toContain("no tiene modelos");
    expect(errors).toContain("nada, que no existe");
    r.router = "group";
    expect(validateRules(r).join("\n")).toContain("fit necesita");
  });

  it("keeps the fixed order in sync", () => {
    const r = sample();
    r.models[1].fixed = true;
    expect(syncFixedOrder(r)).toEqual(["qwen36", "qwen38"]);
    r.models[0].fixed = false;
    expect(syncFixedOrder(r)).toEqual(["qwen38"]);
  });

  it("moves items and names new aliases", () => {
    expect(move(["a", "b", "c"], 0, 1)).toEqual(["b", "a", "c"]);
    expect(move(["a", "b"], 0, -1)).toEqual(["a", "b"]);
    expect(newAlias([{ id: "local-1", strategy: "warm", targets: [], noEvict: false }]).id).toBe("local-2");
  });
});
