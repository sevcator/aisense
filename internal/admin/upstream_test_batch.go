package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/protocol"
	"aisense/internal/proxy"
)

type upstreamTestRequest struct {
	IDs             []string `json:"ids,omitempty"`
	IncludeDisabled bool     `json:"include_disabled"`
	IgnoreLimited   bool     `json:"ignore_limited"`
	ReadOnly        bool     `json:"read_only"`
	CacheResponses  bool     `json:"cache_responses"`
	Tasks           struct {
		DeleteInvalid  bool `json:"delete_invalid"`
		DisableInvalid bool `json:"disable_invalid"`
		HideInvalid    bool `json:"hide_invalid"`
	} `json:"tasks"`
	Checks struct {
		Models         bool   `json:"models"`
		Responses      bool   `json:"responses"`
		Mode           string `json:"mode,omitempty"`
		MaxModels      int    `json:"max_models,omitempty"`
		ModelContains  string `json:"model_contains,omitempty"`
		TierModelsOnly bool   `json:"tier_models_only,omitempty"`
	} `json:"checks"`
	Confirm    bool `json:"confirm"`
	tierRoutes map[string]map[string]bool
}

type availabilityScanKey struct{}

func (in upstreamTestRequest) validate() error {
	if in.Checks.TierModelsOnly && (!in.ReadOnly || !in.Checks.Responses) {
		return errors.New("tier_models_only requires read-only response checks")
	}
	if in.CacheResponses && (!in.ReadOnly || !in.Checks.Responses || in.Checks.Mode != testOnlyResponse) {
		return errors.New("cache_responses requires read-only only_response checks")
	}
	if in.Checks.ModelContains != "" && (!in.ReadOnly || !in.Checks.Responses || len(in.Checks.ModelContains) > 100 || strings.ContainsAny(in.Checks.ModelContains, "\r\n")) {
		return errors.New("model_contains requires read-only response checks and at most 100 characters")
	}
	if in.ReadOnly && (in.Tasks.DeleteInvalid || in.Tasks.DisableInvalid || in.Tasks.HideInvalid) {
		return errors.New("read_only cannot be combined with configuration tasks")
	}
	if in.Checks.MaxModels < 0 || in.Checks.MaxModels > modelalias.MaxTierCandidates {
		return errors.New("max_models must be 0 (all) or between 1 and 8")
	}
	if in.Checks.MaxModels > 0 && !in.Checks.Responses {
		return errors.New("max_models requires response checks")
	}
	if in.Checks.Mode != "" && in.Checks.Mode != testListModels && in.Checks.Mode != testOnlyResponse && in.Checks.Mode != testToolCall && in.Checks.Mode != testCreateFile {
		return errors.New("select list_models, only_response, tool_call or create_file")
	}
	if in.Checks.Mode == testListModels && (!in.Checks.Models || in.Checks.Responses) {
		return errors.New("list_models mode requires model-list checks without responses")
	}
	if in.Checks.Mode != "" && in.Checks.Mode != testListModels && !in.Checks.Responses {
		return errors.New("a response mode requires response checks")
	}
	n := 0
	for _, v := range []bool{in.Tasks.DeleteInvalid, in.Tasks.DisableInvalid, in.Tasks.HideInvalid} {
		if v {
			n++
		}
	}
	if n > 1 {
		return errors.New("select at most one task; uncheck the active task first")
	}
	if (n > 0 || in.Checks.Responses) && !in.Confirm {
		return errors.New("confirmation is required for tasks or response checks")
	}
	return nil
}

type upstreamTestOutcome struct {
	up         *config.Upstream
	result     map[string]any
	invalid    bool
	ignored    bool
	removeKeys map[string]bool
	blocked    map[string][]string
	working    map[string][]string
	verifiedAt time.Time // latest verified answer
}

type upstreamTestTransport interface {
	TestRequest(context.Context, *config.Upstream, string, string, []byte) (*http.Response, error)
}

// upstreamTestBudget bounds one upstream so a single slow provider cannot
// hold the whole batch; routes left untested are reported, never failed.
var upstreamTestBudget = 20 * time.Minute

// testRateLimitWait is the pause before a per-minute rate limit is retried
// once. Spent quotas and balances are never retried.
var testRateLimitWait = 10 * time.Second

// unresponsiveAfter consecutive inference timeouts mark an endpoint as
// unresponsive for the rest of the run.
const unresponsiveAfter = 5

// testRequestTimeout bounds each probe request; an agent conversation gets
// one such budget per allowed turn.
var testRequestTimeout = 30 * time.Second

