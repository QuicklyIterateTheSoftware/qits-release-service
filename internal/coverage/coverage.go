// Package coverage is the golden-master coverage report (qits-1940): which
// operations of the fold's docs/openapi.yml no golden master records. It is
// `qits contracts coverage` moved here (qits-4716), with the same report
// file, the same lines and the same exit codes.
//
// It runs as the build's `check golden-master coverage` step: this
// service's binary in the tools image, with no token. The step's script
// (dsl.coverageStep) reads the exit code and only reports it.
//
// The files it reads are written by the repository's code: their size is
// bounded, and no link leads out of the worktree (internal/tool).
package coverage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"unicode"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Command is the binary's command that writes the report.
const Command = "check-golden-master-coverage"

// EnvGoldenMasters names the directory of the golden masters release.yml
// declares; empty when it declares none.
const EnvGoldenMasters = "QITS_COVERAGE_GOLDEN_MASTERS"

const (
	// OpenAPIPath is the document it reads, and ReportPath the file it
	// writes, which internal/reports collects.
	OpenAPIPath = "docs/openapi.yml"
	ReportPath  = ".qits-reports/uncovered-operations.tsv"
)

// The exit codes; 2 is a wrong environment.
const (
	exitCovered   = 0
	exitFailed    = 1
	exitUncovered = 3
)

// The largest files it reads. On 2026-12-22 the largest real ones were 0.4 MB.
const (
	maxOpenAPI = 4 << 20
	maxIndex   = 16 << 20
	// maxMatches is how often it compares an operation with a call, so the
	// step ends well before its time limit. The largest real one was below
	// a million.
	maxMatches = 50_000_000
)

// indexVersion is the formatVersion of the golden-master index it reads.
const indexVersion = 1

// Main compares the worktree QITS_WORKTREE names. It answers 0 when every
// operation has a golden master, 3 when one has none, 1 when an input is
// missing or cannot be read (then there is no report file: an empty one
// would read as full coverage), and 2 when the environment is wrong.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	masters := getenv(EnvGoldenMasters)
	// A report of an earlier run never stands for this one.
	if err := root.Remove(ReportPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stderr, "qits-release: could not remove the old report:", err)
		return exitFailed
	}
	total, uncovered, err := compare(root, masters)
	if err == nil {
		err = write(root, uncovered)
	}
	if err != nil {
		fmt.Fprintln(stderr, "qits-release:", err)
		return exitFailed
	}
	for _, o := range uncovered {
		line := "uncovered: " + plain(o.name())
		if o.id != "" {
			line += " (" + o.method + " " + plain(o.path) + ")"
		}
		fmt.Fprintln(stdout, line)
	}
	if len(uncovered) == 0 {
		fmt.Fprintf(stdout, "golden-master coverage: all %d operations covered\n", total)
		return exitCovered
	}
	none := ""
	if masters == "" {
		none = " (no golden masters declared)"
	}
	fmt.Fprintf(stdout, "golden-master coverage: %d/%d operations covered%s\n", total-len(uncovered), total, none)
	return exitUncovered
}

// compare answers how many operations the document has, and those without
// a golden master in document order.
func compare(root *os.Root, masters string) (total int, uncovered []operation, err error) {
	raw, err := tool.ReadFile(root, OpenAPIPath, maxOpenAPI)
	if err == nil && raw == nil {
		return 0, nil, fmt.Errorf("no exported OpenAPI at %s", OpenAPIPath)
	}
	var doc document
	if err == nil {
		doc, err = readDocument(raw)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("could not read the OpenAPI document %s: %w", OpenAPIPath, err)
	}
	var calls []call
	if masters != "" {
		index := path.Join(masters, "index.json")
		raw, err := tool.ReadFile(root, index, maxIndex)
		if err == nil && raw == nil {
			return 0, nil, fmt.Errorf("no golden-master index at %s", index)
		}
		if err == nil {
			calls, err = readIndex(raw)
		}
		if err != nil {
			return 0, nil, fmt.Errorf("could not read the golden-master index %s: %w", index, err)
		}
	}
	if len(doc.operations)*len(doc.servers)*len(calls) > maxMatches {
		return 0, nil, fmt.Errorf("%d operations under %d servers and %d recorded calls are more than this check compares",
			len(doc.operations), len(doc.servers), len(calls))
	}
	return len(doc.operations), doc.uncovered(calls), nil
}

// readIndex reads every call the index records. A member that is no string
// is as if it was not there.
func readIndex(raw []byte) ([]call, error) {
	var index struct {
		FormatVersion any `json:"formatVersion"`
		Provider      any `json:"provider"`
		States        []struct {
			Operations []struct {
				OperationID any `json:"operationId"`
				Method      any `json:"method"`
				Path        any `json:"path"`
			} `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, err
	}
	if index.FormatVersion != float64(indexVersion) {
		return nil, fmt.Errorf("golden-master index formatVersion %s, only %d is read", shown(index.FormatVersion), indexVersion)
	}
	if strings.TrimSpace(text(index.Provider)) == "" {
		return nil, errors.New("not a golden-master index: no provider")
	}
	var calls []call
	for _, s := range index.States {
		for _, o := range s.Operations {
			calls = append(calls, call{id: text(o.OperationID), method: text(o.Method), path: text(o.Path)})
		}
	}
	return calls, nil
}

// write writes the report, one "<name>\t<METHOD>\t<path>" line per
// operation. The file is always a new one, so no link is written through.
func write(root *os.Root, uncovered []operation) error {
	var b strings.Builder
	for _, o := range uncovered {
		b.WriteString(plain(o.name()) + "\t" + o.method + "\t" + plain(o.path) + "\n")
	}
	err := root.MkdirAll(path.Dir(ReportPath), 0o755)
	if err == nil {
		var f *os.File
		if f, err = root.OpenFile(ReportPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err == nil {
			_, err = f.WriteString(b.String())
			if err = errors.Join(err, f.Close()); err != nil {
				_ = root.Remove(ReportPath)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("could not write %s: %w", ReportPath, err)
	}
	return nil
}

// plain is s with a space for each control character, so a name adds no
// line and no column.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func shown(v any) string {
	if v == nil {
		return "missing"
	}
	return plain(fmt.Sprint(v))
}
