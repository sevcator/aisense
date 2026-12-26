package pricing

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"aisense/internal/modelalias"
)

// DefaultSources returns the built-in public model catalog and benchmark URLs
// used when the operator has not configured custom sources. It combines live
// pricing catalogs (models.dev, OpenRouter, LiteLLM) with independent coding
// and agent performance leaderboards (SWE-bench, Aider Polyglot).
func DefaultSources() []string {
	return []string{
		"https://models.dev/api.json",
		"https://openrouter.ai/api/v1/models",
		"https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json",
		"https://raw.githubusercontent.com/swe-bench/swe-bench.github.io/master/data/leaderboards.json",
		"https://raw.githubusercontent.com/Aider-AI/aider/main/aider/website/_data/polyglot_leaderboard.yml",
	}
}

// CatalogRow is one ranked model entry for viewing or exporting the public tier
// catalog or a resolved aisense tier walk.
type CatalogRow struct {
	Rank            int     `json:"rank"`
	Family          string  `json:"family,omitempty"`
	Model           string  `json:"model"`
	Input           float64 `json:"input"`
	Output          float64 `json:"output"`
	Blended         float64 `json:"blended"`
	Score           float64 `json:"score,omitempty"`
	ValueScore      float64 `json:"value_score,omitempty"`
	Free            bool    `json:"free"`
	Online          bool    `json:"online"`
	Source          string  `json:"source,omitempty"`
	BenchmarkSource string  `json:"benchmark_source,omitempty"`
}

func spreadsheetText(s string) string {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if trimmed != "" && strings.ContainsRune("=+-@", []rune(trimmed)[0]) {
		return "'" + s
	}
	return s
}

func sourceLabelForURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return strings.TrimSpace(raw)
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case strings.Contains(host, "models.dev"):
		return "models.dev"
	case strings.Contains(host, "openrouter.ai"):
		return "openrouter"
	case strings.Contains(strings.ToLower(parsed.Path), "litellm") || strings.Contains(strings.ToLower(parsed.Path), "model_prices"):
		return "litellm"
	case strings.Contains(strings.ToLower(parsed.Path), "swe-bench") || strings.Contains(strings.ToLower(parsed.Path), "leaderboards.json"):
		return "swebench"
	case strings.Contains(strings.ToLower(parsed.Path), "aider") || strings.Contains(strings.ToLower(parsed.Path), "polyglot_leaderboard"):
		return "aider"
	default:
		return host
	}
}

// ParseCatalog auto-detects and parses popular public model tier and pricing
// formats:
//   - models.dev JSON ({provider: {models: {id: {cost: {input, output}}}}})
//   - OpenRouter / OpenAI-style JSON ({data: [{id, pricing: {prompt, completion}}]})
//   - LiteLLM model_prices_and_context_window.json ({id: {input_cost_per_token, output_cost_per_token}})
//   - Generic JSON (arrays, {models: [...]}, {prices: {...}}, or {model: price|obj})
//   - CSV / TSV (with or without headers)
//   - Markdown tables and plain-text / tier-list lines
//
// Paid entries are returned in paid; free ($0 or explicitly tagged) entries are
// returned in free so free variants never overwrite paid family prices.
func ParseCatalog(body []byte, source string) (paid map[string]Entry, free map[string]Entry, err error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil, fmt.Errorf("empty catalog")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if p, f, ok := parseSWEBenchCatalog(trimmed, source); ok {
			return p, f, nil
		}
		if p, f, ok := parseOpenRouterCatalog(trimmed, source); ok {
			return p, f, nil
		}
		if p, f, ok := parseModelsDevCatalog(trimmed, source); ok {
			return p, f, nil
		}
		if p, f, ok := parseLiteLLMCatalog(trimmed, source); ok {
			return p, f, nil
		}
		if p, f, ok := parseGenericJSONCatalog(trimmed, source); ok {
			return p, f, nil
		}
		return nil, nil, fmt.Errorf("unrecognized JSON model tier format")
	}
	if p, f, ok := parseAiderPolyglotCatalog(trimmed, source); ok {
		return p, f, nil
	}
	if p, f, ok := parseMarkdownTableCatalog(trimmed, source); ok {
		return p, f, nil
	}
	if p, f, ok := parseDelimitedCatalog(trimmed, source); ok {
		return p, f, nil
	}
	if p, f, ok := parseTextTierCatalog(trimmed, source); ok {
		return p, f, nil
	}
	return nil, nil, fmt.Errorf("unrecognized model tier format")
}

