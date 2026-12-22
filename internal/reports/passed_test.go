package reports_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/reports"
)

func TestThePassedNamesSurviveTheLog(t *testing.T) {
	var names []string
	for i := range 4000 {
		names = append(names, fmt.Sprintf("qits.x/internal/p%d.TestNumber%d/ünï_%x", i%40, i, i*7919*i))
	}
	lines := reports.PassedLines(names)
	log := "a line\n" + strings.Join(lines, "\n") + "\nanother\n"
	got, err := reports.ParsePassed(log)
	if err != nil || !slices.Equal(got, names) || len(lines) < 2 {
		t.Fatalf("%d names in %d lines: %v", len(got), len(lines), err)
	}
	if got, err := reports.ParsePassed("nothing"); err != nil || got != nil {
		t.Fatal(got, err)
	}
	for name, broken := range map[string][]string{
		"the first is lost": lines[1:],
		"the last is lost":  lines[:len(lines)-1],
		"one is changed":    append([]string{strings.Replace(lines[0], " H4sI", " H4sJ", 1)}, lines[1:]...),
	} {
		if _, err := reports.ParsePassed(strings.Join(broken, "\n")); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
