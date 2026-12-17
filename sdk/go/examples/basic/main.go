// Command basic is a minimal web server instrumented with OpenTrace.
//
//	OPENTRACE_URL=https://trace.example.com OPENTRACE_API_KEY=... go run ./examples/basic
package main

import (
	"errors"
	"log/slog"
	"net/http"
	"os"

	"github.com/adham90/opentrace/sdk/go/opentrace"
)

func main() {
	ot := opentrace.New(opentrace.Config{Service: "example-api"})
	defer ot.Close()
	slog.SetDefault(ot.Logger())

	outbound := &http.Client{Transport: ot.Transport(nil)}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		opentrace.SetUser(r.Context(), r.PathValue("id"))
		slog.InfoContext(r.Context(), "loading profile", "user_id", r.PathValue("id"))
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /fail", func(w http.ResponseWriter, r *http.Request) {
		slog.ErrorContext(r.Context(), "payment failed", "err", errors.New("card declined"))
		http.Error(w, "payment failed", http.StatusPaymentRequired)
	})
	mux.HandleFunc("GET /panic", func(w http.ResponseWriter, r *http.Request) {
		var m map[string]int
		m["boom"]++
	})
	mux.HandleFunc("GET /upstream", func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, "https://example.com/", nil)
		resp, err := outbound.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp.Body.Close()
		w.Write([]byte("ok\n"))
	})

	addr := ":" + envOr("PORT", "8081")
	slog.Info("listening", "addr", addr)
	if err := http.ListenAndServe(addr, ot.Middleware(mux)); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
