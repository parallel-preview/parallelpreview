// parallelpreview is the program behind compose.yaml, and the review twin on its own:
//
//	parallelpreview serve         the server
//	parallelpreview boxhost       runs boxes as containers, next to the server
//	parallelpreview twin <url>    only the review twin, on a page that is already running
//
// Each subcommand lives in its own file and registers itself in commands.
package main

import (
	"fmt"
	"os"
	"sort"
)

var version = "dev"

type command struct {
	summary string
	run     func(args []string) error
}

var commands = map[string]command{}

func register(name, summary string, run func(args []string) error) {
	commands[name] = command{summary: summary, run: run}
}

func usage() {
	fmt.Fprintf(os.Stderr, "ParallelPreview %s\n\nUsage: parallelpreview <command> [flags]\n\n", version)
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(os.Stderr, "  %-12s %s\n", n, commands[n].summary)
	}
	fmt.Fprintf(os.Stderr, "  %-12s %s\n", "version", "print the version")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	name := os.Args[1]
	switch name {
	case "version", "--version":
		fmt.Println(version)
		return
	case "help", "-h", "--help":
		usage()
		return
	}
	c, ok := commands[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "parallelpreview: unknown command %q\n\n", name)
		usage()
		os.Exit(2)
	}
	if err := c.run(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "parallelpreview %s: %v\n", name, err)
		os.Exit(1)
	}
}
