package modelalias

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
)

// VariantEffort represents the explicit reasoning/thinking level of a model
// variant or client request.
type VariantEffort int

const (
	EffortUnset VariantEffort = iota
	EffortNone
	EffortMinimal
	EffortLow
	EffortMedium
	EffortHigh
	EffortXHigh
	EffortMax
)

// ParseVariantEffort converts a request reasoning effort string into a
// VariantEffort. Explicit disable markers ("none", "off", "disable", "disabled")
// return EffortNone so automatic variant selection can prefer non-thinking
// variants cleanly.
func ParseVariantEffort(s string) VariantEffort {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "off", "disable", "disabled", "no", "false":
		return EffortNone
	case "minimal", "min":
		return EffortMinimal
	case "low":
		return EffortLow
	case "medium", "med":
		return EffortMedium
	case "high":
		return EffortHigh
	case "xhigh", "very_high", "very-high":
		return EffortXHigh
	case "max", "ultra":
		return EffortMax
	default:
		return EffortUnset
	}
}

// VariantInfo describes the variant metadata extracted from an unfiltered raw
// upstream model ID alongside its canonical family root key.
//
// Size, speed, and model-tier identifiers such as pro, nano, mini, micro,
// small, large, xl, plus, air, flash, flashx, lite, and turbo are preserved in
// RootKey because they denote distinct models; variants like -low, -free,
// -batch, or -thinking on top of those models still group under that model's
// own RootKey (for example gpt-5.6-nano -> gpt-5.6-nano-low).
type VariantInfo struct {
	Raw           string
	Head          string
	RootKey       string
	DisplayRoot   string
	Effort        VariantEffort
	ExplicitNone  bool
	NoThink       bool // explicit no-think / non-reasoning / nothinking variants
	Thinking      bool
	NonThinking   bool
	Free          bool
	Paid          bool
	Cheap         bool
	Batch         bool
	Priority      bool
	Fast          bool
	Flex          bool
	Cloud         bool
	TEE           bool
	Coding        bool
	CustomTools   bool
	Search        bool
	Vision        bool
	OCR           bool
	Speech        bool
	DeliveryPro   bool // :pro delivery tag
	PathPro       bool // Pro/ path prefix
	ContextTokens int
	LongContext   bool
	ShortContext  bool
	Preview       bool
	Latest        bool
	Uncensored    bool
	Quantized     bool
	HeavyQuant    bool
	DateStamp     string // YYYYMMDD or 0000MMDD
	InfraPrefix   bool
	InfraSuffix   bool
	VariantCount  int
}

// VariantSelectionContext carries the client request signals and pricing lookup
// hooks used to score and rank unfiltered raw model variants.
type VariantSelectionContext struct {
	TextBytes         int
	ContextTokens     int // estimated total context tokens across messages, system, tools, and output budget
	Effort            VariantEffort
	ThinkingRequested bool
	HasTools          bool
	HasCodingPrompt   bool
	HasSearchTool     bool
	HasImages         bool
	HasVisionTool     bool
	HasAudio          bool
	FastMode          bool
	IsFree            func(rawModel string) bool
	PriceUSD          func(rawModel string) (blended float64, known bool)
}

var contextTokenThresholds = struct {
	large int
	huge  int
	ultra int
}{
	large: 12_000,
	huge:  64_000,
	ultra: 180_000,
}

func effectiveContextTokens(ctx VariantSelectionContext) int {
	if ctx.ContextTokens > 0 {
		return ctx.ContextTokens
	}
	if ctx.TextBytes <= 0 {
		return 0
	}
	return (ctx.TextBytes + 2) / 3
}

type variantMemo struct {
	values sync.Map
	count  atomic.Int64
}

func (m *variantMemo) get(name string, build func(string) VariantInfo) VariantInfo {
	if cached, ok := m.values.Load(name); ok {
		return cached.(VariantInfo)
	}
	value := build(name)
	if m.count.Load() < maxMemoEntries {
		if _, loaded := m.values.LoadOrStore(name, value); !loaded {
			m.count.Add(1)
		}
	}
	return value
}

var variantCache variantMemo

// AnalyzeVariant inspects a raw unfiltered upstream model name and extracts all
// known prefixes, colon delivery tags, context markers, effort/capability
// suffixes, and date stamps without removing separate model identifiers
// (pro, nano, mini, micro, small, large, xl, plus, air, flash, flashx, lite,
// turbo, parameter sizes, etc.).
func AnalyzeVariant(raw string) VariantInfo {
	return variantCache.get(strings.TrimSpace(raw), buildVariantInfo)
}

func buildVariantInfo(raw string) VariantInfo {
	info := VariantInfo{Raw: raw}
	if raw == "" {
		return info
	}
	leaf := stripVariantPath(raw, &info)
	leaf = stripWeightExt(leaf)
	leaf = stripVariantColonTags(leaf, &info)
	leaf = stripVariantPrefixes(leaf, &info)
	leaf = stripVariantBracketContext(leaf, &info)
	leaf = peelVariantSuffixes(leaf, &info)
	leaf = strings.Trim(leaf, "-_ ")
	info.Head = leaf
	info.RootKey = FamilyKey(leaf)
	if info.RootKey == "" && leaf != "" {
		info.RootKey = strings.ToLower(leaf)
	}
	info.DisplayRoot = DisplayName(leaf)
	return info
}

