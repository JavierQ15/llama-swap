# Plan de migración del servidor de IA a llama-swap (fork bosgame)

Servidor: Bosgame AMD Ryzen AI MAX+ 395, Ubuntu 26.04, `192.168.2.250`,
Docker Compose en `~javmarqui/ai-server`.

> **Aplicado el 5/12/2026 con `v279-bosgame.3`.** Diferencias con el plan inicial: los modelos no publican
> puertos; viven en la red interna `bosgame-models` (172.30.43.0/24, creada fuera de compose) con IP fija y
> alias DNS (`llm-qwen36`, `tts`…), y llama-swap escucha solo en su pasarela `172.30.43.1:8080`, red a la
> que se unen LiteLLM, nginx y Prometheus. `model-run` lee `/etc/ai-server/models/<id>.env|.args` (ver
> `models/` y `config.example.yaml`, que es el del servidor). Sin `apiKeys` en llama-swap: la clave que manda
> LiteLLM pasa tal cual a vLLM (`--api-key`) y las sondas la envían con `bearerEnv`. El servidor usa sudo-rs
> (sin `requiretty`). El detalle de lo instalado está en `~/ai-server/README.md` del servidor.

## 1. Situación de partida y objetivo

Hoy cada modelo es un servicio del compose (vLLM ROCm por modelo, whisper.cpp
Vulkan, Zonos Vulkan), LiteLLM delante (Open WebUI lo usa), Prometheus +
Grafana, y un gestor casero en el host (bosgame-llm-manager + página de
control). Problemas vistos:

| Problema | Qué lo resuelve |
| --- | --- |
| Dos vLLM cargando a la vez saturan la GPU y rompen el TTS Vulkan (timeout de anillo de cómputo) | `bosgame.loads.maxConcurrent: 1`: una carga cada vez, la siguiente solo cuando la anterior responde |
| vLLM tarda minutos en cargar | fijos precargados al arrancar; `warm`/`fit` usan lo ya cargado; timeouts largos en LiteLLM y nginx |
| strix-vllm mata vLLM si MemAvailable < 12 GB | antes de cargar se exige MemAvailable − memoria declarada ≥ 14 GiB y GTT libre suficiente |
| Un modelo «levantado» que no responde | inferencia mínima periódica, reinicio con límite |

Objetivo: llama-swap como único orquestador de modelos. LiteLLM sigue delante
(claves, Open WebUI, logs) pero todos sus modelos locales apuntan a
llama-swap.

```
Open WebUI ─┐
clientes  ──┼─> LiteLLM :4000 ──> llama-swap 127.0.0.1:8080 ──> sudo model-run ──> docker run ai-<modelo>
            │                         ▲                               (vLLM / whisper / Zonos, 127.0.0.1:<PORT>)
navegador ──┴─> nginx (auth) ─────────┘ /ui, /api/bosgame
Prometheus ──> llama-swap /metrics + /api/bosgame/metrics
```

## 2. Versión que se despliega

- Fork: `https://github.com/JavierQ15/llama-swap`, rama `bosgame`.
- Se despliega **un tag**, p. ej. `v279-bosgame.1` (base upstream `v279`).
- Binario construido desde el tag con el Containerfile del repo (no hace falta
  Go ni Node en el servidor):

```bash
git clone https://github.com/JavierQ15/llama-swap && cd llama-swap
git checkout v279-bosgame.1
docker build -f deploy/bosgame/Containerfile --target binary \
  --build-arg LS_VERSION=v279-bosgame.1 -o ./out .
./out/llama-swap -version
```

Se guarda como `/usr/local/bin/llama-swap-v279-bosgame.1` y se enlaza
`/usr/local/bin/llama-swap`; volver atrás es cambiar el enlace y reiniciar.

## 3. Dónde corre llama-swap: opción recomendada y alternativa

