// Package calls is how the service reads the calls and refuses in the answers
// openapigen generates from docs/openapi.yml (qits-4859).
package calls

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Refusals are an operation's answers for the statuses a requests.Problem may
// have.
type Refusals[A any] map[int]func(apigen.APIError) A

// In makes the answer of an operation that ended in an error, which it names in
// log when the githost is why. A status docs/openapi.yml does not have for the
// operation is a 500: it has to name it first.
func (rs Refusals[A]) In(ctx context.Context, log *slog.Logger) func(A, error) (A, error) {
	return func(answer A, err error) (A, error) {
		if err == nil {
			return answer, nil
		}
		path := ""
		if r := request(ctx); r != nil {
			path = r.URL.Path
		}
		if p := refusal(log, path, err); p != nil && rs[p.Status] != nil {
			return rs[p.Status](p.Answer()), nil
		}
		return answer, err
	}
}

// refusal is the answer that err is; nil when it is none.
func refusal(log *slog.Logger, path string, err error) *requests.Problem {
	var p *requests.Problem
	switch {
	case errors.As(err, &p):
		return p
	case errors.Is(err, requests.ErrGithost):
		log.Warn("the githost could not be read", "path", path, "error", err)
		return &requests.Problem{Status: http.StatusServiceUnavailable, Code: "GITHOST_UNAVAILABLE",
			Message: "The githost could not be read; ask again shortly."}
	}
	return nil
}

// Failed is the 500 for an error that is no answer. Its detail goes to the
// log; at debug when the caller left, as nothing is wrong here then
// (qits-4800).
func Failed(log *slog.Logger) func(r *http.Request, err error) any {
	return func(r *http.Request, err error) any {
		level := slog.LevelError
		if httpx.CallerGone(r, err) {
			level = slog.LevelDebug
		}
		log.Log(r.Context(), level, "a release request API failed", "path", r.URL.Path, "error", err)
		return apigen.APIError{Message: "The request failed; see the service's log."}
	}
}

// Fail answers a call that ended in err before its operation was asked.
func Fail(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	status, body := http.StatusInternalServerError, any(nil)
	if p := refusal(log, r.URL.Path, err); p != nil {
		status, body = p.Status, p.Answer()
	} else {
		body = Failed(log)(r, err)
	}
	app.JSON(w, status, body)
}

// --- bodies ------------------------------------------------------------------

// maxBody bounds a request body: what comes after it is not read.
const maxBody = 1 << 20

// Body reads a call's body, whose Body function read is.
func Body[T any](read func(limit int64) (T, error)) (T, error) {
	v, err := read(maxBody)
	var tooLarge *http.MaxBytesError
	var wrong *json.UnmarshalTypeError
	switch {
	case err == nil:
		return v, nil
	case errors.As(err, &tooLarge):
		err = io.ErrUnexpectedEOF
	case errors.As(err, &wrong):
		err = shown(wrong)
	}
	return v, unread(err)
}

// OptionalBody is Body for one the document does not require: an empty one is
// one without members.
func OptionalBody[T any](read func(limit int64) (*T, error)) (T, error) {
	return Body(func(limit int64) (T, error) {
		v, err := read(limit)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return enum.Or(v), err
	})
}

// MemberlessBody is Body for one the document requires and whose operation says
// itself what an empty one lacks.
func MemberlessBody[T any](read func(limit int64) (T, error)) (T, error) {
	return Body(func(limit int64) (T, error) {
		v, err := read(limit)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return v, err
	})
}

func unread(err error) error {
	return &requests.Problem{Status: http.StatusBadRequest, Message: "The body is not the JSON this API reads: " + err.Error()}
}

// Member is the member name of a body, read as T; nil when it is absent or
// null. docs/openapi.yml leaves such a member open where its operation refuses
// it in its own words. in is the name of the body in the message.
func Member[T any](raw json.RawMessage, in, name string) (*T, error) {
	if raw == nil || string(raw) == "null" {
		return nil, nil
	}
	var v T
	var wrong *json.UnmarshalTypeError
	if err := json.Unmarshal(raw, &v); errors.As(err, &wrong) {
		wrong.Struct, wrong.Field = in, strings.TrimSuffix(name+"."+wrong.Field, ".")
		return nil, unread(shown(wrong))
	}
	return &v, nil
}

// bodyNames are the names callers know the bodies by, from the message of a
// member of another type.
var bodyNames = map[string]string{
	"CreateReleaseRequest": "api.branchBody", "AddReleaseRequestSource": "api.branchBody", "SetReleaseSourcePriority": "api.branchBody",
	"MoveReleaseRequestSource": "api.moveBody", "WithdrawReleaseRequest": "api.withdrawBody", "CancelReleaseStep": "api.cancelBody",
	"RelocateReleaseRequest": "api.relocateBody", "ApproveReleaseRequest": "api.decisionBody", "DeclineReleaseRequest": "api.decisionBody",
	"OverrideReleaseRequestUpstream": "api.overrideBody", "WaiveReleaseRequestAutomations": "api.waiverBody", "SetReleaseRequestDeployHold": "api.holdBody",
	"ParityTicketRequest": "api.parityTicketBody", "ParityIgnoreRequest": "api.parityIgnoreBody", "StartReleaseThread": "api.threadBody",
	"StartReleaseThreadAnchor": "requests.AnchorAsked", "ReleaseThreadCommentWrite": "api.commentBody", "ReleaseThreadResolve": "api.resolvedBody",
	"ImportSigningKey": "api.importBody", "ExportSigningKey": "api.exportBody",
}

func shown(wrong *json.UnmarshalTypeError) error {
	text := wrong.Error()
	if known, ok := bodyNames[wrong.Struct]; ok {
		_, name, _ := strings.Cut(known, ".")
		text = strings.Replace(text, " "+wrong.Struct+".", " "+name+".", 1)
	}
	// The lines of a thread's anchor: callers know them as int.
	text = strings.TrimSuffix(text, "64")
	return errors.New(goType.ReplaceAllStringFunc(text, func(t string) string {
		if known := bodyNames[strings.TrimPrefix(t, "apigen.")]; known != "" {
			return known
		}
		return t
	}))
}

var goType = regexp.MustCompile(`apigen\.\w+`)

// --- the request behind a call -----------------------------------------------

type requestKey struct{}

// WithRequest is r with itself in its context, for QueryText and PathText.
func WithRequest(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestKey{}, r))
}

func request(ctx context.Context) *http.Request {
	r, _ := ctx.Value(requestKey{}).(*http.Request)
	return r
}

// QueryText is the query parameter name as it was sent, "" when it was not:
// for one whose operation tells what it refuses in its own words.
func QueryText(ctx context.Context, name string) string {
	if r := request(ctx); r != nil {
		return r.URL.Query().Get(name)
	}
	return ""
}

// PathText is the path parameter name as it was sent, for a message.
func PathText(ctx context.Context, name string) string {
	if r := request(ctx); r != nil {
		return r.PathValue(name)
	}
	return ""
}
