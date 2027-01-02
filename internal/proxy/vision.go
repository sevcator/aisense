package proxy

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

// visionNote stands in for an image a model cannot read. The surrounding
// newlines keep it apart from neighbouring text, because the protocol converter
// joins text parts without a separator.
const visionNote = "\n[image omitted: this model cannot read images]\n"

// visionFallbackBudget bounds the time a request spends on vision fallback
// models, so the requested text-only model still answers before the client
// gives up. visionAttemptFloor is the least time a fallback attempt that has
// begun gets to start answering.
var (
	visionFallbackBudget = 30 * time.Second
	visionAttemptFloor   = 5 * time.Second
)

// responseStartDeadlineKey carries the fallback budget's end to the upstream
// request, where it caps the response-start timeout.
type responseStartDeadlineKey struct{}

// visionRouteRest is how long a vision fallback route that failed an image
// request is left out of later image requests, so the screenshots of every
// following turn are not uploaded to it again. Only fallback walks consult it;
// text requests and persisted state never see it.
var visionRouteRest = 10 * time.Minute

func (p *Proxy) restVisionRoute(upstreamID, model string) {
	p.visionResting.Store(upstreamID+"|"+model, time.Now().Add(visionRouteRest))
}

func (p *Proxy) visionRouteResting(upstreamID, model string) bool {
	until, ok := p.visionResting.Load(upstreamID + "|" + model)
	return ok && time.Now().Before(until.(time.Time))
}

// mayHaveImages is a cheap test that lets requests without images skip
// parsing: any quoted name starting with "image" (image, image_url,
// image_file, …) or ending in "_image" (input_image).
func mayHaveImages(body []byte) bool {
	return bytes.Contains(body, []byte(`"image`)) || bytes.Contains(body, []byte(`_image"`))
}

// stripImages replaces every image part of a request with a text note,
// wherever the client put it: message content, Anthropic tool results,
// Responses inputs and tool outputs, or any other nesting. Tool and schema
// definitions are never touched, and numbers survive exactly. It returns nil
// when the body carries no image part.
func stripImages(body []byte) ([]byte, int) {
	if !mayHaveImages(body) {
		return nil, 0
	}
	root, ok := decodeJSONValue(body)
	if !ok {
		return nil, 0
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return nil, 0
	}
	n := stripWalk(obj, "text")
	if n == 0 {
		return nil, 0
	}
	out, ok := marshalJSON(obj)
	if !ok {
		return nil, 0
	}
	return out, n
}

// definitionKeys hold tool and output schemas, where "image" names a field,
// not a picture.
var definitionKeys = map[string]bool{"tools": true, "functions": true, "tool_choice": true, "response_format": true}

// imagePart reports the kind of an image part: an object whose type names an
// image and that carries the image itself.
func imagePart(v any) (string, bool) {
	p, ok := v.(map[string]any)
	if !ok {
		return "", false
	}
	kind, _ := p["type"].(string)
	if !strings.Contains(strings.ToLower(kind), "image") {
		return "", false
	}
	for _, payload := range []string{"image_url", "source", "url", "data", "file_id", "image", "image_data", "image_file"} {
		if _, ok := p[payload]; ok {
			return kind, true
		}
	}
	return "", false
}

// stripWalk replaces image parts in place. The note takes the text type of
// its neighbours (input_text in Responses content, text elsewhere), with
// exactly the fields the protocol converter accepts for a text part.
func stripWalk(v any, textType string) int {
	n := 0
	switch t := v.(type) {
	case map[string]any:
		for key, child := range t {
			if definitionKeys[key] {
				continue
			}
			if kind, ok := imagePart(child); ok {
				t[key] = noteFor(kind, textType)
				n++
				continue
			}
			n += stripWalk(child, textType)
		}
	case []any:
		local := textType
		for _, child := range t {
			if p, ok := child.(map[string]any); ok {
				if kind, _ := p["type"].(string); kind == "input_text" || kind == "output_text" {
					local = "input_text"
				}
			}
		}
		for i, child := range t {
			if kind, ok := imagePart(child); ok {
				t[i] = noteFor(kind, local)
				n++
				continue
			}
			n += stripWalk(child, local)
		}
	}
	return n
}

func noteFor(kind, textType string) map[string]any {
	if kind == "input_image" {
		textType = "input_text"
	}
	return map[string]any{"type": textType, "text": visionNote}
}

