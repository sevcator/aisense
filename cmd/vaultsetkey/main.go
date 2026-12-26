package main

import (
	"encoding/json"
	"fmt"
	"os"

	"aisense/internal/vault"
)

func main() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: vaultsetkey <vault-file> <dir> <upstream-id> <new-key>")
		os.Exit(2)
	}
	vaultPath, dir, upstreamID, newKey := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	data, err := os.ReadFile(vaultPath)
	if err != nil { panic(err) }
	plain, err := vault.OpenInDir(dir, data)
	if err != nil { panic(err) }
	var store map[string]interface{}
	if err := json.Unmarshal(plain, &store); err != nil { panic(err) }
	versions, ok := store["versions"].(map[string]interface{})
	if !ok { panic("no versions") }
	for gen, v := range versions {
		vm, ok := v.(map[string]interface{})
		if !ok { continue }
		ups, ok := vm["upstreams"].(map[string]interface{})
		if !ok { continue }
		entry, ok := ups["id:"+upstreamID].(map[string]interface{})
		if !ok { continue }
		entry["api_keys"] = []string{newKey}
		fmt.Println("updated version", gen)
	}
	out, err := json.Marshal(store)
	if err != nil { panic(err) }
	sealed, err := vault.SealInDir(dir, out)
	if err != nil { panic(err) }
	if err := os.WriteFile(vaultPath, sealed, 0o600); err != nil { panic(err) }
	fmt.Println("vault rewritten")
}
