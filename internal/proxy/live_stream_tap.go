package proxy

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

const liveStreamMaxBytes = 256 * 1024

var (
	liveStreamMu       sync.Mutex
	liveStreamPathOnce sync.Once
	liveStreamPath     string
	liveStreamMode     string // "think", "reply", "tool"
)

func getLiveStreamPath() string {
	liveStreamPathOnce.Do(func() {
		liveStreamPath = strings.TrimSpace(os.Getenv("AISENSE_LIVE_STREAM_LOG"))
	})
	return liveStreamPath
}

// tapLiveStreamFrame appends streaming reasoning/thinking, response text, and
// tool call names from SSE frames to AISENSE_LIVE_STREAM_LOG when configured.
func tapLiveStreamFrame(frame []byte) {
	path := getLiveStreamPath()
	if path == "" || len(frame) == 0 {
		return
	}
	var out strings.Builder
	for _, line := range bytes.Split(frame, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[5:])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var obj struct {
			Choices []struct {
				Delta struct {
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					Content          string `json:"content"`
					ToolCalls        []struct {
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Delta struct {
				Thinking    string `json:"thinking"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if json.Unmarshal(payload, &obj) != nil {
			continue
		}
		var think, reply, toolName, toolArgs string
		if len(obj.Choices) > 0 {
			d := obj.Choices[0].Delta
			if d.ReasoningContent != "" {
				think = d.ReasoningContent
			} else if d.Reasoning != "" {
				think = d.Reasoning
			}
			reply = d.Content
			for _, tc := range d.ToolCalls {
				if tc.Function.Name != "" {
					toolName = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					toolArgs += tc.Function.Arguments
				}
			}
		} else {
			think = obj.Delta.Thinking
			reply = obj.Delta.Text
			toolArgs = obj.Delta.PartialJSON
		}
		if think != "" || reply != "" || toolName != "" || toolArgs != "" {
			liveStreamMu.Lock()
			if think != "" {
				if liveStreamMode != "think" {
					out.WriteString("\n\n--- [THINKING " + time.Now().UTC().Format("15:04:05") + "] ---\n")
					liveStreamMode = "think"
				}
				out.WriteString(think)
			}
			if reply != "" {
				if liveStreamMode != "reply" {
					out.WriteString("\n\n--- [RESPONSE " + time.Now().UTC().Format("15:04:05") + "] ---\n")
					liveStreamMode = "reply"
				}
				out.WriteString(reply)
			}
			if toolName != "" {
				out.WriteString("\n[TOOL] " + toolName + " ")
				liveStreamMode = "tool"
			}
			if toolArgs != "" {
				out.WriteString(toolArgs)
				liveStreamMode = "tool"
			}
			liveStreamMu.Unlock()
		}
	}
	if out.Len() == 0 {
		return
	}
	liveStreamMu.Lock()
	defer liveStreamMu.Unlock()
	if st, err := os.Stat(path); err == nil && st.Size() > liveStreamMaxBytes {
		if data, rerr := os.ReadFile(path); rerr == nil && len(data) > liveStreamMaxBytes/2 {
			_ = os.WriteFile(path, data[len(data)-liveStreamMaxBytes/2:], 0o644)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(out.String())
	_ = f.Close()
}