// imagePaths names, for the log, where a request mentions images without a
// recognisable image part: JSON paths and type names only, never values.
func imagePaths(body []byte) []string {
	root, ok := decodeJSONValue(body)
	if !ok {
		return []string{"(body is not a single JSON value)"}
	}
	var out []string
	var walk func(v any, path string)
	walk = func(v any, path string) {
		if len(out) >= 6 {
			return
		}
		switch t := v.(type) {
		case map[string]any:
			for key, child := range t {
				if definitionKeys[key] {
					continue
				}
				at := path + "." + key
				if strings.Contains(strings.ToLower(key), "image") {
					out = append(out, at)
				}
				if s, ok := child.(string); ok && key == "type" && strings.Contains(strings.ToLower(s), "image") && len(s) <= 40 {
					out = append(out, at+"="+s)
				}
				walk(child, at)
			}
		case []any:
			for i, child := range t {
				walk(child, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	walk(root, "")
	return out
}

var visionRefusal = regexp.MustCompile(`(?i)(does ?n[o']?t support (vision|images?|image[ _]input|multi-?modal)` +
	`|(vision|image)s?[ _](input|inputs|content|understanding)( is| are)? (not supported|unsupported|not enabled|not available|disabled)` +
	`|image_url is only supported` +
	`|unknown variant .?image_url` +
	`|no endpoints? found that supports? image` +
	`|cannot (read|process|see|accept) images?` +
	`|(is not|isn't|not) a (vision|multi-?modal) model` +
	`|unsupported (content|message|part)[ _]type.{0,40}image` +
	`|不支持(图片|图像|视觉))`)

// visionRejection reports whether an upstream refused a request because it
// cannot read the images in it. Both the request and the answer must say so.
func visionRejection(request, evidence []byte) bool {
	return mayHaveImages(request) && visionRefusal.MatchString(upstreamerror.ErrorText(evidence))
}

// visionRoute is the image state of one request. One goroutine owns it, and a
// nil route (a request without images) answers every question with "no".
type visionRoute struct {
	images          int
	bytes           int
	stripped        []byte          // the request with every image replaced by a note
	fallback        map[string]bool // models tried only because they read images
	textOnly        map[string]bool // declared text-only models deferred until vision routes fail
	hasNativeVision bool            // true when at least one non-fallback model can read images
	deadline        time.Time
	dead            map[string]bool // upstream|model pairs that refused this request
	noted           bool            // the strip decision was logged
}

// planVision orders a multi-model attempt list so every vision-capable model is
// tried with the original images before any declared text-only model strips
// them. Vision fallbacks for declared text-only models run after native vision
// models and before the text-only models; fallbacks the client key may not use
// are left out.
func planVision(body []byte, attempts []string, models config.ModelsCfg, key *config.APIKey) ([]string, *visionRoute) {
	stripped, n := stripImages(body)
	if n == 0 {
		return attempts, nil
	}
	v := &visionRoute{
		images:   n,
		bytes:    len(body),
		stripped: stripped,
		fallback: map[string]bool{},
		textOnly: map[string]bool{},
	}
	seen := make(map[string]bool, len(attempts))
	for _, attempt := range attempts {
		seen[attempt] = true
	}
	visionCapable := make([]string, 0, len(attempts))
	fallbacks := make([]string, 0)
	textOnlyModels := make([]string, 0)
	for _, attempt := range attempts {
		if fbs, textOnly := models.VisionFallbacksFor(attempt); textOnly {
			v.textOnly[attempt] = true
			for _, fallback := range fbs {
				if seen[fallback] || !allowedModel(key, fallback) {
					continue
				}
				seen[fallback] = true
				v.fallback[fallback] = true
				fallbacks = append(fallbacks, fallback)
			}
			textOnlyModels = append(textOnlyModels, attempt)
			continue
		}
		visionCapable = append(visionCapable, attempt)
	}
	v.hasNativeVision = len(visionCapable) > 0
	out := make([]string, 0, len(visionCapable)+len(fallbacks)+len(textOnlyModels))
	out = append(out, visionCapable...)
	out = append(out, fallbacks...)
	out = append(out, textOnlyModels...)
	return out, v
}

func (v *visionRoute) isFallback(model string) bool {
	return v != nil && v.fallback[model]
}

func (v *visionRoute) isTextOnly(model string) bool {
	return v != nil && v.textOnly[model]
}

// tierCacheCandidates leaves declared text-only models out of a tier's cached
// fast path so a warm text-only route cannot strip images before uncached
// vision-capable models and vision fallbacks get their turn in phase two.
func (v *visionRoute) tierCacheCandidates(attempts []string) []string {
	if v == nil || len(v.textOnly) == 0 {
		return attempts
	}
	out := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		if !v.textOnly[attempt] {
			out = append(out, attempt)
		}
	}
	return out
}

func (v *visionRoute) fallbacks(attempts []string) []string {
	var out []string
	for _, attempt := range attempts {
		if v.isFallback(attempt) {
			out = append(out, attempt)
		}
	}
	return out
}

// fallbackDeadline starts the vision-fallback clock on the first fallback
// attempt so slow native vision models earlier in a tier/combo cannot exhaust
// the fallback budget before any fallback is tried.
func (v *visionRoute) fallbackDeadline() time.Time {
	if v == nil {
		return time.Time{}
	}
	if v.deadline.IsZero() {
		v.deadline = time.Now().Add(visionFallbackBudget)
	}
	return v.deadline
}

func (v *visionRoute) expired() bool {
	return v != nil && !v.deadline.IsZero() && time.Now().After(v.deadline)
}

// active leaves out the fallbacks that can no longer be tried, so the router
// does not wait for their cooldowns.
func (v *visionRoute) active(attempts []string) []string {
	if v == nil || !v.expired() {
		return attempts
	}
	out := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		if !v.isFallback(attempt) {
			out = append(out, attempt)
		}
	}
	return out
}

func (v *visionRoute) markDead(upstreamID, model string) {
	if v == nil {
		return
	}
	if v.dead == nil {
		v.dead = map[string]bool{}
	}
	v.dead[upstreamID+"|"+model] = true
}

func (v *visionRoute) isDead(upstreamID, model string) bool {
	return v != nil && v.dead[upstreamID+"|"+model]
}
