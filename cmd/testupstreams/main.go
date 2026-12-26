package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"aisense/internal/admin"
	"aisense/internal/config"
	"aisense/internal/modelalias"
)

type checks struct {
	Models        bool   `json:"models"`
	Responses     bool   `json:"responses"`
	Mode          string `json:"mode"`
	MaxModels     int    `json:"max_models"`
	ModelContains string `json:"model_contains,omitempty"`
}
type counts struct {
	Total        int `json:"total"`
	Completed    int `json:"completed"`
	OK           int `json:"ok_count"`
	Failed       int `json:"fail_count"`
	Unknown      int `json:"unknown_count"`
	Ignored      int `json:"ignored_count"`
	Requests     int `json:"requests"`
	Changed      int `json:"changed"`
	RejectedKeys int `json:"rejected_keys"`
	LimitedKeys  int `json:"limited_keys"`
}
type diagnostic struct {
	Model      string `json:"model,omitempty"`
	ID         string `json:"id,omitempty"`
	Check      string `json:"check,omitempty"`
	Valid      string `json:"valid,omitempty"`
	KeyIndex   int    `json:"key_index,omitempty"`
	KeyTotal   int    `json:"key_total,omitempty"`
	ModelIndex int    `json:"model_index,omitempty"`
	ModelTotal int    `json:"model_total,omitempty"`
	Requests   int    `json:"requests,omitempty"`
}
type result struct {
	diagnostic
	IgnoredLimited       bool         `json:"ignored_limited"`
	LimitedKeys          int          `json:"limited_keys"`
	RejectedKeys         int          `json:"rejected_keys"`
	ValidKeys            int          `json:"valid_keys"`
	InvalidKeys          int          `json:"invalid_keys"`
	Unselected           int          `json:"unselected"`
	Selected             []string     `json:"selected_models,omitempty"`
	OK                   bool         `json:"ok"`
	Tested               int          `json:"tested"`
	Skipped              int          `json:"skipped"`
	Restricted           int          `json:"restricted"`
	Blocked              int          `json:"blocked"`
	Succeeded            int          `json:"succeeded"`
	Unknown              int          `json:"unknown"`
	LimitedRoutes        int          `json:"limited_routes,omitempty"`
	PaidUntested         int          `json:"paid_untested,omitempty"`
	EndpointUnresponsive bool         `json:"endpoint_unresponsive,omitempty"`
	BudgetExhausted      bool         `json:"budget_exhausted,omitempty"`
	Diagnostics          []diagnostic `json:"diagnostics,omitempty"`
}

// conflict is an upstream whose planned changes were skipped because its
// tested settings changed during the run. Reasons are reduced to categories.
type conflict struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func (c *conflict) sanitize() {
	c.ID = safe(c.ID)
	switch {
	case strings.HasPrefix(c.Reason, "upstream was removed"):
		c.Reason = "removed"
	case strings.HasPrefix(c.Reason, "upstream settings or credentials changed"):
		c.Reason = "changed"
	case strings.HasPrefix(c.Reason, "a new quota or rate limit"):
		c.Reason = "new_limit"
	default:
		c.Reason = "other"
	}
}

type event struct {
	counts
	Type       string     `json:"type"`
	Checks     *checks    `json:"checks"`
	Result     *result    `json:"result"`
	Conflicts  []conflict `json:"conflicts"`
}
type upstream struct {
	ID        string `json:"id"`
	Enabled   bool   `json:"enabled"`
	Keys      int    `json:"credential_slots"`
	KeyBlocks int    `json:"key_model_block_entries"`
}
type cleanup struct {
	RemovedIDs        []string `json:"removed_upstream_ids"`
	NetKeysRemoved    int      `json:"net_credential_slots_removed"`
	NetKeyBlocksAdded int      `json:"net_key_model_block_entries_added"`
}
type report struct {
	ReadOnly        bool         `json:"read_only,omitempty"`
	ModelResults    []diagnostic `json:"model_results,omitempty"`
	State           string       `json:"state"`
	Updated         time.Time    `json:"updated"`
	Checks          checks       `json:"checks"`
	IncludeDisabled bool         `json:"include_disabled"`
	IgnoreLimited   bool         `json:"ignore_limited"`
	IDs             []string     `json:"requested_ids,omitempty"`
	CommitConfirmed bool         `json:"commit_confirmed"`
	Counts          counts       `json:"summary"`
	Before          []upstream   `json:"before,omitempty"`
	After           []upstream   `json:"after,omitempty"`
	Results         []result     `json:"results"`
	Progress        *diagnostic  `json:"progress,omitempty"`
	Conflicts       []conflict   `json:"conflicts,omitempty"`
	Cleanup         *cleanup     `json:"observed_cleanup,omitempty"`
}