func recordCatalogItem(paid, free map[string]Entry, id string, in, out float64, explicitFree bool, source string) {
	id = strings.TrimSpace(id)
	if id == "" || id == "sample_spec" {
		return
	}
	key := modelalias.FamilyKey(id)
	if key == "" {
		return
	}
	sample := modelalias.BaseName(id)
	if sample == "" {
		sample = id
	}
	isFree := explicitFree || modelalias.IsFreeModelName(id) || (in == 0 && out == 0)
	if isFree {
		entry := Entry{Input: 0, Output: 0, Blended: 0, Free: true, Source: source, Sample: sample}
		free[key] = entry
		if rawKey := normalizeFreeKey(id); rawKey != "" {
			free[rawKey] = entry
		}
		return
	}
	if in < 0 || out < 0 || (in == 0 && out == 0) {
		return
	}
	if in == 0 {
		in = out
	}
	if out == 0 {
		out = in
	}
	entry := entryOf(in, out, source)
	entry.Sample = sample
	paid[key] = entry
}

func normalizeFreeKey(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndex(s, "/"); i >= 0 && i+1 < len(s) {
		s = s[i+1:]
	}
	return s
}

func parseModelsDevCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	var root map[string]struct {
		Models map[string]struct {
			Cost *struct {
				Input  flexNumber `json:"input"`
				Output flexNumber `json:"output"`
			} `json:"cost"`
		} `json:"models"`
	}
	if json.Unmarshal(body, &root) != nil {
		return nil, nil, false
	}
	paid, free := map[string]Entry{}, map[string]Entry{}
	label := source
	if label == "" {
		label = "models.dev"
	}
	matchedProvider := false
	for _, provider := range root {
		if len(provider.Models) == 0 {
			continue
		}
		matchedProvider = true
		for id, model := range provider.Models {
			if model.Cost == nil {
				continue
			}
			in, out := float64(model.Cost.Input), float64(model.Cost.Output)
			if in < 0 || out < 0 {
				continue
			}
			recordCatalogItem(paid, free, id, in, out, in == 0 && out == 0, label)
		}
	}
	if !matchedProvider || (len(paid) == 0 && len(free) == 0) {
		return nil, nil, false
	}
	return paid, free, true
}

func parseOpenRouterCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	var root struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing *struct {
				Prompt     flexNumber `json:"prompt"`
				Completion flexNumber `json:"completion"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &root) != nil || len(root.Data) == 0 {
		return nil, nil, false
	}
	paid, free := map[string]Entry{}, map[string]Entry{}
	label := source
	if label == "" {
		label = "openrouter"
	}
	for _, model := range root.Data {
		if model.ID == "" || model.Pricing == nil {
			continue
		}
		in := float64(model.Pricing.Prompt) * 1e6
		out := float64(model.Pricing.Completion) * 1e6
		if in < 0 || out < 0 {
			continue
		}
		recordCatalogItem(paid, free, model.ID, in, out, in == 0 && out == 0, label)
	}
	if len(paid) == 0 && len(free) == 0 {
		return nil, nil, false
	}
	return paid, free, true
}

// LiteLLM's model_prices_and_context_window.json stores per-token costs in USD.
func parseLiteLLMCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	var root map[string]struct {
		InputCostPerToken  *flexNumber `json:"input_cost_per_token"`
		OutputCostPerToken *flexNumber `json:"output_cost_per_token"`
		Mode               string      `json:"mode"`
	}
	if json.Unmarshal(body, &root) != nil || len(root) == 0 {
		return nil, nil, false
	}
	paid, free := map[string]Entry{}, map[string]Entry{}
	label := source
	if label == "" {
		label = "litellm"
	}
	matched := 0
	for id, model := range root {
		if model.InputCostPerToken == nil && model.OutputCostPerToken == nil {
			continue
		}
		matched++
		if model.Mode != "" && model.Mode != "chat" && model.Mode != "completion" && model.Mode != "responses" {
			continue
		}
		var in, out float64
		if model.InputCostPerToken != nil {
			in = float64(*model.InputCostPerToken) * 1e6
		}
		if model.OutputCostPerToken != nil {
			out = float64(*model.OutputCostPerToken) * 1e6
		}
		if in < 0 || out < 0 {
			continue
		}
		recordCatalogItem(paid, free, id, in, out, in == 0 && out == 0, label)
	}
	if matched == 0 || (len(paid) == 0 && len(free) == 0) {
		return nil, nil, false
	}
	return paid, free, true
}

type genericModelRecord struct {
	ID          string      `json:"id"`
	Model       string      `json:"model"`
	Name        string      `json:"name"`
	Input       *flexNumber `json:"input"`
	Output      *flexNumber `json:"output"`
	InputPrice  *flexNumber `json:"input_price"`
	OutputPrice *flexNumber `json:"output_price"`
	Prompt      *flexNumber `json:"prompt"`
	Completion  *flexNumber `json:"completion"`
	Blended     *flexNumber `json:"blended"`
	Price       *flexNumber `json:"price"`
	Score       *flexNumber `json:"score"`
	Tier        string      `json:"tier"`
	Free        bool        `json:"free"`
	Sample      string      `json:"sample"`
	Cost        *struct {
		Input  *flexNumber `json:"input"`
		Output *flexNumber `json:"output"`
	} `json:"cost"`
	Pricing *struct {
		Prompt     *flexNumber `json:"prompt"`
		Completion *flexNumber `json:"completion"`
		Input      *flexNumber `json:"input"`
		Output     *flexNumber `json:"output"`
	} `json:"pricing"`
}

func (r genericModelRecord) extract(defaultID string) (string, float64, float64, bool, bool) {
	id := firstNonEmpty(r.Sample, r.ID, r.Model, r.Name, defaultID)
	if id == "" {
		return "", 0, 0, false, false
	}
	var in, out float64
	hasPrice := false
	setPair := func(a, b *flexNumber, scale float64) {
		if a == nil && b == nil {
			return
		}
		hasPrice = true
		if a != nil {
			in = float64(*a) * scale
		}
		if b != nil {
			out = float64(*b) * scale
		}
	}
	if r.Cost != nil {
		setPair(r.Cost.Input, r.Cost.Output, 1)
	}
	if !hasPrice && r.Pricing != nil {
		if r.Pricing.Input != nil || r.Pricing.Output != nil {
			setPair(r.Pricing.Input, r.Pricing.Output, 1)
		} else if r.Pricing.Prompt != nil || r.Pricing.Completion != nil {
			scale := 1.0
			if (r.Pricing.Prompt != nil && float64(*r.Pricing.Prompt) > 0 && float64(*r.Pricing.Prompt) < 0.01) ||
				(r.Pricing.Completion != nil && float64(*r.Pricing.Completion) > 0 && float64(*r.Pricing.Completion) < 0.01) {
				scale = 1e6
			}
			setPair(r.Pricing.Prompt, r.Pricing.Completion, scale)
		}
	}
	if !hasPrice {
		setPair(r.Input, r.Output, 1)
	}
	if !hasPrice {
		setPair(r.InputPrice, r.OutputPrice, 1)
	}
	if !hasPrice {
		setPair(r.Prompt, r.Completion, 1)
	}
	if !hasPrice && r.Blended != nil {
		in, out, hasPrice = float64(*r.Blended), float64(*r.Blended), true
	}
	if !hasPrice && r.Price != nil {
		in, out, hasPrice = float64(*r.Price), float64(*r.Price), true
	}
	if !hasPrice && r.Score != nil && float64(*r.Score) > 0 {
		v := float64(*r.Score)
		in, out, hasPrice = v, v, true
	}
	if !hasPrice && r.Tier != "" {
		if v, freeTier, ok := tierLetterPrice(r.Tier); ok {
			if freeTier {
				return id, 0, 0, true, true
			}
			in, out, hasPrice = v, v, true
		}
	}
	if r.Free {
		return id, 0, 0, true, true
	}
	return id, in, out, false, hasPrice
}

func tierLetterPrice(tier string) (price float64, isFree bool, ok bool) {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "FREE", "0", "$0":
		return 0, true, true
	case "S+", "SS", "SSS":
		return 30, false, true
	case "S", "TIER 1", "T1", "1":
		return 20, false, true
	case "A+", "A":
		return 10, false, true
	case "B+", "B", "TIER 2", "T2", "2":
		return 4, false, true
	case "C", "TIER 3", "T3", "3":
		return 1.5, false, true
	case "D", "TIER 4", "T4", "4":
		return 0.5, false, true
	case "F", "E", "CHEAP":
		return 0.1, false, true
	default:
		return 0, false, false
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parseGenericJSONCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	paid, free := map[string]Entry{}, map[string]Entry{}
	label := source
	if label == "" {
		label = "json"
	}
	// 1. Array of records or strings
	if body[0] == '[' {
		var list []json.RawMessage
		if json.Unmarshal(body, &list) != nil || len(list) == 0 {
			return nil, nil, false
		}
		parseRecordList(paid, free, list, label)
		return paid, free, len(paid) > 0 || len(free) > 0
	}
	// 2. Object wrapper ({prices: {...}}, {models: [...]}, {public_catalog: [...]}) or flat map
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || len(obj) == 0 {
		return nil, nil, false
	}
	for _, wrapper := range []string{"prices", "public_catalog", "models", "items", "tiers", "data"} {
		raw, exists := obj[wrapper]
		if !exists {
			continue
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var list []json.RawMessage
			if json.Unmarshal(trimmed, &list) == nil {
				parseRecordList(paid, free, list, label)
				if len(paid) > 0 || len(free) > 0 {
					return paid, free, true
				}
			}
		} else if len(trimmed) > 0 && trimmed[0] == '{' {
			var m map[string]json.RawMessage
			if json.Unmarshal(trimmed, &m) == nil {
				parseRecordMap(paid, free, m, label)
				if len(paid) > 0 || len(free) > 0 {
					return paid, free, true
				}
			}
		}
	}
	parseRecordMap(paid, free, obj, label)
	return paid, free, len(paid) > 0 || len(free) > 0
}

func parseRecordList(paid, free map[string]Entry, list []json.RawMessage, label string) {
	total := len(list)
	for i, raw := range list {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		if raw[0] == '"' {
			var name string
			if json.Unmarshal(raw, &name) == nil && name != "" {
				// Ordered list: earlier entries rank higher.
				rankPrice := float64(total-i) / float64(max(total, 1)) * 20.0
				recordCatalogItem(paid, free, name, rankPrice, rankPrice, modelalias.IsFreeModelName(name), label)
			}
			continue
		}
		var rec genericModelRecord
		if json.Unmarshal(raw, &rec) == nil {
			if id, in, out, isFree, ok := rec.extract(""); ok {
				recordCatalogItem(paid, free, id, in, out, isFree, label)
			}
		}
	}
}

func parseRecordMap(paid, free map[string]Entry, m map[string]json.RawMessage, label string) {
	for k, raw := range m {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		if raw[0] == '{' {
			var rec genericModelRecord
			if json.Unmarshal(raw, &rec) == nil {
				if id, in, out, isFree, ok := rec.extract(k); ok {
					recordCatalogItem(paid, free, id, in, out, isFree, label)
				}
			}
			continue
		}
		var num flexNumber
		if json.Unmarshal(raw, &num) == nil {
			v := float64(num)
			if v >= 0 {
				recordCatalogItem(paid, free, k, v, v, v == 0, label)
			}
		}
	}
}

func parseMarkdownTableCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	lines := strings.Split(string(body), "\n")
	var rows [][]string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		isSep := true
		cleaned := make([]string, len(cells))
		for i, c := range cells {
			c = strings.TrimSpace(c)
			c = strings.Trim(c, "`*")
			cleaned[i] = c
			if strings.Trim(c, "-: ") != "" {
				isSep = false
			}
		}
		if isSep {
			continue
		}
		rows = append(rows, cleaned)
	}
	if len(rows) < 2 {
		return nil, nil, false
	}
	label := source
	if label == "" {
		label = "markdown"
	}
	return parseTabularRows(rows, label)
}

func parseDelimitedCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	text := strings.TrimSpace(string(body))
	lines := strings.Split(text, "\n")
	if len(lines) == 0 {
		return nil, nil, false
	}
	commaCount := strings.Count(lines[0], ",")
	tabCount := strings.Count(lines[0], "\t")
	if commaCount == 0 && tabCount == 0 {
		return nil, nil, false
	}
	r := csv.NewReader(strings.NewReader(text))
	if tabCount > commaCount {
		r.Comma = '\t'
	}
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	rows, err := r.ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, nil, false
	}
	label := source
	if label == "" {
		if r.Comma == '\t' {
			label = "tsv"
		} else {
			label = "csv"
		}
	}
	return parseTabularRows(rows, label)
}

func parseTabularRows(rows [][]string, label string) (map[string]Entry, map[string]Entry, bool) {
	paid, free := map[string]Entry{}, map[string]Entry{}
	modelCol, inCol, outCol, priceCol, scoreCol, tierCol, freeCol := 0, -1, -1, -1, -1, -1, -1
	startRow := 0
	if len(rows) > 1 {
		headerMatched := false
		for idx, cell := range rows[0] {
			h := strings.ToLower(strings.TrimSpace(cell))
			switch {
			case h == "model" || h == "id" || h == "name" || h == "model_id" || h == "model name":
				modelCol = idx
				headerMatched = true
			case strings.Contains(h, "input") || strings.Contains(h, "prompt"):
				inCol = idx
				headerMatched = true
			case strings.Contains(h, "output") || strings.Contains(h, "completion"):
				outCol = idx
				headerMatched = true
			case h == "price" || h == "blended" || h == "blended_per_1m" || h == "cost":
				priceCol = idx
				headerMatched = true
			case h == "score" || h == "resolved" || h == "benchmark" || h == "pass_rate" || h == "pass_rate_2":
				scoreCol = idx
				headerMatched = true
			case h == "tier" || h == "grade":
				tierCol = idx
				headerMatched = true
			case h == "free" || h == "is_free":
				freeCol = idx
				headerMatched = true
			}
		}
		if headerMatched {
			startRow = 1
		}
	}
	attachScore := func(id string, score float64) {
		if score <= 0 {
			return
		}
		key := modelalias.FamilyKey(id)
		if key == "" {
			return
		}
		entry := paid[key]
		if entry.Sample == "" {
			entry.Sample = modelalias.BaseName(id)
			if entry.Sample == "" {
				entry.Sample = id
			}
		}
		if entry.Source == "" {
			entry.Source = label
		}
		entry.Score = score
		entry.BenchmarkSource = label
		paid[key] = entry
	}
	for i := startRow; i < len(rows); i++ {
		row := rows[i]
		if modelCol >= len(row) {
			continue
		}
		id := strings.TrimSpace(row[modelCol])
		if id == "" {
			continue
		}
		isFree := false
		if freeCol >= 0 && freeCol < len(row) {
			v := strings.ToLower(strings.TrimSpace(row[freeCol]))
			isFree = v == "true" || v == "1" || v == "yes" || v == "free"
		}
		rowScore, hasRowScore := parseTableFloat(row, scoreCol)
		if inCol >= 0 || outCol >= 0 {
			in, inOK := parseTableFloat(row, inCol)
			out, outOK := parseTableFloat(row, outCol)
			if inOK || outOK {
				recordCatalogItem(paid, free, id, in, out, isFree || (in == 0 && out == 0), label)
				if hasRowScore {
					attachScore(id, rowScore)
				}
				continue
			}
		}
		if priceCol >= 0 {
			if p, ok := parseTableFloat(row, priceCol); ok {
				recordCatalogItem(paid, free, id, p, p, isFree || p == 0, label)
				if hasRowScore {
					attachScore(id, rowScore)
				}
				continue
			}
		}
		if hasRowScore {
			attachScore(id, rowScore)
			continue
		}
		if tierCol >= 0 && tierCol < len(row) {
			if p, freeTier, ok := tierLetterPrice(row[tierCol]); ok {
				recordCatalogItem(paid, free, id, p, p, isFree || freeTier, label)
				continue
			}
		}
		// Headerless positional fallback: model,input,output or model,price
		if startRow == 0 {
			if len(row) >= 3 {
				if in, ok1 := parseTableFloat(row, 1); ok1 {
					if out, ok2 := parseTableFloat(row, 2); ok2 {
						recordCatalogItem(paid, free, id, in, out, isFree || (in == 0 && out == 0), label)
						continue
					}
				}
			}
			if len(row) >= 2 {
				if p, ok := parseTableFloat(row, 1); ok {
					recordCatalogItem(paid, free, id, p, p, isFree || p == 0, label)
					continue
				}
				if p, freeTier, ok := tierLetterPrice(row[1]); ok {
					recordCatalogItem(paid, free, id, p, p, isFree || freeTier, label)
					continue
				}
			}
		}
		if isFree {
			recordCatalogItem(paid, free, id, 0, 0, true, label)
		}
	}
	return paid, free, len(paid) > 0 || len(free) > 0
}

