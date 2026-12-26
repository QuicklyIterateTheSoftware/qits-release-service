package checkout

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The log of a running image build (qits-5234). A release's images build
// while its publish artifacts step waits for them (imageHold), and each is
// several commands, none of them a step: checks, the build, its push, the
// SBOM export. The waiting step's log read answers the command that runs
// now, one after the other, and then the step's own log. It reads only:
// nothing here changes a build, a step or the release, and a log that cannot
// be read is a line or an empty page.

// imageCursor is a position in the log of an image build's command:
// image:<command>:<offset>. The offset is the command's own cursor, "" at its
// start, or imageWithheld.
type imageCursor struct {
	command, offset string
}

// imageWithheld is the offset of a command whose log is withheld for good,
// once the reader was told so.
const imageWithheld = "withheld"

var imageCursorRule = regexp.MustCompile(`^image:([A-Za-z0-9-]{1,64}):(.{0,64})$`)

func (c imageCursor) String() string { return "image:" + c.command + ":" + c.offset }

// imageCursorOf reads after as an image build's cursor.
func imageCursorOf(after string) (imageCursor, bool) {
	m := imageCursorRule.FindStringSubmatch(after)
	if m == nil {
		return imageCursor{}, false
	}
	c := imageCursor{command: m[1], offset: m[2]}
	if c.offset == "" || c.offset == imageWithheld {
		return c, true
	}
	if _, ok := byteCursor(c.offset); ok {
		return c, true
	}
	_, err := time.Parse(time.RFC3339Nano, c.offset)
	return c, err == nil
}

// IsImageCursor says whether after has the form of an image build's cursor.
func IsImageCursor(after string) bool {
	_, ok := imageCursorOf(after)
	return ok
}

// waitsForImages says whether run is a publish artifacts step not started
// yet: what imageHold holds while the release's images build.
func waitsForImages(run store.ReleaseStepRun) bool {
	return run.LeaseID == nil && isPublishArtifacts(run) &&
		(run.State == apigen.ReleaseStepStateQueued.String() || run.State == apigen.ReleaseStepStateStarting.String())
}

// imageLog answers one page of the image builds' logs for run, after the
// cursor after. answered is false when there is none to answer: the read
// goes on with the step's own log. The first page of a command starts with a
// line that names it. A command that ended is read to its end before the
// next one starts, so a change from one to the next skips nothing. err is
// errRestKept when run has ended and the rest of a command is not to be read
// where it ran: only the kept logs have it.
func (s *Service) imageLog(ctx context.Context, run store.ReleaseStepRun, after string) (page LogPage, answered bool, err error) {
	at, reading := imageCursorOf(after)
	readable := false
	if reading {
		if readable, err = s.ownsImageCommand(ctx, run.RequestID, at.command); err != nil {
			return page, false, err
		}
	}
	now, err := s.imageBuildingFor(ctx, run)
	if err != nil {
		return page, false, err
	}
	answer := func(text string, more bool, next imageCursor) (LogPage, bool, error) {
		return LogPage{StepRunID: run.ID, Text: text, Truncated: more, Next: next.String(),
			Source: apigen.ReleaseStepLogPageDtoSourceLease, Cut: false}, true, nil
	}
	if !reading {
		if now == nil {
			return page, false, nil
		}
		text, more, next, _ := s.imageLogStart(ctx, *now)
		return answer(text, more, next)
	}

	current := now != nil && *now.LeaseID == at.command
	follows := now != nil && !current || run.LeaseID != nil
	lost := "" // said before the next command when this one's end was not read
	unread := false
	if readable && at.offset != imageWithheld {
		p, err := s.imagePage(ctx, at)
		switch {
		case err == nil && (current || p.Text != "" || p.Truncated):
			return answer(p.Text, p.Truncated || follows, imageCursor{at.command, p.Next})
		case errors.Is(err, target.ErrLogWithheld):
			return answer(imageLogWithheld, follows, imageCursor{at.command, imageWithheld})
		case badLogCursor(err) && current:
			// The build went to the shared builder, or came back from it,
			// under the same command: another log, read from its start.
			text, more, next, _ := s.imageLogStart(ctx, *now)
			return answer("\n"+text, more, next)
		case err != nil:
			lost = "qits-release: the rest of the output of " + at.command + ", if there was any, could not be read.\n"
			unread = !errors.Is(err, system.ErrNoLog)
		}
	}
	switch {
	case lost != "" && !slices.Contains(liveStates, run.State):
		return page, false, errRestKept
	case now != nil && !current:
		text, more, next, err := s.imageLogStart(ctx, *now)
		if unread && err != nil {
			// Neither is readable now: the old one is asked again.
			return answer("", false, at)
		}
		return answer(lost+"\n"+text, more, next)
	case run.LeaseID != nil:
		return page, false, nil
	}
	// Nothing new, between two builds, or before the step starts.
	return answer("", false, at)
}

var errRestKept = errors.New("the rest of an image build's log is only in the kept logs")

// ownsImageCommand says whether command is one of the request's image builds
// and may be read. One of another request is no cursor of this log
// (ErrBadCursor). One no build names any more, as after a rerun of the
// publish phase, is not read.
func (s *Service) ownsImageCommand(ctx context.Context, requestID, command string) (bool, error) {
	var b store.ReleaseImageBuild
	var err error
	if owner, ok := imageCommandOwner(command); ok {
		b, err = s.queries().GetImageBuild(ctx, owner)
	} else {
		b, err = s.queries().GetImageBuildByLease(ctx, command)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	case b.RequestID != requestID:
		return false, fmt.Errorf("%w: %s is no image build of this request", ErrBadCursor, command)
	}
	return true, nil
}