**A (recomendada): servicio systemd en el host, sin socket de Docker.**
Usuario `llamaswap` sin grupo `docker`. Solo puede ejecutar con sudo dos
envoltorios de root (`model-run`, `model-stop`) que aceptan un nombre de modelo
dado de alta en `/etc/ai-server/models/<modelo>.env` (también de root) y
construyen el `docker run` con la imagen y argumentos fijados ahí. Así, aunque
alguien consiguiera escribir el `config.yaml` de llama-swap (que la pantalla de
reglas sí puede escribir), no podría lanzar contenedores arbitrarios ni montar
el disco del host. Ventajas extra: lee `/proc/meminfo` y sysfs del host
directamente, y la configuración no depende del compose.

**B: contenedor con el socket de Docker** (imagen `--target runtime`). Más
sencillo, pero el socket equivale a root en el host y cualquiera que edite el
YAML podría lanzar un contenedor privilegiado. Si se elige, montar
`/sys/class/drm` en solo lectura y fijar `procRoot`/`sysRoot`
(`/proc/meminfo` del contenedor muestra la memoria del host salvo que se use
lxcfs).

Ficheros de la opción A en este directorio:

| Fichero | Destino |
| --- | --- |
| `model-run`, `model-stop` | `/usr/local/lib/ai-server/` (root:root 0755) |
| `llama-swap.sudoers` | `/etc/sudoers.d/llama-swap` (0440, `visudo -cf`) |
| `llama-swap.service` | `/etc/systemd/system/` |
| `config.example.yaml` | `/etc/llama-swap/config.yaml` (llamaswap, 0640) tras ajustar |
| — | `/etc/llama-swap/secrets.env` con `LLAMA_SWAP_API_KEY` y `LLAMA_SWAP_ADMIN_TOKEN` |
| — | `/etc/ai-server/models/<modelo>.env` por modelo (root, 0644) |

## 4. Modelos: de servicios del compose a `cmd`/`cmdStop`

Para cada servicio de modelo del `compose.yaml` actual:

1. Copiar imagen (fijada por **digest**), dispositivos (`/dev/kfd`,
   `/dev/dri`), grupos, volúmenes de modelos (solo lectura), variables y
   comando a `/etc/ai-server/models/<modelo>.env` (formato en `model-run`).
   El puerto lo pone llama-swap (`${PORT}`, publicado solo en `127.0.0.1`).
2. Declarar en `config.yaml` su memoria real en `capacities.mem_gib`. Para
   vLLM es `--gpu-memory-utilization × 117 GiB` (vLLM reserva esa fracción
   desde el principio); fijarlo explícito en el `.env` para que la cifra no
   cambie.
3. Elegir fijo o bajo demanda y su TTL; `evict_cost` alto para lo que tarda en
   cargar.
4. Quitar el servicio del compose (o pasarlo a un `profile` desactivado) para
   que Docker no lo arranque por su cuenta.

Reparto inicial propuesto (pool `mem_gib: 104`, ajustar con medidas reales):

| Modelo | Tipo | Modo | Memoria | evict_cost |
| --- | --- | --- | --- | --- |
| whisper (whisper.cpp Vulkan) | STT | fijo | 4 | 100 |
| zonos (Vulkan, voz clonada) | TTS | fijo | 8 | 100 |
| qwen36-35b-a3b (vLLM) | LLM | fijo | 40 | 50 |
| qwen38-27b (vLLM) | LLM | bajo demanda, TTL 30 min | 46 | 20 |
| flint, sage, qwen38-flash-next | LLM | bajo demanda | medir | 10–20 |

Con 4 + 8 + 40 fijos quedan 52 GiB para un modelo bajo demanda a la vez. Los
fijos se cargan primero los de voz (pequeños, Vulkan) y después el LLM, para
que la carga pesada de ROCm nunca coincida con el arranque de Zonos.

Comprobar a mano antes de activar el servicio:

```bash
sudo -u llamaswap sudo -n /usr/local/lib/ai-server/model-run whisper 18199 &
curl -s 127.0.0.1:18199/health
sudo -u llamaswap sudo -n /usr/local/lib/ai-server/model-stop whisper
/usr/local/bin/llama-swap -config /etc/llama-swap/config.yaml -validate
```

