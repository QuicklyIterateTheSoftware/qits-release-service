package reports

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

const (
	// Path is where the service takes a full report.
	Path = "/release/api/step-report"
	// EnvUpload is the address the report goes to, https://<this service>
	// and Path. Only the report step has it.
	EnvUpload = "QITS_STEP_REPORT_URL"
	// NonceHeader carries the step's nonce. Not X-Qits-…: the credential
	// gate drops those of a caller without a token.
	NonceHeader = "Qits-Step-Nonce"
	// UploadPrefix starts the log line that says what became of the upload,
	// for the step's detail. An older service does not read it.
	UploadPrefix = "qits-release-report-upload: "
	// Uploaded is what that line says of a report the service took.
	Uploaded = "uploaded"
)

// The upload's time: two tries of uploadTimeout, uploadPause apart, of the
// step's 300 s.
const uploadTimeout = 30 * time.Second

var uploadPause = 2 * time.Second

// ParseUpload is what a step's log says of its upload; "" when it says
// nothing, as a step of an older tools image.
func ParseUpload(log string) string {
	said := ""
	for l := range strings.SplitSeq(log, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(l), UploadPrefix); ok {
			said = rest
		}
	}
	return said
}

// submit uploads the full report of the collection that found s, and says
// what became of it. Nothing that goes wrong with it is the step's failure.
func submit(getenv func(string) string, full *Full, s Summary) (said string) {
	defer func() {
		if p := recover(); p != nil {
			said = fmt.Sprintf("not uploaded: %v", p)
		}
		said = tool.Redact(strings.Join(strings.Fields(said), " "))
	}()
	nonce := getenv(tool.EnvNonce)
	switch {
	case full == nil:
		return "not uploaded: the step was given no address for it"
	case !tool.IsNonce(nonce):
		return "not uploaded: the step was given no nonce"
	}
	report, err := full.finish(s)
	if err != nil {
		return "not uploaded: " + err.Error()
	}
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	if err := errors.Join(encoder(z).Encode(report), z.Close()); err != nil {
		return "not uploaded: " + err.Error()
	}
	again, err := put(getenv(EnvUpload), nonce, body.Bytes())
	if again {
		time.Sleep(uploadPause)
		_, err = put(getenv(EnvUpload), nonce, body.Bytes())
	}
	if err != nil {
		return "not uploaded: " + err.Error()
	}
	return Uploaded
}

// put sends body once. again says a second try may do better.
func put(address, nonce string, body []byte) (again bool, err error) {
	req, err := http.NewRequest(http.MethodPut, address, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set(NonceHeader, nonce)
	// A refusal comes before the body is sent.
	req.Header.Set("Expect", "100-continue")
	client := &http.Client{Timeout: uploadTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return true, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return false, nil
	}
	var refused struct{ Message string }
	_ = json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&refused)
	return res.StatusCode >= 500, fmt.Errorf("the service answered %d: %.300s", res.StatusCode, refused.Message)
}
