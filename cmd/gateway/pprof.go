package main

import (
	"net/http"
	"net/http/pprof"
	"os"

	"github.com/rs/zerolog/log"
)

// startPprof serves Go's runtime profiles on the container's own loopback (PPROF_ADDR, default 127.0.0.1:6060;
// "off" disables it), never on the public mux: read them with `docker exec surebetter-gateway go tool pprof
// http://127.0.0.1:6060/debug/pprof/heap`.
func startPprof() {
	addr := os.Getenv("PPROF_ADDR")
	if addr == "off" {
		return
	}
	if addr == "" {
		addr = "127.0.0.1:6060"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	go func() {
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Warn().Err(err).Str("addr", addr).Msg("pprof not served")
		}
	}()
}
