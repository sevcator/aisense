package modelalias

import (
	"fmt"
	"reflect"
	"testing"
)

func TestCatalogMembershipValidationPreservesAliasOwnership(t *testing.T) {
	models, aliases := Normalize([]string{"friendly", "vendor/backend"}, map[string][]string{"friendly": {"vendor/backend"}})
	if !reflect.DeepEqual(models, []string{"friendly"}) || !reflect.DeepEqual(aliases["friendly"], []string{"vendor/backend"}) {
		t.Fatalf("raw alias was exposed as a separate model: %v %v", models, aliases)
	}
	models, aliases = Normalize([]string{"keep"}, map[string][]string{"orphan": {"vendor/backend"}})
	if !reflect.DeepEqual(models, []string{"keep"}) || len(aliases) != 0 {
		t.Fatalf("an alias outside the selected catalog survived: %v %v", models, aliases)
	}
	wantModels := []string{"alpha", "beta"}
	wantAliases := map[string][]string{"alpha": {"beta"}, "beta": {"vendor/beta"}}
	models, aliases = Normalize(wantModels, wantAliases)
	if !reflect.DeepEqual(models, wantModels) || !reflect.DeepEqual(aliases, wantAliases) {
		t.Fatal("existing explicitly owned routes changed")
	}
}

func BenchmarkLargeCatalogCandidates(b *testing.B) {
	models := make([]string, 2000)
	aliases := make(map[string][]string, len(models))
	for i := range models {
		models[i] = fmt.Sprintf("catalog-model-%04d", i)
		aliases[models[i]] = []string{"vendor/" + models[i], models[i]}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := Candidates(models, aliases, models[len(models)-1], false); len(got) == 0 {
			b.Fatal("catalog model was lost")
		}
	}
}
