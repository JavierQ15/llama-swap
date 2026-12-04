<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { ArrowDown, ArrowUp, KeyRound, Plus, RefreshCw, RotateCcw, Trash2, X } from "@lucide/svelte";
  import {
    bosgameApi,
    loadToken,
    saveToken,
    type ApplyResult,
    type AuthState,
    type ModelRule,
    type Rules,
    type ServerStatus,
  } from "../../lib/bosgame/api";
  import {
    HEALTH_PROBE_LABELS,
    KIND_LABELS,
    STRATEGY_LABELS,
    cloneRules,
    describeHealth,
    describeState,
    formatGiB,
    formatSeconds,
    move,
    newAlias,
    rulesChanged,
    syncFixedOrder,
    validateRules,
    type StateView,
  } from "../../lib/bosgame/rules";

  let token = $state(loadToken());
  let tokenDraft = $state("");
  let auth = $state<AuthState | null>(null);
  let loaded = $state<Rules | null>(null);
  let draft = $state<Rules | null>(null);
  let status = $state<ServerStatus | null>(null);
  let loadError = $state("");
  let statusError = $state("");
  let preview = $state<ApplyResult | null>(null);
  // The draft the preview was computed for; saving needs a current preview.
  let previewFor = $state("");
  let actionError = $state("");
  let notice = $state("");
  let busy = $state(false);
  let confirming = $state(false);
  let timer: ReturnType<typeof setInterval> | undefined;

  let dirty = $derived(loaded && draft ? rulesChanged(loaded, draft) : false);
  let localErrors = $derived(draft ? validateRules(draft) : []);
  let canEdit = $derived(!!auth?.valid && !!auth?.editable);
  let statusById = $derived(new Map((status?.models ?? []).map((m) => [m.id, m])));
  let previewCurrent = $derived(!!preview && !!draft && previewFor === JSON.stringify(draft));
  let modelIds = $derived((draft?.models ?? []).map((m) => m.id));

  async function refreshAuth(): Promise<void> {
    try {
      auth = await bosgameApi.auth(token);
    } catch (e) {
      auth = null;
      loadError = (e as Error).message;
    }
  }

  async function loadRules(): Promise<void> {
    try {
      loaded = await bosgameApi.rules();
      draft = cloneRules(loaded);
      loadError = "";
      preview = null;
    } catch (e) {
      loadError = (e as Error).message;
    }
  }

  async function refreshStatus(): Promise<void> {
    try {
      status = await bosgameApi.status();
      statusError = "";
    } catch (e) {
      statusError = (e as Error).message;
    }
  }

  onMount(() => {
    refreshAuth();
    loadRules();
    refreshStatus();
    timer = setInterval(refreshStatus, 2000);
  });
  onDestroy(() => clearInterval(timer));

  async function applyToken(): Promise<void> {
    token = tokenDraft.trim();
    saveToken(token);
    tokenDraft = "";
    await refreshAuth();
  }

  function forgetToken(): void {
    token = "";
    saveToken("");
    refreshAuth();
  }

  function toneClass(tone: StateView["tone"]): string {
    return {
      ok: "bg-emerald-500",
      busy: "bg-sky-500 animate-pulse",
      warn: "bg-amber-500",
      idle: "bg-muted-foreground/40",
      bad: "bg-red-600",
    }[tone];
  }

  function setFixed(m: ModelRule, fixed: boolean): void {
    if (!draft) return;
    m.fixed = fixed;
    if (fixed) m.ttl = 0;
    else if (m.ttl === 0) m.ttl = 600;
    draft.fixedOrder = syncFixedOrder(draft);
  }

  function num(v: string): number {
    const n = Number(v);
    return Number.isFinite(n) ? Math.trunc(n) : 0;
  }

  async function review(): Promise<void> {
    if (!draft) return;
    busy = true;
    actionError = "";
    notice = "";
    try {
      previewFor = JSON.stringify(draft);
      preview = await bosgameApi.validate(token, draft);
      if (preview.changes.length === 0) notice = "No hay cambios que aplicar.";
    } catch (e) {
      preview = null;
      actionError = (e as Error).message;
    } finally {
      busy = false;
    }
  }

  async function save(): Promise<void> {
    if (!draft) return;
    busy = true;
    actionError = "";
    try {
      const res = await bosgameApi.save(token, draft);
      confirming = false;
      notice = res.changes.length
        ? `Guardado (${res.changes.length} cambios). Copia anterior: ${res.backup}. ${res.reloading ? "Recargando llama-swap: los modelos fijos se cargarán de uno en uno." : ""}`
        : "No había cambios.";
      await loadRules();
    } catch (e) {
      actionError = (e as Error).message;
    } finally {
      busy = false;
    }
  }

  function discard(): void {
    if (loaded) draft = cloneRules(loaded);
    preview = null;
    actionError = "";
  }

  async function modelAction(kind: "reset" | "restart", id: string): Promise<void> {
    actionError = "";
    try {
      await bosgameApi[kind](token, id);
      notice = kind === "restart" ? `Reiniciando ${id}…` : `Salud de ${id} restablecida.`;
      refreshStatus();
    } catch (e) {
      actionError = (e as Error).message;
    }
  }

  const inputClass =
    "h-8 rounded-md border bg-background px-2 text-sm disabled:opacity-50 focus:outline-none focus:ring-2 focus:ring-ring";