func parseTableFloat(row []string, idx int) (float64, bool) {
	if idx < 0 || idx >= len(row) {
		return 0, false
	}
	s := strings.TrimSpace(row[idx])
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimSuffix(s, "/1M")
	s = strings.TrimSuffix(s, "/M")
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || s == "—" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseTextTierCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	lines := strings.Split(string(body), "\n")
	paid, free := map[string]Entry{}, map[string]Entry{}
	label := source
	if label == "" {
		label = "text"
	}
	type rankedLine struct {
		name string
	}
	var plainOrder []rankedLine
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		// Strip list bullets / numbering ("1. ", "- ", "* ")
		line = strings.TrimLeft(line, "-*• ")
		if dot := strings.Index(line, ". "); dot > 0 && dot <= 4 {
			if _, err := strconv.Atoi(strings.TrimSpace(line[:dot])); err == nil {
				line = strings.TrimSpace(line[dot+2:])
			}
		}
		// Tier-group line: "S: claude-opus-4.6, gpt-5.6" or "free: deepseek-r1:free"
		if colon := strings.Index(line, ":"); colon > 0 {
			left := strings.TrimSpace(line[:colon])
			right := strings.TrimSpace(line[colon+1:])
			if price, freeTier, ok := tierLetterPrice(left); ok && right != "" {
				for _, part := range strings.Split(right, ",") {
					part = strings.TrimSpace(part)
					if part != "" {
						recordCatalogItem(paid, free, part, price, price, freeTier, label)
					}
				}
				continue
			}
			// "model: 12.5" or "model: free"
			if right != "" && !strings.HasPrefix(strings.ToLower(right), "free") {
				if v, err := strconv.ParseFloat(strings.TrimPrefix(right, "$"), 64); err == nil && v >= 0 {
					recordCatalogItem(paid, free, left, v, v, v == 0, label)
					continue
				}
			}
		}
		// "model = 12.5"
		if eq := strings.Index(line, "="); eq > 0 {
			left := strings.TrimSpace(line[:eq])
			right := strings.TrimSpace(line[eq+1:])
			if v, err := strconv.ParseFloat(strings.TrimPrefix(right, "$"), 64); err == nil && v >= 0 {
				recordCatalogItem(paid, free, left, v, v, v == 0, label)
				continue
			}
		}
		// Plain model per line (ordered best to worst)
		if !strings.ContainsAny(line, " \t") {
			plainOrder = append(plainOrder, rankedLine{name: line})
		}
	}
	if len(plainOrder) > 0 {
		total := len(plainOrder)
		for i, item := range plainOrder {
			rankPrice := float64(total-i) / float64(max(total, 1)) * 20.0
			recordCatalogItem(paid, free, item.name, rankPrice, rankPrice, modelalias.IsFreeModelName(item.name), label)
		}
	}
	return paid, free, len(paid) > 0 || len(free) > 0
}

