// Command dbox is a decision-model-first coding assistant that works inside
// a WebAssembly Linux sandbox. See README.md.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
)

type command struct {
	summary string
	run     func(ctx context.Context, args []string) error
}

var commands = map[string]command{}

func register(name, summary string, run func(ctx context.Context, args []string) error) {
	commands[name] = command{summary, run}
}

func usage() {
	fmt.Fprintln(os.Stderr, "dbox - a decision-model-first coding assistant in a WASM sandbox\n\nusage:\n  dbox [chat flags] [DIR]     interactive session with DIR mounted (default: chat)\n  dbox <command> [flags]\n\ncommands:")
	var names []string
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(os.Stderr, "  %-10s %s\n", n, commands[n].summary)
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	args := os.Args[1:]
	name := "chat"
	if len(args) > 0 {
		if _, ok := commands[args[0]]; ok {
			name, args = args[0], args[1:]
		} else if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
			usage()
			return
		}
	}
	c, ok := commands[name]
	if !ok {
		usage()
		os.Exit(2)
	}
	if err := c.run(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, "dbox:", strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
}
