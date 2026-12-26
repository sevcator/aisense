package main

import (
	"fmt"
	"os"

	"aisense/internal/vault"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: vaultdump <vault-file> <config-dir>")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil { panic(err) }
	plain, err := vault.OpenInDir(os.Args[2], data)
	if err != nil { panic(err) }
	fmt.Println(string(plain))
}
