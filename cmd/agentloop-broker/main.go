// Command agentloop-broker is the WebRTC signaling broker (see
// internal/webrtc/signal).
//
// In production it listens on a loopback port and Caddy fronts it with wildcard
// TLS, serving the SPA shell for *.loop.<domain> and reverse-proxying /ws here
// (see web/Caddyfile.example). Caddy is currently deferred (issue #49), so this
// command can also serve the static SPA itself with -spa, giving a complete,
// runnable system over plain HTTP for local end-to-end testing.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/guettli/agentloop/internal/webrtc/signal"
)

func main() {
	log.SetFlags(0)
	addr := flag.String("addr", "127.0.0.1:8080", "listen address (Caddy fronts this in production)")
	claims := flag.String("claims", "", "path to a JSON file persisting id->token-hash claims (empty: in-memory only)")
	spa := flag.String("spa", "", "directory of the static SPA shell to serve (empty: do not serve; Caddy serves it in production)")
	flag.Parse()

	var store signal.ClaimStore
	if *claims != "" {
		store = signal.NewFileStore(*claims)
	}
	broker, err := signal.New(store)
	if err != nil {
		log.Fatalf("agentloop-broker: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/ws", broker.Handler())
	if *spa != "" {
		// SPA hash-routing fallback: unknown paths serve index.html, matching
		// Caddy's try_files behavior.
		mux.Handle("/", spaFileServer(*spa))
	}

	log.Printf("agentloop-broker listening on %s (claims=%q spa=%q)", *addr, *claims, *spa)
	srv := &http.Server{Addr: *addr, Handler: mux}
	log.Fatal(srv.ListenAndServe())
}

// spaFileServer serves files from dir, falling back to index.html for paths
// that do not map to an existing file (client-side routing).
func spaFileServer(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := http.Dir(dir).Open(r.URL.Path); err != nil && r.URL.Path != "/" {
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			fs.ServeHTTP(w, r2)
			return
		}
		fs.ServeHTTP(w, r)
	})
}
