package admin

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"aisense/internal/protocol"
	"aisense/internal/upstreamerror"
)

const (
	testListModels   = "list_models"
	testOnlyResponse = "only_response"
	testToolCall     = "tool_call"
	testCreateFile   = "create_file"
	maxProbeTurns    = 4
)

type modelTestProbe struct {
	reply, tool, filePath, content, patch string
	taskResult                            string
}

func newModelTestProbe(raw, mode string) ([]byte, modelTestProbe) {
	var seed [16]byte
	_, _ = rand.Read(seed[:])
	nonce := fmt.Sprintf("%x", seed)
	p := modelTestProbe{reply: "probe-" + nonce}
	request := map[string]any{
		"model": raw, "stream": false, "max_tokens": 2048,
		"messages": []map[string]string{{"role": "user", "content": "Reply with exactly this string and nothing else: " + p.reply}},
	}
	if mode == testToolCall {
		left, right := int(seed[0])+1, int(seed[1])+1
		p.tool, p.taskResult = "complete_task", fmt.Sprint(left+right)
		request["messages"] = []map[string]string{
			{"role": "system", "content": "You are a tool-using assistant in an agent application. Complete the requested task using a real complete_task tool call. You may think, explain your next step or inspect the isolated virtual directory with glob/read before acting. Do not print a mock call or merely describe the result. Wait for a tool result before claiming success. No shell commands or external actions are available."},
			{"role": "user", "content": fmt.Sprintf("Calculate %d + %d. Submit the answer as a decimal string using complete_task with taskId %s.", left, right, p.reply)},
		}
		request["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{
			"name": p.tool, "description": "Submit a completed task's identifier and calculated result.",
			"parameters": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"taskId": map[string]string{"type": "string"}, "result": map[string]string{"type": "string"}},
				"required":   []string{"taskId", "result"},
			},
		}}}
		request["tool_choice"] = "auto"
	}
	if mode == testCreateFile {
		extensions := []string{"txt", "md", "csv", "tsv", "rtf", "json"}
		ext := extensions[int(seed[0])%len(extensions)]
		quantity := int(seed[1]) + 1
		item := "item-" + nonce[16:]
		p.filePath = "/probe-workspace/agent-" + nonce + "." + ext
		p.content = fmt.Sprintf("Agent probe %s\nItem: %s\nQuantity: %d\nNote: \"verified\" at C:\\probe\n", nonce, item, quantity)
		switch ext {
		case "md":
			p.content = fmt.Sprintf("# Agent probe %s\n\n| Item | Quantity |\n| --- | --- |\n| %s | %d |\n", nonce, item, quantity)
		case "csv":
			p.content = fmt.Sprintf("probe,item,quantity\n%s,%s,%d\n", nonce, item, quantity)
		case "tsv":
			p.content = fmt.Sprintf("probe\titem\tquantity\n%s\t%s\t%d\n", nonce, item, quantity)
		case "rtf":
			p.content = fmt.Sprintf("{\\rtf1\\ansi Agent probe %s\\par Item: %s\\par Quantity: %d\\par}\n", nonce, item, quantity)
		case "json":
			data, _ := json.Marshal(map[string]any{"probe": nonce, "item": item, "quantity": quantity})
			p.content = string(data) + "\n"
		}
		p.tool = "write"
		parameters := map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"filePath": map[string]string{"type": "string", "description": "The absolute path to the file to write (must be absolute, not relative)"},
				"content":  map[string]string{"type": "string", "description": "The content to write to the file"},
			},
			"required": []string{"filePath", "content"},
		}
		description := "Writes the complete contents of a new text file at an absolute path."
		// OpenCode selects apply_patch instead of write for modern GPT models.
		// https://github.com/anomalyco/opencode/blob/dev/packages/opencode/src/tool/registry.ts
		lower := strings.ToLower(raw)
		if strings.Contains(lower, "gpt-") && !strings.Contains(lower, "oss") && !strings.Contains(lower, "gpt-4") {
			p.tool = "apply_patch"
			p.patch = "*** Begin Patch\n*** Add File: " + p.filePath + "\n+" + strings.ReplaceAll(strings.TrimSuffix(p.content, "\n"), "\n", "\n+") + "\n*** End Patch"
			parameters["properties"] = map[string]any{"patchText": map[string]string{"type": "string", "description": "The full patch text that describes all changes to be made"}}
			parameters["required"] = []string{"patchText"}
			description = "Creates a new text file using an add-file patch: *** Begin Patch, *** Add File: <absolute path>, each content line prefixed with +, then *** End Patch."
		}
		file, _ := json.Marshal(map[string]string{"filePath": p.filePath, "content": p.content})
		request["messages"] = []map[string]string{
			{"role": "system", "content": "You are OpenCode, a coding agent in an isolated test workspace. Working directory: /probe-workspace. Platform: linux. The requested file does not exist. Fulfill the explicit file-creation request using a real " + p.tool + " tool call. You may think, explain your next step or inspect the isolated virtual directory with glob/read before acting. Do not print a mock tool call or claim success before receiving a tool result. No shell commands are available. The host maps this virtual workspace to a temporary sandbox and removes the file after verification."},
			{"role": "user", "content": "Create the new file described by this JSON object. Decode the JSON escapes and preserve the complete content, including whitespace and the final newline. Use the exact absolute filePath.\n" + string(file)},
		}
		request["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": p.tool, "description": description, "parameters": parameters}}}
		request["tool_choice"] = "auto"
	}
	if p.tool != "" {
		tools := request["tools"].([]any)
		for _, name := range []string{"glob", "read"} {
			properties := map[string]any{"filePath": map[string]string{"type": "string", "description": "Absolute path in the virtual /probe-workspace"}}
			required := []string{"filePath"}
			description := "Read a file or list a directory in the isolated virtual workspace."
			if name == "glob" {
				properties = map[string]any{"pattern": map[string]string{"type": "string"}, "path": map[string]string{"type": "string", "description": "Optional absolute directory path; defaults to /probe-workspace"}}
				required, description = []string{"pattern"}, "Find files matching a pattern in the isolated virtual workspace."
			}
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": name, "description": description, "parameters": map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}}})
		}
		// parallel_tool_calls is deliberately omitted: several gateways (for
		// example the Hugging Face router) reject the field outright, and the
		// validator already treats more than one requested call as a failure.
		request["tools"] = tools
	}
	body, _ := json.Marshal(request)
	return body, p
}

