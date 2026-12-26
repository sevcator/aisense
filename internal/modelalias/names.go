package modelalias

import (
	"regexp"
	"strings"
)

// Delivery tags choose a provider route, rather than a different set of weights.
// Size, quantization and unknown tags remain part of the model identity.
var deliveryTags = map[string]bool{
	"free": true, "paid": true, "nitro": true,
	"floor": true, "exacto": true,
}

var weightExtensions = map[string]bool{
	".gguf": true, ".ggml": true, ".safetensors": true, ".bin": true,
	".onnx": true, ".pt": true, ".pth": true, ".ckpt": true,
	".tflite": true, ".h5": true, ".hdf5": true, ".nemo": true,
}

// BaseName removes provider/directory prefixes, delivery tags and recognized
// weight-file extensions. Raw catalog routes are retained for forwarding.
func BaseName(model string) string {
	model = strings.TrimSpace(model)
	// Most catalog names are already clean. Avoid the path/tag machinery in
	// the shared routing and catalog-validation hot path.
	if !strings.ContainsAny(model, `/\:`) {
		cut := strings.LastIndexByte(model, '.')
		if cut <= 0 {
			return model
		}
		ext := strings.ToLower(model[cut:])
		if !weightExtensions[ext] && ext != ".gz" && ext != ".xz" && ext != ".zst" && ext != ".bz2" {
			return model
		}
	}
	if strings.Contains(model, "://") {
		if cut := strings.IndexAny(model, "?#"); cut >= 0 {
			model = model[:cut]
		}
	}
	model = strings.TrimRight(model, `/\`)
	if cut := strings.LastIndexAny(model, `/\`); cut >= 0 {
		model = model[cut+1:]
	}
	for {
		before := model
		if strings.Contains(model, ":") {
			parts := strings.Split(model, ":")
			kept := parts[:1]
			for _, tag := range parts[1:] {
				if !deliveryTags[strings.ToLower(strings.TrimSpace(tag))] {
					kept = append(kept, tag)
				}
			}
			model = strings.Join(kept, ":")
		}
		if cut := strings.LastIndexByte(model, '.'); cut > 0 {
			ext := strings.ToLower(model[cut:])
			if ext == ".gz" || ext == ".xz" || ext == ".zst" || ext == ".bz2" {
				if inner := strings.LastIndexByte(model[:cut], '.'); inner > 0 && weightExtensions[strings.ToLower(model[inner:cut])] {
					model = model[:cut]
				}
			}
			if cut = strings.LastIndexByte(model, '.'); cut > 0 && weightExtensions[strings.ToLower(model[cut:])] {
				model = model[:cut]
			}
		}
		model = strings.TrimSpace(model)
		if model == before {
			return model
		}
	}
}

// A quantization suffix is not a decimal model version. Keep Q8_0 / Q4_K_M
// readable even when migrating catalogs that previously advertised q8.0.
var quantizationSuffix = regexp.MustCompile(`(?i)(?:^|[-_:])((?:iq|q)[0-9]+(?:[_.][a-z0-9]+|-(?:[0-9]+|[ksml]|xxs|xs|nl))+)$`)

func splitQuantization(name string) (string, string) {
	if !strings.Contains(name, "q") {
		return name, ""
	}
	match := quantizationSuffix.FindStringSubmatchIndex(name)
	if len(match) == 0 {
		return name, ""
	}
	tag := strings.ReplaceAll(strings.ReplaceAll(name[match[2]:match[3]], ".", "_"), "-", "_")
	return name[:match[0]], tag
}

func startsParameterSize(name string) bool {
	part, _, _ := strings.Cut(name, "-")
	if len(part) < 2 || part[len(part)-1] != 'b' && part[len(part)-1] != 'm' {
		return false
	}
	dots, digits := 0, 0
	for _, r := range part[:len(part)-1] {
		if r == '.' {
			dots++
		} else if r >= '0' && r <= '9' {
			digits++
		} else {
			return false
		}
	}
	return digits > 0 && dots <= 1
}

// Compare labels produced before delivery tags and weight extensions were
// removed. Escaping their separators preserves that older family identity.
var legacySeparators = strings.NewReplacer(".", "-", ":", "-", `\`, "-", "/", "-")

func legacyNameKey(name string) string {
	name = strings.TrimSpace(name)
	if cut := strings.LastIndex(name, "/"); cut >= 0 && cut < len(name)-1 {
		name = name[cut+1:]
	}
	name = legacySeparators.Replace(name)
	return basicFamilyKey(name)
}

// CleanAliasLabel updates an automatically derived label using its real raw
// route. A custom alias for a differently named model keeps its own label.
func CleanAliasLabel(label, raw string) string {
	if raw != "" && legacyNameKey(label) == legacyNameKey(raw) {
		return DisplayName(raw)
	}
	return DisplayName(label)
}

// Rebuild only when stored canonical names need the new cleanup rules. Expand
// old generated groups back to their raw IDs so a former :free group can split
// from a real -free model variant. Deliberate custom aliases stay authoritative.
func canonicalGroupingInputs(models []string, aliases map[string][]string) ([]string, map[string][]string, bool) {
	if aliases == nil {
		return models, aliases, false
	}
	unwrap := map[string]bool{}
	seen := map[string]bool{}
	dirty := false
	for _, model := range models {
		family := FamilyKey(model)
		if model != "*" && (DisplayName(model) != model || seen[family]) {
			dirty = true
		}
		seen[family] = true
		routes := aliases[model]
		if len(routes) == 0 || PreferredDisplayName(routes) == DisplayName(model) {
			continue
		}
		automatic := true
		for _, raw := range routes {
			if legacyNameKey(model) != legacyNameKey(raw) {
				automatic = false
				break
			}
		}
		if automatic {
			unwrap[model], dirty = true, true
		}
	}
	if !dirty {
		return models, aliases, false
	}
	inputs := make([]string, 0, len(models))
	kept := make(map[string][]string, len(aliases))
	for canonical, routes := range aliases {
		if !unwrap[canonical] {
			kept[canonical] = routes
		}
	}
	for _, model := range models {
		if unwrap[model] {
			inputs = append(inputs, aliases[model]...)
		} else {
			inputs = append(inputs, model)
		}
	}
	return inputs, kept, true
}