## 5. LiteLLM

Cada modelo local de LiteLLM pasa a apuntar a llama-swap con el **nombre
lógico** (alias/selector o ID de modelo). Una carga en frío de vLLM puede
tardar minutos y la petición espera en llama-swap, así que los timeouts deben
cubrirla y LiteLLM **no** debe reintentar (cada reintento sería otra petición
en cola):

```yaml
model_list:
  - model_name: local-exclusivo
    litellm_params:
      model: openai/local-exclusivo
      api_base: http://127.0.0.1:8080/v1
      api_key: os.environ/LLAMA_SWAP_API_KEY
      timeout: 1200          # carga en frío + respuesta
      stream_timeout: 1200
      max_retries: 0
  - model_name: local-exclusivo-rapido
    litellm_params:
      model: openai/local-exclusivo-rapido
      api_base: http://127.0.0.1:8080/v1
      api_key: os.environ/LLAMA_SWAP_API_KEY
      timeout: 120           # fit + no_evict: o hay sitio ya, o 429 rápido
      max_retries: 0
  - model_name: tts
    litellm_params:
      model: openai/tts-activo
      api_base: http://127.0.0.1:8080/v1
      api_key: os.environ/LLAMA_SWAP_API_KEY
    model_info: {mode: audio_speech}
  - model_name: stt
    litellm_params:
      model: openai/stt-activo
      api_base: http://127.0.0.1:8080/v1
      api_key: os.environ/LLAMA_SWAP_API_KEY
    model_info: {mode: audio_transcription}

litellm_settings:
  num_retries: 0
  request_timeout: 1200
general_settings:
  background_health_checks: false   # sus health checks cargarían modelos
```

Si LiteLLM corre en el compose (red bridge), `127.0.0.1` no es el host: usar
`host.docker.internal` (con `extra_hosts: ["host.docker.internal:host-gateway"]`)
y que llama-swap escuche además en la IP del bridge, o poner LiteLLM con
`network_mode: host`. Open WebUI no cambia: sigue hablando con LiteLLM.

## 6. nginx (UI y API de gestión)

nginx autentica al usuario y **sustituye** la cabecera `Authorization` por la
clave de llama-swap, para que no choquen las dos autenticaciones básicas. El
token de administración viaja aparte en `X-Admin-Token`, que el navegador solo
envía desde la propia pantalla de reglas.

```nginx
location /llama-swap/ {
    auth_basic           "IA local";
    auth_basic_user_file /etc/nginx/htpasswd-ia;
    proxy_pass           http://127.0.0.1:8080/;
    proxy_set_header     Authorization "Bearer <LLAMA_SWAP_API_KEY>";
    proxy_set_header     Host $host;
    proxy_http_version   1.1;
    proxy_set_header     Upgrade $http_upgrade;
    proxy_set_header     Connection "upgrade";
    proxy_buffering      off;          # eventos SSE de la UI
    proxy_read_timeout   1800s;        # cargas en frío
    client_max_body_size 250m;
}
```

La UI funciona bajo un subpath (`/llama-swap/ui/`). La API de inferencia
(`/v1/*`) puede quedar fuera de nginx: solo la usan LiteLLM y la red local.

## 7. Prometheus y Grafana

```yaml
scrape_configs:
  - job_name: llama-swap
    metrics_path: /metrics
    authorization: {credentials_file: /etc/prometheus/llama-swap.key}
    static_configs: [{targets: ["host.docker.internal:8080"]}]
  - job_name: llama-swap-bosgame
    metrics_path: /api/bosgame/metrics
    authorization: {credentials_file: /etc/prometheus/llama-swap.key}
    static_configs: [{targets: ["host.docker.internal:8080"]}]
```

Alertas sugeridas:

