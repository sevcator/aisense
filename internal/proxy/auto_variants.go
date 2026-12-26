package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

type automaticVariantPlanKey struct{}
type speculativeVariantProbeKey struct{}

var errSpeculativeVariantTimeout = errors.New("speculative automatic variant timeout")

type speculativeProbeParent struct {
	ctx context.Context
}

func speculativeProbeParentFromContext(ctx context.Context) (context.Context, bool) {
	if ctx == nil {
		return nil, false
	}
	p, ok := ctx.Value(speculativeVariantProbeKey{}).(speculativeProbeParent)
	if !ok || p.ctx == nil {
		return nil, false
	}
	return p.ctx, true
}

func isSpeculativeVariantTimeout(ctx context.Context) bool {
	parent, ok := speculativeProbeParentFromContext(ctx)
	if !ok || parent.Err() != nil {
		return false
	}
	return errors.Is(context.Cause(ctx), errSpeculativeVariantTimeout)
}

type speculativeProbeWriter struct {
	http.ResponseWriter
	guard     *responseStartGuard
	committed bool
}

func (w *speculativeProbeWriter) WriteHeader(status int) {
	if !w.committed {
		w.committed = true
		w.guard.started()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *speculativeProbeWriter) Write(data []byte) (int, error) {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *speculativeProbeWriter) Flush() {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *speculativeProbeWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type automaticVariantSearchBudget struct {
	plan           *automaticVariantPlan
	reqDeadline    time.Time
	hasReqDeadline bool
	specPhaseInit  bool
	specPhaseEnd   time.Time
	skipped        []string
}

var (
	speculativeVariantPhaseLimit = 12 * time.Second
	speculativeVariantAttemptMax = 6 * time.Second
	speculativeVariantAttemptMin = 4 * time.Second
	speculativeVariantColdMax    = 15 * time.Second
)

func (b *automaticVariantSearchBudget) nextBudget(attempt string, cycle int) (time.Duration, bool) {
	if b == nil || b.plan == nil || !b.plan.ownsAttempt(attempt) || b.plan.isAttemptProven(attempt) {
		return 0, false
	}
	if b.plan.hasProvenFallbackAfter(attempt) {
		if !b.specPhaseInit {
			b.specPhaseInit = true
			if b.hasReqDeadline {
				rem := time.Until(b.reqDeadline)
				if rem <= speculativeVariantAttemptMin {
					b.specPhaseEnd = time.Now()
				} else {
					b.specPhaseEnd = time.Now().Add(min(speculativeVariantPhaseLimit, max(speculativeVariantAttemptMin/2, rem/3)))
				}
			} else {
				b.specPhaseEnd = time.Now().Add(speculativeVariantPhaseLimit)
			}
		}
		phaseRem := time.Until(b.specPhaseEnd)
		skipFloor := min(speculativeVariantAttemptMin/2, speculativeVariantPhaseLimit/4)
		if phaseRem <= skipFloor {
			return 0, true
		}
		if specRem := b.plan.countSpeculativeBeforeProvenFrom(attempt); specRem > 1 {
			minFloor := min(speculativeVariantAttemptMin, max(skipFloor, phaseRem/2))
			pad := min(time.Second, speculativeVariantAttemptMin/4)
			per := max(minFloor, min(speculativeVariantAttemptMax, phaseRem/time.Duration(min(specRem, 3))+pad))
			return min(phaseRem, per), false
		}
		return phaseRem, false
	}
	if cycle == 1 && b.plan.hasReadyNonDegradedAfter(attempt) {
		remAfter := b.plan.countReadyNonDegradedAfter(attempt)
		if b.hasReqDeadline {
			rem := time.Until(b.reqDeadline)
			if rem <= 6*time.Second {
				return 0, false
			}
			return min(speculativeVariantColdMax, max(min(5*time.Second, speculativeVariantColdMax), rem/time.Duration(min(4, remAfter+1)))), false
		}
		return speculativeVariantColdMax, false
	}
	return 0, false
}

func (b *automaticVariantSearchBudget) flushSkipped(p *Proxy, r *http.Request, cycle int) {
	if b == nil || len(b.skipped) == 0 {
		return
	}
	preview := b.skipped
	if len(preview) > 12 {
		preview = preview[:12]
	}
	p.trace(r, "route.automatic_variant_speculative_skip", map[string]any{
		"cycle":         cycle,
		"skipped_count": len(b.skipped),
		"attempts":      preview,
	})
	b.skipped = nil
}

func (p *Proxy) serveVariantAttempt(
	w http.ResponseWriter,
	r *http.Request,
	typ string,
	errFn func(http.ResponseWriter, int, string, string),
	key *config.APIKey,
	body []byte,
	attempt string,
	cycle int,
	totalAttempts *int,
	rateLimited map[string]bool,
	rateChecked *bool,
	summary *attemptSummary,
	vision *visionRoute,
	budget *automaticVariantSearchBudget,
) (done, continueSearch bool) {
	probeBudget, skip := budget.nextBudget(attempt, cycle)
	if skip {
		if budget != nil {
			budget.skipped = append(budget.skipped, attempt)
		}
		return false, true
	}
	budget.flushSkipped(p, r, cycle)
	if probeBudget <= 0 {
		answered, _ := p.serveModel(w, r, typ, errFn, key, body, attempt, cycle, totalAttempts, rateLimited, rateChecked, summary, vision)
		return answered, false
	}
	parentCtx := r.Context()
	specCtx, specCancel := context.WithCancelCause(parentCtx)
	guard := &responseStartGuard{cancel: func() { specCancel(errSpeculativeVariantTimeout) }}
	probeW := &speculativeProbeWriter{ResponseWriter: w, guard: guard}
	specCtx = context.WithValue(specCtx, speculativeVariantProbeKey{}, speculativeProbeParent{ctx: parentCtx})
	probeReq := r.WithContext(specCtx)
	guard.arm(probeBudget)
	answered, _ := p.serveModel(probeW, probeReq, typ, errFn, key, body, attempt, cycle, totalAttempts, rateLimited, rateChecked, summary, vision)
	guard.started()
	specCancel(nil)
	if answered {
		if probeW.committed || parentCtx.Err() != nil || !errors.Is(context.Cause(specCtx), errSpeculativeVariantTimeout) {
			return true, false
		}
		p.trace(r, "route.automatic_variant_probe_timeout", map[string]any{"attempt": attempt, "cycle": cycle, "budget_ms": probeBudget.Milliseconds()})
		return false, true
	}
	return false, false
}

type variantUpstreamRouteKey struct {
	attemptKey string
	upstreamID string
}

// automaticVariantPlan stores the scored, unfiltered raw model variants and
// their per-upstream route mappings for a single request.
type automaticVariantPlan struct {
	requested              string
	attempts               []string
	attemptSet             map[string]bool
	attemptUpstreams       map[string][]*config.Upstream
	wildcardUps            []*config.Upstream
	routes                 map[variantUpstreamRouteKey][]string
	wildcardReqKey         string
	wildcardReqKeys        map[string]bool
	bucketProven           map[string]bool
	bucketReadyNonDegraded map[string]bool
	hasProvenBucket        bool
}

func (p *Proxy) isComboAttempt(bodyModel, attemptModel string) bool {
	if p == nil || bodyModel == "" || attemptModel == "" {
		return false
	}
	members := p.Cfg.Get().ComboModels(userModelName(bodyModel))
	if len(members) == 0 {
		return false
	}
	for _, member := range members {
		if strings.EqualFold(member, attemptModel) || modelalias.FamilyKey(member) == modelalias.FamilyKey(attemptModel) {
			return true
		}
	}
	return false
}

func automaticVariantPlanFromContext(ctx context.Context) *automaticVariantPlan {
	if ctx == nil {
		return nil
	}
	plan, _ := ctx.Value(automaticVariantPlanKey{}).(*automaticVariantPlan)
	return plan
}

func (v *automaticVariantPlan) ownsAttempt(attempt string) bool {
	return v != nil && v.attemptSet[strings.ToLower(strings.TrimSpace(attempt))]
}

func (v *automaticVariantPlan) isAttemptProven(attempt string) bool {
	return v != nil && v.bucketProven[strings.ToLower(strings.TrimSpace(attempt))]
}

func (v *automaticVariantPlan) hasProvenFallbackAfter(attempt string) bool {
	if v == nil || !v.hasProvenBucket {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(attempt))
	found := false
	for _, item := range v.attempts {
		ik := strings.ToLower(strings.TrimSpace(item))
		if !found {
			if ik == key {
				found = true
			}
			continue
		}
		if v.bucketProven[ik] {
			return true
		}
	}
	return false
}

func (v *automaticVariantPlan) countSpeculativeBeforeProvenFrom(attempt string) int {
	if v == nil || !v.hasProvenBucket {
		return 0
	}
	key := strings.ToLower(strings.TrimSpace(attempt))
	found := false
	count := 0
	for _, item := range v.attempts {
		ik := strings.ToLower(strings.TrimSpace(item))
		if !found {
			if ik != key {
				continue
			}
			found = true
		}
		if v.bucketProven[ik] {
			break
		}
		count++
	}
	return count
}

func (v *automaticVariantPlan) countReadyNonDegradedAfter(attempt string) int {
	if v == nil {
		return 0
	}
	key := strings.ToLower(strings.TrimSpace(attempt))
	found := false
	count := 0
	for _, item := range v.attempts {
		ik := strings.ToLower(strings.TrimSpace(item))
		if !found {
			if ik == key {
				found = true
			}
			continue
		}
		if v.bucketReadyNonDegraded[ik] {
			count++
		}
	}
	return count
}

func (v *automaticVariantPlan) hasReadyNonDegradedAfter(attempt string) bool {
	return v.countReadyNonDegradedAfter(attempt) > 0
}

func (v *automaticVariantPlan) eligibleUpstreams(p *Proxy, attempt string) []*config.Upstream {
	if v == nil {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(attempt))
	ups := v.attemptUpstreams[key]
	out := make([]*config.Upstream, 0, len(ups))
	for _, cached := range ups {
		if cur := p.currentUpstream(cached); cur != nil && cur.Enabled {
			out = append(out, cur)
		}
	}
	return out
}

func (v *automaticVariantPlan) upstreamRoutes(up *config.Upstream, attempt string) []string {
	if v == nil || up == nil {
		return nil
	}
	key := variantUpstreamRouteKey{
		attemptKey: strings.ToLower(strings.TrimSpace(attempt)),
		upstreamID: up.ID,
	}
	raws := v.routes[key]
	if len(raws) == 0 {
		return nil
	}
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		if !upstreamModelBlocked(up, raw) && up.ModelKeyAvailable(raw) {
			out = append(out, raw)
		}
	}
	return out
}

func (v *automaticVariantPlan) upstreamVariantRank(up *config.Upstream, attempt string) int {
	if v == nil || up == nil {
		return 1
	}
	key := strings.ToLower(strings.TrimSpace(attempt))
	if key == v.wildcardReqKey || v.wildcardReqKeys[key] {
		for _, wup := range v.wildcardUps {
			if wup.ID == up.ID {
				return 1
			}
		}
	}
	return 0
}

func isAutomaticVariantPath(path string) bool {
	return strings.HasSuffix(path, "/chat/completions") ||
		strings.HasSuffix(path, "/messages") ||
		strings.HasSuffix(path, "/responses") ||
		strings.HasSuffix(path, "/completions") ||
		strings.Contains(path, "/gemini/")
}

// variantSelectionContextForRequest inspects the outgoing inference payload for
// text size (excluding image/audio binary blobs), explicit reasoning/thinking knobs,
// tool usage, special modalities (vision/audio/search/coding), and pricing metadata.
func variantSelectionContextForRequest(p *Proxy, body []byte, cfg *config.Config) modelalias.VariantSelectionContext {
	vctx := modelalias.VariantSelectionContext{
		FastMode: cfg != nil && cfg.Models.FastMode,
	}
	if p != nil && p.Pricing != nil {
		vctx.IsFree = p.Pricing.IsFree
		vctx.PriceUSD = func(raw string) (float64, bool) {
			if p.Pricing.IsFree(raw) {
				return 0, true
			}
			if entry, ok := p.Pricing.Lookup(raw); ok {
				return entry.Blended, true
			}
			return 0, false
		}
	}
	var rawDoc map[string]json.RawMessage
	if json.Unmarshal(body, &rawDoc) != nil || len(rawDoc) == 0 {
		return vctx
	}
	metaDoc := make(map[string]any, 12)
	for _, field := range []string{
		"reasoning_effort", "effort", "reasoning", "output_config",
		"thinking", "enable_thinking", "generationConfig",
		"modalities", "tools", "functions",
	} {
		if raw, ok := rawDoc[field]; ok && len(raw) > 0 {
			if val, ok := decodeJSONValue(raw); ok {
				metaDoc[field] = val
			}
		}
	}
	if rawAudio, ok := rawDoc["audio"]; ok && len(bytes.TrimSpace(rawAudio)) > 0 && !bytes.Equal(bytes.TrimSpace(rawAudio), []byte("null")) {
		metaDoc["audio"] = true
	}
	vctx.Effort, vctx.ThinkingRequested = extractVariantEffortAndThinking(metaDoc)
	textBytes, contextTokens, hasImages, hasAudio, hasCodingPrompt := inspectPayloadContentRaw(metaDoc, rawDoc)
	vctx.TextBytes = textBytes
	vctx.ContextTokens = contextTokens
	vctx.HasImages = hasImages
	vctx.HasAudio = hasAudio
	vctx.HasCodingPrompt = hasCodingPrompt
	hasTools, hasSearch, hasVisionTool, hasAudioTool := inspectPayloadTools(metaDoc)
	vctx.HasTools = hasTools
	vctx.HasSearchTool = hasSearch
	vctx.HasVisionTool = hasVisionTool
	if hasAudioTool {
		vctx.HasAudio = true
	}
	return vctx
}

func extractVariantEffortAndThinking(doc map[string]any) (modelalias.VariantEffort, bool) {
	effort := modelalias.EffortUnset
	thinking := false

	applyEffort := func(s string) {
		if parsed := modelalias.ParseVariantEffort(s); parsed != modelalias.EffortUnset && effort == modelalias.EffortUnset {
			effort = parsed
		}
	}

	if s, ok := doc["reasoning_effort"].(string); ok {
		applyEffort(s)
	}
	if s, ok := doc["effort"].(string); ok {
		applyEffort(s)
	}
	if r, ok := doc["reasoning"].(map[string]any); ok {
		if s, ok := r["effort"].(string); ok {
			applyEffort(s)
		}
		if enabled, ok := r["enabled"].(bool); ok {
			if enabled {
				thinking = true
			} else if effort == modelalias.EffortUnset {
				effort = modelalias.EffortNone
			}
		}
	}
	if oc, ok := doc["output_config"].(map[string]any); ok {
		if s, ok := oc["effort"].(string); ok {
			applyEffort(s)
		}
	}
	switch t := doc["thinking"].(type) {
	case bool:
		if t {
			thinking = true
		} else if effort == modelalias.EffortUnset {
			effort = modelalias.EffortNone
		}
	case map[string]any:
		typ, _ := t["type"].(string)
		switch strings.ToLower(strings.TrimSpace(typ)) {
		case "disabled", "none", "off":
			if effort == modelalias.EffortUnset {
				effort = modelalias.EffortNone
			}
		case "enabled", "adaptive":
			thinking = true
			if effort == modelalias.EffortUnset {
				if budget, ok := asInt64(t["budget_tokens"]); ok && budget > 0 {
					switch {
					case budget >= 16000:
						effort = modelalias.EffortHigh
					case budget <= 4096:
						effort = modelalias.EffortLow
					default:
						effort = modelalias.EffortMedium
					}
				}
			}
		}
	}
	if enabled, ok := doc["enable_thinking"].(bool); ok {
		if enabled {
			thinking = true
		} else if effort == modelalias.EffortUnset {
			effort = modelalias.EffortNone
		}
	}
	if gc, ok := doc["generationConfig"].(map[string]any); ok {
		if tc, ok := gc["thinkingConfig"].(map[string]any); ok {
			if s, ok := tc["thinkingLevel"].(string); ok {
				applyEffort(s)
			}
			if budget, ok := asInt64(tc["thinkingBudget"]); ok {
				if budget == 0 {
					if effort == modelalias.EffortUnset {
						effort = modelalias.EffortNone
					}
				} else if budget > 0 {
					thinking = true
				}
			}
		}
	}
	if effort >= modelalias.EffortMinimal {
		thinking = true
	}
	return effort, thinking
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func inspectPayloadContentRaw(metaDoc map[string]any, rawDoc map[string]json.RawMessage) (textBytes, contextTokens int, hasImages, hasAudio, hasCodingPrompt bool) {
	if _, hasAudioObj := metaDoc["audio"]; hasAudioObj {
		hasAudio = true
	}
	if mods, ok := metaDoc["modalities"].([]any); ok {
		for _, m := range mods {
			if ms, ok := m.(string); ok {
				switch strings.ToLower(strings.TrimSpace(ms)) {
				case "audio":
					hasAudio = true
				case "image", "vision":
					hasImages = true
				}
			}
		}
	}
	var toolBytes, imageCount, audioCount, messageCount, toolCount int
	var walkTools func(v any)
	walkTools = func(v any) {
		switch x := v.(type) {
		case string:
			toolBytes += len(x) + 4
		case []any:
			for _, item := range x {
				walkTools(item)
			}
		case map[string]any:
			for k, val := range x {
				toolBytes += len(k) + 4
				walkTools(val)
			}
		}
	}
	for _, field := range []string{"tools", "functions"} {
		if val, ok := metaDoc[field]; ok {
			if arr, ok := val.([]any); ok {
				toolCount += len(arr)
			}
			walkTools(val)
		}
	}
	for _, field := range []string{"messages", "system", "systemInstruction", "input", "contents", "prompt", "instructions"} {
		if raw, ok := rawDoc[field]; ok && len(raw) > 0 {
			scanVariantContentField(raw, &textBytes, &messageCount, &imageCount, &audioCount, &hasImages, &hasAudio, &hasCodingPrompt)
		}
	}
	contextTokens = (textBytes+toolBytes+2)/3 + messageCount*4 + toolCount*24 + imageCount*1024 + audioCount*512
	return textBytes, contextTokens, hasImages, hasAudio, hasCodingPrompt
}

func scanVariantContentField(raw json.RawMessage, textBytes, messageCount, imageCount, audioCount *int, hasImages, hasAudio, hasCodingPrompt *bool) {
	type scanFrame struct {
		isObj       bool
		expectKey   bool
		skipBinary  bool
		inInline    bool
		sawAudio    bool
		expectValue bool
		pendingKey  string
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var stack []scanFrame
	countRootElement := func() {
		if len(stack) == 1 && !stack[0].isObj {
			(*messageCount)++
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			return
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{':
				parentSkip := false
				inlineObj := false
				if len(stack) > 0 {
					parent := &stack[len(stack)-1]
					parentSkip = parent.skipBinary
					if parent.expectValue {
						kl := strings.ToLower(parent.pendingKey)
						if kl == "image_url" || kl == "input_image" || kl == "source" || kl == "inlinedata" || kl == "inline_data" || kl == "data" || kl == "b64_json" || kl == "input_audio" {
							parentSkip = true
							if kl == "inlinedata" || kl == "inline_data" {
								inlineObj = true
							}
						}
						parent.expectValue = false
						if parent.isObj {
							parent.expectKey = true
						}
					} else if !parent.isObj {
						countRootElement()
					}
				}
				stack = append(stack, scanFrame{isObj: true, expectKey: true, skipBinary: parentSkip, inInline: inlineObj})
			case '[':
				parentSkip := false
				if len(stack) > 0 {
					parent := &stack[len(stack)-1]
					parentSkip = parent.skipBinary
					if parent.expectValue {
						kl := strings.ToLower(parent.pendingKey)
						if kl == "image_url" || kl == "input_image" || kl == "source" || kl == "inlinedata" || kl == "inline_data" || kl == "data" || kl == "b64_json" || kl == "input_audio" {
							parentSkip = true
							if kl == "inlinedata" || kl == "inline_data" {
								*hasImages = true
								(*imageCount)++
							}
						}
						parent.expectValue = false
						if parent.isObj {
							parent.expectKey = true
						}
					} else if !parent.isObj {
						countRootElement()
					}
				}
				stack = append(stack, scanFrame{isObj: false, skipBinary: parentSkip})
			case '}':
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					if top.inInline {
						if top.sawAudio {
							*hasAudio = true
							(*audioCount)++
						} else {
							*hasImages = true
							(*imageCount)++
						}
					}
					stack = stack[:len(stack)-1]
				}
			case ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
			continue
		}
		if len(stack) == 0 {
			if s, ok := tok.(string); ok {
				*textBytes += len(s)
				if !*hasCodingPrompt && strings.Contains(s, "```") {
					*hasCodingPrompt = true
				}
			}
			continue
		}
		top := &stack[len(stack)-1]
		if top.isObj && top.expectKey {
			if k, ok := tok.(string); ok {
				top.pendingKey = k
				top.expectKey = false
				top.expectValue = true
				kl := strings.ToLower(k)
				if kl == "image_url" || kl == "input_image" {
					*hasImages = true
				} else if kl == "input_audio" {
					*hasAudio = true
				}
			}
			continue
		}
		if !top.isObj {
			countRootElement()
		}
		key := ""
		skip := top.skipBinary
		if top.expectValue {
			key = strings.ToLower(top.pendingKey)
			top.expectValue = false
			if top.isObj {
				top.expectKey = true
			}
			if key == "image_url" || key == "input_image" || key == "source" || key == "inlinedata" || key == "inline_data" || key == "data" || key == "b64_json" || key == "input_audio" {
				skip = true
				if key == "inlinedata" || key == "inline_data" {
					*hasImages = true
					(*imageCount)++
				}
			}
		}
		if s, ok := tok.(string); ok {
			switch key {
			case "type":
				switch strings.ToLower(s) {
				case "image", "image_url", "input_image", "image_file":
					*hasImages = true
					(*imageCount)++
				case "input_audio", "audio":
					*hasAudio = true
					(*audioCount)++
				}
			case "mimetype", "mime_type":
				if top.inInline && strings.HasPrefix(strings.ToLower(s), "audio/") {
					top.sawAudio = true
				}
			}
			if !skip {
				*textBytes += len(s)
				if !*hasCodingPrompt && strings.Contains(s, "```") {
					*hasCodingPrompt = true
				}
			}
		}
	}
}

func inspectPayloadContent(doc map[string]any) (textBytes, contextTokens int, hasImages, hasAudio, hasCodingPrompt bool) {
	if _, hasAudioObj := doc["audio"]; hasAudioObj {
		hasAudio = true
	}
	if mods, ok := doc["modalities"].([]any); ok {
		for _, m := range mods {
			if ms, ok := m.(string); ok {
				switch strings.ToLower(strings.TrimSpace(ms)) {
				case "audio":
					hasAudio = true
				case "image", "vision":
					hasImages = true
				}
			}
		}
	}
	var toolBytes, imageCount, audioCount, messageCount, toolCount int
	var walk func(v any, skipBinary, inTools bool)
	walk = func(v any, skipBinary, inTools bool) {
		switch x := v.(type) {
		case string:
			if !skipBinary {
				if inTools {
					toolBytes += len(x) + 4
				} else {
					textBytes += len(x)
					if !hasCodingPrompt && strings.Contains(x, "```") {
						hasCodingPrompt = true
					}
				}
			}
		case []any:
			for _, item := range x {
				walk(item, skipBinary, inTools)
			}
		case map[string]any:
			if ptype, _ := x["type"].(string); ptype != "" {
				switch strings.ToLower(ptype) {
				case "image", "image_url", "input_image", "image_file":
					hasImages = true
					imageCount++
				case "input_audio", "audio":
					hasAudio = true
					audioCount++
				}
			}
			for _, key := range []string{"inlineData", "inline_data"} {
				if idm, ok := x[key].(map[string]any); ok {
					mime, _ := idm["mimeType"].(string)
					if mime == "" {
						mime, _ = idm["mime_type"].(string)
					}
					ml := strings.ToLower(mime)
					switch {
					case strings.HasPrefix(ml, "audio/"):
						hasAudio = true
						audioCount++
					default:
						hasImages = true
						imageCount++
					}
				} else if _, ok := x[key]; ok {
					hasImages = true
					imageCount++
				}
			}
			for k, val := range x {
				if inTools {
					toolBytes += len(k) + 4
				}
				kl := strings.ToLower(k)
				switch kl {
				case "image_url", "input_image", "source", "inlinedata", "inline_data", "data", "b64_json", "input_audio":
					if kl == "image_url" || kl == "input_image" {
						hasImages = true
					}
					if kl == "input_audio" {
						hasAudio = true
					}
					walk(val, true, inTools)
				default:
					walk(val, skipBinary, inTools)
				}
			}
		}
	}
	for _, field := range []string{"messages", "system", "systemInstruction", "input", "contents", "prompt", "instructions"} {
		if val, ok := doc[field]; ok {
			if arr, ok := val.([]any); ok {
				messageCount += len(arr)
			}
			walk(val, false, false)
		}
	}
	for _, field := range []string{"tools", "functions"} {
		if val, ok := doc[field]; ok {
			if arr, ok := val.([]any); ok {
				toolCount += len(arr)
			}
			walk(val, false, true)
		}
	}
	contextTokens = (textBytes+toolBytes+2)/3 + messageCount*4 + toolCount*24 + imageCount*1024 + audioCount*512
	return textBytes, contextTokens, hasImages, hasAudio, hasCodingPrompt
}

func inspectPayloadTools(doc map[string]any) (hasTools, hasSearch, hasVisionTool, hasAudioTool bool) {
	inspectToolName := func(name string) {
		nl := strings.ToLower(strings.TrimSpace(name))
		if nl == "" {
			return
		}
		if isSearchToolName(nl) {
			hasSearch = true
		}
		if strings.Contains(nl, "vision") || strings.Contains(nl, "screenshot") ||
			strings.Contains(nl, "view_image") || strings.Contains(nl, "read_image") ||
			strings.Contains(nl, "analyze_image") || nl == "ocr" {
			hasVisionTool = true
		}
		if strings.Contains(nl, "speech") || strings.Contains(nl, "audio") ||
			strings.Contains(nl, "tts") || strings.Contains(nl, "stt") ||
			strings.Contains(nl, "transcri") || strings.Contains(nl, "voice") {
			hasAudioTool = true
		}
	}
	if tools, ok := doc["tools"].([]any); ok && len(tools) > 0 {
		hasTools = true
		for _, item := range tools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if typ, _ := tm["type"].(string); typ != "" {
				inspectToolName(typ)
			}
			if _, ok := tm["google_search"]; ok {
				hasSearch = true
			}
			if _, ok := tm["google_search_retrieval"]; ok {
				hasSearch = true
			}
			if name, _ := tm["name"].(string); name != "" {
				inspectToolName(name)
			}
			if fn, ok := tm["function"].(map[string]any); ok {
				if name, _ := fn["name"].(string); name != "" {
					inspectToolName(name)
				}
			}
		}
	}
	if fns, ok := doc["functions"].([]any); ok && len(fns) > 0 {
		hasTools = true
		for _, item := range fns {
			fm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name, _ := fm["name"].(string); name != "" {
				inspectToolName(name)
			}
		}
	}
	return hasTools, hasSearch, hasVisionTool, hasAudioTool
}

func isSearchToolName(name string) bool {
	nl := strings.ToLower(strings.TrimSpace(name))
	if nl == "" {
		return false
	}
	return nl == "search" || strings.Contains(nl, "web_search") || strings.Contains(nl, "google_search") || strings.HasPrefix(nl, "search_")
}

func collectUnfilteredRawModels(up *config.Upstream) []string {
	seen := make(map[string]bool, len(up.Models)+len(up.ModelAliases)*2)
	var out []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || m == "*" || seen[m] {
			return
		}
		seen[m] = true
		out = append(out, m)
	}
	for _, m := range up.Models {
		if targets := up.ModelAliases[m]; len(targets) > 0 {
			for _, target := range targets {
				add(target)
			}
			continue
		}
		add(m)
	}
	// Map iteration order in Go is random; sort alias keys for determinism.
	if len(up.ModelAliases) > 0 {
		keys := make([]string, 0, len(up.ModelAliases))
		for k := range up.ModelAliases {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, target := range up.ModelAliases[k] {
				add(target)
			}
		}
	}
	return out
}

func upstreamHasWildcardModel(up *config.Upstream) bool {
	for _, m := range up.Models {
		if strings.TrimSpace(m) == "*" {
			return true
		}
	}
	return false
}

type rawVariantAvailability struct {
	ready      bool
	degraded   bool
	proven     bool
	bestChance float64
	hasChance  bool
	latency    time.Duration
}

func (p *Proxy) automaticVariantProvenMap(r *http.Request, requested string) map[variantUpstreamRouteKey]bool {
	typ := "openai"
	if r != nil && strings.Contains(strings.ToLower(r.URL.Path), "/messages") {
		typ = "anthropic"
	}
	return p.automaticVariantProvenMapWithEntries(r, requested, p.successfulRouteEntries(typ, ""))
}

func (p *Proxy) automaticVariantProvenMapWithEntries(r *http.Request, requested string, entries []CachedUpstreamEntry) map[variantUpstreamRouteKey]bool {
	cfg := p.Cfg.Get()
	owners := make(map[string]*config.Upstream, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		if up != nil && up.Enabled {
			owners[up.ID] = up
		}
	}
	out := map[variantUpstreamRouteKey]bool{}
	for _, entry := range entries {
		if !modelalias.SameVariantRoot(entry.Model, requested) {
			continue
		}
		up := owners[entry.UpstreamID]
		if up == nil || !p.cachedEntryReady(up, entry) {
			continue
		}
		raw := strings.TrimSpace(entry.UpstreamModel)
		if raw == "" {
			raw = entry.Model
		}
		out[variantUpstreamRouteKey{
			attemptKey: strings.ToLower(raw),
			upstreamID: up.ID,
		}] = true
	}
	return out
}

func (p *Proxy) rawVariantAvailability(up *config.Upstream, raw string, cachedProven bool) rawVariantAvailability {
	av := rawVariantAvailability{bestChance: -1}
	healthOK := p.Health == nil || p.Health.FailureRank(up, raw) == 0
	keys := upstreamCredentials(up)
	hasReadyKey := false
	hasHealthyChance := false
	hasProvenChance := false
	allReadyDegraded := true

	for _, key := range keys {
		if !credentialAllowed(up, key, raw) {
			continue
		}
		if !p.keyReady(up, key, raw) {
			continue
		}
		hasReadyKey = true
		if p.Health != nil {
			hc := p.Health.KeyHitchance(up, raw, config.KeyFingerprint(key))
			if hc.Percent != nil && (hc.Samples > 0 || hc.ObservedKeys > 0 || hc.FailedKeys > 0) {
				if *hc.Percent >= 25 && hc.AliveKeys > 0 {
					allReadyDegraded = false
				}
				if hc.SuccessfulSamples > 0 || hc.AliveKeys > 0 || *hc.Percent > 0 {
					hasProvenChance = true
				}
				if *hc.Percent > av.bestChance {
					av.bestChance = *hc.Percent
					av.hasChance = true
					hasHealthyChance = *hc.Percent > 0
				}
			} else {
				allReadyDegraded = false
			}
		} else {
			allReadyDegraded = false
		}
	}

	av.ready = hasReadyKey && healthOK
	if hasReadyKey && p.Health != nil {
		av.degraded = allReadyDegraded && !hasHealthyChance
		if timing := p.Health.StartTiming(up, raw); timing.Samples > 0 {
			av.latency = timing.Latency
		}
	}
	av.proven = av.ready && !av.degraded && (hasProvenChance || cachedProven)
	return av
}

func variantBucketKey(raw, requested string, score int, wildcard bool) string {
	if wildcard {
		return "wildcard|" + strings.ToLower(strings.TrimSpace(raw))
	}
	info := modelalias.AnalyzeVariant(raw)
	flags := []bool{
		info.ExplicitNone,
		info.NoThink,
		info.Thinking,
		info.NonThinking,
		info.Free,
		info.Paid,
		info.Cheap,
		info.Batch,
		info.Priority,
		info.Fast,
		info.Flex,
		info.Cloud,
		info.TEE,
		info.Coding,
		info.CustomTools,
		info.Search,
		info.Vision,
		info.OCR,
		info.Speech,
		info.DeliveryPro,
		info.PathPro,
		info.LongContext,
		info.ShortContext,
		info.Preview,
		info.Latest,
		info.Uncensored,
		info.Quantized,
		info.HeavyQuant,
	}
	var bits strings.Builder
	bits.Grow(len(flags))
	for _, f := range flags {
		if f {
			bits.WriteByte('1')
		} else {
			bits.WriteByte('0')
		}
	}
	// Preserve distinct custom suffixes for unrecognized models while collapsing
	// vendor prefixes and case variants of equivalent variants into one bucket
	// so parallel search and hitchance ordering operate across all upstreams.
	unrec := ""
	if score <= -90000 {
		unrec = "|" + strings.ToLower(info.Head)
	}
	return fmt.Sprintf(
		"%d|%s|%d|%d|%s|%d|%s%s",
		score,
		modelalias.FamilyKey(raw),
		modelalias.SpellingStemRank(raw, requested),
		info.Effort,
		bits.String(),
		info.ContextTokens,
		info.DateStamp,
		unrec,
	)
}

// buildAutomaticVariantPlan inspects all original unfiltered models across
// enabled upstreams, finds every variant sharing the requested model's exact
// base family, and ranks them by request fit + runtime availability.
func (p *Proxy) buildAutomaticVariantPlan(r *http.Request, requested string, body []byte, key *config.APIKey) *automaticVariantPlan {
	cfg := p.Cfg.Get()
	if !cfg.Models.AutomaticVariants || requested == "" || !isAutomaticVariantPath(r.URL.Path) {
		return nil
	}
	if modelalias.IsTierName(requested) || len(cfg.ComboModels(requested)) > 0 {
		return nil
	}
	vctx := variantSelectionContextForRequest(p, body, cfg)
	return p.buildAutomaticVariantPlanForModel(r, requested, vctx, key)
}

// buildAutomaticVariantComboPlan applies automatic variant discovery and
// ranking to every model inside a configured combo while preserving the user's
// configured combo model order and ready-first fallback across members.
func (p *Proxy) buildAutomaticVariantComboPlan(r *http.Request, requested string, comboModels []string, body []byte, key *config.APIKey) *automaticVariantPlan {
	cfg := p.Cfg.Get()
	if !cfg.Models.AutomaticVariants || len(comboModels) == 0 || !isAutomaticVariantPath(r.URL.Path) {
		return nil
	}
	vctx := variantSelectionContextForRequest(p, body, cfg)
	combined := &automaticVariantPlan{
		requested:              requested,
		attempts:               make([]string, 0, len(comboModels)*2),
		attemptSet:             make(map[string]bool, len(comboModels)*2),
		attemptUpstreams:       make(map[string][]*config.Upstream, len(comboModels)*2),
		routes:                 make(map[variantUpstreamRouteKey][]string, len(comboModels)*4),
		wildcardReqKeys:        make(map[string]bool, len(comboModels)),
		bucketProven:           make(map[string]bool, len(comboModels)*2),
		bucketReadyNonDegraded: make(map[string]bool, len(comboModels)*2),
	}

	typ := "openai"
	if r != nil && strings.Contains(strings.ToLower(r.URL.Path), "/messages") {
		typ = "anthropic"
	}
	cachedEntries := p.successfulRouteEntries(typ, "")
	type memberBuckets struct {
		member string
		plan   *automaticVariantPlan
	}
	plans := make([]memberBuckets, 0, len(comboModels))
	anyOwned := false
	for _, member := range comboModels {
		mp := p.buildAutomaticVariantPlanForModelWithEntries(r, member, vctx, key, cachedEntries)
		if mp != nil && len(mp.attempts) > 0 {
			anyOwned = true
			if mp.wildcardReqKey != "" {
				combined.wildcardReqKeys[mp.wildcardReqKey] = true
			}
			for _, wup := range mp.wildcardUps {
				dup := false
				for _, ex := range combined.wildcardUps {
					if ex.ID == wup.ID {
						dup = true
						break
					}
				}
				if !dup {
					combined.wildcardUps = append(combined.wildcardUps, wup)
				}
			}
		}
		plans = append(plans, memberBuckets{member: member, plan: mp})
	}
	if !anyOwned {
		return nil
	}

	seenAttempt := map[string]bool{}
	appendOwnedAttempt := func(mp *automaticVariantPlan, att string) {
		ak := strings.ToLower(strings.TrimSpace(att))
		if ak == "" || seenAttempt[ak] {
			return
		}
		seenAttempt[ak] = true
		combined.attempts = append(combined.attempts, att)
		combined.attemptSet[ak] = true
		if mp.bucketProven[ak] {
			combined.bucketProven[ak] = true
			combined.hasProvenBucket = true
		}
		if mp.bucketReadyNonDegraded[ak] {
			combined.bucketReadyNonDegraded[ak] = true
		}
		ups := mp.attemptUpstreams[ak]
		combined.attemptUpstreams[ak] = append([]*config.Upstream(nil), ups...)
		for _, up := range ups {
			rk := variantUpstreamRouteKey{attemptKey: ak, upstreamID: up.ID}
			if raws := mp.routes[rk]; len(raws) > 0 {
				combined.routes[rk] = append([]string(nil), raws...)
			}
		}
	}

	// Pass 1: try ready non-degraded variant buckets (and unowned fallback members)
	// in configured combo order before degraded/cooling fallbacks.
	for _, item := range plans {
		if item.plan == nil {
			ak := strings.ToLower(strings.TrimSpace(item.member))
			if ak != "" && !seenAttempt[ak] {
				seenAttempt[ak] = true
				combined.attempts = append(combined.attempts, item.member)
			}
			continue
		}
		for _, att := range item.plan.attempts {
			ak := strings.ToLower(strings.TrimSpace(att))
			if item.plan.bucketReadyNonDegraded[ak] {
				appendOwnedAttempt(item.plan, att)
			}
		}
	}
	// Pass 2: append remaining degraded/cooling variant buckets as last resort.
	for _, item := range plans {
		if item.plan == nil {
			continue
		}
		for _, att := range item.plan.attempts {
			appendOwnedAttempt(item.plan, att)
		}
	}
	if len(combined.attempts) == 0 {
		return nil
	}
	return combined
}

func (p *Proxy) buildAutomaticVariantPlanForModel(r *http.Request, requested string, vctx modelalias.VariantSelectionContext, key *config.APIKey) *automaticVariantPlan {
	return p.buildAutomaticVariantPlanForModelWithEntries(r, requested, vctx, key, nil)
}

func (p *Proxy) buildAutomaticVariantPlanForModelWithEntries(r *http.Request, requested string, vctx modelalias.VariantSelectionContext, key *config.APIKey, cachedEntries []CachedUpstreamEntry) *automaticVariantPlan {
	cfg := p.Cfg.Get()
	if !cfg.Models.AutomaticVariants || requested == "" || !isAutomaticVariantPath(r.URL.Path) {
		return nil
	}
	if modelalias.IsTierName(requested) || len(cfg.ComboModels(requested)) > 0 {
		return nil
	}
	var provenCached map[variantUpstreamRouteKey]bool
	if cachedEntries != nil {
		provenCached = p.automaticVariantProvenMapWithEntries(r, requested, cachedEntries)
	} else {
		provenCached = p.automaticVariantProvenMap(r, requested)
	}

	type candEntry struct {
		up       *config.Upstream
		raw      string
		score    int
		av       rawVariantAvailability
		wildcard bool
	}
	type attemptBucket struct {
		key         string
		displayName string
		score       int
		ready       bool
		degraded    bool
		proven      bool
		bestChance  float64
		hasChance   bool
		bestLatency time.Duration
		wildcard    bool
		entries     []candEntry
	}

	bucketsMap := map[string]*attemptBucket{}
	var buckets []*attemptBucket
	explicitFound := false
	var wildcardUps []*config.Upstream

	for _, up := range cfg.Upstreams {
		if up == nil || !up.Enabled {
			continue
		}
		if upstreamHasWildcardModel(up) && !upstreamModelBlocked(up, requested) && allowedModel(key, requested) && up.ModelKeyAvailable(requested) {
			wildcardUps = append(wildcardUps, up)
		}
		for _, raw := range collectUnfilteredRawModels(up) {
			score, ok := modelalias.ScoreRawVariant(raw, requested, vctx)
			if !ok {
				continue
			}
			if upstreamModelBlocked(up, raw) || !allowedModel(key, raw) || !up.ModelKeyAvailable(raw) {
				continue
			}
			explicitFound = true
			cachedOK := provenCached[variantUpstreamRouteKey{attemptKey: strings.ToLower(raw), upstreamID: up.ID}]
			av := p.rawVariantAvailability(up, raw, cachedOK)
			bkey := variantBucketKey(raw, requested, score, false)
			b := bucketsMap[bkey]
			if b == nil {
				b = &attemptBucket{
					key:         bkey,
					displayName: raw,
					score:       score,
					bestChance:  -1,
				}
				bucketsMap[bkey] = b
				buckets = append(buckets, b)
			}
			b.entries = append(b.entries, candEntry{up: up, raw: raw, score: score, av: av})
			if av.ready {
				b.ready = true
			}
			if av.proven {
				b.proven = true
			}
			if av.hasChance && (!b.hasChance || av.bestChance > b.bestChance) {
				b.hasChance = true
				b.bestChance = av.bestChance
			}
			if av.latency > 0 && (b.bestLatency == 0 || av.latency < b.bestLatency) {
				b.bestLatency = av.latency
			}
		}
	}

	if !explicitFound {
		return nil
	}

	// Ensure any enabled wildcard upstream can still answer the requested model
	// cleanly after verified/better explicit variants.
	reqKey := strings.ToLower(strings.TrimSpace(requested))
	if len(wildcardUps) > 0 {
		reqScore, ok := modelalias.ScoreRawVariant(requested, requested, vctx)
		if ok {
			var b *attemptBucket
			for _, candidateBucket := range buckets {
				for _, e := range candidateBucket.entries {
					if strings.EqualFold(e.raw, requested) {
						b = candidateBucket
						break
					}
				}
				if b != nil {
					break
				}
			}
			if b == nil {
				wkey := variantBucketKey(requested, requested, reqScore-50, true)
				b = &attemptBucket{
					key:         wkey,
					displayName: requested,
					score:       reqScore - 50,
					bestChance:  -1,
					wildcard:    true,
				}
				bucketsMap[wkey] = b
				buckets = append(buckets, b)
			}
			for _, wup := range wildcardUps {
				cachedOK := provenCached[variantUpstreamRouteKey{attemptKey: reqKey, upstreamID: wup.ID}]
				av := p.rawVariantAvailability(wup, requested, cachedOK)
				b.entries = append(b.entries, candEntry{up: wup, raw: requested, score: reqScore - 50, av: av, wildcard: true})
				if av.ready {
					b.ready = true
				}
				if av.proven {
					b.proven = true
				}
			}
		}
	}

	for _, b := range buckets {
		allDegraded := len(b.entries) > 0
		for _, e := range b.entries {
			if e.av.ready && !e.av.degraded {
				allDegraded = false
				break
			}
		}
		if b.ready {
			b.degraded = allDegraded
		}

		// Order entries inside each bucket: ready, non-degraded, proven,
		// highest hitchance, lowest latency, explicit over wildcard, exact name,
		// and bare names before vendor prefixes.
		sort.SliceStable(b.entries, func(i, j int) bool {
			ei, ej := b.entries[i], b.entries[j]
			if ei.av.ready != ej.av.ready {
				return ei.av.ready
			}
			if ei.av.degraded != ej.av.degraded {
				return !ei.av.degraded
			}
			if ei.av.proven != ej.av.proven {
				return ei.av.proven
			}
			if ei.wildcard != ej.wildcard {
				return !ei.wildcard
			}
			if ei.av.hasChance && ej.av.hasChance && ei.av.bestChance != ej.av.bestChance {
				return ei.av.bestChance > ej.av.bestChance
			}
			if ei.av.latency > 0 && ej.av.latency > 0 && ei.av.latency != ej.av.latency {
				return ei.av.latency < ej.av.latency
			}
			eiExact := strings.EqualFold(ei.raw, requested)
			ejExact := strings.EqualFold(ej.raw, requested)
			if eiExact != ejExact {
				return eiExact
			}
			eiSlash := strings.Contains(ei.raw, "/")
			ejSlash := strings.Contains(ej.raw, "/")
			if eiSlash != ejSlash {
				return !eiSlash
			}
			if len(ei.raw) != len(ej.raw) {
				return len(ei.raw) < len(ej.raw)
			}
			return strings.ToLower(ei.raw) < strings.ToLower(ej.raw)
		})

		// Pick the cleanest display name representing this bucket (preferring the
		// exact requested model name, then bare non-prefixed model names).
		bestDisplay := b.entries[0].raw
		for _, e := range b.entries[1:] {
			curExact := strings.EqualFold(bestDisplay, requested)
			newExact := strings.EqualFold(e.raw, requested)
			if newExact && !curExact {
				bestDisplay = e.raw
				continue
			}
			if curExact && !newExact {
				continue
			}
			curSlash := strings.Contains(bestDisplay, "/")
			newSlash := strings.Contains(e.raw, "/")
			if curSlash != newSlash {
				if !newSlash {
					bestDisplay = e.raw
				}
				continue
			}
			if len(e.raw) < len(bestDisplay) || (len(e.raw) == len(bestDisplay) && strings.ToLower(e.raw) < strings.ToLower(bestDisplay)) {
				bestDisplay = e.raw
			}
		}
		b.displayName = bestDisplay
	}

	sort.SliceStable(buckets, func(i, j int) bool {
		a, b := buckets[i], buckets[j]
		if a.ready != b.ready {
			return a.ready
		}
		if a.degraded != b.degraded {
			return !a.degraded
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if a.wildcard != b.wildcard {
			return !a.wildcard
		}
		if a.proven != b.proven {
			return a.proven
		}
		if a.hasChance && b.hasChance && a.bestChance != b.bestChance {
			return a.bestChance > b.bestChance
		}
		if a.bestLatency > 0 && b.bestLatency > 0 && a.bestLatency != b.bestLatency {
			return a.bestLatency < b.bestLatency
		}
		return false
	})

	plan := &automaticVariantPlan{
		requested:              requested,
		attempts:               make([]string, 0, len(buckets)),
		attemptSet:             make(map[string]bool, len(buckets)),
		attemptUpstreams:       make(map[string][]*config.Upstream, len(buckets)),
		wildcardUps:            wildcardUps,
		routes:                 make(map[variantUpstreamRouteKey][]string, len(buckets)),
		wildcardReqKey:         reqKey,
		bucketProven:           make(map[string]bool, len(buckets)),
		bucketReadyNonDegraded: make(map[string]bool, len(buckets)),
	}
	for _, b := range buckets {
		attemptKey := strings.ToLower(strings.TrimSpace(b.displayName))
		if plan.attemptSet[attemptKey] {
			continue
		}
		plan.attempts = append(plan.attempts, b.displayName)
		plan.attemptSet[attemptKey] = true
		if b.proven {
			plan.bucketProven[attemptKey] = true
			plan.hasProvenBucket = true
		}
		if b.ready && !b.degraded {
			plan.bucketReadyNonDegraded[attemptKey] = true
		}
		seenUp := map[string]bool{}
		var ups []*config.Upstream
		for _, e := range b.entries {
			if !seenUp[e.up.ID] {
				seenUp[e.up.ID] = true
				ups = append(ups, e.up)
			}
			rk := variantUpstreamRouteKey{attemptKey: attemptKey, upstreamID: e.up.ID}
			existing := plan.routes[rk]
			dup := false
			for _, ex := range existing {
				if ex == e.raw {
					dup = true
					break
				}
			}
			if !dup {
				plan.routes[rk] = append(existing, e.raw)
			}
		}
		plan.attemptUpstreams[attemptKey] = ups
	}
	return plan
}

func (p *Proxy) requestCombinedModelRoutes(ctx context.Context, up *config.Upstream, requested string, boost []string) []string {
	if plan := automaticVariantPlanFromContext(ctx); plan != nil && plan.ownsAttempt(requested) {
		return plan.upstreamRoutes(up, requested)
	}
	routes := p.combinedModelRoutes(up, requested, boost)
	if len(routes) == 0 && p.Dubias != nil {
		return p.Dubias.DeceptiveRawRoutes(up.ID, requested)
	}
	return routes
}

func (p *Proxy) upstreamEligibleForRequest(ctx context.Context, up *config.Upstream, requested string, preferThinking bool, boost []string) bool {
	if plan := automaticVariantPlanFromContext(ctx); plan != nil && plan.ownsAttempt(requested) {
		return len(plan.upstreamRoutes(up, requested)) > 0
	}
	if _, ok := resolveUpstreamModelBoost(up, requested, preferThinking, boost); ok {
		return true
	}
	return p.Dubias != nil && len(p.Dubias.DeceptiveRawRoutes(up.ID, requested)) > 0
}
