package main

import (
	_ "embed"
	"net/http"
)

//go:embed console/index.html
var consoleHTML []byte

// serveConsole renders the embedded superadmin console (the moved-over
// superadmin UI). It authenticates against the admin API using the
// GATEWAY_ADMIN_KEY the operator enters in the browser (kept in localStorage).
func serveConsole(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The console is embedded in the binary and changes with every rebuild;
	// never let the browser keep an old page that references newer handlers.
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(consoleHTML)
}