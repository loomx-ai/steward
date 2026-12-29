package main

import (
	"context"
	"fmt"
	"os"

	"github.com/loomx-ai/steward/internal/cli"
)

var version = "dev"

func main() {
	ctx := context.Background()
	err := cli.Execute(ctx, version)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
