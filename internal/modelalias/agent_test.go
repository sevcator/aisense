package modelalias

import "testing"

func TestAgentEligibilityKeepsAgentProfiles(t *testing.T) {
	for _, model := range []string{
		"gpt-4.1", "gpt-5-mini", "gpt-6-astra", "o3", "o4-mini",
		"claude-3.7-sonnet", "claude-sonnet-4.6", "claude-opus-4", "claude-haiku-4.5",
		"gemini-2.5-flash", "gemini-3.8-pro", "deepseek-v3.2", "deepseek-v4-flash",
		"glm-4.5-air", "glm-5.3-flash", "glm-4.5v", "glm-4.6v", "glm-5v-turbo", "mimo-v2-flash", "mimo-v2.5-pro",
		"coding-MiMo-v2.6-flash", "free-batch-mimo-v2-flash", "MiniMax-M2.1-highspeed",
		"kimi-k2-thinking", "moonshot/kimi-k3", "Qwen3-Coder-30B-A3B-Instruct",
		"qwen3-coder-480b-a35b-instruct", "qwen3-coder-next", "step-3.5-flash",
		"mistralai/devstral-small-2-24b", "devstral-2", "grok-4", "grok-code-fast-1",
		"ag/openai/GPT-5.6-sol-high", "zai/glm-4.10", "mimo-v2.10-flash",
	} {
		if eligible, reason := AgentEligibility(model); !eligible {
			t.Errorf("agent profile %q was excluded: %s", model, reason)
		}
	}
}

func TestAgentEligibilityRejectsWeakLegacyAndUnverifiedModels(t *testing.T) {
	for _, model := range []string{
		"mistral-nemo", "mistralai/Mistral-Nemo-Instruct-2407", "mistral-nemo-thinking",
		"gpt-oss-20b", "openai/gpt-oss-120b:batch", "gptoss120b",
		"gpt-3.5-turbo", "gpt-4", "gpt-4o", "gpt-5-nano", "o1",
		"claude-3.5-sonnet", "claude-3-opus", "claude-haiku-3.5", "claude-1.3-100k",
		"gemini-1.5-pro", "gemini-2.0-flash", "gemini-2.5-flash-lite",
		"glm-4", "glm-4.32b", "glm-4.5-distill", "glm-4.5-base",
		"mimo-v1", "minimax-m1", "kimi-k1", "deepseek-v3.1", "deepseek-r1-distill-qwen-32b",
		"qwen2.5-coder-32b", "qwen3-coder-7b-instruct", "qwen3-coder-14b", "qwen3-8b",
		"llama-3.1-8b-instruct", "llama-3.3-70b-instruct", "code-llama-70b", "gemma-3-27b",
		"step-2", "grok-3", "expensive-unknown-pro", "auto-claude", "agnes-3.0-flash",
		"gpt-5-image", "nvidia/llama-3.1-nemotron-safety-guard-8b-v3", "auto-best", "*", "",
	} {
		if eligible, reason := AgentEligibility(model); eligible {
			t.Errorf("unapproved model %q was admitted: %s", model, reason)
		}
	}
}