// probeTurn is the validator's reading of one successful (2xx) reply.
type probeTurn struct {
	state, reason string
	// mock is set when the requested call or its result was printed as text
	// instead of being made as a structured call.
	mock bool
	// disguised marks a provider error or canned notice sent as a reply; it
	// ends the conversation. rateOnly marks a disguised per-minute limit.
	disguised, rateOnly bool
}

func (p modelTestProbe) validate(op string, body []byte) (string, string) {
	turn := p.inspect(op, body, "")
	return turn.state, turn.reason
}

// inspect validates one 2xx reply. model is the tested raw route; it only
// scopes plan restrictions that a gateway wrapped into an ordinary reply.
func (p modelTestProbe) inspect(op string, body []byte, model string) probeTurn {
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		return probeTurn{state: "unknown", reason: "unrecognized success envelope or error; retained"}
	}
	// Gateways sometimes wrap a provider error, a spent balance or a retired
	// model into an ordinary reply, occasionally in the other wire shape.
	if text, calls, ok := assistantText(body); ok && !calls {
		if state, reason, rateOnly, found := disguisedFailureDetail(text, model, p.tool != ""); found {
			return probeTurn{state: state, reason: reason, disguised: true, rateOnly: rateOnly}
		}
	}
	type call struct {
		ID, Type string
		Function struct {
			Name      string
			Arguments json.RawMessage
		}
	}
	var response struct {
		Object, Type, Role string
		StopReason         string `json:"stop_reason"`
		Choices            []struct {
			FinishReason string `json:"finish_reason"`
			Message      *struct {
				Role      string
				Content   json.RawMessage
				ToolCalls []call `json:"tool_calls"`
			}
		}
		Content []struct {
			Type, Text, ID, Name string
			Input                json.RawMessage
		}
	}
	if json.Unmarshal(body, &response) != nil {
		return probeTurn{state: "unknown", reason: "unrecognized success envelope or error; retained"}
	}
	var text, toolName, toolID string
	var args []byte
	toolCount := 0
	malformedCall := false
	seenCalls := map[string]bool{}
	recordCall := func(id string) {
		malformedCall = malformedCall || strings.TrimSpace(id) == "" || seenCalls[id]
		seenCalls[id] = true
	}
	stop := response.StopReason
	if op == protocol.Messages {
		if response.Type != "message" || len(response.Content) == 0 || response.Role != "" && response.Role != "assistant" {
			return probeTurn{state: "unknown", reason: "unrecognized Messages response; retained"}
		}
		for _, block := range response.Content {
			switch block.Type {
			case "text":
				text += block.Text
			case "tool_use":
				recordCall(block.ID)
				if p.tool != "" && (block.Name == "glob" || block.Name == "read") {
					_, _, err := p.prepareTool(block.Name, block.Input)
					malformedCall = malformedCall || err != nil || strings.TrimSpace(block.ID) == ""
					continue
				}
				toolCount++
				toolName, toolID, args = block.Name, block.ID, block.Input
			case "thinking", "redacted_thinking":
			default:
				return probeTurn{state: "unknown", reason: "unsupported response content block; retained"}
			}
		}
	} else {
		if response.Object != "" && response.Object != "chat.completion" || len(response.Choices) != 1 || response.Choices[0].Message == nil {
			return probeTurn{state: "unknown", reason: "unrecognized Chat response; retained"}
		}
		choice := response.Choices[0]
		if choice.Message.Role != "" && choice.Message.Role != "assistant" {
			return probeTurn{state: "unknown", reason: "non-assistant Chat response; retained"}
		}
		stop = choice.FinishReason
		if len(choice.Message.Content) > 0 && string(choice.Message.Content) != "null" {
			if json.Unmarshal(choice.Message.Content, &text) != nil {
				var blocks []struct{ Type, Text string }
				if json.Unmarshal(choice.Message.Content, &blocks) != nil {
					return probeTurn{state: "unknown", reason: "unrecognized Chat content; retained"}
				}
				for _, block := range blocks {
					if block.Type == "thinking" || block.Type == "reasoning" || block.Type == "redacted_thinking" {
						continue
					}
					if block.Type != "text" {
						return probeTurn{state: "unknown", reason: "unsupported Chat content block; retained"}
					}
					text += block.Text
				}
			}
		}
		for _, c := range choice.Message.ToolCalls {
			recordCall(c.ID)
			var encoded string
			if c.Type != "function" || json.Unmarshal(c.Function.Arguments, &encoded) != nil {
				malformedCall = true
			}
			if p.tool != "" && (c.Function.Name == "glob" || c.Function.Name == "read") {
				_, _, err := p.prepareTool(c.Function.Name, []byte(encoded))
				malformedCall = malformedCall || err != nil || strings.TrimSpace(c.ID) == ""
				continue
			}
			toolCount++
			if toolCount == 1 {
				toolName, toolID, args = c.Function.Name, c.ID, []byte(encoded)
			}
		}
	}
	if stop != "stop" && stop != "tool_calls" && stop != "end_turn" && stop != "stop_sequence" && stop != "tool_use" {
		return probeTurn{state: "unknown", reason: "response truncated, filtered or incomplete; retained"}
	}
	if malformedCall {
		return probeTurn{state: "invalid", reason: "malformed structured function call"}
	}
	if (p.tool == "" || len(seenCalls) == 0) && cannedGatewayResponse([]byte(text)) {
		return probeTurn{state: "invalid", reason: "canned gateway response without generation"}
	}
	// Some providers stream their reasoning inline as <think>...</think>.
	answer := stripThinking(text)
	if p.tool == "" {
		if toolCount == 0 && echoMatches(answer, p.reply) {
			return probeTurn{state: "valid", reason: "unique response challenge matched"}
		}
		if answer == "" && toolCount == 0 {
			return probeTurn{state: "unknown", reason: "no generated response content; retained"}
		}
		return probeTurn{state: "invalid", reason: "response did not match the unique challenge"}
	}
	if toolCount == 0 && answer == "" {
		return probeTurn{state: "unknown", reason: "no generated content or tool call; retained"}
	}
	if toolCount == 0 && p.mockCall(answer) {
		return probeTurn{state: "invalid", reason: "printed a mock " + p.tool + " call or result as text instead of a structured call", mock: true}
	}
	if toolCount != 1 || toolName != p.tool || strings.TrimSpace(toolID) == "" {
		return probeTurn{state: "invalid", reason: "expected one real " + p.tool + " tool call, not a text claim or mock call"}
	}
	if p.tool == "complete_task" {
		// A JSON number or "376.0" is still a correct structured result; the
		// test is about real tool calling, not string formatting.
		values, err := probeArgumentValues(args, true)
		if err != nil {
			return probeTurn{state: "invalid", reason: "tool arguments must be a single object with unique string or number fields"}
		}
		if len(values) != 2 || strings.TrimSpace(values["taskId"]) != p.reply || !sameDecimal(values["result"], p.taskResult) {
			return probeTurn{state: "invalid", reason: "tool call did not match the randomized task ID and calculated result"}
		}
		return probeTurn{state: "valid", reason: "structured tool call and randomized task result validated"}
	}
	values, err := probeArguments(args)
	if err != nil {
		return probeTurn{state: "invalid", reason: "tool arguments must be a single object with unique string fields"}
	}
	if p.tool == "write" {
		if len(values) != 2 || values["filePath"] != p.filePath || !sameFileContent(values["content"], p.content) {
			return probeTurn{state: "invalid", reason: "write call did not match the randomized file path and complete content"}
		}
	} else if len(values) != 1 || strings.TrimSpace(strings.ReplaceAll(values["patchText"], "\r\n", "\n")) != p.patch {
		return probeTurn{state: "invalid", reason: "apply_patch call did not contain exactly the requested add-file patch"}
	}
	// Never execute a returned path or patch. Only the exact validated payload
	// is written under a fresh host-owned directory, with no shell or formatter.
	dir, err := os.MkdirTemp("", "aisense-file-probe-")
	if err != nil {
		return probeTurn{state: "unknown", reason: "temporary file sandbox unavailable; retained"}
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, path.Base(p.filePath))
	if err := os.WriteFile(file, []byte(p.content), 0600); err != nil {
		return probeTurn{state: "unknown", reason: "temporary file creation failed; retained"}
	}
	written, err := os.ReadFile(file)
	if err != nil || string(written) != p.content {
		return probeTurn{state: "unknown", reason: "temporary file read-back verification failed; retained"}
	}
	if err := os.RemoveAll(dir); err != nil {
		return probeTurn{state: "unknown", reason: "temporary file cleanup failed; retained"}
	}
	return probeTurn{state: "valid", reason: "OpenCode " + p.tool + " call created a temporary file with the exact requested content; verified and removed"}
}

