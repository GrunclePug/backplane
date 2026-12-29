package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/grunclepug/backplane/internal/mcp"
)

// runMCP is `backplane mcp`: it offers the API of a running Backplane as tools to the program that
// started it. It doesn't open the database, so it runs on any machine that reaches Backplane.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backplane mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	address := fs.String("url", os.Getenv("BACKPLANE_URL"), "address of the running Backplane, such as https://backplane.example (default: BACKPLANE_URL)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: BACKPLANE_TOKEN=<API token> backplane mcp [--url <address>]\n\nSpeaks the Model Context Protocol on standard input and output.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "backplane mcp: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *address == "" {
		_, _ = fmt.Fprintln(stderr, "backplane mcp: set BACKPLANE_URL to the address of Backplane")
		return 2
	}
	// The token has no flag: other users could read it in the list of processes.
	api, err := mcp.NewClient(*address, os.Getenv("BACKPLANE_TOKEN"))
	if err == nil {
		err = mcp.Serve(context.Background(), stdin, stdout, api, Version)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "backplane mcp: %v\n", err)
		return 1
	}
	return 0
}
