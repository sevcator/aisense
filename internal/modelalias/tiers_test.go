package modelalias

import (
	"reflect"
	"testing"
)

func TestTierNames(t *testing.T) {
	for _, name := range []string{"auto-best", "AUTO-BEST", "Auto-Cheap", "free", "FREE", "ag/auto-best", " provider/auto-best", "provider/free"} {
		if tier, ok := TierName(name); !ok || (tier != TierBest && tier != TierCheap && tier != TierFree) {
			t.Fatalf("TierName(%q) = %q, %v", name, tier, ok)
		}
	}
	for _, name := range []string{"", "*", "best", "shit", "bestx", "gpt-best", "auto", "free-model"} {
		if _, ok := TierName(name); ok {
			t.Fatalf("TierName(%q) must not be a tier", name)
		}
		if IsTierName(name) {
			t.Fatalf("IsTierName(%q) = true", name)
		}
	}
}

func TestIsFreeModelName(t *testing.T) {
	for _, name := range []string{"deepseek/deepseek-r1:free", "qwen-3-free", "free-gpt-4o-mini", "llama-3.3-70b_free", "gemini-2.5-flash (free)"} {
		if !IsFreeModelName(name) {
			t.Fatalf("IsFreeModelName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"free", "FREE", "free-model", "freechat", "claude-opus-4.6", "gpt-5.6"} {
		if IsFreeModelName(name) {
			t.Fatalf("IsFreeModelName(%q) = true, want false", name)
		}
	}
}

func TestIsJunkName(t *testing.T) {
	for _, name := range []string{"free-model", "free-tier", "unknown", "placeholder", "test", "demo", "sandbox", "step-router-v1", "router", "routerv2", "ag/router-v1"} {
		if !IsJunkName(name) {
			t.Fatalf("IsJunkName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"model", "chat", "assistant", "gpt-4-free", "glm-5.3-flash", "ornit-assistant", "gpt-test", "testmodel", "main-model", "freechat"} {
		if IsJunkName(name) {
			t.Fatalf("IsJunkName(%q) = true, want false", name)
		}
	}
}

func TestIsChatModel(t *testing.T) {
	for _, name := range []string{"text-embedding-v4", "text-embedding-v3", "agnes-image-2.5-flash", "agnes-video-2.5", "stepaudio-2.5-chat", "whisper-large", "reranker-v2", "nvidia/llama-3.1-nemotron-safety-guard-8b-v3", "nvidia/llama-3.1-nemoguard-8b-content-safety", "meta/llama-guard-3-8b", "llama-prompt-guard-2-22m", "deepseek-ocr", "paddleocr-vl"} {
		if IsChatModel(name) {
			t.Fatalf("IsChatModel(%q) = true, want false", name)
		}
	}
	for _, name := range []string{"glm-5.3", "claude-opus-4.6", "minimax-m3", "kimi-k3"} {
		if !IsChatModel(name) {
			t.Fatalf("IsChatModel(%q) = false, want true", name)
		}
	}
}

func TestTierCandidatesHeuristicOrder(t *testing.T) {
	models := []string{
		"gpt-5.6", "claude-opus-4.6", "glm-5.3-flash", "minimax-m2.7-highspeed",
		"free", "text-embedding-v3", "MiniMax-M2.1-highspeed",
	}
	best := TierCandidates(models, TierBest)
	if len(best) == 0 || best[0] != "claude-opus-4.6" {
		t.Fatalf("auto-best[0] = %v, want claude-opus-4.6 first", best)
	}
	cheap := TierCandidates(models, TierCheap)
	if len(cheap) == 0 || cheap[0] != "minimax-m2.1-highspeed" {
		t.Fatalf("auto-cheap[0] = %v, want minimax-m2.1-highspeed first", cheap)
	}
	// Junk, non-chat and duplicate families never appear.
	for _, name := range append(append([]string(nil), best...), cheap...) {
		if !SelectableModel(name) {
			t.Fatalf("tier walk contains unselectable model %q", name)
		}
	}
	for _, walk := range [][]string{best, cheap} {
		for i, name := range walk {
			for _, later := range walk[i+1:] {
				if FamilyKey(name) == FamilyKey(later) {
					t.Fatalf("tier walk repeats family: %q and %q", name, later)
				}
			}
		}
	}
	if !reflect.DeepEqual(best, reverse(cheap)) && len(best) != len(cheap) {
		t.Fatalf("tier walks disagree in length: %v vs %v", best, cheap)
	}
}

func TestTierCandidatesCap(t *testing.T) {
	models := make([]string, 0, MaxTierCandidates+8)
	for i := 0; i < MaxTierCandidates+8; i++ {
		models = append(models, "model-"+string(rune('a'+i)))
	}
	walk := TierCandidates(models, TierBest)
	if len(walk) != MaxTierCandidates {
		t.Fatalf("tier walk length = %d, want %d", len(walk), MaxTierCandidates)
	}
	if got := RankTierCandidates(models, TierBest); len(got) != len(models) {
		t.Fatalf("runtime ranking lost fallback families: %v", got)
	}
}

func reverse(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[len(in)-1-i] = v
	}
	return out
}
