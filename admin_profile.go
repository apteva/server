package main

import (
	"net/http"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"
)

// GET /api/admin/profile/cpu?seconds=15
// GET /api/admin/profile/{heap|goroutine|allocs|block|mutex}
//
// Profiles of this server process, for a platform admin only, in the format
// `go tool pprof` reads. They answer "what is the server busy with" on a live
// installation without restarting it or opening a debug port. The standard
// /debug/pprof routes are deliberately not registered.
func (s *Server) handleAdminProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requirePlatformAdmin(w, r); !ok {
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/profile"), "/")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if name == "cpu" {
		seconds := 15
		if raw := r.URL.Query().Get("seconds"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 60 {
				http.Error(w, "seconds must be between 1 and 60", http.StatusBadRequest)
				return
			}
			seconds = n
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="cpu.pb.gz"`)
		// Only one CPU profile can run in a process at a time.
		if err := pprof.StartCPUProfile(w); err != nil {
			w.Header().Del("Content-Disposition")
			http.Error(w, "a CPU profile is already running", http.StatusConflict)
			return
		}
		select {
		case <-time.After(time.Duration(seconds) * time.Second):
		case <-r.Context().Done():
		}
		pprof.StopCPUProfile()
		return
	}
	switch name {
	case "heap", "goroutine", "allocs", "block", "mutex":
	default:
		http.Error(w, "unknown profile; use cpu, heap, goroutine, allocs, block or mutex", http.StatusNotFound)
		return
	}
	profile := pprof.Lookup(name)
	if profile == nil {
		http.Error(w, "profile unavailable", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.pb.gz"`)
	_ = profile.WriteTo(w, 0)
}
