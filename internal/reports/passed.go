package reports

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

// PassedPrefix starts each log line that carries a part of the names of the
// tests that passed: "<n>/<of> <base64>". Joined, the parts are the gzipped
// names, one per line: qits-landing-app's 3924 names would else be some
// 400 KB of log in every build.
const PassedPrefix = "qits-release-passed: "

const (
	// maxPassed is how many passed tests are named: five times what the
	// largest repository has.
	maxPassed = 20_000
	// passedPart is how much of the names one line carries.
	passedPart = 4000
	// maxPassedText bounds the names once unpacked.
	maxPassedText = maxPassed * 200
)

// PassedLines are the log lines that carry names; none for no names.
func PassedLines(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	var text strings.Builder
	for _, n := range names {
		n = strings.ReplaceAll(n, "\n", " ") + "\n"
		if text.Len()+len(n) > maxPassedText {
			break
		}
		text.WriteString(n)
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	_, _ = io.WriteString(z, text.String())
	_ = z.Close()
	all := base64.StdEncoding.EncodeToString(packed.Bytes())
	of := (len(all) + passedPart - 1) / passedPart
	var out []string
	for i := 0; i < of; i++ {
		out = append(out, fmt.Sprintf("%s%d/%d %s", PassedPrefix, i+1, of, all[i*passedPart:min(len(all), (i+1)*passedPart)]))
	}
	return out
}

// ParsePassed reads the names from a step's log; none when it has no such
// line. A part that is missing or changed is an error: gzip checks its sum.
func ParsePassed(log string) ([]string, error) {
	var all strings.Builder
	next, last := 1, 0
	for _, l := range strings.Split(log, "\n") {
		raw, found := strings.CutPrefix(strings.TrimSpace(l), PassedPrefix)
		if !found {
			continue
		}
		var n, of int
		var part string
		if _, err := fmt.Sscanf(raw, "%d/%d %s", &n, &of, &part); err != nil || n != next || last != 0 && of != last {
			return nil, errors.New("a part of the names is missing")
		}
		next, last = n+1, of
		all.WriteString(part)
	}
	if last == 0 {
		return nil, nil
	}
	if next != last+1 {
		return nil, errors.New("the last parts of the names are missing")
	}
	packed, err := base64.StdEncoding.DecodeString(all.String())
	if err != nil {
		return nil, err
	}
	z, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	text, err := io.ReadAll(io.LimitReader(z, maxPassedText+1))
	if err != nil {
		return nil, err
	}
	if len(text) > maxPassedText {
		return nil, errors.New("the names are longer than a build may print")
	}
	return strings.Split(strings.TrimSuffix(string(text), "\n"), "\n"), nil
}
