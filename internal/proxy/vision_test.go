package proxy

import (
	"slices"
	"strings"
	"testing"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

const pngData = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func TestStripImagesReplacesEveryImagePart(t *testing.T) {
	for _, tc := range []struct {
		name, from, body string
		images           int
		gone, kept       []string
	}{
		{
			name: "openai chat, user and tool messages", from: "openai", images: 2,
			body: `{"model":"glm-5.3","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"what is on screen?"},{"type":"image_url","image_url":{"url":"` + pngData + `"}}]},` +
				`{"role":"assistant","content":"let me look"},{"role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}]}`,
			gone: []string{"image_url", "base64"},
			kept: []string{"what is on screen?", "let me look", `"tool_call_id":"c1"`},
		},
		{
			name: "numbers stay exact", images: 1,
			body: `{"model":"glm-5.3","seed":9007199254740993,"temperature":0.1,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}]}`,
			gone: []string{"image_url"},
			kept: []string{`"seed":9007199254740993`, `"temperature":0.1`},
		},
		{
			name: "anthropic image and tool_result", from: "anthropic", images: 2,
			body: `{"model":"glm-5.3","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo"}},{"type":"text","text":"describe"}]},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"screenshot","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo"}},{"type":"text","text":"captured"}]}]}]}`,
			gone: []string{`"type":"image"`, "iVBORw0KGgo"},
			kept: []string{"describe", "captured", `"tool_use_id":"t1"`},
		},
		{
			name: "responses input_image", images: 1,
			body: `{"model":"glm-5.3","input":[{"role":"user","content":[{"type":"input_text","text":"read this"},{"type":"input_image","image_url":"` + pngData + `"}]}]}`,
			gone: []string{"input_image", "base64"},
			kept: []string{"read this", `{"text":"\n[image omitted: this model cannot read images]\n","type":"input_text"}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, n := stripImages([]byte(tc.body))
			if n != tc.images || out == nil {
				t.Fatalf("stripped %d images, want %d", n, tc.images)
			}
			text := string(out)
			for _, s := range tc.gone {
				if strings.Contains(text, s) {
					t.Errorf("%q survived: %s", s, text)
				}
			}
			for _, s := range append(tc.kept, "[image omitted: this model cannot read images]") {
				if !strings.Contains(text, s) {
					t.Errorf("%q lost: %s", s, text)
				}
			}
			if tc.from != "" {
				if _, err := protocol.Request([]byte(tc.body), tc.from); err == nil {
					t.Fatal("the converter accepted images; this test assumes it refuses them")
				}
				if _, err := protocol.Request(out, tc.from); err != nil {
					t.Fatalf("the stripped body must convert: %v", err)
				}
			}
		})
	}
	for _, body := range []string{
		`{"model":"glm-5.3","messages":[{"role":"user","content":"a plain \"image\" word"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"text","text":"no pictures"}]}]}`,
		`not json "image_url"`,
	} {
		if out, n := stripImages([]byte(body)); out != nil || n != 0 {
			t.Errorf("a request without image parts must stay untouched: %s", body)
		}
	}
}

// Clients put images in more places than message content. Each must be found,
// or the request goes to a model that cannot read it.
func TestStripImagesFindsImagesWhereverTheClientPutsThem(t *testing.T) {
	for _, tc := range []struct{ name, body, note string }{
		{"responses tool output", `{"model":"glm-5.3","input":[{"type":"function_call","call_id":"c1","name":"shot","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"` + pngData + `"}]}]}`, `"type":"input_text"`},
		{"content as one object", `{"model":"glm-5.3","messages":[{"role":"user","content":{"type":"image_url","image_url":{"url":"` + pngData + `"}}}]}`, `"type":"text"`},
		{"unknown key", `{"model":"glm-5.3","messages":[{"role":"user","content":"look"}],"attachments":[{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}`, `"type":"text"`},
		{"assistants image_file", `{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"image_file","image_file":{"file_id":"file-1"}}]}]}`, `"type":"text"`},
		{"image_url among responses parts", `{"model":"glm-5.3","input":[{"role":"user","content":[{"type":"input_text","text":"see"},{"type":"image_url","image_url":"` + pngData + `"}]}]}`, `"type":"input_text"`},
	} {
		out, n := stripImages([]byte(tc.body))
		if n != 1 || out == nil {
			t.Errorf("%s: found %d images", tc.name, n)
			continue
		}
		text := string(out)
		if strings.Contains(text, "base64") || strings.Contains(text, "file-1") || !strings.Contains(text, "[image omitted") || !strings.Contains(text, tc.note) {
			t.Errorf("%s: %s", tc.name, text)
		}
	}

	schema := `"tools":[{"type":"function","function":{"name":"shot","parameters":{"type":"object","properties":{"image":{"type":"string","description":"an image"}}}}}]`
	if out, n := stripImages([]byte(`{"model":"glm-5.3",` + schema + `,"messages":[{"role":"user","content":"hi"}]}`)); out != nil || n != 0 {
		t.Fatal("a tool schema field named image is not a picture")
	}
	out, n := stripImages([]byte(`{"model":"glm-5.3",` + schema + `,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}]}`))
	if n != 1 || !strings.Contains(string(out), `"image":{"description":"an image","type":"string"}`) {
		t.Fatalf("the tool schema must survive stripping: %s", out)
	}

	odd := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"text","text":"x"},{"image":"iVBORw0KGgo"}]}]}`)
	if out, _ := stripImages(odd); out != nil {
		t.Fatal("an untyped part is not recognised as an image")
	}
	if paths := imagePaths(odd); !slices.Contains(paths, ".messages[0].content[1].image") {
		t.Fatalf("the log must say where the unrecognised image is: %v", paths)
	}
}

func TestVisionRejectionNeedsImagesAndARefusal(t *testing.T) {
	withImage := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}]}`)
	withoutImage := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`)
	for _, refusal := range []string{
		`{"error":{"message":"Model 'glm-5.3' does not support vision input.","code":"unsupported_model_feature","type":"invalid_request_error"}}`,
		`{"error":{"message":"Invalid content type. image_url is only supported by certain models.","type":"invalid_request_error","param":"messages.[0].content.[1].type","code":null}}`,
		"{\"error\":{\"message\":\"Failed to deserialize the JSON body into the target type: messages[0]: unknown variant `image_url`, expected `text` at line 1 column 90\",\"type\":\"invalid_request_error\"}}",
		`{"error":{"message":"No endpoints found that support image input","code":404}}`,
		`{"object":"error","message":"Image input is not supported for this model","type":"invalid_request_error"}`,
	} {
		if !visionRejection(withImage, []byte(refusal)) {
			t.Errorf("not recognized as an image refusal: %s", refusal)
		}
		if visionRejection(withoutImage, []byte(refusal)) {
			t.Errorf("a request without images cannot have been refused for them: %s", refusal)
		}
	}
	for _, other := range []string{
		`{"error":{"message":"Model 'glm-5.3-flash' is currently unavailable.","code":"model_unavailable","type":"invalid_request_error"}}`,
		"{\"error\":{\"message\":\"Missing `reasoning_content` field in the assistant message at message index 2\",\"type\":\"invalid_request_error\"}}",
		`{"error":{"message":"messages must be an array","type":"invalid_request_error"}}`,
		`{"error":{"message":"Rate limit reached for requests per minute","type":"rate_limit_error"}}`,
	} {
		if visionRejection(withImage, []byte(other)) {
			t.Errorf("mistaken for an image refusal: %s", other)
		}
	}
}

func TestPlanVisionPutsFallbacksFirst(t *testing.T) {
	image := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}]}`)
	var models config.ModelsCfg
	open := &config.APIKey{ID: "k", Enabled: true}
	attempts, route := planVision(image, []string{"glm-5.3"}, models, open)
	if want := []string{"glm-5v-turbo", "glm-4.6v", "glm-4.5v", "glm-5.3"}; !slices.Equal(attempts, want) {
		t.Fatalf("attempts = %v, want %v", attempts, want)
	}
	if route == nil || route.images != 1 || !route.isFallback("glm-4.6v") || route.isFallback("glm-5.3") || route.stripped == nil {
		t.Fatalf("route = %+v", route)
	}
	if attempts, route := planVision([]byte(`{"model":"glm-5.3","messages":[]}`), []string{"glm-5.3"}, models, open); route != nil || !slices.Equal(attempts, []string{"glm-5.3"}) {
		t.Fatal("a request without images keeps its attempts")
	}
	if attempts, _ := planVision(image, []string{"deepseek-v4-pro"}, models, open); !slices.Equal(attempts, []string{"deepseek-v4-pro"}) {
		t.Fatal("a model nobody declared text-only gets no fallbacks")
	}
	restricted := &config.APIKey{ID: "r", Enabled: true, BlockedModels: []string{"glm-5v-turbo"}}
	if attempts, _ := planVision(image, []string{"glm-5.3"}, models, restricted); slices.Contains(attempts, "glm-5v-turbo") {
		t.Fatal("a fallback the key may not use must be left out")
	}
	if attempts, _ := planVision(image, []string{"glm-4.6v", "glm-5.3"}, models, open); !slices.Equal(attempts, []string{"glm-4.6v", "glm-5v-turbo", "glm-4.5v", "glm-5.3"}) {
		t.Fatalf("models already asked for are not repeated: %v", attempts)
	}
	if attempts, _ := planVision(image, []string{"gemini-4-neon", "glm-5.3", "gpt-6.3-astra"}, models, open); !slices.Equal(attempts, []string{"gemini-4-neon", "gpt-6.3-astra", "glm-5v-turbo", "glm-4.6v", "glm-4.5v", "glm-5.3"}) {
		t.Fatalf("vision-capable models must run before text-only models strip images: %v", attempts)
	}
}

func TestResponseStartBudgetCoversTheUpload(t *testing.T) {
	for _, tc := range []struct {
		base int
		size int64
		want int
	}{
		{20, 0, 20}, {20, -1, 20}, {20, 40 << 10, 20}, {20, 200 << 10, 23}, {20, 2 << 20, 52}, {20, 100 << 20, 120}, {120, 50 << 20, 120}, {30, 1 << 10, 30},
	} {
		if got := responseStartSeconds(tc.base, tc.size); got != tc.want {
			t.Errorf("base %d, %d bytes: %d s, want %d", tc.base, tc.size, got, tc.want)
		}
	}
}