// FormatCatalog renders rows in a popular interchange format.
// Supported formats: json, litellm, openrouter, csv, tsv, markdown, text.
func FormatCatalog(rows []CatalogRow, format string) (body string, contentType string, ext string, err error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "json":
		data, err := json.MarshalIndent(map[string]any{"models": rows}, "", "  ")
		return string(data), "application/json", "json", err

	case "litellm":
		out := make(map[string]map[string]any, len(rows))
		for _, r := range rows {
			out[r.Model] = map[string]any{
				"input_cost_per_token":  r.Input / 1e6,
				"output_cost_per_token": r.Output / 1e6,
				"mode":                  "chat",
				"litellm_provider":      r.Source,
			}
		}
		data, err := json.MarshalIndent(out, "", "  ")
		return string(data), "application/json", "json", err

	case "openrouter":
		items := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			items = append(items, map[string]any{
				"id": r.Model,
				"pricing": map[string]string{
					"prompt":     strconv.FormatFloat(r.Input/1e6, 'f', -1, 64),
					"completion": strconv.FormatFloat(r.Output/1e6, 'f', -1, 64),
				},
			})
		}
		data, err := json.MarshalIndent(map[string]any{"data": items}, "", "  ")
		return string(data), "application/json", "json", err

	case "csv", "tsv":
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		ext = "csv"
		contentType = "text/csv; charset=utf-8"
		if strings.EqualFold(format, "tsv") {
			w.Comma = '\t'
			ext = "tsv"
			contentType = "text/tab-separated-values; charset=utf-8"
		}
		_ = w.Write([]string{"rank", "model", "input_per_1m", "output_per_1m", "blended_per_1m", "free", "source"})
		for _, r := range rows {
			_ = w.Write([]string{
				strconv.Itoa(r.Rank),
				spreadsheetText(r.Model),
				strconv.FormatFloat(r.Input, 'f', 4, 64),
				strconv.FormatFloat(r.Output, 'f', 4, 64),
				strconv.FormatFloat(r.Blended, 'f', 4, 64),
				strconv.FormatBool(r.Free),
				spreadsheetText(r.Source),
			})
		}
		w.Flush()
		return buf.String(), contentType, ext, w.Error()

	case "markdown", "md":
		var b strings.Builder
		b.WriteString("| Rank | Model | Input / 1M | Output / 1M | Blended / 1M | Free | Source |\n")
		b.WriteString("| ---: | --- | ---: | ---: | ---: | :---: | --- |\n")
		for _, r := range rows {
			freeStr := ""
			if r.Free {
				freeStr = "yes"
			}
			fmt.Fprintf(&b, "| %d | `%s` | $%.4f | $%.4f | $%.4f | %s | %s |\n",
				r.Rank, r.Model, r.Input, r.Output, r.Blended, freeStr, r.Source)
		}
		return b.String(), "text/markdown; charset=utf-8", "md", nil

	case "text", "txt":
		var b strings.Builder
		for _, r := range rows {
			if r.Free {
				fmt.Fprintf(&b, "%d. %s (free)\n", r.Rank, r.Model)
			} else {
				fmt.Fprintf(&b, "%d. %s ($%.4f/1M)\n", r.Rank, r.Model, r.Blended)
			}
		}
		return b.String(), "text/plain; charset=utf-8", "txt", nil

	default:
		return "", "", "", fmt.Errorf("unsupported format %q (supported: json, litellm, openrouter, csv, tsv, markdown, text)", format)
	}
}

