package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Every request of the publish step to qits-artifacts goes through send: one
// that got no answer or a 5xx is tried again (qits-5214), as an image push is
// (qits-5117). A 4xx is the store's word and ends it at once, 408 and 429
// too: qits-artifacts answers neither to a request of this step.
//
// A repeat is safe: the store never overwrites a version, and answers the
// same upload a second time, when the first one was stored and its answer was
// lost, by its kind:
//
//   - maven and go files, with their content hash: 201, as the first time.
//   - an npm dist-tag: 200, it is set again.
//   - an sbom: 200 with the digest it holds, which sbom compares.
//   - a daemon and an apk: 409; the caller compares the stored digest.
//   - docs: 409, which the callers take as published.
//   - an npm package: 403, for the same bytes too; uploadNpm then asks for
//     the content hash the store holds.
//
// The SBOM backfills and the images' SBOMs are sent once (once): they fail
// nothing, and the next release heals what is missing.

const (
	// stepLimit is the publish step's time limit, dsl's checkTimeout.
	stepLimit = 300 * time.Second
	// stepWork is how long after its start the step may wait for the store.
	// The rest is left to end with its own error (ExitStore), not killed at
	// its limit: client's timeout alone is as long as the limit.
	stepWork = stepLimit - 15*time.Second
	// leastTry is the time a repeat must have left: a connection that is not
	// answered fails after 30 s, and an upload needs some time beyond that.
	leastTry = time.Minute
)

// repeatPauses are the pauses between the tries of a request, an image
// push's. With 30 s for each unanswered connection the fifth try begins 195 s
// after the first, within what stepWork and leastTry allow.
var repeatPauses = []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second}

// pause waits d, or until ctx ends; a test sets its own.
var pause = func(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// answer is what the store answered: at most 1 MiB of the body.
type answer struct {
	status int
	header http.Header
	body   []byte
	// repeated says it answers a repeat, so an earlier try may have been
	// carried out and only its answer lost.
	repeated bool
}

// context is the step's, which ends stepWork after its start.
func (r registry) context() context.Context {
	if r.ctx == nil {
		return context.Background()
	}
	return r.ctx
}

// within is when work that may take budget from now ends, at the latest with
// the step's own context.
func (r registry) within(budget time.Duration) time.Time {
	end := time.Now().Add(budget)
	if d, ok := r.context().Deadline(); ok && d.Before(end) {
		return d
	}
	return end
}

// send sends one request with the token, again while the store does not
// answer or answers a 5xx. Its storeError says how often it was tried.
func (r registry) send(method, url string, body []byte, ctype string, headers map[string]string) (answer, error) {
	ctx, tries := r.context(), len(repeatPauses)+1
	for try := 1; ; try++ {
		a, err := r.once(ctx, method, url, body, ctype, headers)
		a.repeated = try > 1
		var se storeError
		if !errors.As(err, &se) {
			return a, err
		}
		last := storeError{fmt.Sprintf("%s (try %d of %d)", se.msg, try, tries)}
		if try == tries || ctx.Err() != nil {
			return a, last
		}
		d := repeatPauses[try-1]
		if end, ok := ctx.Deadline(); ok && time.Until(end) < d+leastTry {
			return a, storeError{last.msg + "; too little of the step's time is left for another"}
		}
		if r.log != nil {
			fmt.Fprintf(r.log, "qits-release: %s; trying again in %d s\n", redact(last.msg), int(d.Seconds()))
		}
		pause(ctx, d)
		if ctx.Err() != nil {
			return a, last
		}
	}
}

// once sends one request with the token, bounded by ctx as well as by the
// client's timeout. No answer and a 5xx are a storeError.
func (r registry) once(ctx context.Context, method, url string, body []byte, ctype string, headers map[string]string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("User-Agent", "qits-release-service")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return answer{}, storeError{fmt.Sprintf("%s %s did not answer: %v", method, url, err)}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil && method == http.MethodGet {
		return answer{}, storeError{fmt.Sprintf("%s %s did not answer in full: %v", method, url, err)}
	}
	a := answer{status: resp.StatusCode, header: resp.Header, body: b}
	if a.status >= 500 {
		return a, storeError{fmt.Sprintf("%s %s answered %d", method, url, a.status)}
	}
	return a, nil
}
