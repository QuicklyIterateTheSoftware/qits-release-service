package api

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/reports"
)

// reportRead is how long the body of a report may take, twice what the step
// waits.
const reportRead = time.Minute

// PutStepReport answers PUT /release/api/step-report: the full report of a
// build, from its running report step (qits-5225). It is the one operation
// without a sign-in: the step's nonce is checked in its place, before the
// body is read and again as it is stored. Every nonce that is no such step's
// gets the same answer, and none is logged.
func (a API) PutStepReport(w http.ResponseWriter, r *http.Request) {
	refuse := func(err error) {
		switch {
		case errors.Is(err, checkout.ErrNoReportStep):
			app.JSON(w, http.StatusForbidden, apigen.APIError{Message: "Only the running report step of a build may store its report."})
		case errors.Is(err, reports.ErrTooLarge):
			app.JSON(w, http.StatusRequestEntityTooLarge, apigen.APIError{Message: err.Error()})
		default:
			app.JSON(w, http.StatusInternalServerError, calls.Failed(a.Log)(r, err))
		}
	}
	nonce := r.Header.Get(reports.NonceHeader)
	if _, err := a.Checkout.ReportingStep(r.Context(), nonce); err != nil {
		refuse(err)
		return
	}
	compressed := false
	switch r.Header.Get("Content-Encoding") {
	case "":
	case "gzip":
		compressed = true
	default:
		app.JSON(w, http.StatusBadRequest, apigen.APIError{Message: "The body may be compressed with gzip only."})
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(reportRead))
	report, err := reports.Read(r.Body, compressed)
	if errors.Is(err, reports.ErrTooLarge) {
		refuse(err)
		return
	}
	if err != nil {
		app.JSON(w, http.StatusBadRequest, apigen.APIError{Message: "The body is no report: " + err.Error()})
		return
	}
	if err := a.Checkout.StoreReport(r.Context(), nonce, report); err != nil {
		refuse(err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetReleaseCommitFiles answers GET /release/api/release-commit-files: the
// generated docs/release-notes/<version>/* files for a running release commit
// step, authenticated strictly by Qits-Step-Nonce (qits-6230).
func (a API) GetReleaseCommitFiles(w http.ResponseWriter, r *http.Request) {
	nonce := r.Header.Get(reports.NonceHeader)
	files, err := a.Checkout.ReleaseCommitFiles(r.Context(), nonce)
	if err != nil {
		if errors.Is(err, checkout.ErrNoReleaseCommitStep) {
			app.JSON(w, http.StatusForbidden, apigen.APIError{Message: "Only the running release commit step may read its generated files."})
			return
		}
		app.JSON(w, http.StatusInternalServerError, calls.Failed(a.Log)(r, err))
		return
	}
	if acceptsGzip(r.Header.Get("Accept-Encoding")) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusOK)
		gz := gzip.NewWriter(w)
		_ = json.NewEncoder(gz).Encode(files)
		_ = gz.Close()
		return
	}
	app.JSON(w, http.StatusOK, files)
}

func acceptsGzip(header string) bool {
	for part := range strings.SplitSeq(header, ",") {
		enc, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			return true
		}
	}
	return false
}
