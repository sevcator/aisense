package dubias

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

const (
	StatusMatch      = "match"
	StatusDeceptive  = "deceptive"
	StatusUnscorable = "unscorable"
	StatusError      = "error"

	ColorGreen  = "green"
	ColorYellow = "yellow"

	sdkModule      = "github.com/Ikaleio/dubias/sdk/go"
	sdkLatestURL   = "https://proxy.golang.org/github.com/!ikaleio/dubias/sdk/go/@latest"
	updateCheckTTL = 15 * time.Minute

	// Daily Dubias check schedule parameters:
	// - Known (scored) models: re-check every 4 hours.
	// - Unknown / error models: retry every 30s up to 50 attempts initially,
	//   then pause 1 hour before attempting another 30 checks.
	KnownRecheckInterval  = 4 * time.Hour
	UnknownRetryInterval  = 30 * time.Second
	InitialMaxAttempts    = 50
	SubsequentMaxAttempts = 30
	PauseAfterBurst       = 1 * time.Hour
)

// CandidateScore is one ranked Dubias candidate with percentage similarity.
type CandidateScore struct {
	Model       string  `json:"model"`
	DisplayName string  `json:"display_name,omitempty"`
	Family      string  `json:"family,omitempty"`
	Probability float64 `json:"probability"` // 0..100 percentage
	Score       float64 `json:"score"`
}

// Verdict is the persisted Dubias analysis for one (upstream, model) pair.
type Verdict struct {
	UpstreamID     string           `json:"upstream_id"`
	UpstreamName   string           `json:"upstream_name,omitempty"`
	Model          string           `json:"model"`
	RawModel       string           `json:"raw_model,omitempty"`
	Status         string           `json:"status"`        // match, deceptive, unscorable, error
	Color          string           `json:"color"`         // green (match), yellow (deceptive), "" (error/unscorable)
	DisplayLabel   string           `json:"display_label"` // model (match) or "predicted [model]" (deceptive)
	Prediction     string           `json:"prediction,omitempty"`
	PredictionName string           `json:"prediction_name,omitempty"`
	Confidence     float64          `json:"confidence,omitempty"` // 0..100 percentage
	Candidates     []CandidateScore `json:"candidates,omitempty"`
	Decision       string           `json:"decision,omitempty"`
	UsedOutputs    int              `json:"used_outputs"`
	Error          string           `json:"error,omitempty"`
	CheckedAt      time.Time        `json:"checked_at"`
	RetryAttempts  int              `json:"retry_attempts,omitempty"`
	RetryPhase     int              `json:"retry_phase,omitempty"` // 0 = initial burst (50), 1+ = subsequent bursts (30)
	NextCheckAt    time.Time        `json:"next_check_at,omitempty"`
}

