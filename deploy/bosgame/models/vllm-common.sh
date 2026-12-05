# Opciones comunes de los vLLM (strix-vllm, ROCm). Las incluyen los .env de cada modelo.
# Sin reinicio automático de Docker: lo gestiona llama-swap. Mismas opciones que tenía compose.
VLLM_IMAGE=ghcr.io/asf0/strix-vllm@sha256:f0471c69aa1e305de4a2e0682e14909b8433c3497eb4018675f832625e6cfa72
VLLM_DOCKER_ARGS="--init --user 1000:1000 --group-add 991 --group-add 44 --device /dev/kfd --device /dev/dri
 --security-opt seccomp=unconfined --security-opt no-new-privileges=true --cap-drop ALL
 --shm-size 4g --memory 48g --pids-limit 2048 --log-driver json-file --log-opt max-size=20m --log-opt max-file=3
 -v /home/javmarqui/ai-server/models:/models:ro -v /home/javmarqui/ai-server/cache/runtime:/cache
 -e HF_HUB_OFFLINE=1 -e TRANSFORMERS_OFFLINE=1 -e HF_HUB_DISABLE_TELEMETRY=1 -e DO_NOT_TRACK=1
 -e VLLM_NO_USAGE_STATS=1 -e HF_HOME=/cache/huggingface -e HOME=/cache -e XDG_CACHE_HOME=/cache
 -e MTP=0 -e REPLAYSSM=0 -e STRIX_MIN_AVAIL_GB=12 -e STRIX_MIN_GPU_FREE_GB=8 -e MIOPEN_FIND_MODE=FAST"
AUDIO_DOCKER_ARGS="--init --user 1000:1000 --group-add 991 --group-add 44 --device /dev/dri
 --security-opt no-new-privileges=true --cap-drop ALL --read-only --tmpfs /tmp:size=1g,mode=1777
 --cpus 8 --pids-limit 256 --log-driver json-file --log-opt max-size=20m --log-opt max-file=3"