// imageBuildingFor is the image build run waits for now: the one BUILDING
// with a command at run's version and generation; nil when there is none.
func (s *Service) imageBuildingFor(ctx context.Context, run store.ReleaseStepRun) (*store.ReleaseImageBuild, error) {
	if !waitsForImages(run) {
		return nil, nil
	}
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return nil, err
	}
	builds, err := s.queries().ListBuildingImageBuilds(ctx, run.RequestID)
	if err != nil {
		return nil, err
	}
	var now *store.ReleaseImageBuild
	for i, b := range builds {
		if b.LeaseID != nil && b.Version == w.Name && b.Generation == run.Generation && (now == nil || b.UpdatedAt.After(now.UpdatedAt)) {
			now = &builds[i]
		}
	}
	return now, nil
}

const (
	imageLogWithheld = "qits-release: the output of this command is withheld: it was started with a secret and its step daemon restarted since, so it can no longer be masked. The command itself runs on.\n"
	imageLogAway     = "qits-release: the output cannot be read from qits-system now.\n"
	imageLogNone     = "qits-release: no output yet.\n"
)

// imageLogLine is a line of this service between two commands' output.
func imageLogLine(what string) string { return "--- " + what + " ---\n" }

// imageLogHeading is the line that names an image build's command.
func imageLogHeading(name, version, command string) string {
	what := "build of the image "
	if imagePushRefRule.MatchString(command) {
		what = "push of the image "
	}
	return imageLogLine(what + name + " " + version + ", command " + command)
}

// imageLogStart is the first page of b's command: the line that names it and
// what it wrote so far. err says that its log could not be read; the page
// says so too.
func (s *Service) imageLogStart(ctx context.Context, b store.ReleaseImageBuild) (text string, more bool, next imageCursor, err error) {
	next = imageCursor{command: *b.LeaseID, offset: ""}
	text = imageLogHeading(b.Name, b.Version, next.command)
	p, err := s.imagePage(ctx, next)
	switch {
	case errors.Is(err, target.ErrLogWithheld):
		next.offset = imageWithheld
		return text + imageLogWithheld, false, next, nil
	case errors.Is(err, system.ErrNoLog), err == nil && p.Text == "":
		// It waits for memory, a builder or its container, or is silent.
		return text + imageLogNone, false, next, nil
	case err != nil:
		return text + imageLogAway, false, next, err
	}
	next.offset = p.Next
	return text + p.Text, p.Truncated, next, nil
}

// lineStamp is docker's time at the start of a line of a lease's own log.
var lineStamp = regexp.MustCompile(`(?m)^(\d{4}-\d{2}-\d{2}T[0-9:.]+(?:Z|[+-]\d{2}:\d{2}))( |$)`)

// imagePage reads the page of an image build's command at c, redacted. Its
// Next is never one that would answer the same lines again.
func (s *Service) imagePage(ctx context.Context, c imageCursor) (system.LogPage, error) {
	p, err := s.System.LogPage(ctx, c.command, c.offset)
	if err != nil {
		return system.LogPage{}, err
	}
	seekable := s.seekable(c.command)
	if p.Next == "" {
		p.Next = c.offset
		if from, ok := byteCursor(c.offset); seekable && (ok || c.offset == "") {
			p.Next = strconv.FormatInt(from+int64(len(p.Text)), 10)
		}
	}
	p.Text = redact(p.Text)
	if !seekable {
		// The shared builder's lines carry their time. A client that saw one
		// at the start of a line (`qits release-request step --follow`)
		// leaves out every line without a time of the log stored at the end,
		// which is all of the step's own: so it is no line's first word.
		p.Text = lineStamp.ReplaceAllString(p.Text, "[$1]$2")
	}
	return p, nil
}

func badLogCursor(err error) bool {
	return errors.Is(err, target.ErrBadCursor) || errors.Is(err, system.ErrBadCursor)
}

const (
	// maxFailureRead bounds the read of a failed image build's log for its
	// detail, all its pages: the release pass waits for it.
	maxFailureRead = 30 * time.Second
	// failureTail is how much of the log's end is read for it.
	failureTail = 64 << 10
)

// lastLogLines are the last n lines of the whole log of the ended command or
// lease ref, redacted. A log of one page is read as it is. The end of a
// longer command's log is found by seeking (logEndOf) and its last
// failureTail bytes are read; a shared builder's log, which has no byte
// offsets, is followed for at most maxLogPages pages. The read ends after
// maxFailureRead. err says that the end was not reached; no lines are
// answered then, as others are not why it failed.
func lastLogLines(ctx context.Context, sys system.System, ref string, n int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, maxFailureRead)
	defer cancel()
	p, err := sys.LogPage(ctx, ref, "")
	if err != nil {
		return "", err
	}
	tail, pages, inside := p.Text, maxLogPages, false
	if from, ok := byteCursor(p.Next); p.Truncated && ok && seekableOf(sys, ref) {
		end, err := logEndOf(ctx, sys, ref, from)
		if err != nil {
			return "", err
		}
		pages = maxEndPages
		if end-failureTail > from {
			tail, p.Next, inside = "", strconv.FormatInt(end-failureTail, 10), true
		}
	}
	for ; p.Truncated && p.Next != ""; pages-- {
		if pages == 0 {
			return "", errors.New("it is too long to be read to its end")
		}
		after := p.Next
		if p, err = sys.LogPage(ctx, ref, after); err != nil {
			return "", err
		}
		text := p.Text
		if inside {
			// The first line read starts inside one.
			_, text, _ = strings.Cut(text, "\n")
			inside = false
		}
		tail = rawTail(tail+text, maxLogTail)
		if p.Next == after {
			break
		}
	}
	return lastLines(logTail(tail), n), nil
}