func stripVariantPath(raw string, info *VariantInfo) string {
	trimmed := strings.TrimRight(raw, `/\`)
	cut := strings.LastIndexAny(trimmed, `/\`)
	if cut < 0 {
		return trimmed
	}
	prefixPath := trimmed[:cut]
	leaf := trimmed[cut+1:]
	for _, seg := range strings.FieldsFunc(prefixPath, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch strings.ToLower(strings.TrimSpace(seg)) {
		case "no-think", "nothink", "no-thinking", "non-thinking", "non-reasoning":
			info.NoThink = true
			info.NonThinking = true
			info.ExplicitNone = true
			if info.Effort == EffortUnset {
				info.Effort = EffortNone
			}
			info.VariantCount++
		case "free", "bonus":
			info.Free = true
			info.VariantCount++
		case "batch":
			info.Batch = true
			info.VariantCount++
		case "coding", "code":
			info.Coding = true
			info.VariantCount++
		case "fast":
			info.Fast = true
			info.VariantCount++
		case "pro":
			info.PathPro = true
			info.VariantCount++
		case "kiro", "antigravity", "ag", "lora":
			info.InfraPrefix = true
			info.VariantCount++
		}
	}
	return leaf
}

func stripWeightExt(name string) string {
	if cut := strings.LastIndexByte(name, '.'); cut > 0 {
		ext := strings.ToLower(name[cut:])
		if ext == ".gz" || ext == ".xz" || ext == ".zst" || ext == ".bz2" {
			if inner := strings.LastIndexByte(name[:cut], '.'); inner > 0 && weightExtensions[strings.ToLower(name[inner:cut])] {
				name = name[:cut]
			}
		}
		if cut = strings.LastIndexByte(name, '.'); cut > 0 && weightExtensions[strings.ToLower(name[cut:])] {
			name = name[:cut]
		}
	}
	return strings.TrimSpace(name)
}

func stripVariantPrefixes(name string, info *VariantInfo) string {
	type prefixRule struct {
		prefix string
		apply  func(*VariantInfo)
	}
	rules := []prefixRule{
		{prefix: "no-think-", apply: func(i *VariantInfo) {
			i.NoThink = true
			i.NonThinking = true
			i.ExplicitNone = true
			if i.Effort == EffortUnset {
				i.Effort = EffortNone
			}
		}},
		{prefix: "nothink-", apply: func(i *VariantInfo) {
			i.NoThink = true
			i.NonThinking = true
			i.ExplicitNone = true
			if i.Effort == EffortUnset {
				i.Effort = EffortNone
			}
		}},
		{prefix: "free-", apply: func(i *VariantInfo) { i.Free = true }},
		{prefix: "batch-", apply: func(i *VariantInfo) { i.Batch = true }},
		{prefix: "coding-", apply: func(i *VariantInfo) { i.Coding = true }},
		{prefix: "fast-", apply: func(i *VariantInfo) { i.Fast = true }},
		{prefix: "kiro-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
		{prefix: "gwm-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
		{prefix: "fw-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
		{prefix: "e2ee-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
		{prefix: "orcacyber-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
		{prefix: "0g-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
		{prefix: "zai-", apply: func(i *VariantInfo) { i.InfraPrefix = true }},
	}
	for {
		lower := strings.ToLower(name)
		matched := false
		for _, rule := range rules {
			if strings.HasPrefix(lower, rule.prefix) && len(name) > len(rule.prefix)+2 && hasAlnum(name[len(rule.prefix):]) {
				rule.apply(info)
				info.VariantCount++
				name = name[len(rule.prefix):]
				matched = true
				break
			}
		}
		if !matched {
			return name
		}
	}
}

func stripVariantColonTags(name string, info *VariantInfo) string {
	if !strings.Contains(name, ":") {
		return name
	}
	parts := strings.Split(name, ":")
	kept := parts[:1]
	for _, rawTag := range parts[1:] {
		tag := strings.ToLower(strings.TrimSpace(rawTag))
		if applyColonVariantTag(tag, info) {
			info.VariantCount++
			continue
		}
		kept = append(kept, rawTag)
	}
	return strings.Join(kept, ":")
}

func applyColonVariantTag(tag string, info *VariantInfo) bool {
	switch tag {
	case "free", "bonus":
		info.Free = true
	case "paid":
		info.Paid = true
	case "batch":
		info.Batch = true
	case "fast", "nitro":
		info.Fast = true
	case "cheap", "floor":
		info.Cheap = true
	case "reliable":
		info.Priority = true
	case "exacto":
		info.CustomTools = true
		info.Coding = true
	case "pro":
		info.DeliveryPro = true
	case "flex":
		info.Flex = true
	case "tee":
		info.TEE = true
	case "cloud":
		info.Cloud = true
	case "latest":
		info.Latest = true
	case "thinking", "think":
		info.Thinking = true
	case "nothinking", "non-reasoning":
		info.NoThink = true
		info.NonThinking = true
		info.ExplicitNone = true
		if info.Effort == EffortUnset {
			info.Effort = EffortNone
		}
	case "fp8", "bf16":
		info.Quantized = true
	case "q8_0", "q4_0", "q4_k_m", "q5_k_m", "q6_k", "nvfp4", "awq", "exl3", "int4", "int8":
		info.Quantized = true
		info.HeavyQuant = true
	default:
		return false
	}
	return true
}

func stripVariantBracketContext(head string, info *VariantInfo) string {
	for {
		trimmed := strings.TrimSpace(head)
		if !strings.HasSuffix(trimmed, "]") {
			return trimmed
		}
		open := strings.LastIndexByte(trimmed, '[')
		if open <= 0 {
			return trimmed
		}
		tag := strings.ToLower(strings.TrimSpace(trimmed[open+1 : len(trimmed)-1]))
		if tokens, ok := parseContextToken(tag); ok {
			applyContextTokens(tokens, info)
			info.VariantCount++
			head = strings.TrimSpace(trimmed[:open])
			continue
		}
		return trimmed
	}
}

func parseContextToken(tok string) (int, bool) {
	switch tok {
	case "long", "longcontext", "longtext":
		return 256_000, true
	case "short", "compact":
		return 32_000, true
	}
	if len(tok) < 2 {
		return 0, false
	}
	unit := tok[len(tok)-1]
	numStr := tok[:len(tok)-1]
	if !isAllDigits(numStr) {
		return 0, false
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return 0, false
	}
	switch unit {
	case 'm':
		if n >= 1 && n <= 16 {
			return n * 1_000_000, true
		}
	case 'k':
		if n >= 4 && n <= 4096 {
			return n * 1_000, true
		}
	}
	return 0, false
}

func applyContextTokens(tokens int, info *VariantInfo) {
	if tokens >= 128_000 {
		info.LongContext = true
		if tokens > info.ContextTokens {
			info.ContextTokens = tokens
		}
		return
	}
	if tokens > 0 && tokens <= 32_000 {
		info.ShortContext = true
		if info.ContextTokens == 0 || tokens < info.ContextTokens {
			info.ContextTokens = tokens
		}
	}
}

func peelVariantSuffixes(head string, info *VariantInfo) string {
	for {
		lower := strings.ToLower(head)
		if next, ok := peelDateSuffix(head, lower, info); ok {
			head = next
			info.VariantCount++
			continue
		}
		if next, ok := peelMultiTokenVariantSuffix(head, lower, info); ok {
			head = next
			info.VariantCount++
			continue
		}
		if next, ok := peelSingleTokenVariantSuffix(head, lower, info); ok {
			head = next
			info.VariantCount++
			continue
		}
		return head
	}
}

func peelDateSuffix(head, lower string, info *VariantInfo) (string, bool) {
	// YYYY-MM-DD (10 chars)
	if len(head) > 11 && head[len(head)-11] == '-' {
		sub := lower[len(head)-10:]
		if stamp, ok := parseDashYYYYMMDD(sub); ok && hasAlnum(head[:len(head)-11]) {
			recordDateStamp(info, stamp)
			return head[:len(head)-11], true
		}
	}
	// MM-DD (exact 2+2 digits so version numbers like -4-6 are never stripped)
	if len(head) > 6 && head[len(head)-6] == '-' {
		sub := lower[len(head)-5:]
		if stamp, ok := parseDashMMDD(sub); ok && hasAlnum(head[:len(head)-6]) {
			recordDateStamp(info, stamp)
			return head[:len(head)-6], true
		}
	}
	cut := strings.LastIndexByte(head, '-')
	if cut <= 0 {
		return head, false
	}
	rest := head[:cut]
	tok := lower[cut+1:]
	if !hasAlnum(rest) || len(tok) < 4 || !isAllDigits(tok) {
		return head, false
	}
	if stamp, ok := parseCompactDateToken(tok); ok {
		recordDateStamp(info, stamp)
		return rest, true
	}
	return head, false
}

func recordDateStamp(info *VariantInfo, stamp string) {
	if stamp > info.DateStamp {
		info.DateStamp = stamp
	}
}

func parseDashYYYYMMDD(s string) (string, bool) {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return "", false
	}
	if !isAllDigits(s[:4]) || !isAllDigits(s[5:7]) || !isAllDigits(s[8:10]) {
		return "", false
	}
	y, _ := strconv.Atoi(s[:4])
	m, _ := strconv.Atoi(s[5:7])
	d, _ := strconv.Atoi(s[8:10])
	if y < 2020 || y > 2035 || m < 1 || m > 12 || d < 1 || d > 31 {
		return "", false
	}
	return s[:4] + s[5:7] + s[8:10], true
}

func parseDashMMDD(s string) (string, bool) {
	if len(s) != 5 || s[2] != '-' || !isAllDigits(s[:2]) || !isAllDigits(s[3:5]) {
		return "", false
	}
	m, _ := strconv.Atoi(s[:2])
	d, _ := strconv.Atoi(s[3:5])
	if m < 1 || m > 12 || d < 1 || d > 31 {
		return "", false
	}
	return "0000" + s[:2] + s[3:5], true
}

func parseCompactDateToken(tok string) (string, bool) {
	switch len(tok) {
	case 8:
		y, _ := strconv.Atoi(tok[:4])
		m, _ := strconv.Atoi(tok[4:6])
		d, _ := strconv.Atoi(tok[6:8])
		if y >= 2020 && y <= 2035 && m >= 1 && m <= 12 && d >= 1 && d <= 31 {
			return tok, true
		}
	case 6:
		p1, _ := strconv.Atoi(tok[:4])
		p2, _ := strconv.Atoi(tok[4:6])
		// YYYYMM (e.g. 202507)
		if p1 >= 2020 && p1 <= 2035 && p2 >= 1 && p2 <= 12 {
			return tok + "00", true
		}
		// YYMMDD (e.g. 260709)
		yy, _ := strconv.Atoi(tok[:2])
		mm, _ := strconv.Atoi(tok[2:4])
		dd, _ := strconv.Atoi(tok[4:6])
		if yy >= 23 && yy <= 35 && mm >= 1 && mm <= 12 && dd >= 1 && dd <= 31 {
			return "20" + tok, true
		}
	case 4:
		a, _ := strconv.Atoi(tok[:2])
		b, _ := strconv.Atoi(tok[2:4])
		// YYMM (e.g. 2407, 2507, 2512, 2603)
		if a >= 23 && a <= 35 && b >= 1 && b <= 12 {
			return "20" + tok + "00", true
		}
		// MMDD (e.g. 0324, 0731, 0813, 0902, 1017)
		if a >= 1 && a <= 12 && b >= 1 && b <= 31 {
			return "0000" + tok, true
		}
	}
	return "", false
}

func peelMultiTokenVariantSuffix(head, lower string, info *VariantInfo) (string, bool) {
	type multiRule struct {
		suffix string
		apply  func(*VariantInfo)
	}
	rules := []multiRule{
		{suffix: "-extended-thinking", apply: func(i *VariantInfo) {
			i.Thinking = true
			if i.Effort < EffortHigh {
				i.Effort = EffortHigh
			}
		}},
		{suffix: "-extra-low", apply: func(i *VariantInfo) {
			if i.Effort == EffortUnset {
				i.Effort = EffortMinimal
			}
		}},
		{suffix: "-very-low", apply: func(i *VariantInfo) {
			if i.Effort == EffortUnset {
				i.Effort = EffortMinimal
			}
		}},
		{suffix: "-extra-high", apply: func(i *VariantInfo) {
			i.Thinking = true
			if i.Effort < EffortXHigh {
				i.Effort = EffortXHigh
			}
		}},
		{suffix: "-very-high", apply: func(i *VariantInfo) {
			i.Thinking = true
			if i.Effort < EffortXHigh {
				i.Effort = EffortXHigh
			}
		}},
		{suffix: "-non-reasoning", apply: func(i *VariantInfo) {
			i.NoThink = true
			i.NonThinking = true
			i.ExplicitNone = true
			if i.Effort == EffortUnset {
				i.Effort = EffortNone
			}
		}},
		{suffix: "-non-thinking", apply: func(i *VariantInfo) {
			i.NoThink = true
			i.NonThinking = true
			i.ExplicitNone = true
			if i.Effort == EffortUnset {
				i.Effort = EffortNone
			}
		}},
		{suffix: "-no-thinking", apply: func(i *VariantInfo) {
			i.NoThink = true
			i.NonThinking = true
			i.ExplicitNone = true
			if i.Effort == EffortUnset {
				i.Effort = EffortNone
			}
		}},
		{suffix: "-no-think", apply: func(i *VariantInfo) {
			i.NoThink = true
			i.NonThinking = true
			i.ExplicitNone = true
			if i.Effort == EffortUnset {
				i.Effort = EffortNone
			}
		}},
		{suffix: "-for-coding", apply: func(i *VariantInfo) { i.Coding = true }},
		{suffix: "-think-search", apply: func(i *VariantInfo) { i.Thinking = true; i.Search = true }},
		{suffix: "-vision-exp", apply: func(i *VariantInfo) { i.Vision = true; i.Preview = true }},
		{suffix: "-build-fast", apply: func(i *VariantInfo) { i.Coding = true; i.Fast = true }},
		{suffix: "-build-search", apply: func(i *VariantInfo) { i.Coding = true; i.Search = true }},
		{suffix: "-fast-api", apply: func(i *VariantInfo) { i.Fast = true }},
		{suffix: "-none-priority", apply: func(i *VariantInfo) {
			i.Effort = EffortNone
			i.ExplicitNone = true
			i.NonThinking = true
			i.Priority = true
		}},
		{suffix: "-minimal-priority", apply: func(i *VariantInfo) { i.Effort = EffortMinimal; i.Priority = true }},
		{suffix: "-low-priority", apply: func(i *VariantInfo) { i.Effort = EffortLow; i.Priority = true }},
		{suffix: "-medium-priority", apply: func(i *VariantInfo) { i.Effort = EffortMedium; i.Priority = true }},
		{suffix: "-high-priority", apply: func(i *VariantInfo) { i.Effort = EffortHigh; i.Priority = true }},
		{suffix: "-xhigh-priority", apply: func(i *VariantInfo) { i.Effort = EffortXHigh; i.Priority = true }},
		{suffix: "-max-priority", apply: func(i *VariantInfo) { i.Effort = EffortMax; i.Priority = true }},
		{suffix: "-none-fast", apply: func(i *VariantInfo) {
			i.Effort = EffortNone
			i.ExplicitNone = true
			i.NonThinking = true
			i.Fast = true
		}},
		{suffix: "-minimal-fast", apply: func(i *VariantInfo) { i.Effort = EffortMinimal; i.Fast = true }},
		{suffix: "-low-fast", apply: func(i *VariantInfo) { i.Effort = EffortLow; i.Fast = true }},
		{suffix: "-medium-fast", apply: func(i *VariantInfo) { i.Effort = EffortMedium; i.Fast = true }},
		{suffix: "-high-fast", apply: func(i *VariantInfo) { i.Effort = EffortHigh; i.Fast = true }},
		{suffix: "-xhigh-fast", apply: func(i *VariantInfo) { i.Effort = EffortXHigh; i.Fast = true }},
		{suffix: "-max-fast", apply: func(i *VariantInfo) { i.Effort = EffortMax; i.Fast = true }},
		{suffix: "-tiered-xhigh", apply: func(i *VariantInfo) { i.Effort = EffortXHigh; i.InfraSuffix = true }},
		{suffix: "-tiered-high", apply: func(i *VariantInfo) { i.Effort = EffortHigh; i.InfraSuffix = true }},
		{suffix: "-n-openai", apply: func(i *VariantInfo) { i.InfraSuffix = true }},
		{suffix: "-n-cc", apply: func(i *VariantInfo) { i.InfraSuffix = true }},
	}
	for _, rule := range rules {
		if strings.HasSuffix(lower, rule.suffix) {
			rest := head[:len(head)-len(rule.suffix)]
			if hasAlnum(rest) {
				rule.apply(info)
				return rest, true
			}
		}
	}
	return head, false
}

func isTieredMaxBrand(rest string) bool {
	l := strings.ToLower(strings.TrimSpace(rest))
	for _, brand := range []string{"qwen", "ernie", "step", "hunyuan", "abab"} {
		if strings.HasPrefix(l, brand) {
			return true
		}
	}
	return false
}

func peelSingleTokenVariantSuffix(head, lower string, info *VariantInfo) (string, bool) {
	cut := strings.LastIndexByte(head, '-')
	if cut <= 0 {
		return head, false
	}
	rest := head[:cut]
	if !hasAlnum(rest) {
		return head, false
	}
	tok := lower[cut+1:]
	if tokens, ok := parseContextToken(tok); ok {
		applyContextTokens(tokens, info)
		return rest, true
	}
	switch tok {
	case "none":
		info.Effort = EffortNone
		info.ExplicitNone = true
		info.NonThinking = true
	case "minimal":
		info.Effort = EffortMinimal
	case "low":
		info.Effort = EffortLow
	case "medium":
		// Mistral Medium ("mistral-medium") is a distinct model size tier, not reasoning effort.
		if strings.EqualFold(strings.TrimSpace(rest), "mistral") {
			return head, false
		}
		info.Effort = EffortMedium
	case "high":
		info.Effort = EffortHigh
	case "xhigh":
		info.Effort = EffortXHigh
	case "max":
		// Vendor series like Qwen/Ernie/Step use "-max" as a separate flagship model tier.
		if isTieredMaxBrand(rest) {
			return head, false
		}
		if info.Effort == EffortUnset {
			info.Effort = EffortMax
		}
	case "thinking", "think", "extended", "reasoning", "reasoner":
		info.Thinking = true
	case "nothinking", "chat":
		info.NoThink = true
		info.NonThinking = true
		info.ExplicitNone = true
		if info.Effort == EffortUnset {
			info.Effort = EffortNone
		}
	case "free", "bonus":
		info.Free = true
	case "cheap":
		info.Cheap = true
	case "batch":
		info.Batch = true
	case "priority":
		info.Priority = true
	case "fast", "highspeed", "ultraspeed", "lightning":
		info.Fast = true
	case "flex":
		info.Flex = true
	case "cloud":
		info.Cloud = true
	case "tee":
		info.TEE = true
	case "latest", "all":
		info.Latest = true
	case "coding", "code", "codex", "build":
		info.Coding = true
	case "customtools":
		info.CustomTools = true
		info.Coding = true
	case "search", "online", "sonar":
		info.Search = true
	case "vision", "vl":
		info.Vision = true
	case "ocr":
		info.OCR = true
		info.Vision = true
	case "speech", "audio", "voice", "tts", "asr", "realtime", "live":
		info.Speech = true
	case "preview", "exp", "beta", "alpha", "theta", "contributor":
		info.Preview = true
	case "uncensored", "abliterated", "unrestricted", "heretic":
		info.Uncensored = true
	case "fp8", "bf16":
		info.Quantized = true
	case "q8_0", "exl3", "nvfp4", "awq", "int4", "int8":
		info.Quantized = true
		info.HeavyQuant = true
	case "p", "n", "sg", "tokens", "microusd", "mopd", "rl", "tiered", "legal", "healthcare", "decision", "decisions", "instruct", "it":
		info.InfraSuffix = true
	default:
		return head, false
	}
	return rest, true
}

// SameVariantRoot reports whether two unfiltered model names belong to the exact
// same base model family (ignoring only architecture-preserving variant
// prefixes, colon tags, context markers, effort/speed/coding suffixes, and date
// stamps). Separate models (pro, nano, mini, micro, small, large, xl, plus,
// air, flash, flashx, lite, turbo, sol vs luna, etc.) never match.
func SameVariantRoot(a, b string) bool {
	return SameVariantRootInfo(AnalyzeVariant(a), AnalyzeVariant(b))
}

// SameVariantRootInfo compares two pre-analyzed VariantInfo values for family identity.
func SameVariantRootInfo(a, b VariantInfo) bool {
	return a.RootKey != "" && a.RootKey == b.RootKey
}

func isHardNonChatCandidate(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(BaseName(raw)))
	for _, m := range []string{
		"embed", "rerank", "re-rank", "reranker", "moderat",
		"nemoguard", "safety-guard", "llama-guard", "prompt-guard",
		"content-safety", "safeguard", "diffusion", "sdxl", "flux",
		"dall-e", "dalle", "video", "whisper",
	} {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

func variantPriceScore(cand VariantInfo, ctx VariantSelectionContext) int {
	isFree := cand.Free || (ctx.IsFree != nil && ctx.IsFree(cand.Raw))
	if isFree {
		return 12000
	}
	if ctx.PriceUSD != nil {
		if usd, known := ctx.PriceUSD(cand.Raw); known {
			if usd <= 0 {
				return 12000
			}
			// Adjust for known provider delivery tags on the same family price.
			if cand.Cheap {
				usd *= 0.6
			} else if cand.Flex {
				usd *= 0.75
			}
			if cand.Paid || cand.PathPro || cand.DeliveryPro {
				usd *= 1.5
			}
			score := 9000 - int(math.Round(2200*math.Log10(1+usd*10)))
			if score < 1000 {
				return 1000
			}
			if score > 9000 {
				return 9000
			}
			return score
		}
	}
	// Fallback when numeric pricing is unavailable: preserve relative cost tiers.
	base := 5000
	if cand.Cheap {
		return base + 600
	}
	if cand.Flex {
		return base + 300
	}
	if cand.Paid || cand.PathPro || cand.DeliveryPro {
		return base - 500
	}
	return base
}

var separateModelTokens = map[string]bool{
	"pro": true, "nano": true, "mini": true, "micro": true,
	"small": true, "medium": true, "large": true, "xl": true,
	"xxl": true, "xxxl": true, "plus": true, "air": true,
	"flash": true, "flashx": true, "lite": true, "turbo": true,
	"prime": true, "ultra": true, "max": true, "mega": true,
	"super": true, "tiny": true, "open": true, "coder": true,
	"instruct": true, "base": true, "sonnet": true, "opus": true,
	"haiku": true, "instant": true, "heavy": true, "deep": true,
	"sol": true, "luna": true, "terra": true, "nova": true,
	"vega": true, "hydrogen": true, "neon": true, "helium": true,
	"argon": true, "xenon": true, "krypton": true, "next": true,
	"zero": true, "core": true, "edge": true, "omni": true,
	"speciale": true, "research": true, "deepresearch": true,
	"gpt": true, "claude": true, "gemini": true, "qwen": true,
	"deepseek": true, "llama": true, "mistral": true, "mixtral": true,
	"glm": true, "grok": true, "kimi": true, "minimax": true,
	"yi": true, "command": true,
	"speech": true, "audio": true, "voice": true, "tts": true,
	"asr": true, "realtime": true, "live": true, "ocr": true,
	"embed": true, "embedding": true, "rerank": true, "reranker": true,
	"image": true, "video": true, "diffusion": true,
}

func isAlphaASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func isParameterSizeColonTag(tag string) bool {
	if len(tag) < 2 {
		return false
	}
	last := tag[len(tag)-1]
	if last != 'b' && last != 'm' && last != 'k' {
		return false
	}
	hasDigit := false
	for i := 0; i < len(tag)-1; i++ {
		if tag[i] >= '0' && tag[i] <= '9' {
			hasDigit = true
		} else if tag[i] != '.' && tag[i] != 'x' && tag[i] != 'a' {
			return false
		}
	}
	return hasDigit
}

func splitVariantHeadTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.TrimSpace(s)), func(r rune) bool {
		return r == '-' || r == '_' || r == ' '
	})
}

// matchUnrecognizedVariant checks if cand carries unknown provider/mode tags or
// alphabetic suffixes on top of req while strictly rejecting distinct models,
// parameter sizes, or numeric version changes.
func matchUnrecognizedVariant(cand, req VariantInfo) bool {
	if cand.RootKey == "" || req.RootKey == "" {
		return false
	}
	candHead := cand.Head
	if strings.Contains(candHead, ":") && !strings.Contains(req.Head, ":") {
		parts := strings.Split(candHead, ":")
		allSafeTags := len(parts) > 1
		for _, rawTag := range parts[1:] {
			tag := strings.ToLower(strings.TrimSpace(rawTag))
			if tag == "" || isParameterSizeColonTag(tag) || separateModelTokens[tag] {
				allSafeTags = false
				break
			}
			for i := 0; i < len(tag); i++ {
				if tag[i] >= '0' && tag[i] <= '9' {
					allSafeTags = false
					break
				}
			}
		}
		if allSafeTags {
			candHead = strings.TrimSpace(parts[0])
			if FamilyKey(candHead) == req.RootKey {
				return true
			}
		}
	}

	candTokens := splitVariantHeadTokens(candHead)
	reqTokens := splitVariantHeadTokens(req.Head)
	if len(candTokens) <= len(reqTokens) || len(reqTokens) == 0 {
		return false
	}
	prefix := strings.Join(candTokens[:len(reqTokens)], "-")
	if FamilyKey(prefix) != req.RootKey {
		return false
	}
	for _, extra := range candTokens[len(reqTokens):] {
		if len(extra) < 2 || !isAlphaASCII(extra) || separateModelTokens[extra] {
			return false
		}
	}
	return true
}

func variantPriceBonusSmall(cand VariantInfo, ctx VariantSelectionContext) int {
	return variantPriceScore(cand, ctx) / 10
}

// ScoreRawVariant evaluates how well candRaw satisfies a request for reqRaw
// under ctx when automatic variant switching is enabled. Returns ok=false if
// candRaw belongs to a different model family or incompatible modality.
func ScoreRawVariant(candRaw, reqRaw string, ctx VariantSelectionContext) (int, bool) {
	cand := AnalyzeVariant(candRaw)
	req := AnalyzeVariant(reqRaw)
	unrecognized := false
	if !SameVariantRootInfo(cand, req) {
		if !matchUnrecognizedVariant(cand, req) {
			return 0, false
		}
		unrecognized = true
	}
	if SelectableModel(req.Raw) && isHardNonChatCandidate(cand.Raw) {
		return 0, false
	}
	// Gate speech/audio and OCR variants so plain text requests never hit them
	// unless audio/speech or vision/OCR context is present (or explicitly requested).
	if cand.Speech && !ctx.HasAudio && !req.Speech {
		return 0, false
	}
	if cand.OCR && !ctx.HasImages && !ctx.HasVisionTool && !req.OCR {
		return 0, false
	}
	// Unrecognized filter variants always sit at the very end after no-think.
	if unrecognized {
		return -100000 + variantPriceBonusSmall(cand, ctx), true
	}
	// No-think / no-think:free always go to the bottom below all recognized
	// variants (regardless of price, batch, effort, tools, or flags) unless the
	// caller literally named a no-think model itself.
	if cand.NoThink && !req.NoThink {
		return -80000 + variantPriceBonusSmall(cand, ctx), true
	}

	score := variantPriceScore(cand, ctx)

	// Special modality / capability gates (vision, speech, search, coding/tools, context size/batch).
	if cand.Speech {
		if ctx.HasAudio || req.Speech {
			score += 40000
		}
	}
	if cand.Vision {
		if ctx.HasImages || ctx.HasVisionTool || req.Vision {
			score += 38000
		} else {
			score -= 45000
		}
	}
	if cand.Search {
		if ctx.HasSearchTool || req.Search {
			score += 36000
		} else {
			score -= 45000
		}
	}

	estTokens := effectiveContextTokens(ctx)
	// Strongly demote any variant whose explicit context window is smaller than
	// the detected request context so it does not overflow.
	if estTokens > 0 && cand.ContextTokens > 0 && estTokens > cand.ContextTokens {
		score -= 35000
	}

	switch {
	case estTokens >= contextTokenThresholds.ultra:
		if cand.ContextTokens >= 500_000 {
			score += 31000
		} else if cand.Batch {
			score += 30500
		} else if cand.LongContext && (cand.ContextTokens == 0 || cand.ContextTokens >= estTokens) {
			score += 27000
		}
		if cand.ShortContext {
			score -= 35000
		}
	case estTokens >= contextTokenThresholds.huge:
		if cand.Batch {
			score += 30000
		} else if cand.ContextTokens >= 256_000 || cand.LongContext {
			score += 27000
		} else if cand.ContextTokens >= 128_000 {
			score += 20000
		}
		if cand.ShortContext {
			score -= 35000
		}
	case estTokens >= contextTokenThresholds.large:
		if cand.Batch {
			score += 29000
		} else if cand.ContextTokens >= 256_000 || cand.LongContext {
			score += 26000
		} else if cand.ContextTokens >= 128_000 {
			score += 18000
		}
		if cand.ShortContext {
			score -= 30000
		}
	default:
		if req.Batch {
			if cand.Batch {
				score += 24000
			} else {
				score -= 4000
			}
		} else if cand.Batch {
			// Outside big-context requests, keep batch below normal models so interactive/free run first.
			score -= 20000
		}
		if req.LongContext {
			if cand.LongContext {
				score += 18000
			}
		} else if cand.LongContext {
			score -= 200
		}
		if cand.ShortContext && !req.ShortContext {
			score -= 800
		}
	}

	// Explicit reasoning effort vs default thinking preference:
	// - When an explicit effort (-low, -high, -medium, -xhigh, -max, -none) is requested,
	//   matching effort levels jump to the front (sorted by price within matches).
	// - Otherwise, effort-locked overrides sit below normal price ordering (-26000),
	//   while general think/thinking ranks above standard at the same price.
	targetEffort := ctx.Effort
	if targetEffort == EffortUnset {
		targetEffort = req.Effort
	}
	switch {
	case targetEffort == EffortNone:
		if cand.ExplicitNone && !cand.NoThink {
			score += 25000
		} else if cand.Thinking || cand.Effort >= EffortMedium {
			score -= 16000
		} else if cand.Effort == EffortLow {
			score -= 10000
		}
	case targetEffort != EffortUnset:
		if cand.Effort == targetEffort && !cand.NoThink {
			score += 25000
		} else if cand.Effort != EffortUnset && !cand.NoThink {
			diff := int(cand.Effort) - int(targetEffort)
			if diff < 0 {
				diff = -diff
			}
			if diff == 1 {
				score += 8000
			} else {
				score -= 5000 * diff
			}
		}
	default:
		hasEffortOverride := cand.Effort != EffortUnset && !cand.NoThink
		if hasEffortOverride {
			score -= 26000
		}
		if cand.Thinking {
			if ctx.ThinkingRequested || req.Thinking {
				score += 14000
			} else {
				score += 250
			}
		}
	}

	// Tools & coding preference (within the same price tier).
	if ctx.HasTools || ctx.HasCodingPrompt || req.Coding || req.CustomTools {
		if req.Coding && cand.Coding {
			score += 14000
		} else if req.CustomTools && cand.CustomTools {
			score += 14000
		} else if cand.CustomTools {
			score += 700
		} else if cand.Coding {
			score += 600
		}
	} else if cand.Coding || cand.CustomTools {
		score -= 150
	}

	// Speed / priority preference.
	if ctx.FastMode || req.Fast || req.Priority {
		if cand.Priority {
			score += 1200
		}
		if cand.Fast {
			score += 1100
		}
	} else {
		if cand.Fast {
			score -= 30
		}
		if cand.Priority {
			score -= 40
		}
	}

	// Hygiene & tie-breakers: release stability, uncensored policy, quants, dates.
	if req.Preview {
		if cand.Preview {
			score += 800
		}
	} else if cand.Preview {
		score -= 300
	}
	if req.Uncensored {
		if cand.Uncensored {
			score += 1200
		}
	} else if cand.Uncensored {
		score -= 900
	}
	if cand.HeavyQuant {
		score -= 220
	} else if cand.Quantized {
		score -= 50
	}
	if cand.InfraPrefix {
		score -= 120
	}
	if cand.InfraSuffix {
		score -= 120
	}
	if cand.TEE {
		score -= 80
	}
	if cand.Latest || cand.Cloud {
		score -= 20
	}

	if req.DateStamp != "" {
		if cand.DateStamp == req.DateStamp {
			score += 1500
		} else if cand.DateStamp != "" {
			score += dateFreshnessScore(cand.DateStamp)
		}
	} else if cand.DateStamp != "" {
		score += dateFreshnessScore(cand.DateStamp) - 60
	} else {
		score += 80
	}

	if stems := VariantSpellingStems(req.Raw); len(stems) > 0 {
		rank := spellingStemRankForStems(cand.Raw, stems)
		if rank < len(stems) {
			score += (len(stems) - rank) * 700
		}
	}
	if strings.EqualFold(cand.Raw, req.Raw) {
		score += 25
	}
	score -= cand.VariantCount * 10

	return score, true
}

// VariantSpellingStems returns ordered base model spelling stems to try for
// requested (for example, "claude-opus-4.6" yields "claude-opus-4.6",
// "claude-opus-4-6", "claude-4-6-opus", "claude-4.6-opus").
func VariantSpellingStems(requested string) []string {
	info := AnalyzeVariant(requested)
	rawHead := strings.ToLower(strings.TrimSpace(info.Head))
	if rawHead == "" {
		rawHead = strings.ToLower(strings.TrimSpace(BaseName(requested)))
	}
	if rawHead == "" {
		return nil
	}

	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	head := rawHead
	if strings.Contains(rawHead, "_") && !strings.Contains(rawHead, "-") {
		add(rawHead)
		head = strings.ToLower(strings.TrimSpace(DisplayName(rawHead)))
	}

	parts := strings.Split(head, "-")
	n := len(parts)
	switch {
	case n >= 3 && isAlphaWord(parts[n-2]) && hasSplitDotVersion(parts[n-1]):
		prefix := strings.Join(parts[:n-2], "-")
		sub := parts[n-2]
		dotVer, dashVer, _ := splitDotVersion(parts[n-1])
		add(prefix + "-" + sub + "-" + dotVer)
		add(prefix + "-" + sub + "-" + dashVer)
		add(prefix + "-" + dashVer + "-" + sub)
		add(prefix + "-" + dotVer + "-" + sub)
	case n >= 4 && isAlphaWord(parts[n-3]) && isVersionMajorTok(parts[n-2]) && isAllDigits(parts[n-1]) && len(parts[n-1]) <= 2:
		prefix := strings.Join(parts[:n-3], "-")
		sub := parts[n-3]
		dotVer := parts[n-2] + "." + parts[n-1]
		dashVer := parts[n-2] + "-" + parts[n-1]
		add(prefix + "-" + sub + "-" + dashVer)
		add(prefix + "-" + sub + "-" + dotVer)
		add(prefix + "-" + dashVer + "-" + sub)
		add(prefix + "-" + dotVer + "-" + sub)
	case n >= 3 && hasSplitDotVersion(parts[n-2]) && isAlphaWord(parts[n-1]):
		prefix := strings.Join(parts[:n-2], "-")
		dotVer, dashVer, _ := splitDotVersion(parts[n-2])
		sub := parts[n-1]
		add(prefix + "-" + dotVer + "-" + sub)
		add(prefix + "-" + dashVer + "-" + sub)
		add(prefix + "-" + sub + "-" + dotVer)
		add(prefix + "-" + sub + "-" + dashVer)
	case n >= 4 && isVersionMajorTok(parts[n-3]) && isAllDigits(parts[n-2]) && len(parts[n-2]) <= 2 && isAlphaWord(parts[n-1]):
		prefix := strings.Join(parts[:n-3], "-")
		dotVer := parts[n-3] + "." + parts[n-2]
		dashVer := parts[n-3] + "-" + parts[n-2]
		sub := parts[n-1]
		add(prefix + "-" + dashVer + "-" + sub)
		add(prefix + "-" + dotVer + "-" + sub)
		add(prefix + "-" + sub + "-" + dashVer)
		add(prefix + "-" + sub + "-" + dotVer)
	case n >= 3 && isAlphaWord(parts[n-2]) && isAllDigits(parts[n-1]) && len(parts[n-1]) <= 2:
		prefix := strings.Join(parts[:n-2], "-")
		add(head)
		add(prefix + "-" + parts[n-1] + "-" + parts[n-2])
	case n >= 3 && isAllDigits(parts[n-2]) && len(parts[n-2]) <= 2 && isAlphaWord(parts[n-1]):
		prefix := strings.Join(parts[:n-2], "-")
		add(head)
		add(prefix + "-" + parts[n-1] + "-" + parts[n-2])
	case n >= 2 && hasSplitDotVersion(parts[n-1]):
		prefix := strings.Join(parts[:n-1], "-")
		dotVer, dashVer, _ := splitDotVersion(parts[n-1])
		add(prefix + "-" + dotVer)
		add(prefix + "-" + dashVer)
	case n >= 3 && isVersionMajorTok(parts[n-2]) && isAllDigits(parts[n-1]) && len(parts[n-1]) <= 2:
		prefix := strings.Join(parts[:n-2], "-")
		add(prefix + "-" + parts[n-2] + "-" + parts[n-1])
		add(prefix + "-" + parts[n-2] + "." + parts[n-1])
	default:
		add(head)
	}
	return out
}

// SpellingStemRank returns the zero-based stem index of candRaw for requested
// (or len(VariantSpellingStems(requested)) if candRaw uses another shorthand).
func SpellingStemRank(candRaw, reqRaw string) int {
	stems := VariantSpellingStems(reqRaw)
	if len(stems) == 0 {
		return 0
	}
	return spellingStemRankForStems(candRaw, stems)
}

// BestSpellingStemRank returns the best (lowest) spelling stem rank across routes.
func BestSpellingStemRank(routes []string, requested string) int {
	stems := VariantSpellingStems(requested)
	if len(stems) == 0 {
		return 0
	}
	best := len(stems)
	for _, raw := range routes {
		if r := spellingStemRankForStems(raw, stems); r < best {
			best = r
		}
	}
	return best
}

func spellingStemRankForStems(candRaw string, stems []string) int {
	lower := strings.ToLower(strings.TrimSpace(candRaw))
	for rank, stem := range stems {
		if matchesSpellingStem(lower, stem) {
			return rank
		}
	}
	return len(stems)
}

func matchesSpellingStem(lower, stem string) bool {
	if stem == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(lower[offset:], stem)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(stem)
		leftOK := start == 0 || !isASCIIAlnum(lower[start-1])
		rightOK := end == len(lower) || !isASCIIAlnum(lower[end])
		if rightOK && end < len(lower) && lower[end] == '.' && end+1 < len(lower) && lower[end+1] >= '0' && lower[end+1] <= '9' {
			// Prevent "claude-opus-4" from matching inside "claude-opus-4.6".
			rightOK = false
		}
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func hasSplitDotVersion(tok string) bool {
	_, _, ok := splitDotVersion(tok)
	return ok
}

func splitDotVersion(tok string) (dotVer, dashVer string, ok bool) {
	if strings.Count(tok, ".") != 1 {
		return "", "", false
	}
	cut := strings.IndexByte(tok, '.')
	maj, min := tok[:cut], tok[cut+1:]
	if !isVersionMajorTok(maj) || !isAllDigits(min) || len(min) == 0 || len(min) > 2 {
		return "", "", false
	}
	return maj + "." + min, maj + "-" + min, true
}

func isVersionMajorTok(tok string) bool {
	if len(tok) == 0 {
		return false
	}
	if tok[0] == 'v' {
		tok = tok[1:]
	}
	return len(tok) > 0 && len(tok) <= 2 && isAllDigits(tok)
}

func isAlphaWord(tok string) bool {
	if len(tok) == 0 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func dateFreshnessScore(stamp string) int {
	if len(stamp) != 8 || !isAllDigits(stamp) {
		return 0
	}
	y, _ := strconv.Atoi(stamp[:4])
	m, _ := strconv.Atoi(stamp[4:6])
	d, _ := strconv.Atoi(stamp[6:8])
	if y == 0 {
		return (m*31 + d) / 20
	}
	if y < 2020 {
		y = 2020
	}
	days := (y-2020)*372 + m*31 + d
	s := days / 40
	if s > 90 {
		return 90
	}
	return s
}

// OrderVariantModels filters and ranks candidate raw model names for requested
// under ctx from highest to lowest fit, breaking ties stably by original order.
func OrderVariantModels(models []string, requested string, ctx VariantSelectionContext) []string {
	type scoredModel struct {
		name  string
		score int
		index int
	}
	seen := make(map[string]struct{}, len(models))
	var out []scoredModel
	for idx, raw := range models {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		score, ok := ScoreRawVariant(trimmed, requested, ctx)
		if !ok {
			continue
		}
		out = append(out, scoredModel{name: trimmed, score: score, index: idx})
	}
	for i := 1; i < len(out); i++ {
		cur := out[i]
		j := i - 1
		for j >= 0 && (out[j].score < cur.score || (out[j].score == cur.score && out[j].index > cur.index)) {
			out[j+1] = out[j]
			j--
		}
		out[j+1] = cur
	}
	res := make([]string, len(out))
	for i, item := range out {
		res[i] = item.name
	}
	return res
}

func hasAlnum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