// sameFileContent compares written file data. The final newline and CRLF line
// endings are not significant: models routinely end a JSON string without the
// trailing newline, and editors normalize both. Every other byte must match.
func sameFileContent(got, want string) bool {
	normalize := func(s string) string { return strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n") }
	return got == want || normalize(got) == normalize(want)
}

// echoMatches accepts the challenge with harmless wrapping a model may add:
// quotes, backticks, emphasis or a final period. Prose still fails.
func echoMatches(answer, reply string) bool {
	answer = strings.TrimSpace(answer)
	if answer == reply {
		return true
	}
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.Trim(answer, "`\"'*_ \t\r\n"), "."))
	return strings.Trim(trimmed, "`\"'*_ \t\r\n") == reply
}

// sameDecimal compares a submitted result with the expected integer sum.
func sameDecimal(got, want string) bool {
	got = strings.TrimSpace(got)
	if got == want {
		return true
	}
	if got == "" || strings.ContainsAny(got, "xXpP_") {
		return false
	}
	g, err := strconv.ParseFloat(got, 64)
	w, werr := strconv.ParseFloat(want, 64)
	return err == nil && werr == nil && g == w
}

// mockCall reports the requested call or result printed as text: call
// markup, or the probe's unique payload next to call-like syntax. A plain
// plan such as "I will submit the result next" is not a mock call.
func (p modelTestProbe) mockCall(answer string) bool {
	lower := strings.ToLower(answer)
	for _, marker := range []string{"<function_calls>", "<invoke", "<tool_call>", "<|tool_call", "[tool_call", "<tool_use>", "call:" + p.tool} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	payload := p.reply
	if p.filePath != "" {
		payload = p.filePath
	}
	if payload == "" || !strings.Contains(answer, payload) {
		return false
	}
	if strings.Contains(lower, p.tool+"(") || strings.Contains(answer, "*** Begin Patch") {
		return true
	}
	if !strings.Contains(answer, "{") {
		return false
	}
	for _, field := range []string{"taskid", `"result"`, "filepath", "patchtext", `"content"`} {
		if strings.Contains(lower, field) {
			return true
		}
	}
	return false
}