// parseSWEBenchCatalog parses SWE-bench leaderboards.json, extracting per-family
// resolution scores (0..100) from Verified, Multilingual, Lite, and Test splits.
// Multi-model ensemble entries are skipped so scores reflect single models.
func parseSWEBenchCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	var root struct {
		Leaderboards []struct {
			Name    string `json:"name"`
			Results []struct {
				Name     string     `json:"name"`
				Resolved flexNumber `json:"resolved"`
				Tags     []string   `json:"tags"`
			} `json:"results"`
		} `json:"leaderboards"`
	}
	if json.Unmarshal(body, &root) != nil || len(root.Leaderboards) == 0 {
		return nil, nil, false
	}
	label := source
	if label == "" {
		label = "swebench"
	}
	priority := func(name string) int {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "verified":
			return 4
		case "multilingual":
			return 3
		case "lite":
			return 2
		case "test":
			return 1
		default:
			return 0
		}
	}
	type scored struct {
		prio  int
		score float64
		entry Entry
	}
	best := map[string]scored{}
	for _, lb := range root.Leaderboards {
		prio := priority(lb.Name)
		if prio == 0 {
			continue
		}
		for _, res := range lb.Results {
			score := float64(res.Resolved)
			if score <= 0 || score > 100 {
				continue
			}
			var modelTags []string
			for _, tag := range res.Tags {
				t := strings.TrimSpace(tag)
				if strings.HasPrefix(strings.ToLower(t), "model:") {
					m := strings.TrimSpace(t[len("model:"):])
					if m != "" {
						modelTags = append(modelTags, m)
					}
				}
			}
			if len(modelTags) != 1 {
				continue
			}
			modelID := modelTags[0]
			key := modelalias.FamilyKey(modelID)
			if key == "" {
				continue
			}
			cur, exists := best[key]
			if !exists || prio > cur.prio || (prio == cur.prio && score > cur.score) {
				sample := modelalias.BaseName(modelID)
				if sample == "" {
					sample = modelID
				}
				best[key] = scored{
					prio:  prio,
					score: score,
					entry: Entry{
						Score:           score,
						BenchmarkSource: label,
						Source:          label,
						Sample:          sample,
					},
				}
			}
		}
	}
	if len(best) == 0 {
		return nil, nil, false
	}
	paid := make(map[string]Entry, len(best))
	for k, v := range best {
		paid[k] = v.entry
	}
	return paid, map[string]Entry{}, true
}

