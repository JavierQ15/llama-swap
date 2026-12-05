# Fork bosgame de llama-swap

Fork de [mostlygeek/llama-swap](https://github.com/mostlygeek/llama-swap) para
el servidor de IA local Bosgame AMD Ryzen AI MAX+ 395 (APU Strix Halo, memoria
unificada con ~117 GiB de GTT). Añade cuatro cosas a llama-swap sin cambiar su
comportamiento cuando no se usan:

1. **Pantalla «Reglas»** en la UI (`/ui/#/reglas`), en castellano.
2. **Cargas escalonadas y seguras**: nunca dos modelos cargando a la vez,
   comprobación de memoria real del host antes de cada carga.
3. **Salud real**: inferencia mínima periódica por modelo (LLM, TTS y STT) y
   reinicio automático con límite.
4. **API de gestión** protegida con un token de administración.

El plan para llevarlo al servidor está en
[`deploy/bosgame/MIGRACION.md`](../../deploy/bosgame/MIGRACION.md).

## Ramas, versiones y cómo sincronizar con upstream

- `main` del fork = `main` de upstream, sin cambios nuestros. Solo avanza por
  fast-forward.
- `bosgame` = upstream + nuestros commits. Es la rama que se despliega.
- Versión base: tag upstream `v279` (marcado también como `base-v279`).
- Versiones del fork: tags `v<upstream>-bosgame.<n>`, p. ej. `v279-bosgame.1`.
  El servidor siempre se despliega desde un tag, nunca desde una rama.

Sincronizar con una versión nueva de upstream:

```bash
git fetch upstream --tags
git checkout main && git merge --ff-only upstream/main && git push origin main
git checkout bosgame
git rebase v280            # o la versión estable que toque
go test ./internal/... && (cd ui && npm ci && npm run check && npm run build)
git push --force-with-lease origin bosgame
git tag v280-bosgame.1 && git push origin v280-bosgame.1
```

Para que el rebase sea casi siempre limpio, el código del fork vive en ficheros
propios y los ficheros de upstream solo tienen cambios de una línea:

| Fichero de upstream | Cambio |
| --- | --- |
| `internal/router/{group,matrix,capacity}.go` | `processes[id] = decorate(...)` (1 línea cada uno) |
| `llama-swap.go` | crear el gestor, retener cargas durante la recarga, enrutar `/api/bosgame/` (~25 líneas) |
| `ui/src/App.svelte` | ruta `/reglas` y su título (2 líneas) |
| `ui/src/components/AppSidebar.svelte` | entrada «Reglas» en el pie del menú |
| `internal/router/loading.go` | 3 ganchos para el texto de carga (`router.SetLoadingText`) |

Ficheros propios: `internal/router/decorate.go`, `internal/server/bosgame.go`,
`bosgame_main.go`, `internal/bosgame/`, `ui/src/lib/bosgame/`,
`ui/src/routes/bosgame/`, `docs/bosgame/`, `deploy/bosgame/`. Si un rebase
choca, casi siempre será en `llama-swap.go`; el resto se resuelve solo.

## Configuración: sección `bosgame:`

Va en el mismo `config.yaml`. Upstream ignora claves raíz desconocidas, así que
el fichero sigue cargando en llama-swap original. No admite macros
`${env.*}` dentro de `bosgame:`.

```yaml
bosgame:
  loads:
    maxConcurrent: 1             # cargas simultáneas (1 = serializar todas)
    warmupProbe: true            # mantener el turno hasta que responda una inferencia
    warmupTimeoutSeconds: 300
    memory:
      enabled: true
      pool: mem_gib              # pool de capacities con la memoria declarada (GiB)
      minAvailableAfterLoadGiB: 14   # MemAvailable mínimo tras restar lo declarado
      gttReserveGiB: 2               # GTT libre mínimo tras restar lo declarado
      waitSeconds: 90            # espera a que se libere memoria antes de rechazar
      procRoot: /proc            # para contenedores o pruebas
      sysRoot: /sys
  health:
    enabled: true
    intervalSeconds: 60
    timeoutSeconds: 60
    failuresBeforeRestart: 2
    maxRestarts: 3               # por modelo, dentro de la ventana
    restartWindowMinutes: 60
    keepFixedLoaded: true        # volver a cargar fijos que aparezcan parados
  selectors:
    tts: tts-activo              # selector pin que elige el TTS activo
    stt: stt-activo
  backups: 10                    # copias config.yaml.bak-* que se conservan
  models:
    zonos:
      kind: tts                  # llm | tts | stt | embedding | other
      healthcheck:
        type: tts                # chat | completion | embedding | tts | stt | http | none
        voice: javier
        # path: /ruta            # obligatorio con type http
        # model: nombre          # por defecto useModelName o el ID
        # expectStatus: 200
        # bearerEnv: VLLM_API_KEY   # variable del entorno de llama-swap enviada como Bearer (vLLM --api-key)
```

## Qué guarda cada regla de la pantalla

| Pantalla | Clave en el YAML |
| --- | --- |
| Fijo | modelo en `hooks.on_startup.preload` (en el orden de arranque) y `ttl: 0` al marcarlo |
| Bajo demanda / TTL | `models.<id>.ttl` |
| Memoria (GiB) | `models.<id>.capacities.<pool>` |
| Desalojo | `models.<id>.evict_cost` |
| Prioridad | `routing.scheduler.settings.fifo.priority.<id>` |
| Tipo, comprobación | `bosgame.models.<id>.kind`, `.healthcheck.type` |
| Alias lógicos | `selectors.<alias>` (`strategy`, `targets`, `settings.no_evict`) |
| TTS/STT activo | primer elemento de `selectors.tts-activo.targets` / `stt-activo` |

El YAML se edita como árbol: solo se escriben los valores que cambian y se
conservan comentarios, macros, anclas y claves que la pantalla no gestiona.
Antes de guardar se valida con `config-schema.json`, con el cargador real de
llama-swap y con la sección `bosgame:`. Se guarda de forma atómica (temporal +
rename; si el fichero está montado suelto en un contenedor, se reescribe en el
sitio) dejando `config.yaml.bak-<fecha>`, y después se recarga llama-swap
(si se arranca con `-watch-config`, la recarga la hace el vigilante).

## Cómo funcionan las cargas

Cada proceso de modelo que crea un router pasa por un decorador
(`router.SetProcessDecorator`). Cuando hay que arrancar un modelo:

1. espera turno en una cola FIFO (`maxConcurrent` cargas a la vez);
2. con los modelos desalojados ya parados, lee `MemAvailable` de
   `/proc/meminfo` y `mem_info_gtt_{total,used}` de
   `/sys/class/drm/card*/device/` y exige que, restando la memoria declarada,
   queden los márgenes configurados; si no, espera hasta `waitSeconds` y rechaza;
3. arranca el modelo y espera a su `checkEndpoint`;
4. con `warmupProbe`, hace una inferencia mínima y no libera el turno hasta que
   responde (o vence `warmupTimeoutSeconds`). Errores de red, timeouts y 5xx se
   reintentan; un 4xx (voz, ruta o modelo mal configurados) libera el turno al
   momento y deja el modelo «fallando».

Las peticiones a modelos ya cargados no pasan por la cola. Con `sendLoadingState: true`, el cliente de chat
recibe mientras tanto (como razonamiento) un aviso en castellano y la fase real: «en cola: antes termina de
cargarse X», «liberando sitio», «esperando memoria», «cargando», «comprobando que responde».
 La precarga de
`hooks.on_startup.preload` va en orden y cada fijo espera al anterior.

Durante una recarga de configuración se retienen las cargas nuevas hasta que el
servidor anterior ha parado sus modelos, para que la precarga del nuevo no se
solape con ellos.

## Salud y reinicios

Cada `intervalSeconds` se hace una inferencia mínima directa al upstream (no
pasa por llama-swap, así que no reinicia el TTL): chat con `max_tokens: 1`,
síntesis de «Hola.» en WAV, transcripción de 1 s de silencio, embedding de
«ok» o un GET. Tras `failuresBeforeRestart` fallos seguidos el modelo se para
y, si es fijo, se vuelve a cargar (pasando por la cola). Un fijo que llama-swap ha descargado para hacer
sitio a otro más grande no se recarga mientras eso exija descargar algo, y su vuelta no gasta reinicios; solo
cuentan las paradas que no pidió llama-swap (caídas). Si supera
`maxRestarts` en `restartWindowMinutes` queda **fallido**: descargado y sin más
intentos hasta pulsar «Restablecer salud» o reiniciarlo a mano.

## API

| Método y ruta | Uso | Token |
| --- | --- | --- |
| `GET /api/bosgame/status` | estado en vivo (memoria, cola, modelos, salud) | no |
| `GET /api/bosgame/metrics` | métricas Prometheus del fork | no |
| `GET /api/bosgame/rules` | reglas actuales y revisión del fichero | no |
| `GET /api/bosgame/auth` | si hay token configurado y si el enviado vale | no |
| `POST /api/bosgame/rules/validate` | qué cambiaría en el YAML y qué se reiniciaría | sí |
| `PUT /api/bosgame/rules` | guardar y recargar (409 si el fichero cambió) | sí |
| `POST /api/bosgame/models/{id}/restart` | reiniciar un modelo | sí |
| `POST /api/bosgame/models/{id}/reset` | limpiar el estado «fallido» | sí |

Todas pasan además por `apiKeys` de llama-swap si está configurado. El token va
en la cabecera `X-Admin-Token` (nunca en cookie) y se define con
`LLAMA_SWAP_ADMIN_TOKEN` o `LLAMA_SWAP_ADMIN_TOKEN_FILE` (el fichero se relee en cada comprobación, así que
renovarlo no exige reiniciar); sin él, la pantalla es de solo lectura. Se rechazan peticiones de navegador entre sitios.

Métricas: `bosgame_host_mem_available_bytes`, `bosgame_host_gtt_free_bytes`,
`bosgame_host_gtt_total_bytes`, `bosgame_loads_active`, `bosgame_loads_waiting`,
`bosgame_declared_loaded_gib`, y por modelo `bosgame_model_ready`,
`bosgame_model_healthy`, `bosgame_model_failed`,
`bosgame_model_consecutive_failures`, `bosgame_model_restarts_window`.

## Limitaciones conocidas

- **Aplicar reglas recarga llama-swap y eso para todos los modelos cargados**
  (comportamiento de upstream: la recarga construye un servidor nuevo). Los
  fijos vuelven a cargarse de uno en uno. La pantalla avisa antes de guardar de
  qué modelos se reiniciarán. Conservar procesos entre recargas exigiría
  cambiar `internal/process` de upstream; queda como mejora futura.
- El router `capacity` no tiene un «nunca desalojar» absoluto: un fijo con
  `evict_cost` alto solo se desaloja si no hay otra forma de servir la
  petición; si ocurre, la salud lo vuelve a cargar. Para garantizarlo, declarar
  memorias que sumen menos que el pool.
- La pantalla edita solo el fichero de `-config`; los modelos definidos en
  `-config-dir` se ven pero no se pueden cambiar desde ella.
- Fuera de Linux no hay `/proc/meminfo`: la comprobación de memoria se omite
  con un aviso en el log y solo cuentan las capacidades declaradas.
