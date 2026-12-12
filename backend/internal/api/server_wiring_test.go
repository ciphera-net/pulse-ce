package api

import (
	"os"
	"path/filepath"
)

// readServerWiring is the source of the server's wiring for the tests that pin where a route is mounted:
// cmd/server/main.go, then cmd/server/cloud.go, which holds what only Cloud wires (Community Edition plan, Phase 1),
// Warden's /internal/admin surface included. main.go comes first, so an order check among its own lines still reads
// its order. It has os.ReadFile's signature so a test reads it the same way.
func readServerWiring() ([]byte, error) {
	var out []byte
	for _, f := range []string{"main.go", "cloud.go"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "cmd", "server", f))
		if err != nil {
			return nil, err
		}
		out = append(append(out, b...), '\n')
	}
	return out, nil
}
