// Command xalgo answers questions about X's open-source For You feed
// algorithm (github.com/xai-org/x-algorithm) from a local, pinned clone of
// its source code, citing path:line for every claim.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

const usage = `xalgo answers questions about X's For You feed algorithm from its source code.

Usage:
  xalgo sync [-n]                      clone or fetch x-algorithm and pin its newest commit
  xalgo status                         show the data folder and the pinned commit
  xalgo search [-k N] [-text] TERMS    show the code that matches TERMS (no model call)
  xalgo ask [-k N] [-n] QUESTION       answer QUESTION from the code, citing path:line
  xalgo why [-k N] [-n] DESCRIPTION    map what happened to a post to weights, scorers and filters
  xalgo changes [-n] [-notable] [FROM] [TO]
                                       explain what changed between two commits
                                       (default: the previous pin to the current pin)
  xalgo help                           show this text

Every command takes -o json (errors too). -n shows what would be sent to the
model and calls none.

Environment:
  XALGO_PROVIDER   openai (any OpenAI-compatible endpoint) or anthropic
  XALGO_MODEL      model name
  XALGO_API_KEY    API key (optional for a local OpenAI-compatible server)
  XALGO_BASE_URL   endpoint base URL (defaults: https://api.openai.com/v1,
                   https://api.anthropic.com)
  XALGO_HOME       data folder (default: $XDG_DATA_HOME/xalgo or ~/.local/share/xalgo)
  XALGO_REPO_URL   repository to sync (default: ` + defaultRepoURL + `)
`

// cliError is an error with a stable code and a hint for the next step.
type cliError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	exit    int
}

func (e *cliError) Error() string { return e.Message }

func errorf(code, hint, format string, a ...any) *cliError {
	return &cliError{Code: code, Message: fmt.Sprintf(format, a...), Hint: hint, exit: exitError}
}

func usageErr(format string, a ...any) *cliError {
	return &cliError{Code: "usage", Message: fmt.Sprintf(format, a...), Hint: "xalgo help", exit: exitUsage}
}

// output carries the chosen format and the writers.
type output struct {
	json   bool
	stdout io.Writer
	stderr io.Writer
}

// emit prints v as JSON, or calls text to print it for people.
func (o *output) emit(v any, text func(w io.Writer)) {
	if o.json {
		enc := json.NewEncoder(o.stdout)
		enc.SetIndent("", "  ")
		enc.Encode(v)
		return
	}
	text(o.stdout)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	out := &output{json: wantsJSON(args), stdout: stdout, stderr: stderr}
	err := dispatch(args, out)
	if err == nil {
		return exitOK
	}
	var ce *cliError
	if !errors.As(err, &ce) {
		ce = &cliError{Code: "error", Message: err.Error(), exit: exitError}
	}
	if out.json {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(map[string]any{"error": ce})
	} else {
		fmt.Fprintln(stderr, "xalgo:", ce.Message)
		if ce.Hint != "" {
			fmt.Fprintln(stderr, "hint:", ce.Hint)
		}
	}
	return ce.exit
}

// wantsJSON looks for -o json before flags are parsed, so that a usage
// error is reported in JSON too.
func wantsJSON(args []string) bool {
	for i, a := range args {
		switch {
		case a == "-o=json" || a == "--o=json":
			return true
		case (a == "-o" || a == "--o") && i+1 < len(args) && args[i+1] == "json":
			return true
		}
	}
	return false
}

func dispatch(args []string, out *output) error {
	if len(args) == 0 {
		fmt.Fprint(out.stderr, usage)
		return usageErr("no command given")
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "sync":
		return cmdSync(rest, out)
	case "status":
		return cmdStatus(rest, out)
	case "search":
		return cmdSearch(rest, out)
	case "ask":
		return cmdAsk(rest, out, askMode)
	case "why":
		return cmdAsk(rest, out, whyMode)
	case "changes":
		return cmdChanges(rest, out)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(out.stdout, usage)
		return nil
	}
	return usageErr("unknown command %q", cmd)
}

// newFlags returns a flag set with the common -o flag.
func newFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("o", "text", "output format: text or json")
	return fs, format
}

// parse parses flags that may come before or after positional arguments
// and returns the positional ones.
func parse(fs *flag.FlagSet, format *string, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageErr("%s: %v", fs.Name(), err)
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		if args[0] == "--" {
			pos = append(pos, args[1:]...)
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	if *format != "text" && *format != "json" {
		return nil, usageErr("-o must be text or json, not %q", *format)
	}
	return pos, nil
}

// joinArgs joins positional arguments into one query.
func joinArgs(pos []string) string {
	return strings.TrimSpace(strings.Join(pos, " "))
}
