package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"aisense/internal/modelalias"
)

type upstream struct {
	Models []string `json:"models"`
}

type cfg struct {
	Upstreams []upstream `json:"upstreams"`
}

func main() {
	data, _ := os.ReadFile("config.json")
	var c cfg
	json.Unmarshal(data, &c)
	seen := map[string]bool{}
	var all []string
	for _, u := range c.Upstreams {
		for _, m := range u.Models {
			if !seen[m] {
				seen[m] = true
				all = append(all, m)
			}
		}
	}
	fmt.Println("Raw unique models:", len(all))

	current := modelalias.PresentationNames(all, modelalias.VariantOptions{
		Reasoning: true, Other: true, Fast: true, Date: true,
		Custom: []string{"openai"},
	})
	fmt.Println("Current config (reasoning+other+fast+date):", len(current))

	maximal := modelalias.PresentationNames(all, modelalias.VariantOptions{
		Reasoning: true, Other: true, Fast: true, Date: true, Codex: true,
		Custom: []string{"openai"},
	})
	fmt.Println("Maximal (+ codex):", len(maximal))

	sort.Strings(current)
	for _, m := range current {
		fmt.Println(" ", m)
	}
}
