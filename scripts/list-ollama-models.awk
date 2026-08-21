# Print the id of every model whose provider is "ollama" in the gateway
# config.yaml. Used by both the ollama-init.sh entrypoint (container start)
# and `make model-sync` so the model list has a single source of truth.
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