```yaml
- alert: ModeloFallido
  expr: bosgame_model_failed == 1
  for: 1m
- alert: ModeloNoResponde
  expr: bosgame_model_ready == 1 and bosgame_model_healthy == 0
  for: 5m
- alert: MemoriaDisponibleBaja
  expr: bosgame_host_mem_available_bytes < 14 * 1024^3
  for: 2m
- alert: CargasAtascadas
  expr: bosgame_loads_waiting > 0 and bosgame_loads_active == 1
  for: 20m
```

El repo incluye paneles de upstream en `docs/grafana/` como punto de partida.

## 8. Qué se retira

- `bosgame-llm-manager` (servicio del host) y su unidad systemd: `systemctl
  disable --now`, guardar su configuración en el repo de ai-server y borrar el
  binario tras dos semanas sin incidencias.
- La página de control casera: la sustituye `/llama-swap/ui/#/reglas` (estado,
  reglas, reinicios) y el resto de la UI de llama-swap (logs, actividad,
  rendimiento).
- Los servicios de modelos del compose (vLLM, whisper, Zonos) pasan a
  `/etc/ai-server/models/*.env`; las imágenes se conservan.
- Las entradas de LiteLLM que apuntaban directamente a los puertos de cada
  vLLM.

Se mantienen: LiteLLM, Open WebUI, Prometheus, Grafana, nginx.

## 9. Pasos y vuelta atrás

1. Construir el binario del tag y copiarlo (no toca nada en marcha).
2. Crear usuario, envoltorios, sudoers, `.env` de modelos y `config.yaml`;
   `llama-swap -validate`; probar `model-run`/`model-stop` a mano con un modelo
   de voz.
3. Ventana de corte: parar el gestor casero y los servicios de modelos del
   compose.
4. `systemctl enable --now llama-swap`; seguir `journalctl -u llama-swap -f`
   hasta ver «listo y respondiendo» de cada fijo, de uno en uno.
5. Cambiar LiteLLM a llama-swap y reiniciarlo; probar desde Open WebUI un chat,
   una transcripción y una síntesis.
6. Activar nginx y el scrape de Prometheus; comprobar la pantalla de reglas
   (cambiar el TTL de un modelo bajo demanda y guardar).

Vuelta atrás: `systemctl disable --now llama-swap` (para los contenedores
`ai-*` vía `model-stop`), restaurar el `compose.yaml` y la configuración de
LiteLLM anteriores y volver a arrancar el gestor casero. Copias de cada cambio
hecho desde la pantalla: `/etc/llama-swap/config.yaml.bak-*`.

## 10. Puntos a vigilar

- Guardar reglas recarga llama-swap y **para los modelos cargados**; los fijos
  vuelven a cargarse uno a uno (minutos con vLLM). Hacer cambios fuera de horas
  de uso. La pantalla avisa de qué se reiniciará.
- Medir la memoria real de cada modelo (GTT usado antes/después) y ajustar
  `capacities.mem_gib`; si se declara de menos, la comprobación de
  MemAvailable/GTT sigue protegiendo, pero el planificador de capacidad deja de
  acertar.
- `healthCheckTimeout: 1200` es el máximo hasta que `/health` responde; si un
  vLLM tarda más (primera compilación), subirlo.
- Al recargar o parar el servicio, llama-swap da 30 s a cada modelo (límite
  fijo de upstream) y `model-stop` usa `docker stop -t 25`. Si un contenedor
  tarda más, el siguiente `model-run` lo elimina con `docker rm -f` (libera el
  nombre y el puerto) y la comprobación de memoria espera a que la GTT quede
  libre antes de cargar.
- Si una comprobación de salud está mal configurada (voz, ruta o nombre de
  modelo que el upstream rechaza con 4xx), la carga no espera los
  `warmupTimeoutSeconds`: se da por mal configurada al primer 4xx, se libera el
  turno y el modelo aparece «fallando» en la pantalla. Revisar los `AJUSTAR`
  antes del corte.
- La comprobación de salud del TTS genera audio cada minuto: si pesa, subir
  `intervalSeconds` o usar `healthcheck.type: http` para Zonos.
