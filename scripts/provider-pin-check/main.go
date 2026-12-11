// Command provider-pin-check enforces the Terraform provider pin policy offline, or rebuilds
// the checksum table from the lock files with -refresh (online).
//
// Usage (from the repository root):
//
//	go run ./scripts/provider-pin-check [-root .] [-table tests/provider-checksums.json]
//	go run ./scripts/provider-pin-check -refresh [-timeout 60s]
//
// Exit status is 0 when the policy holds (or the table was refreshed), 1 on any violation or error and 2 on a
// command-line syntax error.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/caylent-solutions/terraform-terratest-framework/internal/providerpin"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("provider-pin-check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "repository root to scan")
	table := flags.String("table", "tests/provider-checksums.json", "checksum table, relative to -root unless absolute")
	refresh := flags.Bool("refresh", false, "rebuild the checksum table from the lock files (online)")
	timeout := flags.Duration("timeout", 60*time.Second, "per-request timeout for -refresh")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: unexpected arguments %v\n", flags.Args())
		return 1
	}
	if *timeout <= 0 {
		fmt.Fprintf(stderr, "ERROR: -timeout must be positive, got %s\n", *timeout)
		return 1
	}
	tablePath := *table
	if !filepath.IsAbs(tablePath) {
		tablePath = filepath.Join(*root, tablePath)
	}
	if *refresh {
		if err := providerpin.Refresh(*root, tablePath, providerpin.HTTPSFetcher(*timeout)); err != nil {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "refreshed %s\n", tablePath)
		return 0
	}
	violations, err := providerpin.Check(*root, tablePath)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
	for _, violation := range violations {
		fmt.Fprintf(stderr, "ERROR: %s\n", violation)
	}
	if len(violations) > 0 {
		return 1
	}
	return 0
}