func (s *Server) runUpstreamTests(w http.ResponseWriter, r *http.Request, stream bool) {
	var in upstreamTestRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		s.writeJSON(w, 400, map[string]string{"error": "invalid test request"})
		return
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		s.writeJSON(w, 400, map[string]string{"error": "unexpected trailing JSON"})
		return
	}
	if err := in.validate(); err != nil {
		s.writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if in.Checks.Responses && in.Checks.Mode == "" {
		in.Checks.Mode = testOnlyResponse
	}
	if !s.testMu.TryLock() {
		s.writeJSON(w, 409, map[string]string{"error": "another test batch is running"})
		return
	}
	defer s.testMu.Unlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if in.CacheResponses {
		ctx = context.WithValue(proxy.WithAvailabilityRequest(ctx), availabilityScanKey{}, true)
	}
	flusher, canFlush := w.(http.Flusher)
	sse := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if stream && !canFlush {
		s.writeJSON(w, 500, map[string]string{"error": "streaming is not supported"})
		return
	}
	if stream {
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		if sse {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	emit := func(event any) bool {
		if !stream {
			return true
		}
		b, _ := json.Marshal(event)
		var err error
		if sse {
			_, err = fmt.Fprintf(w, "data: %s\n\n", b)
		} else {
			_, err = fmt.Fprintf(w, "%s\n", b)
		}
		if err != nil {
			cancel()
			return false
		}
		flusher.Flush()
		return true
	}
	// Mutating tests freeze catalog discovery so their plans can commit.
	// Read-only tests use an immutable snapshot and need not wait for a sweep.
	if !in.ReadOnly {
		for !s.discoveryRun.TryLock() {
			if !emit(map[string]any{"type": "heartbeat"}) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
		defer s.discoveryRun.Unlock()
	}
	snapshot := s.Cfg.Get()
	ups := snapshotTestUpstreams(snapshot, in.IDs, in.IncludeDisabled)
	if in.Checks.TierModelsOnly {
		in.tierRoutes = map[string]map[string]bool{}
		selected := make([]*config.Upstream, 0, len(ups))
		for _, up := range ups {
			if routes := tierTestModelRoutes(snapshot.Models, up); len(routes) > 0 {
				in.tierRoutes[up.ID] = routes
				selected = append(selected, up)
			}
		}
		ups = selected
	}
	workers := min(10, len(ups))
	start := map[string]any{"type": "start", "total": len(ups), "workers": workers, "checks": in.Checks, "ignore_limited": in.IgnoreLimited}
	if !emit(start) {
		return
	}
	transport, shared := s.Proxy.(upstreamTestTransport)
	if !shared {
		p := proxy.New(s.Cfg, nil)
		p.DebugErrors = s.DebugErrors
		p.DebugLast = s.DebugLast
		defer p.CloseTestConnections()
		transport = p
	}
	jobs := make(chan *config.Upstream)
	completed := make(chan upstreamTestOutcome, 10)
	progress := make(chan map[string]any, 10)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for up := range jobs {
				if ctx.Err() != nil {
					return
				}
				out := s.checkUpstream(ctx, transport, up, in, func(detail map[string]any) {
					if !stream {
						return
					}
					select {
					case progress <- detail:
					case <-ctx.Done():
					}
				})
				select {
				case completed <- out:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, up := range ups {
			select {
			case jobs <- up:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(completed) }()
	// Wait for workers before releasing the batch lock or closing pooled clients.
	defer func() { cancel(); wg.Wait() }()
	var outcomes []upstreamTestOutcome
	results := []map[string]any{}
	okCount, unknownCount, invalidCount := 0, 0, 0
	ignoredCount := 0
	requestCount := 0
	rejectedKeys, limitedKeys := 0, 0
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
loop:
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if !emit(map[string]any{"type": "heartbeat"}) {
				return
			}
		case detail := <-progress:
			if !emit(detail) {
				return
			}
		case out, open := <-completed:
			if !open {
				break loop
			}
			outcomes = append(outcomes, out)
			results = append(results, out.result)
			requestCount += intValue(out.result["requests"])
			rejectedKeys += intValue(out.result["rejected_keys"])
			limitedKeys += intValue(out.result["limited_keys"])
			if out.ignored {
				ignoredCount++
			} else if out.result["ok"] == true {
				okCount++
			} else if out.invalid {
				invalidCount++
			} else {
				unknownCount++
			}
			if !emit(map[string]any{"type": "result", "result": out.result, "completed": len(outcomes), "total": len(ups), "ok_count": okCount, "fail_count": invalidCount, "unknown_count": unknownCount, "ignored_count": ignoredCount}) {
				return
			}
		}
	}
	// Workers have exited, but their final progress can still be buffered.
drain:
	for {
		select {
		case detail := <-progress:
			if !emit(detail) {
				return
			}
		default:
			break drain
		}
	}
	changed, conflicts, err := s.commitUpstreamTests(ctx, snapshot, in, outcomes)
	if err != nil {
		failure := map[string]any{"type": "error", "error": err.Error()}
		if stream {
			emit(failure)
		} else {
			s.writeJSON(w, 409, failure)
		}
		return
	}
	if !in.ReadOnly {
		s.afterUpstreamTests(in, outcomes)
	}
	summary := map[string]any{"type": "complete", "total": len(ups), "completed": len(outcomes), "ok_count": okCount, "fail_count": invalidCount, "unknown_count": unknownCount, "ignored_count": ignoredCount, "changed": changed, "requests": requestCount, "checks": in.Checks, "ignore_limited": in.IgnoreLimited, "rejected_keys": rejectedKeys, "limited_keys": limitedKeys, "conflicts": conflicts}
	if stream {
		emit(summary)
	} else {
		summary["results"] = results
		s.writeJSON(w, 200, summary)
	}
}

// afterUpstreamTests carries a committed run's evidence beyond its own
// edits. An upstream with a verified answer shows as available, like after a
// live success, unless live traffic saw it fail since. Tested upstreams whose
// last catalog discovery failed are discovered again, so their status
// reflects the cleaned keys instead of the failure seen before the run.
func (s *Server) afterUpstreamTests(in upstreamTestRequest, outcomes []upstreamTestOutcome) {
	cfg := s.Cfg.Get()
	current := map[string]*config.Upstream{}
	for _, up := range cfg.Upstreams {
		if up != nil {
			current[up.ID] = up
		}
	}
	tested := map[string]bool{}
	for _, out := range outcomes {
		tested[out.up.ID] = true
		up := current[out.up.ID]
		if !in.Checks.Responses || out.ignored || out.verifiedAt.IsZero() || up == nil || !up.Enabled {
			continue
		}
		if config.ExactEndpointIdentity(up) == config.ExactEndpointIdentity(out.up) && up.RoutingIdentity() == out.up.RoutingIdentity() {
			s.healthManager().MarkVerified(up, out.verifiedAt)
		}
	}
	if !cfg.ModelDiscovery.Enabled {
		return
	}
	var stale []string
	for _, up := range cfg.Upstreams {
		if up != nil && up.Enabled && tested[up.ID] && up.ModelsRefreshError != "" {
			stale = append(stale, up.ID)
		}
	}
	if len(stale) > 0 {
		s.queueModelDiscovery(stale)
	}
}

// credentialEvidence collects what one credential's replies say about the
// credential itself. Only explicit invalid-key wording counts against it;
// any accepted or otherwise answered inference request clears it.
type credentialEvidence struct {
	rejections      int // explicit rejections from any request kind
	probeRejections int // ... from chat/messages capability probes
	inferRejected   int
	rejectedModels  map[string]bool
	inferAccepted   int // recognized completions
	inferOther      int // inference replies that were neither accepted nor rejected
	nonRejected     int // probe or catalog replies that suggest the key was accepted
}

// observe records one reply. bearer reports whether the key was sent as an
// Authorization bearer token rather than an x-api-key header.
func (ev *credentialEvidence) observe(kind, op, model string, status int, body []byte, bearer bool) {
	if status >= 500 {
		return // Gateways fail before authentication; no evidence either way.
	}
	text := providerErrorText(body)
	if !bearer && strings.Contains(text, "missing or invalid") {
		// "missing or invalid" may just mean the expected header was absent.
		return
	}
	switch {
	case credentialRejected(status, text):
		ev.rejections++
		switch kind {
		case "inference":
			ev.inferRejected++
			ev.rejectedModels[model] = true
		case "probe":
			ev.probeRejections++
		}
	case kind == "inference":
		if inferenceAccepted(op, status, body) {
			ev.inferAccepted++
		} else {
			ev.inferOther++
		}
	case status >= 200 && status < 300 || status == 400 || status == 422:
		// A listed catalog or a request-shape diagnostic usually comes after
		// authentication. A missing route (404/405), a generic or
		// differently-placed-header 401/403 and a 429 say nothing either way.
		ev.nonRejected++
	}
}

// rejected requires several explicit refusals and no request that got past
// authentication. testable is the number of model routes this credential
// could be asked about. Without inference, two refusals including a chat or
// messages probe, or three in total, are needed.
func (ev *credentialEvidence) rejected(testable int) bool {
	if ev.inferAccepted > 0 || ev.inferOther > 0 {
		return false
	}
	if ev.inferRejected > 0 {
		return ev.inferRejected >= 2 && (len(ev.rejectedModels) >= 2 || testable <= 1)
	}
	return ev.nonRejected == 0 && (ev.rejections >= 3 || ev.rejections >= 2 && ev.probeRejections >= 1)
}

// pendingModel is a route whose failures arrived before its protocol was
// confirmed by any completion; it is re-checked once the protocol is proven.
type pendingModel struct {
	index int
	raw   string
	ops   []string
}

func (s *Server) checkUpstream(ctx context.Context, transport upstreamTestTransport, up *config.Upstream, in upstreamTestRequest, progress func(map[string]any)) upstreamTestOutcome {
	start := time.Now()
	out := upstreamTestOutcome{up: up, removeKeys: map[string]bool{}, blocked: map[string][]string{}, working: map[string][]string{}}
	out.result = map[string]any{"id": up.ID, "ok": false, "valid": "unknown", "detail": "Not verified: see check details; ambiguous failures are retained.", "checks": in.Checks, "capabilities": map[string]protocol.Evidence{}}
	requests := 0
	diagnostics := []map[string]any{}
	defer func() {
		out.result["latency_ms"] = time.Since(start).Milliseconds()
		out.result["requests"] = requests
		out.result["diagnostics"] = diagnostics
	}()
	// One discovery budget across credentials, protocols, pages and confirmations.
	// Inference keeps its own per-request budget so large catalogs can be tested.
	discoveryBudget := 25 * time.Second
	discoveryExhausted := false
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if len(keys) == 0 || up.AuthMode == "none" || up.AuthMode == "oauth" || up.AuthMode == "passthrough" {
		keys = []string{""}
	}
	if up.AuthMode == "passthrough" {
		out.result["detail"] = "Not verified: passthrough requires client credentials."
		return out
	}
	var resolver protocol.Resolver
	validKeys, invalidKeys, limitedKeys, rejectedKeys := 0, 0, 0, 0
	out.result["key_total"] = len(keys)
	addCount := func(field string, n int) {
		if n != 0 {
			out.result[field] = intValue(out.result[field]) + n
		}
	}
	// ignoreLimited reports the upstream as ignored. passed counts model/key
	// pairs that already succeeded; they are shown but never committed.
	ignoreLimited := func(keyIndex, passed int) bool {
		if !in.IgnoreLimited {
			return false
		}
		out.ignored, out.invalid = true, false
		out.result["ok"], out.result["valid"], out.result["ignored_limited"] = false, "ignored", true
		out.result["detail"] = "Ignored upstream: rate-limited or no quota. Remaining checks skipped; no keys, models or upstream settings changed."
		if passed > 0 {
			out.result["succeeded"] = passed
			out.result["detail"] = fmt.Sprint(out.result["detail"]) + fmt.Sprintf(" %s passed before the limit.", describeCount(passed, "model/key pair", "model/key pairs"))
		}
		out.result["limited_keys"], out.result["invalid_keys"], out.result["valid_keys"] = limitedKeys, 0, validKeys
		out.result["rejected_keys"] = 0
		out.result["blocked"] = 0
		out.result["untested_keys"] = len(keys) - keyIndex - 1
		return true
	}
	var selectedFamilies []string
	if in.Checks.MaxModels > 0 {
		configured := []string{}
		for _, name := range up.Models {
			if routes := up.ModelAliases[name]; len(routes) > 0 {
				configured = append(configured, routes...)
			} else {
				configured = append(configured, name)
			}
		}
		_, selectedFamilies = s.selectTestModels(configured, up, in.Checks.MaxModels, nil)
		if len(selectedFamilies) == 0 {
			selectedFamilies = nil // Discover a selection from the first usable live catalog.
		}
	}
	outageSlots := 0
	endpointStopped := false
	// stopOnOutage ends credential iteration once two consecutive slots saw
	// only endpoint-level failures and no slot produced positive evidence.
	// Untested credentials stay untested: no invalidity, no destructive edit.
	// It returns the number of untested remaining slots when stopping.
	stopOnOutage := func(keyIndex int) int {
		if endpointStopped || outageSlots < 2 || validKeys > 0 || len(out.working) > 0 || len(out.blocked) > 0 {
			return 0
		}
		remaining := len(keys) - keyIndex - 1
		if remaining <= 0 {
			return 0
		}
		endpointStopped = true
		out.result["endpoint_unavailable"] = true
		out.result["untested_keys"] = remaining
		return remaining
	}
	// Evidence shared by all credentials of this upstream.
	opConfirmed := map[string]bool{} // a recognized completion proved the operation
	modelTimeouts := map[string]int{}
	consecutiveTimeouts := 0
	unresponsive, budgetExhausted := false, false
	for keyIndex, key := range keys {
		if ctx.Err() != nil {
			return out
		}
		keyCtx := ctx
		discoveryStart := time.Now()
		discoveryCtx, cancelDiscovery := context.WithTimeout(keyCtx, discoveryBudget)
		caps := map[string]protocol.Evidence{}
		lastRequest := "no request made"
		keyLimited := false
		keyStopReason := ""
		// A limit on one inference request can reach less than the credential:
		// one route, a shared provider pool, or the metered routes that spent
		// credits pay for. Free routes are known from the catalog or by name.
		lastLimitScope := limitAccount
		routeLimits := 0 // consecutive route-scoped limits; the third counts for the credential
		paidLimited := false
		var routeHints map[string]catalogHint
		freeTestable := 0
		isFree := func(raw string) bool { return routeHints[raw].free || freeRouteName(raw) }
		ev := &credentialEvidence{rejectedModels: map[string]bool{}}
		modelTimedOut, modelAnswered := false, false
		activeModel := ""
		report := func(check, state, reason string, modelIndex, modelTotal int) {
			detail := map[string]any{"type": "progress", "id": up.ID, "check": check, "key_index": keyIndex + 1, "key_total": len(keys), "model_index": modelIndex, "model_total": modelTotal, "valid": state, "reason": reason, "requests": requests}
			if modelIndex > 0 && activeModel != "" {
				detail["model"] = activeModel
			}
			// Bound retained diagnostics; streaming still reports every model.
			if len(diagnostics) < 200 {
				diagnostics = append(diagnostics, detail)
			} else {
				out.result["diagnostics_truncated"] = true
			}
			progress(detail)
		}
		send := func(c context.Context, op string, body []byte) (*http.Response, error) {
			copy := *up
			catalog := op == "models" || strings.HasPrefix(op, "models?")
			if catalog && !caps[protocol.Chat].Supported && caps[protocol.Messages].Supported {
				copy.Type = "anthropic"
			}
			kind, model := "catalog", ""
			if !catalog {
				kind, model = "probe", requestModel(body)
				if model != "" {
					kind = "inference"
				}
			}
			request := func() (*http.Response, error) {
				for attempt := 0; ; attempt++ {
					if keyStopReason != "" {
						return nil, errors.New(keyStopReason)
					}
					if c.Err() != nil {
						lastRequest = "deadline exceeded or cancelled before request"
						return nil, c.Err()
					}
					requests++
					resp, err := transport.TestRequest(c, &copy, key, op, body)
					lastRequest = "transport failure"
					if errors.Is(err, context.DeadlineExceeded) {
						lastRequest = "request deadline exceeded"
						if kind == "inference" {
							modelTimedOut = true
							consecutiveTimeouts++
						}
					} else if errors.Is(err, context.Canceled) {
						lastRequest = "request cancelled"
					} else if err == nil {
						lastRequest = fmt.Sprintf("HTTP %d", resp.StatusCode)
						if kind == "inference" {
							modelAnswered = true
							consecutiveTimeouts = 0
						}
						// Inspect only bounded error evidence, then replay the bytes to
						// the caller. Limits stop this credential's remaining requests.
						prefix, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
						limited := accountLimited(resp.StatusCode, prefix, model)
						if limited && attempt == 0 && readErr == nil && len(prefix) <= 1<<20 && pureRateLimit(resp.StatusCode, prefix) {
							// A per-minute limit clears by itself: pause once, then retry
							// the same request before treating the credential as limited.
							// Only when the pause fits the request's own deadline; a short
							// capability probe keeps treating the limit as a stop signal.
							wait, ok := rateLimitWait(resp.Header)
							if shared, supported := transport.(interface {
								ProviderRateReadyAt(*config.Upstream, string, string) time.Time
							}); supported {
								wait = max(wait, time.Until(shared.ProviderRateReadyAt(&copy, key, model)))
								ok = ok && wait <= 30*time.Second
							}
							if deadline, bounded := c.Deadline(); bounded && time.Until(deadline) < wait+time.Second {
								ok = false
							}
							if ok {
								resp.Body.Close()
								timer := time.NewTimer(wait)
								select {
								case <-c.Done():
									timer.Stop()
									lastRequest = "request cancelled during rate-limit pause"
									return nil, c.Err()
								case <-timer.C:
								}
								continue
							}
						}
						if limited {
							scope := limitAccount
							if kind == "inference" {
								scope = limitScope(resp.StatusCode, prefix, model)
								if scope == limitPaid && (freeTestable == 0 || isFree(model)) || scope == limitRoute && routeLimits >= 2 {
									scope = limitAccount
								}
							}
							lastLimitScope = scope
							if scope == limitAccount {
								keyLimited = true
								keyStopReason = "quota or rate limit (including daily/weekly limits); remaining checks skipped and credential retained"
							}
						} else if len(prefix) > 1<<20 && (resp.StatusCode >= 400 || !catalog) {
							keyStopReason = "provider error/response exceeds evidence limit; quota cannot be ruled out, remaining checks skipped and credential retained"
						}
						if readErr != nil {
							resp.Body.Close()
							return nil, readErr
						}
						if len(prefix) <= 1<<20 {
							bearer := op != protocol.Messages && !(catalog && copy.Type == "anthropic")
							ev.observe(kind, op, model, resp.StatusCode, prefix, bearer)
							if kind == "inference" && inferenceAccepted(op, resp.StatusCode, prefix) {
								opConfirmed[op] = true
							}
						}
						resp.Body = struct {
							io.Reader
							io.Closer
						}{io.MultiReader(bytes.NewReader(prefix), resp.Body), resp.Body}
					}
					return resp, err
				}
			}
			resp, err := request()
			if catalog && keyStopReason == "" && err == nil && (resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 || resp.StatusCode == 405) {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				if copy.Type == "anthropic" {
					copy.Type = "openai"
				} else {
					copy.Type = "anthropic"
				}
				previous := lastRequest
				resp, err = request()
				lastRequest = previous + "; alternate auth: " + lastRequest
				return resp, err
			}
			return resp, err
		}
		identity := config.KeyFingerprint(key) + up.ID
		for _, op := range []string{protocol.Chat, protocol.Messages} {
			caps[op] = resolver.Probe(discoveryCtx, identity, op, send)
			e := caps[op]
			state := "unknown"
			if e.Supported {
				state = "schema only"
			} else if e.Unsupported {
				state = "unsupported"
			}
			report("capability "+op, state, fmt.Sprintf("%s (HTTP %d); authentication and inference not verified", e.Source, e.Status), 0, 0)
		}
		out.result["capabilities"] = caps
		if keyStopReason != "" {
			discoveryBudget -= time.Since(discoveryStart)
			cancelDiscovery()
			if keyLimited {
				limitedKeys++
				if ignoreLimited(keyIndex, intValue(out.result["succeeded"])) {
					return out
				}
			}
			report("credential", "unknown", keyStopReason, 0, 0)
			continue
		}
		slotOutage := endpointWideOutage(caps)
		if !in.Checks.Models && !in.Checks.Responses {
			discoveryExhausted = discoveryExhausted || discoveryCtx.Err() != nil
			discoveryBudget -= time.Since(discoveryStart)
			cancelDiscovery()
			if caps[protocol.Chat].Supported || caps[protocol.Messages].Supported {
				validKeys++
			}
			if slotOutage {
				outageSlots++
			} else {
				outageSlots = 0
			}
			if remaining := stopOnOutage(keyIndex); remaining > 0 {
				report("endpoint", "unknown", fmt.Sprintf("endpoint unavailable: repeated transport/5xx failures across %d credential slots; %d remaining credential slots not tested; no destructive action", outageSlots, remaining), 0, 0)
				break
			}
			continue // Lack of capability evidence never proves invalidity.
		}
		models, hints, catalogState, catalogReason := testCatalogWithHints(discoveryCtx, send)
		if catalogState == "invalid" {
			models, hints, catalogState, catalogReason = testCatalogWithHints(discoveryCtx, send)
		}
		routeHints = hints
		report("catalog", catalogState, catalogReason+"; "+lastRequest, 0, len(models))
		// A definitive catalog result overrides the outage classification.
		if slotOutage && catalogState != "unknown" {
			slotOutage = false
		}
		discoveryExhausted = discoveryExhausted || discoveryCtx.Err() != nil
		discoveryBudget -= time.Since(discoveryStart)
		cancelDiscovery()
		if keyStopReason != "" {
			if keyLimited {
				limitedKeys++
				if ignoreLimited(keyIndex, intValue(out.result["succeeded"])) {
					return out
				}
			}
			report("credential", "unknown", keyStopReason, 0, 0)
			continue
		}
		if slotOutage {
			outageSlots++
		} else {
			outageSlots = 0
		}
		if remaining := stopOnOutage(keyIndex); remaining > 0 {
			report("endpoint", "unknown", fmt.Sprintf("endpoint unavailable: repeated transport/5xx failures across %d credential slots; %d remaining credential slots not tested; no destructive action", outageSlots, remaining), 0, 0)
			break
		}
		if in.Checks.Models && !in.Checks.Responses {
			switch {
			case catalogState == "valid":
				validKeys++
			case catalogState == "invalid":
				invalidKeys++
			case key != "" && ev.rejected(0):
				invalidKeys++
				rejectedKeys++
				if in.Tasks.DeleteInvalid {
					out.removeKeys[key] = true
				}
				report("credential", stateRejected, fmt.Sprintf("credential rejected: %d explicit invalid-key replies and no accepted request", ev.rejections), 0, 0)
			}
			continue
		}
		if catalogState != "valid" {
			models = nil
		}
		if catalogState != "valid" || in.CacheResponses || in.Checks.TierModelsOnly {
			// Provider catalogs can omit working deployment aliases. The
			// availability scan covers configured routes as well as discovery.
			for _, model := range up.Models {
				raw := up.ModelAliases[model]
				if len(raw) == 0 {
					raw = []string{model}
				}
				models = append(models, raw...)
			}
		}
		models = normalizeStringList(models)
		if in.Checks.TierModelsOnly {
			selected := models[:0]
			for _, raw := range models {
				if in.tierRoutes[up.ID][raw] && !up.KeyModelBlocked(key, raw) {
					selected = append(selected, raw)
				}
			}
			models = selected
		}
		if contains := strings.ToLower(strings.TrimSpace(in.Checks.ModelContains)); contains != "" {
			selected := models[:0]
			for _, raw := range models {
				if strings.Contains(strings.ToLower(raw), contains) {
					selected = append(selected, raw)
				}
			}
			models = selected
		}
		sort.Strings(models)
		unselected := 0
		if in.Checks.MaxModels > 0 {
			total := len(models)
			models, selectedFamilies = s.selectTestModels(models, up, in.Checks.MaxModels, selectedFamilies)
			if len(selectedFamilies) == 0 {
				selectedFamilies = nil
			}
			unselected = total - len(models)
			out.result["selected_models"] = selectedFamilies
			out.result["unselected"] = intValue(out.result["unselected"]) + unselected
			report("selection", "unknown", fmt.Sprintf("up to %d best chat model families per upstream; %d raw routes selected for this credential, %d untested routes retained", in.Checks.MaxModels, len(models), unselected), 0, len(models))
		}
		skipReason := func(raw string) string {
			if embeddingAvailability(in, raw) && !hints[raw].unavailable {
				return ""
			}
			// Explicit Gemma availability selection includes ambiguous names
			// such as DiffusionGemma. Catalog modality evidence still wins;
			// embedding models continue to use their own operation.
			name := strings.ToLower(raw)
			explicitGemma := in.ReadOnly && in.Checks.ModelContains != "" && strings.Contains(name, "gemma") && !strings.Contains(name, "embed")
			switch {
			case raw == "*" || modelalias.IsMetaName(raw):
				return "non-chat or meta model"
			case hints[raw].nonChat || hints[raw].unavailable:
				return hints[raw].reason
			case nonChatModel(raw) && !explicitGemma:
				return "non-chat or meta model"
			}
			return ""
		}
		testable := 0
		for _, raw := range models {
			if skipReason(raw) == "" {
				testable++
				if isFree(raw) {
					freeTestable++
				}
			}
		}
		var operations []string
		for _, op := range []string{protocol.Chat, protocol.Messages} {
			if caps[op].Supported {
				operations = append(operations, op)
			}
		}
		for _, op := range []string{protocol.Chat, protocol.Messages} {
			if !caps[op].Supported && !caps[op].Unsupported {
				// An inconclusive schema probe can still hide a working operation.
				// Try it before deleting; only its success is definitive evidence.
				operations = append(operations, op)
			}
		}
		good, bad, skipped, unknown, restricted := 0, 0, 0, 0, 0
		limitedRoutes, paidUntested := 0, 0
		keyRejected := false
		fingerprint := config.KeyFingerprint(key)
		var pending []pendingModel
		stopRemaining := func(modelIndex int, check, reason string) {
			unknown += len(models) - modelIndex
			report(check, "unknown", reason, 0, len(models))
		}
		for modelIndex, raw := range models {
			activeModel = raw
			if ctx.Err() != nil {
				return out
			}
			if keyStopReason != "" {
				stopRemaining(modelIndex, "credential", keyStopReason+"; planned failures for this credential discarded")
				break
			}
			if key != "" && ev.rejected(testable) {
				keyRejected = true
				stopRemaining(modelIndex, "credential", "credential rejected by the provider; remaining models not tested")
				break
			}
			if unresponsive {
				stopRemaining(modelIndex, "endpoint", fmt.Sprintf("endpoint unresponsive: %d consecutive inference timeouts; remaining models not tested; no destructive action", unresponsiveAfter))
				break
			}
			if time.Since(start) > upstreamTestBudget {
				budgetExhausted = true
				stopRemaining(modelIndex, "endpoint", "upstream test time budget exhausted; remaining models not tested; no destructive action")
				break
			}
			state := "unknown"
			reason := "no compatible operation available within discovery budget"
			routeLimited := false
			if why := skipReason(raw); why != "" {
				state, reason = "skipped", why
			} else if paidLimited && !isFree(raw) {
				reason = "metered model not tested: the credential has no credits for paid models; retained"
				paidUntested++
			} else if modelTimeouts[raw] >= 2 {
				reason = "timed out with two earlier credentials of this upstream; not retried; retained"
			} else if embeddingAvailability(in, raw) {
				state, reason = testEmbeddingResponse(keyCtx, send, raw)
			} else if len(operations) > 0 {
				state = "invalid"
				var unconfirmed []string
				// recheckable stays true while every attempt failed as a route
				// failure, confirmed or still awaiting protocol confirmation.
				recheckable := true
				modelTimedOut, modelAnswered = false, false
				for _, op := range operations {
					lastLimitScope = limitAccount // a limit disguised as a reply stays credential-wide
					attempt, attemptReason := testModelResponse(keyCtx, send, op, raw, in.Checks.Mode)
					if attempt == stateRejected && ev.inferRejected < 2 && keyStopReason == "" {
						// Confirm a refusal with a fresh request before it can count twice.
						report("response "+op, "unconfirmed", attemptReason+"; "+lastRequest+"; confirmation required", modelIndex+1, len(models))
						attempt, attemptReason = testModelResponse(keyCtx, send, op, raw, in.Checks.Mode)
					}
					// A second independent failure on every supported protocol is
					// required before persisting a route block.
					if attempt == "invalid" {
						if caps[op].Supported || opConfirmed[op] {
							report("response "+op, "unconfirmed", attemptReason+"; "+lastRequest+"; confirmation required", modelIndex+1, len(models))
							attempt, attemptReason = testModelResponse(keyCtx, send, op, raw, in.Checks.Mode)
							recheckable = recheckable && attempt == "invalid"
						} else {
							unconfirmed = append(unconfirmed, op)
							attempt = "unknown"
							attemptReason = "model failure on a protocol not yet confirmed by any completion; re-checked if it is confirmed later"
						}
					} else {
						recheckable = false
					}
					if attempt == stateLimited && keyStopReason == "" {
						switch lastLimitScope {
						case limitRoute, limitPool:
							routeLimited = true
							if lastLimitScope == limitRoute {
								routeLimits++
							}
							attemptReason = "rate limit or quota for this model only; the credential's other models are still tested; retained"
						case limitPaid:
							paidLimited = true
							attemptReason = "credits exhausted for metered models; free models of the credential are still tested; retained"
						default:
							keyLimited = true
							keyStopReason = "quota or rate limit (including daily/weekly limits); remaining checks skipped and credential retained"
						}
					}
					reason = attemptReason + "; " + lastRequest
					report("response "+op, attempt, reason, modelIndex+1, len(models))
					if keyStopReason != "" || attempt == stateLimited {
						state = "unknown"
						break
					}
					if attempt == "valid" {
						state = "valid"
						if in.CacheResponses {
							// Only a validated nonce reply is evidence. Catalog listings,
							// error envelopes and timeouts never warm the routing cache.
							if err := s.Cfg.RecordCachedModelRoute(up, protocol.Format(op), raw, raw, fingerprint); err != nil {
								addCount("cache_errors", 1)
								report("cache", "unknown", "response verified but cache persistence failed", modelIndex+1, len(models))
							} else {
								addCount("cached_responses", 1)
							}
						}
						break
					}
					switch {
					case attempt == "unknown" || attempt == stateRejected || state == "unknown":
						state = "unknown"
					case attempt == "skipped" && state != stateRestricted:
						state = "skipped"
					case attempt == stateRestricted:
						state = stateRestricted
					}
				}
				if state == "unknown" && keyStopReason == "" && len(unconfirmed) > 0 && recheckable {
					pending = append(pending, pendingModel{index: modelIndex, raw: raw, ops: unconfirmed})
				}
				if modelTimedOut && !modelAnswered && state == "unknown" {
					modelTimeouts[raw]++
				}
				if consecutiveTimeouts >= unresponsiveAfter {
					unresponsive = true
				}
			}
			if routeLimited {
				limitedRoutes++
			} else if state == "valid" || state == "invalid" || state == stateRestricted {
				routeLimits = 0
			}
			switch state {
			case "valid":
				good++
				out.working[fingerprint] = append(out.working[fingerprint], raw)
				out.verifiedAt = time.Now()
			case "invalid":
				bad++
				out.blocked[fingerprint] = append(out.blocked[fingerprint], raw)
			case "skipped":
				skipped++
			case stateRestricted:
				restricted++
			default:
				unknown++
			}
			// Never send response bodies, credentials, URLs or provider error messages.
			report("model summary", state, reason, modelIndex+1, len(models))
		}
		// Failures that arrived before any completion proved their protocol are
		// re-checked once now that the protocol is confirmed; otherwise retained.
		for _, p := range pending {
			activeModel = p.raw
			if keyStopReason != "" || ctx.Err() != nil || key != "" && ev.rejected(testable) {
				break
			}
			confirmed := true
			for _, op := range p.ops {
				if !opConfirmed[op] {
					confirmed = false
					break
				}
			}
			if !confirmed {
				continue
			}
			state, reason := "invalid", ""
			for _, op := range p.ops {
				attempt, attemptReason := testModelResponse(keyCtx, send, op, p.raw, in.Checks.Mode)
				reason = attemptReason + "; " + lastRequest + "; protocol confirmed by another completion"
				report("response "+op, attempt, reason, p.index+1, len(models))
				if attempt != "invalid" {
					state = "unknown"
					break
				}
			}
			if keyStopReason != "" || state != "invalid" {
				continue
			}
			unknown--
			bad++
			out.blocked[fingerprint] = append(out.blocked[fingerprint], p.raw)
			report("model summary", state, reason, p.index+1, len(models))
		}
		if keyStopReason == "" && good == 0 && bad == 0 && (paidLimited || limitedRoutes > 0) {
			// Nothing answered beyond route-scoped limits and spent credits.
			keyLimited = true
			keyStopReason = "quota or rate limit on every tested route, including spent credits for paid models; credential retained"
			report("credential", "unknown", keyStopReason, 0, len(models))
		}
		if keyStopReason != "" {
			if keyLimited {
				limitedKeys++
				if ignoreLimited(keyIndex, intValue(out.result["succeeded"])+good) {
					return out
				}
			}
			delete(out.blocked, fingerprint)
			unknown += bad
			bad = 0
		}
		if key != "" && keyStopReason == "" && !keyRejected && ev.rejected(testable) {
			keyRejected = true
		}
		if keyRejected {
			// The key itself is refused: remove the credential rather than
			// blocking each of its routes one by one.
			rejectedKeys++
			invalidKeys++
			out.removeKeys[key] = true
			delete(out.blocked, fingerprint)
			delete(out.working, fingerprint)
			unknown += bad
			bad = 0
			report("credential", stateRejected, fmt.Sprintf("credential rejected: %d explicit invalid-key replies and no accepted request; the key is removed", ev.rejections), 0, len(models))
		} else {
			if good > 0 {
				validKeys++
			}
			if bad > 0 && good == 0 && skipped == 0 && restricted == 0 && unknown == 0 && unselected == 0 && catalogState == "valid" {
				invalidKeys++
				out.removeKeys[key] = true
			} else if keyStopReason == "" && good == 0 && catalogState == "invalid" && in.Checks.Models {
				invalidKeys++
			}
		}
		addCount("tested", good+bad+unknown)
		addCount("skipped", skipped)
		addCount("restricted", restricted)
		addCount("blocked", bad)
		addCount("succeeded", good)
		addCount("unknown", unknown)
		addCount("limited_routes", limitedRoutes)
		addCount("paid_untested", paidUntested)
		for _, field := range []string{"tested", "skipped", "blocked", "succeeded", "unknown"} {
			out.result[field] = intValue(out.result[field])
		}
	}
	out.result["valid_keys"] = validKeys
	out.result["invalid_keys"] = invalidKeys
	out.result["limited_keys"] = limitedKeys
	out.result["rejected_keys"] = rejectedKeys
	out.invalid = invalidKeys == len(keys)
	if validKeys > 0 {
		out.result["ok"], out.result["valid"] = true, "yes"
		out.result["detail"] = "Valid catalog evidence only; inference and model availability were not verified. Unconfirmed keys are retained."
		if in.Checks.Responses {
			out.result["detail"] = "Unique response challenge passed for at least one model/key pair, not proof every pair works or of model identity. Unconfirmed models and keys are retained."
			if in.Checks.Mode == testCreateFile {
				out.result["detail"] = "OpenCode file tool call validated and a temporary file created, read back and removed for at least one model/key pair. Text-only responses do not pass this agent test."
			} else if in.Checks.Mode == testToolCall {
				out.result["detail"] = "Structured tool call and randomized task result validated for at least one model/key pair. No files written or external actions executed."
			}
		}
		if !in.Checks.Models && !in.Checks.Responses {
			out.result["detail"] = "Valid capability evidence only; authentication and model availability were not verified. No inference or config edits."
		}
	} else if out.invalid {
		out.result["valid"] = "no"
		out.result["detail"] = "Confirmed invalid: every credential was rejected, returned an empty catalog, or had all advertised supported models repeatedly fail."
		if rejectedKeys == len(keys) {
			out.result["detail"] = "Confirmed invalid: the provider explicitly rejected every credential (invalid, revoked or expired key)."
		}
	} else if len(out.blocked) > 0 {
		out.result["detail"] = "Not verified as a whole. Unknown models and keys are retained; individually confirmed model failures are blocked."
	}
	if rejectedKeys > 0 && !out.invalid {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + fmt.Sprintf(" %s explicitly rejected by the provider and removed.", describeCount(rejectedKeys, "credential was", "credentials were"))
	}
	if endpointStopped {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + " Endpoint unavailable: repeated transport/5xx failures across credential slots; untested keys are retained."
	}
	if unresponsive {
		out.result["endpoint_unresponsive"] = true
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + " Endpoint unresponsive: repeated inference timeouts; remaining models were not tested."
	}
	if budgetExhausted {
		out.result["budget_exhausted"] = true
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + " Upstream time budget exhausted; remaining models were not tested."
	}
	if discoveryExhausted {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + " Discovery budget exhausted or cancelled; remaining discovery checks are unverified."
	}
	if limitedKeys > 0 {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + " Quota/rate-limited credentials are retained, including daily and weekly limits."
	}
	if n := intValue(out.result["limited_routes"]); n > 0 {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + fmt.Sprintf(" %s rate-limited for that model only; retained.", describeCount(n, "route was", "routes were"))
	}
	if n := intValue(out.result["paid_untested"]); n > 0 {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + fmt.Sprintf(" %s not tested because the credential has no credits for paid models; free models were tested.", describeCount(n, "metered route was", "metered routes were"))
	}
	if r := intValue(out.result["restricted"]); r > 0 {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + fmt.Sprintf(" %s restricted by plan or entitlement; retained.", describeCount(r, "model/key pair is", "model/key pairs are"))
	}
	if in.Checks.MaxModels > 0 {
		out.result["detail"] = fmt.Sprint(out.result["detail"]) + " Sampled the best model families only; unselected routes are unverified and never count as failures."
	}
	return out
}

// rateLimitWait returns how long to pause before retrying a per-minute rate
// limit, honoring a short Retry-After. A long one means the limit will not
// clear within the test, so no retry happens.
func rateLimitWait(header http.Header) (time.Duration, bool) {
	wait := testRateLimitWait
	if value := strings.TrimSpace(header.Get("Retry-After")); value != "" {
		if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
			wait = time.Duration(seconds) * time.Second
		} else if date, err := http.ParseTime(value); err == nil {
			wait = time.Until(date)
		}
	}
	if wait > 30*time.Second {
		return 0, false
	}
	return max(250*time.Millisecond, wait), true
}

// endpointWideOutage reports whether one credential slot saw only
// endpoint-level failures: transport breakdowns or gateway 502/503/504 on
// every probed operation. Authentication, rate limits, other statuses, and
// any positive evidence never qualify; definitive catalog results are
// handled by the caller. Such outages are endpoint properties, not per-key
// evidence, so they never mark credentials invalid.
func endpointWideOutage(caps map[string]protocol.Evidence) bool {
	for _, op := range []string{protocol.Chat, protocol.Messages} {
		e := caps[op]
		switch {
		case e.Supported:
			return false
		case e.Source == "transport_failure":
		case e.Source == "server_error" && (e.Status == 502 || e.Status == 503 || e.Status == 504):
		default:
			return false
		}
	}
	return true
}

func intValue(v any) int { n, _ := v.(int); return n }

func testCatalog(ctx context.Context, send protocol.Send) ([]string, string, string) {
	models, _, state, reason := testCatalogWithHints(ctx, send)
	return models, state, reason
}

// testCatalogWithHints also returns per-model catalog metadata (non-chat
// modality, disabled or unavailable entries) for routes in a valid catalog.
func testCatalogWithHints(ctx context.Context, send protocol.Send) ([]string, map[string]catalogHint, string, string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var models []string
	var items []map[string]any
	op := "models"
	seen := map[string]bool{}
	concrete := 0 // entries other than the wildcard or meta routers such as "auto"
	for page := 0; page < 100; page++ {
		resp, err := send(ctx, op, nil)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
				return nil, nil, "unknown", "catalog deadline exceeded; retained"
			}
			return nil, nil, "unknown", "catalog request failed; retained"
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
		resp.Body.Close()
		if ctx.Err() != nil {
			return nil, nil, "unknown", "catalog deadline exceeded or cancelled while reading; retained"
		}
		if testRequestLimited(resp.StatusCode, b) {
			return nil, nil, "unknown", "catalog quota or rate limit; retained"
		}
		if err != nil || len(b) > 4<<20 || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, nil, "unknown", "catalog HTTP/read/size failure; retained"
		}
		var list struct {
			upstreamModelList
			HasMore    bool            `json:"has_more"`
			LastID     string          `json:"last_id"`
			Error      json.RawMessage `json:"error"`
			Total      int             `json:"total"`
			TotalCount int             `json:"total_count"`
		}
		if json.Unmarshal(b, &list) != nil || list.Data == nil || len(list.Error) > 0 && string(list.Error) != "null" {
			return nil, nil, "unknown", "not a model catalog (invalid JSON, missing data, or error envelope)"
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(b, &fields)
		for _, name := range []string{"next", "next_page", "next_cursor", "next_page_token", "continuation_token", "pagination"} {
			value := string(fields[name])
			if value != "" && value != "null" && value != `""` && value != "false" {
				return nil, nil, "unknown", "unsupported pagination; incomplete catalog"
			}
		}
		for _, item := range list.Data {
			id, ok := item["id"].(string)
			if !ok || strings.TrimSpace(id) == "" {
				return nil, nil, "unknown", "invalid model identifier in catalog"
			}
			// Meta routers ("auto", "openrouter/auto") are listed by many real
			// gateways; they are skipped when testing, not a broken catalog.
			if id != "*" && !modelalias.IsMetaName(id) {
				concrete++
			}
		}
		models = append(models, normalizeDiscoveredModels(list.upstreamModelList)...)
		items = append(items, list.Data...)
		if len(models) > 100000 {
			return nil, nil, "unknown", "catalog model limit exceeded"
		}
		if !list.HasMore {
			if list.Total > len(models) || list.TotalCount > len(models) {
				return nil, nil, "unknown", "catalog count indicates missing models"
			}
			if len(models) == 0 {
				return nil, nil, "invalid", "complete empty catalog"
			}
			if concrete == 0 {
				return nil, nil, "unknown", "catalog lists only wildcard or meta model names"
			}
			return normalizeStringList(models), catalogHints(items), "valid", "nonempty complete catalog; inference not verified"
		}
		if list.LastID == "" || seen[list.LastID] {
			return nil, nil, "unknown", "missing or repeated pagination cursor"
		}
		seen[list.LastID] = true
		op = "models?after_id=" + url.QueryEscape(list.LastID)
	}
	return nil, nil, "unknown", "catalog page limit exceeded"
}

// cannedGatewayPatterns are signatures of fake "gateway" services that reply
// to every prompt with a fixed template instead of model output. Matched
// case-insensitively against generated text, never metadata or error fields.
var cannedGatewayPatterns = []string{
	"successfully processed prompt",
	"gateway status: operational",
	"9router gateway",
	// Motivational-quote injection: autoapp.biz.id and similar gateways return
	// a rotating set of classic inspirational quotes regardless of the prompt.
	"live the life you have imagined",
	"your only limit is your mind",
	"you are capable of amazing things",
	"every day is a new chance to grow stronger",
	"happiness is not something ready made",
	"believe you can and you're halfway there",
	"the secret of getting ahead is getting started",
	"it always seems impossible until it's done",
	"the future belongs to those who believe",
	"act as if what you do makes a difference",
	"success is not final, failure is not fatal",
	"in the middle of every difficulty lies opportunity",
}

// cannedMotivationalResponse matches the broader class of fake gateways that
// inject inspirational quotes into ordinary chat completions. The phrases are
// distinctive enough that they never appear in legitimate task responses.
var cannedMotivationalResponse = regexp.MustCompile(
	`(?i)(` +
		`your (only |true )?(limit|limitation)s? (is|are) (your|the) mind|` +
		`live the life you (have imagined|dream|want)|` +
		`you are capable of (amazing|great|incredible|extraordinary) things|` +
		`every day is a new (chance|opportunity) to (grow|be better|start over)|` +
		`happiness is not (something )?ready[- ]made|` +
		`believe (in yourself|you can)|you('re| are) halfway there|` +
		`the secret of getting ahead|` +
		`act as if what you do makes a difference|` +
		`success is not final.*failure is not fatal|` +
		`in the middle of every difficulty lies opportunity|` +
		`the future belongs to those who believe|` +
		`it always seems impossible until it('?s| is) done` +
		`)`,
)

func cannedGatewayResponse(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	for _, pattern := range cannedGatewayPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	// Regex catches variants and paraphrases not covered by the exact list.
	return cannedMotivationalResponse.Match(body)
}

func nonChatModel(raw string) bool {
	s := strings.ToLower(raw)
	for _, token := range []string{"embedding", "embed-", "rerank", "whisper", "tts", "dall-e", "image", "moderation", "transcri", "stable-diffusion", "flux", "sora", "video"} {
		if strings.Contains(s, token) {
			return true
		}
	}
	// The shared catalog heuristic also knows ASR, speech, voice and audio
	// generation names; such routes cannot answer a chat probe.
	return !modelalias.IsChatModel(raw)
}

func testModelResponse(ctx context.Context, send protocol.Send, op, raw, mode string) (finalState string, finalReason string) {
	body, probe := newModelTestProbe(raw, mode)
	if op == protocol.Messages {
		var err error
		body, err = protocol.Request(body, "openai")
		if err != nil {
			return "skipped", "request conversion unsupported"
		}
	}
	turns := 1
	if probe.tool != "" {
		turns = maxProbeTurns
	}
	c, cancel := context.WithTimeout(ctx, time.Duration(turns)*testRequestTimeout)
	availability, _ := ctx.Value(availabilityScanKey{}).(bool)
	if availability {
		cancel()
		// The provider's timeout starts after Tor grants a background lease;
		// time spent yielding to live inference is bounded separately.
		c, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	mockTurns := 0
	rateRetried := false
	completionTokensRetried := false
	for turn := 0; turn < turns; turn++ {
		if c.Err() != nil {
			return "unknown", "agent conversation deadline exceeded or cancelled; retained"
		}
		requestCtx, requestCancel := context.WithTimeout(c, testRequestTimeout)
		if availability {
			requestCancel()
			requestCtx, requestCancel = proxy.WithBackgroundRequestTimeout(c, testRequestTimeout)
		}
		resp, err := send(requestCtx, op, body)
		if err != nil {
			requestCancel()
			if errors.Is(err, context.DeadlineExceeded) {
				return "unknown", "response deadline exceeded; retained"
			}
			return "unknown", "response request failed; retained"
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		readContextErr := requestCtx.Err()
		resp.Body.Close()
		requestCancel()
		if readContextErr != nil {
			return "unknown", "response deadline exceeded or cancelled while reading; retained"
		}
		if err != nil || len(b) > 1<<20 {
			return "unknown", "response body unreadable or too large; retained"
		}
		if op == protocol.Chat && !completionTokensRetried {
			if fixed, retry := proxy.CompletionTokensCompatibilityBody(resp.StatusCode, b, body); retry {
				completionTokensRetried = true
				body = fixed
				turn--
				continue
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// Status alone is never proof: auth, rate, server, HTML and generic
			// protocol errors cannot remove a credential or model by themselves.
			return classifyProviderFailure(resp.StatusCode, b, raw, probe.tool != "")
		}
		if testRequestLimited(resp.StatusCode, b) {
			return stateLimited, "quota or rate limit (including daily/weekly limits); retained"
		}
		turnResult := probe.inspect(op, b, raw)
		state, reason := turnResult.state, turnResult.reason
		if turnResult.disguised {
			// A gateway error sent as a reply ends the conversation. A disguised
			// per-minute limit gets the same single pause as an HTTP 429.
			if turnResult.rateOnly && !rateRetried {
				rateRetried = true
				timer := time.NewTimer(testRateLimitWait)
				select {
				case <-c.Done():
					timer.Stop()
					return "unknown", "agent conversation deadline exceeded or cancelled; retained"
				case <-timer.C:
				}
				turn--
				continue
			}
			return state, reason
		}
		if probe.tool != "" && (state == "invalid" || state == "unknown") {
			if turnResult.mock {
				mockTurns++
			}
			next, err := probe.continueAgent(op, body, b)
			if err != nil {
				return "unknown", "agent continuation unavailable or evidence limit reached; retained"
			}
			if next != nil {
				if turn+1 == turns {
					return probeTurnLimit(ctx, send, op, raw, probe.tool, mockTurns, turns)
				}
				body = next
				continue
			}
		}
		return state, reason
	}
	return "unknown", "agent conversation incomplete; retained"
}

// probeTurnLimit decides an agent conversation that never made the requested
// call. Repeatedly printed mock calls fail the tool test. Otherwise a fresh
// unique-response challenge separates a working chat model (retained) from an
// endpoint that ignores instructions altogether (fails like Only response).
func probeTurnLimit(ctx context.Context, send protocol.Send, op, raw, tool string, mockTurns, turns int) (string, string) {
	if mockTurns >= 2 {
		return "invalid", fmt.Sprintf("printed the %s call or result as text on %d of %d turns instead of making a structured call", tool, mockTurns, turns)
	}
	state, reason := testModelResponse(ctx, send, op, raw, testOnlyResponse)
	switch state {
	case "valid":
		return "unknown", fmt.Sprintf("agent turn limit reached without a %s call; a fresh unique-response challenge passed, so plain chat works; retained", tool)
	case "invalid":
		return "invalid", fmt.Sprintf("no %s call within %d turns and a fresh unique-response challenge failed (%s)", tool, turns, reason)
	}
	return state, "agent turn limit reached before the requested action; follow-up response challenge inconclusive (" + reason + ")"
}

// commitUpstreamTests applies the planned changes upstream by upstream. An
// upstream whose tested settings changed during the run, or that newly hit a
// quota or rate limit, is reported as a conflict and left untouched; the
// rest still commit. Only a change to global test inputs aborts everything.
func (s *Server) commitUpstreamTests(ctx context.Context, snapshot *config.Config, in upstreamTestRequest, outcomes []upstreamTestOutcome) (int, []map[string]any, error) {
	conflicts := []map[string]any{}
	if in.ReadOnly {
		return 0, conflicts, ctx.Err()
	}
	if ctx.Err() != nil {
		return 0, conflicts, ctx.Err()
	}
	type plan struct {
		before      *config.Upstream
		remove      bool
		removeKeys  map[string]bool
		block       map[string][]string
		unblock     map[string][]string
		disable     bool
		hide        bool
		removeEmpty bool
	}
	var plans []plan
	for _, out := range outcomes {
		if out.ignored {
			continue
		}
		p := plan{before: out.up}
		if in.Checks.Responses {
			// Keep only effective edits so an unchanged result never rewrites
			// the configuration: new blocks, and clears of existing blocks.
			p.block, p.unblock = map[string][]string{}, map[string][]string{}
			for hash, routes := range out.blocked {
				for _, raw := range routes {
					if !containsString(out.up.KeyBlockedModels[hash], raw) {
						p.block[hash] = append(p.block[hash], raw)
					}
				}
			}
			for hash, routes := range out.working {
				for _, raw := range routes {
					if containsString(out.up.KeyBlockedModels[hash], raw) {
						p.unblock[hash] = append(p.unblock[hash], raw)
					}
				}
			}
		}
		applyKeys := in.Checks.Responses || in.Tasks.DeleteInvalid
		if out.invalid {
			switch {
			case in.Tasks.DeleteInvalid:
				p.remove = true
			case in.Tasks.DisableInvalid:
				// Keep the credentials of a disabled upstream so the task stays
				// reversible; removing all of them would delete it instead.
				p.disable, applyKeys = true, false
			case in.Tasks.HideInvalid:
				p.hide, applyKeys = true, false
			}
		}
		if applyKeys && len(out.removeKeys) > 0 {
			p.removeKeys = out.removeKeys
			p.removeEmpty = out.removeKeys[""]
		}
		if !p.remove && !p.disable && !p.hide && len(p.removeKeys) == 0 && len(p.block) == 0 && len(p.unblock) == 0 {
			continue
		}
		plans = append(plans, p)
	}
	if len(plans) == 0 {
		return 0, conflicts, nil
	}
	changed := 0
	err := s.Cfg.Update(func(c *config.Config) error {
		changed = 0
		conflicts = conflicts[:0]
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !reflect.DeepEqual(testProxyInputs(c.Proxies), testProxyInputs(snapshot.Proxies)) || c.ModelDiscovery.IgnoreCertErrors != snapshot.ModelDiscovery.IgnoreCertErrors {
			return errors.New("configuration changed during testing; no test changes were applied, run again")
		}
		current := map[string]*config.Upstream{}
		for _, up := range c.Upstreams {
			current[up.ID] = up
		}
		removed := map[*config.Upstream]bool{}
		for _, p := range plans {
			latest := current[p.before.ID]
			if latest == nil {
				conflicts = append(conflicts, map[string]any{"id": p.before.ID, "reason": "upstream was removed during the test; no change applied"})
				continue
			}
			if reason := testInputsChanged(p.before, latest); reason != "" {
				conflicts = append(conflicts, map[string]any{"id": p.before.ID, "reason": reason + "; no change applied to this upstream"})
				continue
			}
			original := *latest
			original.APIKeys = append([]string(nil), latest.APIKeys...)
			original.KeyBlockedModels = config.CloneModelAliases(latest.KeyBlockedModels)
			if len(original.KeyBlockedModels) == 0 {
				original.KeyBlockedModels = nil
			}
			if p.remove || p.removeEmpty {
				removed[latest] = true
				changed++
				continue
			}
			if len(p.removeKeys) > 0 {
				keys := []string{}
				for _, key := range latest.APIKeys {
					if p.removeKeys[key] {
						delete(latest.KeyBlockedModels, config.KeyFingerprint(key))
					} else {
						keys = append(keys, key)
					}
				}
				latest.APIKeys = keys
				if len(keys) == 0 && (latest.AuthMode == "" || latest.AuthMode == "swap") {
					// A keyless swap upstream would forward client credentials.
					removed[latest] = true
					changed++
					continue
				}
			}
			present := map[string]bool{}
			for _, key := range config.NormalizeAPIKeys(latest.APIKeys) {
				present[config.KeyFingerprint(key)] = true
			}
			present[config.KeyFingerprint("")] = len(latest.APIKeys) == 0 || latest.AuthMode == "none" || latest.AuthMode == "oauth"
			for hash, routes := range p.unblock {
				good := map[string]bool{}
				for _, raw := range routes {
					good[raw] = true
				}
				var remaining []string
				for _, raw := range latest.KeyBlockedModels[hash] {
					if !good[raw] {
						remaining = append(remaining, raw)
					}
				}
				if len(remaining) == 0 {
					delete(latest.KeyBlockedModels, hash)
				} else {
					latest.KeyBlockedModels[hash] = remaining
				}
			}
			for hash, routes := range p.block {
				if !present[hash] {
					continue
				}
				if latest.KeyBlockedModels == nil {
					latest.KeyBlockedModels = map[string][]string{}
				}
				latest.KeyBlockedModels[hash] = normalizeStringList(append(latest.KeyBlockedModels[hash], routes...))
			}
			if len(latest.KeyBlockedModels) == 0 {
				latest.KeyBlockedModels = nil
			}
			if p.disable {
				latest.Enabled = false
			}
			if p.hide {
				latest.HiddenInvalid = true
			}
			if !reflect.DeepEqual(&original, latest) {
				changed++
			}
		}
		if len(removed) > 0 {
			remaining := make([]*config.Upstream, 0, len(c.Upstreams))
			for _, up := range c.Upstreams {
				if !removed[up] {
					remaining = append(remaining, up)
				}
			}
			c.Upstreams = remaining
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if changed == 0 {
			return errNoTestChanges // Conflicts only: keep the published config.
		}
		return nil
	})
	if errors.Is(err, errNoTestChanges) {
		return 0, conflicts, nil
	}
	if err != nil {
		return 0, []map[string]any{}, err
	}
	return changed, conflicts, nil
}

var errNoTestChanges = errors.New("no test changes")

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// testProxyInputs keeps the proxy settings that shape test traffic and drops
// health telemetry that background checks refresh constantly.
func testProxyInputs(p config.ProxyCfg) any {
	urls := []string{}
	for _, entry := range p.List {
		if entry != nil && !entry.Excluded {
			urls = append(urls, entry.URL)
		}
	}
	sort.Strings(urls)
	return []any{p.Enabled, urls}
}

// testInputsChanged reports why a plan made from the tested snapshot would be
// stale. Health telemetry, credential order and ordinary cooldowns change with
// live traffic and are ignored; a newly observed quota or rate limit is not.
func testInputsChanged(before, now *config.Upstream) string {
	b, n := *before, *now
	b.Health, n.Health = nil, nil
	b.APIKeys = append([]string(nil), before.APIKeys...)
	n.APIKeys = append([]string(nil), now.APIKeys...)
	sort.Strings(b.APIKeys)
	sort.Strings(n.APIKeys)
	if len(b.KeyBlockedModels) == 0 {
		b.KeyBlockedModels = nil
	}
	if len(n.KeyBlockedModels) == 0 {
		n.KeyBlockedModels = nil
	}
	if !reflect.DeepEqual(b, n) {
		return "upstream settings or credentials changed during the test"
	}
	return ""
}