func safe(s string) string {
	if len(s) > 180 || strings.ContainsAny(s, "?@\\") || strings.Contains(s, "://") || strings.Contains(strings.ToLower(s), "www.") || strings.ContainsFunc(s, unicode.IsControl) {
		h := sha256.Sum256([]byte(s))
		return fmt.Sprintf("redacted-%x", h[:8])
	}
	return s
}
func (d *diagnostic) sanitize() {
	d.ID = safe(d.ID)
	if d.Model != "" {
		d.Model = safe(d.Model)
	}
	for _, s := range []*string{&d.Check, &d.Valid} {
		switch *s {
		case "", "yes", "no", "unknown", "ignored", "valid", "invalid", "skipped", "unconfirmed", "unsupported", "schema only", "rejected", "limited", "restricted", "catalog", "credential", "endpoint", "selection", "model summary", "capability chat/completions", "capability messages", "response chat/completions", "response messages":
		default:
			*s = "unrecognized"
		}
	}
}
func save(path string, r *report) error {
	r.Updated = time.Now().UTC()
	b, _ := json.MarshalIndent(r, "", "  ")
	f, err := os.CreateTemp(filepath.Dir(path), ".testupstreams-*") // New inode, mode 0600, including replacements.
	if err != nil {
		return errors.New("report creation failed")
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		return errors.New("report replacement failed")
	}
	return nil
}
func freshCode(ctx context.Context, a config.AdminCfg) (string, error) {
	for a.TOTPSecret != "" {
		now := time.Now()
		code := admin.TOTPCode(a.TOTPSecret, now)
		if code == "" {
			return "", errors.New("invalid admin two-factor configuration")
		}
		if now.Unix()/30 > a.TOTPLastCounter {
			return code, nil
		}
		timer := time.NewTimer(time.Until(now.Truncate(30 * time.Second).Add(30 * time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return "", nil
}
func preview(c config.Config, path string, w io.Writer) error {
	total, enabled, slots, pairs := 0, 0, 0, 0
	all := map[string]bool{}
	for _, u := range c.Upstreams {
		if u == nil {
			continue
		}
		total++
		if u.Enabled {
			enabled++
		}
		slots += len(u.APIKeys)
		for _, m := range modelalias.Build(u.Models, u.ModelAliases).Models {
			if modelalias.SelectableModel(m) && modelalias.FamilyKey(m) != "" {
				all[modelalias.FamilyKey(m)] = true
				pairs++
			}
		}
	}
	var cache struct {
		FetchedAt time.Time                          `json:"fetched_at"`
		Prices    map[string]struct{ Source string } `json:"prices"`
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "tier-pricing.json"))
	sources, age, ranked := map[string]bool{}, int64(-1), 0
	if err == nil && json.Unmarshal(data, &cache) == nil {
		ranked = len(cache.Prices)
		for _, e := range cache.Prices {
			sources[e.Source] = true
		}
		delete(sources, "")
		if !cache.FetchedAt.IsZero() {
			age = int64(time.Since(cache.FetchedAt).Seconds())
		}
	}
	return json.NewEncoder(w).Encode(map[string]any{"total_upstreams": total, "enabled_upstreams": enabled, "disabled_upstreams": total - enabled, "credential_slots": slots, "configured_canonical_chat_families": len(all), "configured_canonical_chat_pairs": pairs, "cached_ranking_families": ranked, "cached_ranking_sources": len(sources), "cached_ranking_age_seconds": age})
}
func run(ctx context.Context, args []string, w io.Writer) (err error) {
	f := flag.NewFlagSet("testupstreams", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	path := f.String("config", "config.json", "read-only app configuration")
	mode := f.String("mode", "create_file", "list_models, only_response, tool_call or create_file")
	maxModels := f.Int("max-models", 5, "best unique chat families per upstream: 0=all, 1..8=limited")
	ignoreLimited := f.Bool("ignore-limited", true, "skip known or newly rate/quota-limited upstreams without changes")
	readOnly := f.Bool("read-only", false, "report availability without deleting, blocking or changing routes and credentials")
	modelContains := f.String("model-contains", "", "case-insensitive model name filter for read-only response checks")
	ids := f.String("ids", "", "optional comma-separated upstream IDs; omitted tests all")
	confirm := f.Bool("confirm", false, "authorize HTTP batch inference and server cleanup")
	out := f.String("out", "upstream-test-report.json", "atomic, credential-free JSON report")
	inspect := f.Bool("preview", false, "configured inventory and cached ranking counts only; no HTTP or report")
	timeout := f.Duration("timeout", 60*time.Minute, "overall timeout, including two-factor wait")
	if e := f.Parse(args); e == flag.ErrHelp {
		f.SetOutput(w)
		f.PrintDefaults()
		return nil
	} else if e != nil || f.NArg() != 0 || (*mode != "list_models" && *mode != "only_response" && *mode != "tool_call" && *mode != "create_file") || *maxModels < 0 || *maxModels > 8 || *timeout <= 0 {
		return errors.New("invalid arguments; use -help")
	}
	if !*inspect && !*confirm {
		return errors.New("-confirm is required before admin requests and cleanup")
	}
	if *modelContains != "" && (!*readOnly || *mode == "list_models" || len(*modelContains) > 100 || strings.ContainsAny(*modelContains, "\r\n")) {
		return errors.New("-model-contains requires read-only response checks")
	}
	requestedIDs := []string{}
	wanted := map[string]bool{}
	if *ids != "" {
		for _, value := range strings.Split(*ids, ",") {
			id := strings.TrimSpace(value)
			if id != "" && !wanted[safe(id)] {
				wanted[safe(id)] = true
				requestedIDs = append(requestedIDs, id)
			}
		}
		if len(requestedIDs) == 0 {
			return errors.New("-ids must contain at least one upstream ID")
		}
	}
	data, e := config.ReadFile(*path)
	var c config.Config
	if e != nil || json.Unmarshal(data, &c) != nil {
		return errors.New("cannot read configuration")
	}
	if *inspect {
		return preview(c, *path, w)
	}
	a := c.Server.Admin
	if a.Port < 1 || a.Port > 65535 || a.Username == "" || a.Password == "" {
		return errors.New("invalid admin listener or credentials configuration")
	}
	cfgPath, _ := filepath.Abs(*path)
	reportPath, e := filepath.Abs(*out)
	credentialPath := strings.TrimSuffix(cfgPath, filepath.Ext(cfgPath)) + ".credentials.vault"
	if e != nil || strings.EqualFold(reportPath, cfgPath) || strings.EqualFold(reportPath, credentialPath) || os.MkdirAll(filepath.Dir(reportPath), 0700) != nil {
		return errors.New("invalid report destination")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, ResponseHeaderTimeout: 30 * time.Second}, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }} // No environment proxy or redirects.
	defer client.CloseIdleConnections()
	base := url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", a.Port), Path: strings.TrimSuffix(config.NormalizeAdminPath(a.Path), "/") + "/admin/api/"}
	request := func(method, op string, body any) (*http.Response, error) {
		dest := base
		dest.Path += op
		if dest.Scheme != "http" || !net.ParseIP(dest.Hostname()).IsLoopback() || dest.User != nil || dest.RawQuery != "" || dest.Fragment != "" {
			return nil, errors.New("unsafe admin destination")
		}
		var reader io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, dest.String(), reader)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Aisense-Request", "1")
		req.Header.Set("Accept", "application/x-ndjson")
		resp, e := client.Do(req)
		if e != nil {
			return nil, errors.New("admin request failed or cancelled")
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("admin request failed (HTTP %d)", resp.StatusCode)
		}
		return resp, nil
	}
	state := func() ([]upstream, error) {
		resp, e := request(http.MethodGet, "state", nil)
		if e != nil {
			return nil, e
		}
		defer resp.Body.Close()
		var wire struct {
			Upstreams []*struct {
				ID               string
				Enabled          bool
				APIKeys          []json.RawMessage            `json:"api_keys"`
				KeyBlockedModels map[string][]json.RawMessage `json:"key_blocked_models"`
			}
		}
		d := json.NewDecoder(io.LimitReader(resp.Body, 32<<20))
		if d.Decode(&wire) != nil || wire.Upstreams == nil || d.Decode(new(any)) != io.EOF {
			return nil, errors.New("invalid admin state")
		}
		ups := []upstream{}
		for _, u := range wire.Upstreams {
			if u != nil {
				n := 0
				for _, blocks := range u.KeyBlockedModels {
					n += len(blocks)
				}
				ups = append(ups, upstream{safe(u.ID), u.Enabled, len(u.APIKeys), n})
			}
		}
		return ups, nil
	}
	r := report{State: "running", Checks: checks{Models: *mode == "list_models", Responses: *mode != "list_models", Mode: *mode, MaxModels: *maxModels}, IncludeDisabled: true, IgnoreLimited: *ignoreLimited, Results: []result{}}
	r.ReadOnly = *readOnly
	r.Checks.ModelContains = strings.TrimSpace(*modelContains)
	if *mode == "list_models" {
		r.Checks.MaxModels = 0
	}
	for _, id := range requestedIDs {
		r.IDs = append(r.IDs, safe(id))
	}
	if err = save(reportPath, &r); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			r.State = "failed"
			if ctx.Err() != nil {
				r.State = "cancelled"
			}
		}
		if e := save(reportPath, &r); e != nil {
			err = e
		}
	}()
	code, e := freshCode(ctx, a)
	if e != nil {
		return e
	}
	resp, e := request(http.MethodPost, "login", map[string]string{"username": a.Username, "password": a.Password, "code": code})
	if e != nil {
		return e
	}
	resp.Body.Close()
	if r.Before, err = state(); err != nil {
		return err
	}
	expectedTotal := len(r.Before)
	if len(requestedIDs) > 0 {
		expectedTotal = 0
		for _, up := range r.Before {
			if wanted[up.ID] {
				expectedTotal++
			}
		}
		if expectedTotal != len(requestedIDs) {
			return errors.New("requested upstream ID was not found")
		}
	}
	batch := map[string]any{"include_disabled": true, "ignore_limited": r.IgnoreLimited, "tasks": map[string]bool{"delete_invalid": true}, "checks": r.Checks, "confirm": true}
	if r.ReadOnly {
		batch["tasks"] = map[string]bool{}
		batch["read_only"] = true
	}
	if len(requestedIDs) > 0 {
		batch["ids"] = requestedIDs
	}
	resp, e = request(http.MethodPost, "upstreams/test-all/stream", batch)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	started, seen := false, map[string]bool{}
	modelPositions := map[string]int{}