func (p modelTestProbe) prepareTool(name string, arguments []byte) (string, bool, error) {
	values, err := probeArguments(arguments)
	if err != nil {
		return "", false, err
	}
	requestedPath := values["filePath"]
	if name == "glob" {
		if values["pattern"] == "" || len(values) > 2 {
			return "", false, errors.New("invalid glob arguments")
		}
		for key := range values {
			if key != "pattern" && key != "path" {
				return "", false, errors.New("unexpected glob field")
			}
		}
		requestedPath = values["path"]
		if requestedPath == "" {
			requestedPath = "/probe-workspace"
		}
	} else if name != "read" || requestedPath == "" || len(values) != 1 {
		return "", false, errors.New("invalid read arguments")
	}
	clean := path.Clean(requestedPath)
	if clean != "/probe-workspace" && !strings.HasPrefix(clean, "/probe-workspace/") {
		return "Path is outside the isolated virtual workspace.", true, nil
	}
	if name == "glob" {
		return "[]", false, nil
	}
	if clean == "/probe-workspace" {
		return "Directory /probe-workspace is empty. The requested file does not exist yet.", false, nil
	}
	return "File does not exist in the virtual workspace.", true, nil
}

// Struct unmarshalling accepts duplicate keys, case variants and null strings.
// Tool arguments need the actual schema, not those permissive conversions.
func probeArguments(body []byte) (map[string]string, error) {
	return probeArgumentValues(body, false)
}

// probeArgumentValues decodes one flat argument object. numbers allows JSON
// numbers, kept as their literal text, for the generic calculation task.
func probeArgumentValues(body []byte, numbers bool) (map[string]string, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errors.New("expected object")
	}
	values := map[string]string{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("expected field name")
		}
		if _, exists := values[key]; exists {
			return nil, errors.New("duplicate field")
		}
		var value any
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		switch v := value.(type) {
		case string:
			values[key] = v
		case json.Number:
			if !numbers {
				return nil, errors.New("expected string field")
			}
			values[key] = v.String()
		default:
			return nil, errors.New("expected string field")
		}
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	var trailing any
	if d.Decode(&trailing) != io.EOF {
		return nil, errors.New("trailing arguments")
	}
	return values, nil
}

func testRequestLimited(status int, body []byte) bool {
	if status == 402 || status == 429 {
		return true
	}
	if status < 400 && !upstreamerror.HasErrorEnvelopeWithLimit(body, 1<<20) {
		return false
	}
	// Quota evidence must cover the same bounded body as model invalidity.
	text := upstreamerror.ErrorTextWithLimit(body, 1<<20)
	return upstreamerror.QuotaEvidence(status, text) || upstreamerror.RateLimitEvidence(status, text)
}
