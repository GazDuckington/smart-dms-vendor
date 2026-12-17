#!/bin/sh
# AI gateway Ollama bootstrap (VENDOR side — lives in this repo).
#
# Starts `ollama serve`, then pulls every LOCAL (ollama-provider) model
# referenced in this repo's config.yaml — the single vendor-owned source of
# model definitions. Cloud/openai-provider models are intentionally NOT pulled:
# those IDs live on external APIs, not Ollama's registry.
#
# Editing config.yaml is enough to make a new local model available: the next
# container start pulls it automatically. After editing config.yaml run:
#     make model-sync
set -e

GATEWAY_CONFIG="${GATEWAY_CONFIG:-/app/gateway-config.yaml}"

echo "== starting ollama serve =="
ollama serve &
SERVER_PID=$!

# Wait for the server to accept requests (cap the wait so we never hang).
for i in $(seq 1 30); do
	if ollama list >/dev/null 2>&1; then
		break
	fi
	sleep 1
done

MODELS=""
if [ -f "$GATEWAY_CONFIG" ]; then
	# Collect every model whose provider is "ollama".
	MODELS=$(awk -f /app/list-ollama-models.awk "$GATEWAY_CONFIG" | sort -u)
fi

# Fall back to the historical defaults if the gateway config is missing or has
# no ollama-provider models (so the stack still boots for a fresh checkout).
if [ -z "$MODELS" ]; then
	MODELS="qwen3:4b-instruct nomic-embed-text:latest qwen3-vl:2b-instruct"
fi

for m in $MODELS; do
	echo "== pulling $m =="
	ollama pull "$m" || true
done

wait "$SERVER_PID"