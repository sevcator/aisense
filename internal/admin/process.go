package admin

import (
	"net"
	"net/http"
)

func (s *Server) shutdownProcess(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "process control requires a local connection"})
		return
	}
	if s.Shutdown == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "process control is unavailable"})
		return
	}
	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "shutting_down"})
	s.Shutdown()
}
