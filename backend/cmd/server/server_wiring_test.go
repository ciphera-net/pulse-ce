package main

import "os"

// readServerWiring is the source of the server's wiring for the tests that pin what it says: main.go, then cloud.go,
// which holds what only Cloud wires (Community Edition plan, Phase 1), then paid.go, which holds the paid features'
// wiring (Cloud and the paid edition; plan §15). A line moved between them stays pinned, and main.go comes first, so
// an order check among main.go's own lines still reads main.go's order. It has os.ReadFile's signature so a test
// reads it the same way.
func readServerWiring() ([]byte, error) {
	var out []byte
	for _, f := range []string{"main.go", "cloud.go", "paid.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		out = append(append(out, b...), '\n')
	}
	return out, nil
}
