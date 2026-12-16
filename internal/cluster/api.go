package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// WriteReq is the body of POST /write on the coordinator.
type WriteReq struct {
	Docs   []Doc    `json:"docs"`
	Delete []string `json:"delete"`
}

// Handler is the coordinator's public HTTP API:
//
//	GET  /search?q=...&k=10   ranked ids and scores (JSON)
//	POST /write               {"docs":[{id,title,text}],"delete":[ids]}  upsert/delete
//	POST /compact             merge every shard's segments
//	GET  /cache               cache hits, misses, size
//	GET  /healthz
//
// There is no authentication: bind it to loopback or put it behind something
// that has some.
func (c *Coordinator) Handler() http.Handler {
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if q == "" || len(q) > 1000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "q is required (at most 1000 bytes)"})
			return
		}
		k := 10
		if s := r.URL.Query().Get("k"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 100 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "k must be 1..100"})
				return
			}
			k = n
		}
		start := time.Now()
		res, err := c.Search(r.Context(), q, k)
		if errors.Is(err, ErrOverloaded) {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Result
			TookMicros int64 `json:"took_us"`
		}{res, time.Since(start).Microseconds()})
	})
	mux.HandleFunc("/write", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req WriteReq
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		res, err := c.Apply(r.Context(), req.Docs, req.Delete)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("/compact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		if err := c.Compact(r.Context()); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/cache", func(w http.ResponseWriter, r *http.Request) {
		h, m, n := c.CacheStats()
		writeJSON(w, http.StatusOK, map[string]uint64{"hits": h, "misses": m, "size": uint64(n)})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}

// RunGenerationChecks calls CheckGenerations every interval until ctx ends.
func (c *Coordinator) RunGenerationChecks(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.CheckGenerations(ctx)
		}
	}
}