// Progress reports live status of a background Dubias scan.
type Progress struct {
	Running    bool      `json:"running"`
	Total      int       `json:"total"`
	Completed  int       `json:"completed"`
	Matched    int       `json:"matched"`
	Deceptive  int       `json:"deceptive"`
	Errors     int       `json:"errors"`
	Current    string    `json:"current,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
}

// RunnerOutput is the compact JSON emitted by the external dubias-runner helper.
type RunnerOutput struct {
	BuiltAt     string           `json:"built_at,omitempty"`
	Decision    string           `json:"decision"`
	UsedOutputs int              `json:"used_outputs"`
	Candidates  []CandidateScore `json:"candidates,omitempty"`
	Error       string           `json:"error,omitempty"`
}

type runnerInput struct {
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	Model     string `json:"model"`
	API       string `json:"api"`
	CachePath string `json:"cache_path"`
	TimeoutS  int    `json:"timeout_s"`
}

// Manager coordinates the minimalist auto-updating Dubias runner binary and
// persists verdicts beside the aisense config directory.
type Manager struct {
	dir           string
	runnerPath    string
	versionPath   string
	dataCachePath string
	verdictsPath  string

	updateMu    sync.Mutex
	sdkVersion  string
	builtAt     string
	lastChecked time.Time
	updateErr   string

	mu       sync.RWMutex
	verdicts map[string]*Verdict
	loaded   bool
	progress Progress
}

// New creates a minimalist Dubias manager storing its auto-updated runner,
// reference cache, and verdicts beside the aisense config directory.
func New(dir string) *Manager {
	if dir == "" {
		dir = "."
	}
	return &Manager{
		dir:           dir,
		runnerPath:    filepath.Join(dir, "dubias-runner"),
		versionPath:   filepath.Join(dir, "dubias-runner.version"),
		dataCachePath: filepath.Join(dir, "dubias-data.bin"),
		verdictsPath:  filepath.Join(dir, "dubias-verdicts.json"),
		verdicts:      map[string]*Verdict{},
	}
}

func verdictKey(upstreamID, model string) string {
	return strings.ToLower(strings.TrimSpace(upstreamID)) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func (m *Manager) loadVerdictsLocked() {
	if m.loaded {
		return
	}
	m.loaded = true
	data, err := os.ReadFile(m.verdictsPath)
	if err != nil {
		return
	}
	var list []*Verdict
	if json.Unmarshal(data, &list) != nil {
		return
	}
	for _, v := range list {
		if v == nil || v.UpstreamID == "" || v.Model == "" {
			continue
		}
		// Re-classify loaded verdicts with current matching & color rules
		// so legitimate variants (e.g. deepseek-v4.1-flash-bonus) are never
		// left flagged in red or misclassified after rule improvements.
		if (v.Status == StatusMatch || v.Status == StatusDeceptive) && v.Prediction != "" {
			clean := canonicalModelLabel(v.Model)
			if ModelsMatch(v.Model, v.Prediction) {
				v.Status = StatusMatch
				v.Color = ColorGreen
				v.DisplayLabel = clean
			} else {
				v.Status = StatusDeceptive
				v.Color = ColorYellow
				v.DisplayLabel = fmt.Sprintf("%s [%s]", v.Prediction, clean)
			}
		}
		m.verdicts[verdictKey(v.UpstreamID, v.Model)] = v
	}
}

func (m *Manager) persistVerdictsLocked() {
	list := make([]*Verdict, 0, len(m.verdicts))
	for _, v := range m.verdicts {
		list = append(list, v)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].UpstreamID != list[j].UpstreamID {
			return list[i].UpstreamID < list[j].UpstreamID
		}
		return list[i].Model < list[j].Model
	})
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(m.verdictsPath, data, 0o600)
}

// EnsureUpdated checks whether a newer version of the official Dubias SDK
// exists and rebuilds the standalone dubias-runner helper when needed. If the
// network or build fails while an existing runner is already present, it logs
// a warning and keeps the working runner so checks remain reliable.
func (m *Manager) EnsureUpdated(ctx context.Context) error {
	m.updateMu.Lock()
	defer m.updateMu.Unlock()

	_, statErr := os.Stat(m.runnerPath)
	hasBinary := statErr == nil
	if hasBinary && m.sdkVersion == "" {
		if b, err := os.ReadFile(m.versionPath); err == nil {
			m.sdkVersion = strings.TrimSpace(string(b))
		}
	}
	if hasBinary && time.Since(m.lastChecked) < updateCheckTTL {
		return nil
	}
	m.lastChecked = time.Now()

	latest, err := fetchLatestSDKVersion(ctx)
	if err != nil {
		m.updateErr = err.Error()
		if hasBinary {
			log.Printf("[aisense] dubias update check skipped (%v); using existing runner %s", err, m.sdkVersion)
			return nil
		}
		// Still attempt building @latest directly if Go proxy metadata failed.
		latest = "latest"
	}

	if hasBinary && latest != "" && latest != "latest" && m.sdkVersion == latest {
		m.updateErr = ""
		return nil
	}

	if err := m.buildRunner(ctx, latest); err != nil {
		m.updateErr = err.Error()
		if hasBinary {
			log.Printf("[aisense] dubias runner update to %s failed (%v); keeping working runner %s", latest, err, m.sdkVersion)
			return nil
		}
		return fmt.Errorf("build dubias runner: %w", err)
	}

	m.sdkVersion = latest
	m.updateErr = ""
	_ = os.WriteFile(m.versionPath, []byte(latest+"\n"), 0o600)
	log.Printf("[aisense] dubias runner updated to %s", latest)
	return nil
}

func fetchLatestSDKVersion(ctx context.Context) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sdkLatestURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("proxy status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	var info struct {
		Version string `json:"Version"`
	}
	if err := json.Unmarshal(body, &info); err != nil || info.Version == "" {
		return "", fmt.Errorf("invalid version response")
	}
	return info.Version, nil
}

func (m *Manager) buildRunner(ctx context.Context, version string) error {
	if version == "" {
		version = "latest"
	}
	tmpDir, err := os.MkdirTemp("", "aisense-dubias-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module dubiasrunner\n\ngo 1.23\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "main.go"), []byte(runnerSource), 0o600); err != nil {
		return err
	}

	buildCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	getCmd := exec.CommandContext(buildCtx, "go", "get", sdkModule+"@"+version)
	getCmd.Dir = tmpDir
	if out, err := getCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go get: %v: %s", err, strings.TrimSpace(string(out)))
	}

	tmpBin := m.runnerPath + ".tmp"
	buildCmd := exec.CommandContext(buildCtx, "go", "build", "-o", tmpBin, ".")
	buildCmd.Dir = tmpDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpBin)
		return fmt.Errorf("go build: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(tmpBin, 0o755); err != nil {
		_ = os.Remove(tmpBin)
		return err
	}
	return os.Rename(tmpBin, m.runnerPath)
}

// Status returns runner readiness, version, and current scan progress.
func (m *Manager) Status() map[string]any {
	m.updateMu.Lock()
	_, err := os.Stat(m.runnerPath)
	ready := err == nil
	ver := m.sdkVersion
	if ready && ver == "" {
		if b, rerr := os.ReadFile(m.versionPath); rerr == nil {
			ver = strings.TrimSpace(string(b))
		}
	}
	builtAt := m.builtAt
	updateErr := m.updateErr
	m.updateMu.Unlock()

	m.mu.Lock()
	m.loadVerdictsLocked()
	count := len(m.verdicts)
	prog := m.progress
	m.mu.Unlock()

	return map[string]any{
		"ready":      ready,
		"version":    ver,
		"built_at":   builtAt,
		"load_error": updateErr,
		"verdicts":   count,
		"progress":   prog,
	}
}

// Verdicts returns all saved verdicts sorted by upstream and model.
func (m *Manager) Verdicts() []*Verdict {
	m.mu.Lock()
	m.loadVerdictsLocked()
	out := make([]*Verdict, 0, len(m.verdicts))
	for _, v := range m.verdicts {
		cp := *v
		cp.Candidates = append([]CandidateScore(nil), v.Candidates...)
		out = append(out, &cp)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpstreamID != out[j].UpstreamID {
			return out[i].UpstreamID < out[j].UpstreamID
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// Clear removes all saved verdicts.
func (m *Manager) Clear() {
	m.mu.Lock()
	m.verdicts = map[string]*Verdict{}
	m.loaded = true
	m.persistVerdictsLocked()
	m.mu.Unlock()
}

// SaveVerdict stores and persists one verdict, updating its Daily Dubias check
// schedule (4h for known models; 30s retries up to 50 initial / 30 subsequent
// attempts with 1h pause between bursts for unknown/error models).
// A transient error never erases a previously verified (green/yellow) verdict.
func (m *Manager) SaveVerdict(v *Verdict) {
	if v == nil || v.UpstreamID == "" || v.Model == "" {
		return
	}
	m.mu.Lock()
	m.loadVerdictsLocked()
	key := verdictKey(v.UpstreamID, v.Model)
	prev := m.verdicts[key]
	ApplySchedule(v, prev, time.Now())
	if prev != nil && (prev.Status == StatusMatch || prev.Status == StatusDeceptive) &&
		(v.Status == StatusError || v.Status == StatusUnscorable) {
		// Preserve the last known verified verdict on transient re-check errors.
		kept := *prev
		kept.Candidates = append([]CandidateScore(nil), prev.Candidates...)
		kept.Error = v.Error
		kept.RetryAttempts = v.RetryAttempts
		kept.RetryPhase = v.RetryPhase
		kept.NextCheckAt = v.NextCheckAt
		v = &kept
	}
	m.verdicts[key] = v
	m.persistVerdictsLocked()
	m.mu.Unlock()
}

// ApplySchedule computes NextCheckAt, RetryAttempts, and RetryPhase on v based
// on the previous verdict state and the Daily Dubias check policy.
func ApplySchedule(v, prev *Verdict, now time.Time) {
	if v == nil {
		return
	}
	if v.Status == StatusMatch || v.Status == StatusDeceptive {
		v.RetryAttempts = 0
		v.RetryPhase = 0
		v.NextCheckAt = now.Add(KnownRecheckInterval)
		return
	}
	var prevAttempts, prevPhase int
	if prev != nil && prev.Status != StatusMatch && prev.Status != StatusDeceptive {
		prevAttempts = prev.RetryAttempts
		prevPhase = prev.RetryPhase
	}
	attempts := prevAttempts + 1
	limit := InitialMaxAttempts
	if prevPhase > 0 {
		limit = SubsequentMaxAttempts
	}
	if attempts >= limit {
		v.RetryAttempts = 0
		v.RetryPhase = 1
		v.NextCheckAt = now.Add(PauseAfterBurst)
		return
	}
	v.RetryAttempts = attempts
	v.RetryPhase = prevPhase
	v.NextCheckAt = now.Add(UnknownRetryInterval)
}

// IsDue reports whether (upstreamID, model) is due for a Daily Dubias check.
func (m *Manager) IsDue(upstreamID, model string, now time.Time) bool {
	m.mu.Lock()
	m.loadVerdictsLocked()
	v := m.verdicts[verdictKey(upstreamID, model)]
	m.mu.Unlock()
	if v == nil || v.NextCheckAt.IsZero() {
		return true
	}
	return !now.Before(v.NextCheckAt)
}

// IsDeceptive reports whether Dubias has flagged (upstreamID, model) as a
// deceptive/fake model (resembling a different model than advertised).
func (m *Manager) IsDeceptive(upstreamID, model string) bool {
	_, deceptive := m.RealModelName(upstreamID, model)
	return deceptive
}

// RealModelName returns the real underlying model name for (upstreamID, model).
// If Dubias identified the upstream model as deceptive, it returns the canonical
// predicted model name and true; otherwise it returns model and false.
func (m *Manager) RealModelName(upstreamID, model string) (string, bool) {
	if m == nil || upstreamID == "" || model == "" {
		return model, false
	}
	m.mu.Lock()
	m.loadVerdictsLocked()
	v := m.verdicts[verdictKey(upstreamID, model)]
	m.mu.Unlock()
	if v != nil && v.Status == StatusDeceptive && strings.TrimSpace(v.Prediction) != "" {
		return canonicalModelLabel(v.Prediction), true
	}
	return model, false
}

// DeceptiveRawRoutes returns any raw/advertised upstream model names on
// upstreamID that Dubias identified as actually being requestedRealModel.
func (m *Manager) DeceptiveRawRoutes(upstreamID, requestedRealModel string) []string {
	if m == nil || upstreamID == "" || requestedRealModel == "" {
		return nil
	}
	m.mu.Lock()
	m.loadVerdictsLocked()
	var out []string
	seen := map[string]bool{}
	for _, v := range m.verdicts {
		if v == nil || !strings.EqualFold(v.UpstreamID, upstreamID) || v.Status != StatusDeceptive || v.Prediction == "" {
			continue
		}
		if !ModelsMatch(v.Prediction, requestedRealModel) {
			continue
		}
		raw := strings.TrimSpace(v.RawModel)
		if raw == "" {
			raw = strings.TrimSpace(v.Model)
		}
		if raw != "" && !seen[strings.ToLower(raw)] {
			seen[strings.ToLower(raw)] = true
			out = append(out, raw)
		}
	}
	m.mu.Unlock()
	sort.Strings(out)
	return out
}

// RunDailyCheck periodically checks enabled upstream models when Daily Dubias
// check is enabled in Settings.
func (m *Manager) RunDailyCheck(ctx context.Context, enabled func() bool, upstreams func() []*config.Upstream) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	// Give the gateway a brief startup window before the first background pass.
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	for {
		if enabled != nil && enabled() {
			m.runDuePass(ctx, upstreams)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) runDuePass(ctx context.Context, upstreams func() []*config.Upstream) {
	// Do not interfere while a manual scan is active.
	m.mu.RLock()
	manualRunning := m.progress.Running
	m.mu.RUnlock()
	if manualRunning || upstreams == nil {
		return
	}
	now := time.Now()
	type item struct {
		up        *config.Upstream
		model     string
		checkedAt time.Time
		is402     bool
	}
	var due []item
	for _, up := range upstreams() {
		if up == nil || !up.Enabled {
			continue
		}
		seen := map[string]bool{}
		for _, raw := range up.Models {
			model := strings.TrimSpace(raw)
			if model == "" || model == "*" || seen[strings.ToLower(model)] || !modelalias.SelectableModel(model) {
				continue
			}
			seen[strings.ToLower(model)] = true
			if m.IsDue(up.ID, model, now) {
				m.mu.RLock()
				prev := m.verdicts[verdictKey(up.ID, model)]
				m.mu.RUnlock()
				var checkedAt time.Time
				var is402 bool
				if prev != nil {
					checkedAt = prev.CheckedAt
					is402 = strings.Contains(prev.Error, "HTTP 402")
				}
				due = append(due, item{up: up, model: model, checkedAt: checkedAt, is402: is402})
			}
		}
	}
	if len(due) == 0 {
		return
	}
	// Cycle round-robin across models (oldest-checked first, deprioritizing
	// HTTP 402 insufficient-credit models so working models are checked first).
	sort.SliceStable(due, func(i, j int) bool {
		if due[i].is402 != due[j].is402 {
			return !due[i].is402
		}
		return due[i].checkedAt.Before(due[j].checkedAt)
	})
	// Pick at most 1 due model per upstream per tick so background checks
	// never trigger per-upstream parallel-request rate limits.
	seenUp := map[string]bool{}
	var batch []item
	for _, it := range due {
		if seenUp[it.up.ID] {
			continue
		}
		seenUp[it.up.ID] = true
		batch = append(batch, it)
		if len(batch) >= 4 {
			break
		}
	}
	if err := m.EnsureUpdated(ctx); err != nil {
		log.Printf("[aisense] daily dubias check update failed: %v", err)
		return
	}
	var wg sync.WaitGroup
	for _, it := range batch {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(it item) {
			defer wg.Done()
			apiKind := "chat_completions"
			if strings.EqualFold(strings.TrimSpace(it.up.Type), "anthropic") {
				apiKind = "messages"
			}
			callCtx, cancel := context.WithTimeout(ctx, 240*time.Second)
			defer cancel()
			m.DetectModel(callCtx, it.up, it.model, apiKind)
		}(it)
	}
	wg.Wait()
}

// SetProgress updates background scan progress.
func (m *Manager) SetProgress(p Progress) {
	m.mu.Lock()
	m.progress = p
	m.mu.Unlock()
}

// BuildVerdict converts a RunnerOutput into a structured aisense Verdict
// following the red (matching model, kept as is) / yellow (deceptive model,
// labeled "<predicted> [<advertised>]") convention.
func BuildVerdict(upstreamID, upstreamName, advertisedModel, rawModel string, out *RunnerOutput, runErr error) *Verdict {
	v := &Verdict{
		UpstreamID:   upstreamID,
		UpstreamName: upstreamName,
		Model:        advertisedModel,
		RawModel:     rawModel,
		DisplayLabel: advertisedModel,
		CheckedAt:    time.Now(),
	}
	if runErr != nil {
		v.Status = StatusError
		v.Decision = "error"
		v.Error = runErr.Error()
		return v
	}
	if out == nil {
		v.Status = StatusUnscorable
		v.Decision = "unscorable"
		v.Error = "no output returned"
		return v
	}
	v.Decision = out.Decision
	v.UsedOutputs = out.UsedOutputs
	if (out.Decision != "scored" && out.Decision != "partial") || len(out.Candidates) == 0 {
		v.Status = StatusUnscorable
		if out.Error != "" {
			v.Error = out.Error
		} else {
			v.Error = out.Decision
		}
		return v
	}

	cands := make([]CandidateScore, len(out.Candidates))
	for i, c := range out.Candidates {
		c.Probability = math.Round(c.Probability*10) / 10
		c.Score = math.Round(c.Score*1000) / 1000
		cands[i] = c
	}
	top := cands[0]
	v.Prediction = top.Model
	v.PredictionName = top.DisplayName
	v.Confidence = top.Probability
	v.Candidates = cands

	clean := canonicalModelLabel(advertisedModel)
	if ModelsMatch(advertisedModel, top.Model) {
		v.Status = StatusMatch
		v.Color = ColorGreen
		v.DisplayLabel = clean
	} else {
		v.Status = StatusDeceptive
		v.Color = ColorYellow
		v.DisplayLabel = fmt.Sprintf("%s [%s]", top.Model, clean)
	}
	return v
}

// canonicalModelLabel returns the clean canonical model name (stripping
// delivery/date/variant suffixes like -1214-bonus, -bonus, -free) for display.
func canonicalModelLabel(model string) string {
	info := modelalias.AnalyzeVariant(model)
	if root := strings.TrimSpace(info.DisplayRoot); root != "" {
		return root
	}
	if name := strings.TrimSpace(modelalias.DisplayName(model)); name != "" {
		return name
	}
	return strings.TrimSpace(model)
}

// ModelsMatch reports whether an advertised model name and a Dubias predicted
// model ID refer to the same underlying model (including legitimate delivery
// variants like -bonus, -free, date stamps, and flash/flashx sub-variants).
func ModelsMatch(advertised, predicted string) bool {
	if advertised == "" || predicted == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(advertised), strings.TrimSpace(predicted)) {
		return true
	}
	if modelalias.Matches(advertised, predicted) || modelalias.SameVariantRoot(advertised, predicted) {
		return true
	}
	aRoot := normalizeMatchRoot(modelalias.AnalyzeVariant(advertised).DisplayRoot)
	pRoot := normalizeMatchRoot(modelalias.AnalyzeVariant(predicted).DisplayRoot)
	if aRoot != "" && pRoot != "" {
		if strings.EqualFold(aRoot, pRoot) {
			return true
		}
		if modelalias.FamilyKey(aRoot) != "" && modelalias.FamilyKey(aRoot) == modelalias.FamilyKey(pRoot) {
			return true
		}
	}
	return false
}

func normalizeMatchRoot(root string) string {
	s := strings.ToLower(strings.TrimSpace(root))
	s = strings.ReplaceAll(s, "-flashx", "-flash")
	return s
}

// DetectModel ensures the Dubias algorithm/runner is up to date, runs
// fingerprint detection against one upstream model, and persists the verdict.
func (m *Manager) DetectModel(ctx context.Context, up *config.Upstream, advertisedModel, apiKind string) *Verdict {
	if up == nil {
		return BuildVerdict("", "", advertisedModel, advertisedModel, nil, fmt.Errorf("upstream is nil"))
	}
	rawModel := resolveRawModel(up, advertisedModel)
	if err := m.EnsureUpdated(ctx); err != nil {
		v := BuildVerdict(up.ID, up.Name, advertisedModel, rawModel, nil, err)
		m.SaveVerdict(v)
		return v
	}
	apiKey := ""
	if !strings.EqualFold(strings.TrimSpace(up.AuthMode), "none") && len(up.APIKeys) > 0 {
		apiKey = up.APIKeys[0]
	}
	if apiKind == "" {
		apiKind = "chat_completions"
	}
	inBytes, _ := json.Marshal(runnerInput{
		BaseURL:   up.BaseURL,
		APIKey:    apiKey,
		Model:     rawModel,
		API:       apiKind,
		CachePath: m.dataCachePath,
		TimeoutS:  90,
	})

	cmd := exec.CommandContext(ctx, m.runnerPath)
	cmd.Stdin = bytes.NewReader(inBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		v := BuildVerdict(up.ID, up.Name, advertisedModel, rawModel, nil, fmt.Errorf("%s", msg))
		m.SaveVerdict(v)
		return v
	}
	var out RunnerOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
		v := BuildVerdict(up.ID, up.Name, advertisedModel, rawModel, nil, fmt.Errorf("invalid runner output: %w", err))
		m.SaveVerdict(v)
		return v
	}
	if out.BuiltAt != "" {
		m.updateMu.Lock()
		m.builtAt = out.BuiltAt
		m.updateMu.Unlock()
	}
	v := BuildVerdict(up.ID, up.Name, advertisedModel, rawModel, &out, nil)
	m.SaveVerdict(v)
	return v
}

func resolveRawModel(up *config.Upstream, model string) string {
	if up == nil {
		return model
	}
	if aliases := up.ModelAliases[model]; len(aliases) > 0 {
		return aliases[0]
	}
	for _, m := range up.Models {
		if strings.EqualFold(m, model) {
			return m
		}
	}
	return model
}

// runnerSource is the tiny standalone helper built on demand against the
// latest published github.com/Ikaleio/dubias/sdk/go release.
const runnerSource = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

type input struct {
	BaseURL   string ` + "`json:\"base_url\"`" + `
	APIKey    string ` + "`json:\"api_key\"`" + `
	Model     string ` + "`json:\"model\"`" + `
	API       string ` + "`json:\"api\"`" + `
	CachePath string ` + "`json:\"cache_path\"`" + `
	TimeoutS  int    ` + "`json:\"timeout_s\"`" + `
}

type cand struct {
	Model       string  ` + "`json:\"model\"`" + `
	DisplayName string  ` + "`json:\"display_name,omitempty\"`" + `
	Family      string  ` + "`json:\"family,omitempty\"`" + `
	Probability float64 ` + "`json:\"probability\"`" + `
	Score       float64 ` + "`json:\"score\"`" + `
}

type output struct {
	BuiltAt     string ` + "`json:\"built_at,omitempty\"`" + `
	Decision    string ` + "`json:\"decision\"`" + `
	UsedOutputs int    ` + "`json:\"used_outputs\"`" + `
	Candidates  []cand ` + "`json:\"candidates,omitempty\"`" + `
	Error       string ` + "`json:\"error,omitempty\"`" + `
}

func main() {
	var in input
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx := context.Background()
	det, err := lmfpd.Load(ctx, lmfpd.LoadOptions{Cache: in.CachePath, TTL: time.Hour})
	if err != nil {
		_ = json.NewEncoder(os.Stdout).Encode(output{Decision: "error", Error: err.Error()})
		return
	}
	api := lmfpd.APIChatCompletions
	if in.API == "messages" {
		api = lmfpd.APIMessages
	}
	timeout := time.Duration(in.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	res, err := det.Detect(ctx, lmfpd.DetectConfig{
		BaseURL: in.BaseURL, APIKey: in.APIKey, Model: in.Model,
		API: api, Count: 3, Parallel: 1, Timeout: timeout,
	})
	if err != nil {
		_ = json.NewEncoder(os.Stdout).Encode(output{BuiltAt: det.BuiltAt(), Decision: "error", Error: err.Error()})
		return
	}
	out := output{BuiltAt: det.BuiltAt()}
	if res.Analysis != nil {
		out.Decision = res.Analysis.Decision
		out.UsedOutputs = res.Analysis.UsedOutputs
		limit := len(res.Analysis.Results)
		if limit > 5 {
			limit = 5
		}
		hasProb := limit > 0 && res.Analysis.Results[0].Probability != nil
		for i := 0; i < limit; i++ {
			r := res.Analysis.Results[i]
			p := 0.0
			if r.Probability != nil {
				p = *r.Probability * 100
			}
			out.Candidates = append(out.Candidates, cand{
				Model: r.Model, DisplayName: r.DisplayName, Family: r.Family,
				Probability: p, Score: r.Score,
			})
		}
		if !hasProb && len(out.Candidates) > 0 {
			maxS := out.Candidates[0].Score
			var sum float64
			ws := make([]float64, len(out.Candidates))
			for i, c := range out.Candidates {
				ws[i] = math.Exp((c.Score - maxS) * 10)
				sum += ws[i]
			}
			if sum > 0 {
				for i := range out.Candidates {
					out.Candidates[i].Probability = ws[i] / sum * 100
				}
			}
		}
		if out.Decision != "scored" && out.Decision != "partial" {
			out.Error = res.Analysis.Evidence.Reason
		}
	}
	if out.Error == "" && res.Error != nil && (out.Decision != "scored" && out.Decision != "partial") {
		out.Error = *res.Error
		for _, s := range res.Samples {
			if s.Error != nil && *s.Error != "" {
				out.Error = fmt.Sprintf("%s (%s)", *res.Error, *s.Error)
				break
			}
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
}
`
