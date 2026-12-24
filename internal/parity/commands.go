package parity

import (
	"bytes"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/apigen"

	"qits.wohlben.eu/qits-integrations-golib/actions"
)

// The qits CLI makes most of its commands from the services' OpenAPI
// documents, and such a command has no pact. So the pacts alone do not say
// what the CLI makes: an operation with x-qits-action is made by it too, as is
// one that a hand-written command of its docs/commands.md calls. An operation
// with x-qits-no-action is none of the CLI's, for the reason given there.
//
// The service applies this to a report before it stores it (Cover). The
// step's own output compares pacts alone.

const (
	// CLI is the repository of the qits CLI.
	CLI = "qits-platform-access-monorepo"
	// SpecPath is a service's OpenAPI document.
	SpecPath = "docs/openapi.yml"
	// CommandsPath is the CLI's list of its commands and their operations.
	CommandsPath = "docs/commands.md"
)

// SpecOperation is one operation of a service's OpenAPI document.
type SpecOperation struct {
	Method, Path string
	// Command says that x-qits-action makes it a command of the CLI.
	Command bool
	// NoAction is the reason of x-qits-no-action, "" when there is none.
	NoAction string
}

// call names the operation as ReadHandWritten does.
func (o SpecOperation) call() string { return callOf(o.Method, o.Path) }

var pathParam = regexp.MustCompile(`\{[^}]*\}`)

// callOf is a method and path with the names of the path parameters left
// out, since the CLI's list names some of them differently.
func callOf(method, path string) string {
	path, _, _ = strings.Cut(path, "?")
	return method + " " + pathParam.ReplaceAllString(path, "{}")
}

// ReadSpec reads the operations of an OpenAPI document by operationId. An
// x-qits-action the CLI cannot build is no command: the CLI leaves it out.
func ReadSpec(raw []byte) (map[string]SpecOperation, error) {
	stated, err := actions.ReadActions(raw)
	if err != nil {
		return nil, err
	}
	commands := map[string]bool{}
	for _, a := range stated {
		if len(a.Problems) == 0 {
			commands[a.Method+" "+a.Path] = true
		}
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	out := map[string]SpecOperation{}
	for path, item := range doc.Paths {
		for verb, node := range item {
			var op struct {
				ID       string `yaml:"operationId"`
				NoAction any    `yaml:"x-qits-no-action"`
			}
			if node.Decode(&op) != nil || op.ID == "" {
				continue // no operation: parameters, a summary
			}
			method := strings.ToUpper(verb)
			out[op.ID] = SpecOperation{Method: method, Path: path, Command: commands[method+" "+path],
				NoAction: strings.TrimSpace(text(op.NoAction))}
		}
	}
	return out, nil
}

var listedCall = regexp.MustCompile("`(GET|PUT|POST|PATCH|DELETE|HEAD) (/[^`\\s]+)`")

// ReadHandWritten reads the calls of the hand-written commands from the CLI's
// docs/commands.md: the table rows with the verdict "hand-written", or
// "change", which stay hand-written until their service has the change.
func ReadHandWritten(list []byte) map[string]bool {
	out := map[string]bool{}
	for line := range bytes.Lines(list) {
		row := strings.TrimSpace(string(line))
		if !strings.HasPrefix(row, "| `") || !slices.ContainsFunc(strings.Split(row, "|"), func(cell string) bool {
			cell = strings.TrimSpace(cell)
			return cell == "hand-written" || strings.HasPrefix(cell, "change ")
		}) {
			continue
		}
		for _, call := range listedCall.FindAllStringSubmatch(row, -1) {
			out[callOf(call[1], call[2])] = true
		}
	}
	return out
}

// CLILacks are the providers of the entries the CLI lacks, sorted.
func (r Report) CLILacks() []string {
	var out []string
	for _, e := range r.Entries {
		if e.LackedBy == CLI {
			out = append(out, e.Provider)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Cover drops the entries the CLI lacks only by its pacts, and ignores those
// whose spec says the CLI has no command for them. specs are the services'
// operations by provider; an entry of a provider without one stays as it is.
func (r *Report) Cover(specs map[string]map[string]SpecOperation, handWritten map[string]bool) {
	kept := []Entry{}
	for _, e := range r.Entries {
		if op, ok := specs[e.Provider][e.OperationID]; ok && e.LackedBy == CLI {
			if op.Command || handWritten[op.call()] {
				continue
			}
			if op.NoAction != "" {
				e.Status, e.Reason = apigen.ParityStatusIgnored.String(), op.NoAction
			}
		}
		kept = append(kept, e)
	}
	r.Entries = kept
}
