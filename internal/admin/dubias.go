package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
	"aisense/internal/dubias"
	"aisense/internal/modelalias"
)

func (s *Server) dubiasManager() *dubias.Manager {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Dubias == nil {
		s.Dubias = dubias.New("")
	}
	return s.Dubias
}

func (s *Server) dubiasVerdicts(w http.ResponseWriter, r *http.Request) {
	mgr := s.dubiasManager()
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":   mgr.Status(),
		"verdicts": mgr.Verdicts(),
	})
}

func (s *Server) dubiasClearVerdicts(w http.ResponseWriter, r *http.Request) {
	mgr := s.dubiasManager()
	mgr.Clear()
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) dubiasStop(w http.ResponseWriter, r *http.Request) {
	s.dubiasScanMu.Lock()
	cancel := s.dubiasCancel
	s.dubiasScanMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) dubiasAPIKind(up *config.Upstream) string {
	if up == nil {
		return "chat_completions"
	}
	if strings.EqualFold(strings.TrimSpace(up.Type), "anthropic") {
		return "messages"
	}
	return "chat_completions"
}

func (s *Server) dubiasCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UpstreamID  string `json:"upstream_id"`
		Model       string `json:"model"`
		MaxModels   int    `json:"max_models"`
		Concurrency int    `json:"concurrency"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&in)
	}
	mgr := s.dubiasManager()
	cfg := s.Cfg.Get()

	// Single-model synchronous check.
	if strings.TrimSpace(in.UpstreamID) != "" && strings.TrimSpace(in.Model) != "" {
		var target *config.Upstream
		for _, up := range cfg.Upstreams {
			if up != nil && up.ID == strings.TrimSpace(in.UpstreamID) {
				target = up
				break
			}
		}
		if target == nil {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "upstream not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 240*time.Second)
		defer cancel()
		v := mgr.DetectModel(ctx, target, strings.TrimSpace(in.Model), s.dubiasAPIKind(target))
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "verdict": v})
		return
	}

	// Build scan queue across one upstream or all enabled upstreams.
	type task struct {
		up    *config.Upstream
		model string
	}
	var tasks []task
	for _, up := range cfg.Upstreams {
		if up == nil || !up.Enabled {
			continue
		}
		if strings.TrimSpace(in.UpstreamID) != "" && up.ID != strings.TrimSpace(in.UpstreamID) {
			continue
		}
		seen := map[string]bool{}
		count := 0
		for _, m := range up.Models {
			m = strings.TrimSpace(m)
			if m == "" || m == "*" || seen[strings.ToLower(m)] || !modelalias.SelectableModel(m) {
				continue
			}
			seen[strings.ToLower(m)] = true
			tasks = append(tasks, task{up: up, model: m})
			count++
			if in.MaxModels > 0 && count >= in.MaxModels {
				break
			}
		}
	}
	if len(tasks) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no eligible chat models found to check"})
		return
	}

	s.dubiasScanMu.Lock()
	if s.dubiasCancel != nil {
		s.dubiasScanMu.Unlock()
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "a Dubias scan is already running"})
		return
	}
	scanCtx, cancel := context.WithCancel(context.Background())
	s.dubiasCancel = cancel
	s.dubiasScanMu.Unlock()

	workers := in.Concurrency
	if workers <= 0 {
		workers = 4
	}
	if workers > 8 {
		workers = 8
	}

	prog := dubias.Progress{
		Running:   true,
		Total:     len(tasks),
		StartedAt: time.Now(),
	}
	mgr.SetProgress(prog)

	go func() {
		defer func() {
			cancel()
			s.dubiasScanMu.Lock()
			s.dubiasCancel = nil
			s.dubiasScanMu.Unlock()
		}()
		// Ensure the Dubias runner/algorithm is up to date before fanning out.
		if err := mgr.EnsureUpdated(scanCtx); err != nil {
			prog.Running = false
			prog.FinishedAt = time.Now()
			prog.LastError = err.Error()
			mgr.SetProgress(prog)
			return
		}
		// Group tasks by upstream so each upstream is checked sequentially
		// (avoiding per-upstream HTTP 429 parallel request limits), while
		// distinct upstreams run concurrently.
		byUpstream := map[string][]task{}
		var upOrder []string
		for _, t := range tasks {
			if _, ok := byUpstream[t.up.ID]; !ok {
				upOrder = append(upOrder, t.up.ID)
			}
			byUpstream[t.up.ID] = append(byUpstream[t.up.ID], t)
		}

		var progMu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, workers)
		for _, uid := range upOrder {
			upTasks := byUpstream[uid]
			wg.Add(1)
			go func(list []task) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				for _, t := range list {
					if scanCtx.Err() != nil {
						return
					}
					progMu.Lock()
					prog.Current = t.up.ID + " / " + t.model
					mgr.SetProgress(prog)
					progMu.Unlock()

					callCtx, callCancel := context.WithTimeout(scanCtx, 240*time.Second)
					v := mgr.DetectModel(callCtx, t.up, t.model, s.dubiasAPIKind(t.up))
					callCancel()

					progMu.Lock()
					prog.Completed++
					switch v.Status {
					case dubias.StatusMatch:
						prog.Matched++
					case dubias.StatusDeceptive:
						prog.Deceptive++
					default:
						prog.Errors++
					}
					mgr.SetProgress(prog)
					progMu.Unlock()
				}
			}(upTasks)
		}
		wg.Wait()
		progMu.Lock()
		prog.Running = false
		prog.Current = ""
		prog.FinishedAt = time.Now()
		mgr.SetProgress(prog)
		progMu.Unlock()
	}()

	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"started": true,
		"total":   len(tasks),
	})
}
