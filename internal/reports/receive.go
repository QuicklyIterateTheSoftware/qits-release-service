package reports

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// ErrTooLarge is an upload past MaxReport, compressed or not, past MaxTests
// or past maxOther.
var ErrTooLarge = fmt.Errorf("the report is larger than %d MiB, holds more than %d tests or more than %d MiB beside them",
	MaxReport>>20, MaxTests, maxOther>>20)

// atMost reads at most left bytes; one more is ErrTooLarge.
type atMost struct {
	r    io.Reader
	left int
}

func (a *atMost) Read(p []byte) (int, error) {
	n, err := a.r.Read(p[:min(len(p), a.left+1)])
	if a.left -= n; a.left < 0 {
		return 0, ErrTooLarge
	}
	return n, err
}

// Read reads an uploaded report, a test at a time, and ends at the first
// limit. The step that sent it runs beside the repository's code, so nothing
// it says is trusted: an unknown member is refused, and every text is
// redacted and cut here again.
func Read(body io.Reader, compressed bool) (apigen.StepReport, error) {
	r := apigen.StepReport{Tests: []apigen.StepReportTest{}, Warnings: 0}
	body = &atMost{r: body, left: MaxReport}
	if compressed {
		z, err := gzip.NewReader(body)
		if err != nil {
			return r, err
		}
		body = &atMost{r: z, left: MaxReport}
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	seen := map[string]bool{}
	err := members(dec, func(key string) error {
		if seen[key] {
			return fmt.Errorf("it holds %q twice", key)
		}
		seen[key] = true
		switch key {
		case "tests":
			return readTests(dec, &r)
		case "coverage":
			return readOther(dec, &r.Coverage)
		case "contracts":
			return readOther(dec, &r.Contracts)
		case "goldenMasterCoverage":
			return readOther(dec, &r.GoldenMasterCoverage)
		case "sizes":
			return readOther(dec, &r.Sizes)
		case "warnings":
			return dec.Decode(&r.Warnings)
		}
		return fmt.Errorf("it holds an unknown member %q", clip(key))
	})
	if err != nil {
		return r, err
	}
	if !seen["tests"] || !seen["warnings"] {
		return r, errors.New("it holds no tests or no warnings")
	}
	if _, err := dec.Token(); err != io.EOF {
		return r, errors.Join(errors.New("it holds more after its object"), err)
	}
	if c := r.Coverage; c != nil {
		for _, f := range c.Files {
			if f.Covered < 0 || f.Lines < f.Covered || f.Lines > maxLines {
				return r, fmt.Errorf("%s has %d of %d lines covered", clip(f.Path), f.Covered, f.Lines)
			}
		}
	}
	if err := sanitizeSizes(r.Sizes); err != nil {
		return r, err
	}
	return r, nil
}

// readOther reads a member of at most maxOther bytes: a list of many small
// values takes far more memory than its text.
func readOther(dec *json.Decoder, into any) error {
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if len(raw) > maxOther {
		return ErrTooLarge
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	return strict.Decode(into)
}

func readTests(dec *json.Decoder, r *apigen.StepReport) error {
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return errors.Join(errors.New("tests is no list"), err)
	}
	for dec.More() {
		if len(r.Tests) == MaxTests {
			return ErrTooLarge
		}
		var t apigen.StepReportTest
		if err := dec.Decode(&t); err != nil {
			return err
		}
		if t.Status.IsZero() || t.DurationMs < 0 || t.DurationMs > maxDuration {
			return fmt.Errorf("the test %q has no status, or a duration out of range", clip(t.Name))
		}
		t.Suite, t.Name, t.File = label(t.Suite), label(t.Name), label(t.File)
		t.Message, t.Stack, t.Output = cut(t.Message, maxText), cut(t.Stack, maxText), cut(t.Output, maxOutput)
		r.Tests = append(r.Tests, t)
	}
	_, err := dec.Token()
	return err
}
