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
#     make rebuild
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
	MODELS=$(awk '
		/^[a-z_]+:/ { section = $1; sub(/:.*/, "", section); next }
		section == "models" && /^[[:space:]]*-[[:space:]]*id:/ {
			id = $0
			sub(/^[^:]*:[[:space:]]*/, "", id)
			gsub(/"/, "", id)
			sub(/[[:space:]]*#.*/, "", id)
			gsub(/[[:space:]]+$/, "", id)
			next
		}
		section == "models" && /^[[:space:]]+provider:/ {
			p = $0
			sub(/^[^:]*:[[:space:]]*/, "", p)
			gsub(/"/, "", p)
			sub(/[[:space:]]*#.*/, "", p)
			gsub(/[[:space:]]+$/, "", p)
			if (p == "ollama" && id != "") print id
			id = ""
		}
	' "$GATEWAY_CONFIG" | sort -u)
fi

# Fall back to the historical defaults if the gateway config is missing or has
# no ollama-provider models (so the stack still boots for a fresh checkout).
if [ -z "$MODELS" ]; then
	MODELS="qwen2.5:3b nomic-embed-text:latest"
fi

for m in $MODELS; do
	echo "== pulling $m =="
	ollama pull "$m" || true
done

wait "$SERVER_PID"