stream:
	for scanner.Scan() {
		var ev event
		if json.Unmarshal(scanner.Bytes(), &ev) != nil {
			return errors.New("invalid admin stream event")
		}
		switch ev.Type {
		case "start":
			if started || ev.Checks == nil || *ev.Checks != r.Checks || ev.Total != expectedTotal {
				return errors.New("admin API did not confirm requested test scope")
			}
			started, r.Counts = true, ev.counts
		case "result":
			if !started || ev.Result == nil || seen[ev.Result.ID] || ev.Total != r.Counts.Total || ev.Completed != len(r.Results)+1 {
				return errors.New("invalid admin result sequence")
			}
			seen[ev.Result.ID] = true
			ev.Result.sanitize()
			for i := range ev.Result.Selected {
				ev.Result.Selected[i] = safe(ev.Result.Selected[i])
			}
			for i := range ev.Result.Diagnostics {
				ev.Result.Diagnostics[i].sanitize()
			}
			ev.Requests = r.Counts.Requests + ev.Result.Requests
			r.Results, r.Counts = append(r.Results, *ev.Result), ev.counts
			fmt.Fprintf(w, "result id=%s completed=%d/%d ok=%d failed=%d unknown=%d ignored=%d\n", ev.Result.ID, ev.Completed, ev.Total, ev.OK, ev.Failed, ev.Unknown, ev.Ignored)
		case "progress":
			var d diagnostic
			if !started || json.Unmarshal(scanner.Bytes(), &d) != nil {
				return errors.New("invalid admin progress event")
			}
			d.sanitize()
			r.Progress = &d
			if d.Check == "model summary" && d.Model != "" {
				identity := fmt.Sprintf("%s|%d|%s", d.ID, d.KeyIndex, d.Model)
				if pos, exists := modelPositions[identity]; exists {
					r.ModelResults[pos] = d
				} else {
					modelPositions[identity] = len(r.ModelResults)
					r.ModelResults = append(r.ModelResults, d)
				}
			}
		case "heartbeat":
		case "error":
			var failure struct{ Error string }
			_ = json.Unmarshal(scanner.Bytes(), &failure)
			if failure.Error == "configuration changed during testing; no test changes were applied, run again" {
				return errors.New(failure.Error)
			}
			return errors.New("admin stream reported an error")
		case "complete":
			if !started || ev.Checks == nil || *ev.Checks != r.Checks || ev.Total != r.Counts.Total || ev.Completed != ev.Total || ev.Completed != len(r.Results) || ev.OK+ev.Failed+ev.Unknown+ev.Ignored != ev.Total {
				return errors.New("invalid admin completion event")
			}
			for i := range ev.Conflicts {
				ev.Conflicts[i].sanitize()
			}
			r.Conflicts = ev.Conflicts
			r.CommitConfirmed, r.Counts, r.State = true, ev.counts, "committed"
			if err = save(reportPath, &r); err != nil {
				return err
			}
			break stream
		default: // In particular, never expose the free-form error event payload.
			return errors.New("admin stream reported an error or unsupported event")
		}
		if ev.Type == "result" || time.Since(r.Updated) >= 2*time.Second {
			if err = save(reportPath, &r); err != nil {
				return err
			}
		}
	}
	if scanner.Err() != nil || !r.CommitConfirmed {
		return errors.New("admin stream ended without confirmed completion")
	}
	if r.After, err = state(); err != nil {
		return err
	}
	r.Cleanup = &cleanup{RemovedIDs: []string{}}
	afterIDs := map[string]bool{}
	for _, u := range r.After {
		afterIDs[u.ID] = true
		r.Cleanup.NetKeysRemoved -= u.Keys
		r.Cleanup.NetKeyBlocksAdded += u.KeyBlocks
	}
	for _, u := range r.Before {
		r.Cleanup.NetKeysRemoved += u.Keys
		r.Cleanup.NetKeyBlocksAdded -= u.KeyBlocks
		if !afterIDs[u.ID] {
			r.Cleanup.RemovedIDs = append(r.Cleanup.RemovedIDs, u.ID)
		}
	}
	r.State = "complete"
	fmt.Fprintf(w, "complete upstreams=%d requests=%d removed_upstreams=%d net_removed_credential_slots=%d rejected_keys=%d limited_keys=%d conflicts=%d\n", r.Counts.Completed, r.Counts.Requests, len(r.Cleanup.RemovedIDs), r.Cleanup.NetKeysRemoved, r.Counts.RejectedKeys, r.Counts.LimitedKeys, len(r.Conflicts))
	return nil
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