// parseAiderPolyglotCatalog parses Aider's polyglot_leaderboard.yml without
// external YAML dependencies, extracting model IDs and pass_rate_2 scores.
func parseAiderPolyglotCatalog(body []byte, source string) (map[string]Entry, map[string]Entry, bool) {
	text := string(body)
	if !strings.Contains(text, "pass_rate_2:") || !strings.Contains(text, "dirname:") {
		return nil, nil, false
	}
	label := source
	if label == "" {
		label = "aider"
	}
	paid := map[string]Entry{}
	var curModel, curCmd string
	var curScore float64
	flush := func() {
		if curScore <= 0 || curScore > 100 {
			return
		}
		candidate := extractCommandModelFlag(curCmd)
		if candidate == "" {
			candidate = curModel
		}
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		key := modelalias.FamilyKey(candidate)
		if key == "" {
			return
		}
		if prev, ok := paid[key]; ok && prev.Score >= curScore {
			return
		}
		sample := modelalias.BaseName(candidate)
		if sample == "" {
			sample = candidate
		}
		paid[key] = Entry{
			Score:           curScore,
			BenchmarkSource: label,
			Source:          label,
			Sample:          sample,
		}
	}
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "- ") {
			flush()
			curModel, curCmd, curScore = "", "", 0
			line = strings.TrimSpace(line[2:])
		}
		colon := strings.Index(line, ":")
		if colon <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:colon])
		v := strings.Trim(strings.TrimSpace(line[colon+1:]), `"'`)
		switch k {
		case "model":
			curModel = v
		case "command":
			curCmd = v
		case "pass_rate_2":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				curScore = f
			}
		}
	}
	flush()
	if len(paid) == 0 {
		return nil, nil, false
	}
	return paid, map[string]Entry{}, true
}

func extractCommandModelFlag(cmd string) string {
	fields := strings.Fields(cmd)
	for i := 0; i < len(fields)-1; i++ {
		if fields[i] == "--model" {
			return strings.Trim(fields[i+1], `"'`)
		}
	}
	return ""
}

func sortPublicRows(rows []CatalogRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Free != rows[j].Free {
			return !rows[i].Free
		}
		if rows[i].Score != rows[j].Score {
			return rows[i].Score > rows[j].Score
		}
		if rows[i].Blended != rows[j].Blended {
			return rows[i].Blended > rows[j].Blended
		}
		return rows[i].Model < rows[j].Model
	})
	for i := range rows {
		rows[i].Rank = i + 1
	}
}
