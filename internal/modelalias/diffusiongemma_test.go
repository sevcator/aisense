package modelalias

import "testing"

func TestDiffusionGemmaIsSelectableChatWithoutAdmittingImageDiffusion(t *testing.T) {
	if !SelectableModel("google/diffusiongemma-26b-a4b-it") {
		t.Fatal("working chat family was excluded by an image keyword")
	}
	for _, model := range []string{"stable-diffusion-xl", "flux-diffusion", "embeddinggemma-300m"} {
		if SelectableModel(model) {
			t.Fatalf("non-chat model admitted: %s", model)
		}
	}
}
