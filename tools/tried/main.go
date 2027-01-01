// tried écrit la liste des versions essayées (versions.yaml) telle qu'elle est signée et publiée en ligne
// (.github/workflows/services.yml).
//
//	go run ./tools/tried > services.json
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/bootstrap"
)

func main() {
	if err := json.NewEncoder(os.Stdout).Encode(bootstrap.BuiltinTried()); err != nil {
		fmt.Fprintln(os.Stderr, "tried:", err)
		os.Exit(1)
	}
}
