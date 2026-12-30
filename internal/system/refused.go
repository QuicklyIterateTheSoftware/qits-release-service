package system

import (
	"errors"
	"fmt"
	"net/http"
)

// Refused is an ask that was not done, and why.
type Refused struct {
	// Op is what was asked, for the message: "holdWorkVolume".
	Op string
	// Status is an HTTP status: 409 asks again later, any other 4xx never; 0 when there was no answer.
	Status        int
	Code, Message string
	// Err is why there was no answer when Status is 0.
	Err error
}

func (r *Refused) Error() string {
	if r.Status == 0 {
		return fmt.Sprintf("there was no answer to %s: %v", r.Op, r.Err)
	}
	msg := r.Op + " was refused"
	if r.Code != "" {
		msg += " with " + r.Code
	}
	if r.Message != "" {
		msg += ": " + r.Message
	}
	return msg
}

func (r *Refused) Unwrap() error { return r.Err }

func hasCode(err error, code string) bool {
	r, ok := errors.AsType[*Refused](err)
	return ok && r.Code == code
}

const (
	codeExists  = "LEASE_EXISTS"
	codeInUse   = "WORK_VOLUME_IN_USE"
	CodePurging = "WORK_VOLUME_PURGING"
	// CodeVolumeLost: the place was lost with its node (qits-3962): the request gets another one.
	CodeVolumeLost = "WORK_VOLUME_LOST"
	// CodeTargetUnavailable: the node that was named is unknown or takes no request now (qits-3964).
	CodeTargetUnavailable = "RELEASE_TARGET_UNAVAILABLE"
)

// Exists says whether err refuses a second live command for one owner ref.
func Exists(err error) bool { return hasCode(err, codeExists) }

// InUse says whether err refuses a volume that is not free yet: something still uses it, or
// what the request had there before is still being deleted (qits-4373). Asking again soon is
// all it needs.
func InUse(err error) bool { return hasCode(err, codeInUse) || hasCode(err, CodePurging) }

// Lost says whether err is the refusal of a lost work volume.
func Lost(err error) bool { return hasCode(err, CodeVolumeLost) }

// Unavailable says whether err refuses the node that was named.
func Unavailable(err error) bool { return hasCode(err, CodeTargetUnavailable) }

// Permanent says whether asking again will not help: a 4xx other than 409.
func Permanent(err error) bool { return Refuses(err) && status(err) != http.StatusConflict }

// Refuses says whether err is an answer that it was not done, now or ever: a 4xx. After any
// other error it may have been done.
func Refuses(err error) bool { return status(err) >= 400 && status(err) < 500 }

// NoTarget says whether err refuses a hold because the node it named is gone (404).
func NoTarget(err error) bool { return status(err) == http.StatusNotFound }

func status(err error) int {
	if r, ok := errors.AsType[*Refused](err); ok {
		return r.Status
	}
	return 0
}

// Refusal is a refusal with that status and code.
func Refusal(op string, status int, code string) error {
	return &Refused{Op: op, Status: status, Code: code, Message: http.StatusText(status)}
}

// Unreachable is an ask without an answer, for fakes.
func Unreachable(op string) error {
	return &Refused{Op: op, Err: errors.New("connection refused")}
}
