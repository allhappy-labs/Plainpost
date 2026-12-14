package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/acceptance"
)

func main() {
	destination := flag.String("output", "", "empty artifact output directory")
	fixtures := flag.String("fixtures", "", "account fixture directory")
	clock := flag.String("clock", "", "acceptance clock in RFC3339")
	flag.Parse()
	now, err := time.Parse(time.RFC3339, *clock)
	if err != nil || acceptance.GenerateArtifacts(*destination, *fixtures, now) != nil {
		_, _ = fmt.Fprintln(os.Stderr, "acceptance artifacts unavailable")
		os.Exit(1)
	}
}