</script>

<div class="p-2 space-y-4 max-w-[1400px]">
  <div class="mt-4 flex flex-wrap items-end justify-between gap-3">
    <div>
      <h3 class="text-lg font-semibold">Reglas de carga de modelos</h3>
      <p class="text-muted-foreground text-xs">
        {#if loaded}Fichero <code>{loaded.configPath}</code> · revisión <code>{loaded.revision}</code> · router
          <code>{loaded.router}</code>{/if}
      </p>
    </div>
    <div class="flex items-center gap-2 text-sm">
      <KeyRound class="size-4 text-muted-foreground" />
      {#if !auth}
        <span class="text-muted-foreground">Comprobando acceso…</span>
      {:else if !auth.tokenConfigured}
        <span class="text-amber-600">Solo lectura: el servidor no tiene token de administración</span>
      {:else if auth.valid}
        <span class="text-emerald-600">Token válido: puedes aplicar cambios</span>
        <Button variant="ghost" size="sm" onclick={forgetToken}>Olvidar</Button>
      {:else}
        <input
          type="password"
          class="{inputClass} w-56"
          placeholder="Token de administración"
          autocomplete="off"
          bind:value={tokenDraft}
          onkeydown={(e) => e.key === "Enter" && applyToken()}
        />
        <Button size="sm" onclick={applyToken} disabled={!tokenDraft.trim()}>Usar token</Button>
        {#if token}<span class="text-red-600">Token no válido</span>{/if}
      {/if}
    </div>
  </div>

  {#if loadError}
    <div class="rounded-md border border-red-500/50 bg-red-500/10 p-3 text-sm">{loadError}</div>
  {/if}

  <!-- Live server state -->
  <section class="grid gap-3 md:grid-cols-3">
    <div class="rounded-lg border p-3 space-y-1">
      <h4 class="text-xs font-semibold uppercase text-muted-foreground">Memoria del host</h4>
      {#if status?.host.available}
        <div class="text-sm">
          MemAvailable <strong>{formatGiB(status.host.memAvailableGiB)}</strong> de {formatGiB(status.host.memTotalGiB)}
        </div>
        {#if status.host.hasGTT}
          <div class="text-sm">
            GTT libre <strong>{formatGiB(status.host.gttFreeGiB)}</strong> de {formatGiB(status.host.gttTotalGiB)}
          </div>
          <div class="h-2 rounded bg-muted overflow-hidden">
            <div class="h-full bg-sky-500" style="width: {Math.min(100, (status.host.gttUsedGiB / status.host.gttTotalGiB) * 100)}%"></div>
          </div>
        {/if}
        <div class="text-xs text-muted-foreground">
          Antes de cargar se exige dejar {status.limits.minAvailableAfterLoadGiB} GiB de MemAvailable y {status.limits.gttReserveGiB} GiB
          de GTT{status.limits.memoryCheck ? "" : " (comprobación desactivada)"}.
        </div>
      {:else}
        <div class="text-sm text-muted-foreground">No disponible: {status?.host.error ?? statusError ?? "…"}</div>
      {/if}
    </div>
    <div class="rounded-lg border p-3 space-y-1">
      <h4 class="text-xs font-semibold uppercase text-muted-foreground">Cargas</h4>
      {#if status}
        <div class="text-sm">
          Máximo simultáneas: <strong>{status.loads.maxConcurrent}</strong>
          {#if status.loads.held}<span class="ml-2 text-amber-600">retenidas por recarga</span>{/if}
          {#if status.paused}<span class="ml-2 text-amber-600">inferencia en pausa</span>{/if}
        </div>
        <div class="text-sm">
          Cargando:
          {#each status.loads.active ?? [] as a (a.model)}
            <strong>{a.model}</strong>
            <span class="text-muted-foreground">({formatSeconds((Date.parse(status.time) - Date.parse(a.since)) / 1000)})</span>
          {:else}<span class="text-muted-foreground">nada</span>{/each}
        </div>
        <div class="text-sm">
          En cola: {#if (status.loads.waiting ?? []).length}<strong>{(status.loads.waiting ?? []).join(" → ")}</strong>{:else}<span
              class="text-muted-foreground">vacía</span
            >{/if}
        </div>
      {/if}
    </div>
    <div class="rounded-lg border p-3 space-y-1">
      <h4 class="text-xs font-semibold uppercase text-muted-foreground">Memoria declarada</h4>
      {#if status}
        <div class="text-sm">
          En uso por modelos cargados: <strong>{status.declaredLoadedGiB} GiB</strong>
          {#if status.poolTotal} de {status.poolTotal} GiB del pool{/if}
        </div>
        {#if status.poolTotal}
          <div class="h-2 rounded bg-muted overflow-hidden">
            <div class="h-full bg-violet-500" style="width: {Math.min(100, (status.declaredLoadedGiB / status.poolTotal) * 100)}%"></div>
          </div>
        {/if}
        <div class="text-xs text-muted-foreground">
          Salud: inferencia cada {status.health.intervalSeconds} s; reinicio tras {status.health.failuresBeforeRestart} fallos; máx.
          {status.health.maxRestarts} reinicios en {status.health.restartWindowMinutes} min.
        </div>
      {/if}
    </div>
  </section>

  {#if draft}
    <!-- Models -->
    <section class="rounded-lg border">
      <div class="flex items-center justify-between p-3 border-b">
        <h4 class="text-sm font-semibold">Modelos</h4>
        <span class="text-xs text-muted-foreground"
          >Fijo = se carga al arrancar y nunca caduca · Bajo demanda = se carga al pedirlo y se descarga tras el TTL</span
        >
      </div>
      <div class="overflow-x-auto">
        <table class="w-full text-sm">
          <thead class="text-xs text-muted-foreground">
            <tr class="border-b">
              <th class="p-2 text-left">Modelo</th>
              <th class="p-2 text-left">Estado</th>
              <th class="p-2 text-left">Salud</th>
              <th class="p-2 text-left">Modo</th>
              <th class="p-2 text-left">TTL (s)</th>
              <th class="p-2 text-left">GiB</th>
              <th class="p-2 text-left" title="evict_cost: cuanto más alto, más se evita descargarlo">Desalojo</th>
              <th class="p-2 text-left" title="Prioridad en la cola de peticiones">Prioridad</th>
              <th class="p-2 text-left">Tipo</th>
              <th class="p-2 text-left">Comprobación</th>
            </tr>
          </thead>
          <tbody>
            {#each draft.models as m (m.id)}
              {@const live = statusById.get(m.id)}
              {@const st = live ? describeState(live) : { label: "…", tone: "idle" as const }}
              {@const hv = describeHealth(live?.health.state ?? "")}
              <tr class="border-b last:border-0 align-top">
                <td class="p-2 min-w-40">
                  <div class="flex items-center gap-1">
                    <span class="font-medium whitespace-nowrap">{m.id}</span>
                    <Button variant="ghost" size="icon" class="size-6" title="Reiniciar {m.id}" disabled={!canEdit} onclick={() => modelAction("restart", m.id)}>
                      <RefreshCw class="size-4" />
                    </Button>
                    {#if live?.health.state === "fallido"}
                      <Button variant="ghost" size="icon" class="size-6" title="Restablecer salud" disabled={!canEdit} onclick={() => modelAction("reset", m.id)}>
                        <RotateCcw class="size-4" />
                      </Button>
                    {/if}
                  </div>
                  {#if m.name}<div class="text-xs text-muted-foreground">{m.name}</div>{/if}
                  {#if live?.activeFor?.length}<div class="text-xs text-sky-600">activo en {live.activeFor.join(", ")}</div>{/if}
                </td>
                <td class="p-2 whitespace-nowrap">
                  <span class="inline-flex items-center gap-1.5"><span class="size-2 rounded-full {toneClass(st.tone)}"></span>{st.label}</span>
                  {#if live?.unloadInSeconds !== undefined}
                    <div class="text-xs text-muted-foreground">se descarga en {formatSeconds(live.unloadInSeconds)}</div>
                  {/if}
                </td>
                <td class="p-2 whitespace-nowrap" title={live?.health.lastError ?? ""}>
                  <span class="inline-flex items-center gap-1.5"><span class="size-2 rounded-full {toneClass(hv.tone)}"></span>{hv.label}</span>
                  {#if live?.health.restarts?.length}
                    <div class="text-xs text-muted-foreground">{live.health.restarts.length} reinicios recientes</div>
                  {/if}
                  {#if live?.health.lastError}
                    <div class="text-xs text-red-600 max-w-56 truncate">{live.health.lastError}</div>
                  {/if}
                </td>
                <td class="p-2">
                  <select
                    class="{inputClass} w-32"
                    value={m.fixed ? "fijo" : "demanda"}
                    disabled={!canEdit}
                    onchange={(e) => setFixed(m, (e.currentTarget as HTMLSelectElement).value === "fijo")}
                  >
                    <option value="fijo">Fijo</option>
                    <option value="demanda">Bajo demanda</option>
                  </select>
                </td>
                <td class="p-2">
                  <input
                    type="number"
                    min="0"
                    class="{inputClass} w-20"
                    value={m.ttl}
                    disabled={!canEdit || m.fixed}
                    oninput={(e) => (m.ttl = num((e.currentTarget as HTMLInputElement).value))}
                  />
                  {#if m.fixed && m.ttl > 0}<div class="text-xs text-amber-600">fijo con TTL {m.ttl}</div>{/if}
                  {#if !m.fixed && m.ttl === 0}<div class="text-xs text-muted-foreground">0 = no caduca</div>{/if}
                </td>
                <td class="p-2">
                  <input
                    type="number"
                    min="0"
                    class="{inputClass} w-16"
                    value={m.memoryGiB}
                    disabled={!canEdit}
                    oninput={(e) => (m.memoryGiB = num((e.currentTarget as HTMLInputElement).value))}
                  />
                </td>
                <td class="p-2">
                  <input
                    type="number"
                    min="0"
                    class="{inputClass} w-16"
                    value={m.evictCost}
                    disabled={!canEdit}
                    oninput={(e) => (m.evictCost = num((e.currentTarget as HTMLInputElement).value))}
                  />
                </td>
                <td class="p-2">
                  <input
                    type="number"
                    class="{inputClass} w-16"
                    value={m.priority}
                    disabled={!canEdit}
                    oninput={(e) => (m.priority = num((e.currentTarget as HTMLInputElement).value))}
                  />
                </td>
                <td class="p-2">
                  <select class="{inputClass} w-28" bind:value={m.kind} disabled={!canEdit}>
                    {#each Object.entries(KIND_LABELS) as [value, label] (value)}
                      <option {value}>{label}</option>
                    {/each}
                  </select>
                </td>
                <td class="p-2">
                  <select class="{inputClass} w-40" bind:value={m.health} disabled={!canEdit}>
                    {#each Object.entries(HEALTH_PROBE_LABELS) as [value, label] (value)}
                      <option {value}>{label}</option>
                    {/each}
                  </select>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </section>

    <div class="grid gap-3 lg:grid-cols-3">
      <!-- Fixed load order -->
      <section class="rounded-lg border p-3 space-y-2">
        <h4 class="text-sm font-semibold">Orden de arranque de los fijos</h4>
        <p class="text-xs text-muted-foreground">Se cargan de uno en uno: el siguiente empieza cuando el anterior responde.</p>
        {#each draft.fixedOrder as id, i (id)}
          <div class="flex items-center justify-between rounded border px-2 py-1 text-sm">
            <span>{i + 1}. {id}</span>
            <span>
              <Button variant="ghost" size="icon" disabled={!canEdit || i === 0} onclick={() => draft && (draft.fixedOrder = move(draft.fixedOrder, i, -1))}>
                <ArrowUp class="size-4" />
              </Button>
              <Button
                variant="ghost"
                size="icon"
                disabled={!canEdit || i === draft.fixedOrder.length - 1}
                onclick={() => draft && (draft.fixedOrder = move(draft.fixedOrder, i, 1))}
              >
                <ArrowDown class="size-4" />
              </Button>
            </span>
          </div>
        {:else}
          <p class="text-sm text-muted-foreground">Ningún modelo fijo.</p>
        {/each}
      </section>

      <!-- Active audio -->
      <section class="rounded-lg border p-3 space-y-3">
        <h4 class="text-sm font-semibold">Voz activa</h4>
        {#each [{ key: "tts", label: "TTS (síntesis)" }, { key: "stt", label: "STT (transcripción)" }] as item (item.key)}
          {@const audio = item.key === "tts" ? draft.tts : draft.stt}
          <div class="space-y-1">
            <div class="text-sm">{item.label}</div>
            {#if audio}
              <select class="{inputClass} w-full" bind:value={audio.active} disabled={!canEdit}>
                {#if !audio.active}<option value="">(sin elegir)</option>{/if}
                {#each audio.options as opt (opt)}
                  <option value={opt}>{opt}</option>
                {/each}
              </select>
              <div class="text-xs text-muted-foreground">Los clientes piden el modelo <code>{audio.selector}</code>.</div>
            {:else}
              <div class="text-xs text-muted-foreground">Marca algún modelo con tipo {item.key.toUpperCase()}.</div>
            {/if}
          </div>
        {/each}
      </section>

      <!-- Aliases -->
      <section class="rounded-lg border p-3 space-y-3">
        <div class="flex items-center justify-between">
          <h4 class="text-sm font-semibold">Alias lógicos</h4>
          <Button size="sm" variant="outline" disabled={!canEdit} onclick={() => draft && draft.aliases.push(newAlias(draft.aliases))}>
            <Plus class="size-4" /> Añadir
          </Button>
        </div>
        {#each draft.aliases as a, ai (ai)}
          <div class="rounded border p-2 space-y-2">
            <div class="flex items-center gap-2">
              <input class="{inputClass} flex-1 font-medium" bind:value={a.id} disabled={!canEdit} aria-label="Nombre del alias" />
              <Button variant="ghost" size="icon" title="Borrar alias" disabled={!canEdit} onclick={() => draft && draft.aliases.splice(ai, 1)}>
                <Trash2 class="size-4" />
              </Button>
            </div>
            <select class="{inputClass} w-full" bind:value={a.strategy} disabled={!canEdit}>
              {#each Object.entries(STRATEGY_LABELS) as [value, label] (value)}
                <option {value} disabled={value === "fit" && draft.router !== "capacity"}>{label}</option>
              {/each}
            </select>
            <ol class="space-y-1">
              {#each a.targets as t, ti (t)}
                <li class="flex items-center justify-between rounded bg-muted/50 px-2 text-sm">
                  <span>{ti + 1}. {t}</span>
                  <span>
                    <Button variant="ghost" size="icon" disabled={!canEdit || ti === 0} onclick={() => (a.targets = move(a.targets, ti, -1))}>
                      <ArrowUp class="size-3" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      disabled={!canEdit || ti === a.targets.length - 1}
                      onclick={() => (a.targets = move(a.targets, ti, 1))}
                    >
                      <ArrowDown class="size-3" />
                    </Button>
                    <Button variant="ghost" size="icon" disabled={!canEdit} onclick={() => a.targets.splice(ti, 1)}>
                      <X class="size-3" />
                    </Button>
                  </span>
                </li>
              {/each}
            </ol>
            <div class="flex items-center gap-2">
              <select
                class="{inputClass} flex-1"
                disabled={!canEdit}
                value=""
                onchange={(e) => {
                  const el = e.currentTarget as HTMLSelectElement;
                  if (el.value && !a.targets.includes(el.value)) a.targets.push(el.value);
                  el.value = "";
                }}
              >
                <option value="">Añadir modelo…</option>
                {#each modelIds.filter((id) => !a.targets.includes(id)) as id (id)}
                  <option value={id}>{id}</option>
                {/each}
              </select>
              {#if a.strategy === "fit"}
                <label class="flex items-center gap-1 text-xs whitespace-nowrap">
                  <input type="checkbox" bind:checked={a.noEvict} disabled={!canEdit} /> no desalojar
                </label>
              {/if}
            </div>
          </div>
        {:else}
          <p class="text-sm text-muted-foreground">Sin alias.</p>
        {/each}
      </section>
    </div>

    <!-- Apply -->
    <section class="rounded-lg border p-3 space-y-3">
      {#if localErrors.length}
        <ul class="text-sm text-red-600 list-disc pl-5">
          {#each localErrors as err (err)}<li>{err}</li>{/each}
        </ul>
      {/if}
      {#if actionError}<div class="rounded-md border border-red-500/50 bg-red-500/10 p-2 text-sm">{actionError}</div>{/if}
      {#if notice}<div class="rounded-md border border-emerald-500/50 bg-emerald-500/10 p-2 text-sm">{notice}</div>{/if}
      {#if preview && previewCurrent && preview.changes.length}
        <div class="space-y-1">
          <h4 class="text-sm font-semibold">Cambios que se escribirán en el YAML</h4>
          <table class="text-sm">
            <tbody>
              {#each preview.changes as c (c.path)}
                <tr>
                  <td class="pr-3 font-mono text-xs">{c.path}</td>
                  <td class="pr-3 text-muted-foreground line-through">{c.from}</td>
                  <td>{c.to}</td>
                </tr>
              {/each}
            </tbody>
          </table>
          {#if preview.restarts.length}
            <p class="text-sm text-amber-600">
              Al aplicar se recarga llama-swap y se paran los modelos cargados ({preview.restarts.join(", ")}); los fijos vuelven a cargarse
              de uno en uno.
            </p>
          {/if}
        </div>
      {/if}
      <div class="flex flex-wrap items-center gap-2">
        <Button variant="outline" disabled={!canEdit || !dirty || busy || localErrors.length > 0} onclick={review}>Revisar cambios</Button>
        {#if confirming}
          <span class="text-sm">¿Guardar y recargar?</span>
          <Button disabled={busy} onclick={save}>Sí, aplicar</Button>
          <Button variant="ghost" onclick={() => (confirming = false)}>Cancelar</Button>
        {:else}
          <Button
            disabled={!canEdit || !dirty || busy || localErrors.length > 0 || !previewCurrent || !preview?.ok || !preview.changes.length}
            onclick={() => (confirming = true)}>Guardar y aplicar</Button
          >
        {/if}
        <Button variant="ghost" disabled={!dirty || busy} onclick={discard}>Descartar</Button>
        {#if dirty}<span class="text-xs text-amber-600">Hay cambios sin guardar</span>{/if}
      </div>
    </section>
  {/if}
</div>
