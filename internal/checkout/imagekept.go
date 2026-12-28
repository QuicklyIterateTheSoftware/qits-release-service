package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The kept logs of a release's image builds (qits-5234): the log of each
// command is stored in release_image_build_log when it has ended, before its
// lease, command or container is ended, and read ahead of the publish
// artifacts step's own once that step has ended (keptLog). Keeping one never
// decides anything: a read or a write that fails is a line, and the build
// goes on.

const (
	// imageLogHead and imageLogTail are what is kept of a longer log, about
	// 1 MiB: a build's log is 3 to 65 KB (December 2026).
	imageLogHead = 256 << 10
	imageLogTail = 768 << 10
	// imageLogMarks bounds the error lines kept from between them.
	imageLogMarks = 64 << 10
	// imageLogRead and imageLogWrite bound the keeping of one log: the
	// release pass waits for it. imageLogCut bounds the read of a build that
	// is ended while it runs: a person's rerun waits for that.
	imageLogRead  = 10 * time.Second
	imageLogWrite = 3 * time.Second
	imageLogCut   = 3 * time.Second

	// The limits of the table. 800 images a day (2026-12-25, a busy one) are
	// about 1700 commands and 30 MB: 14 days of them are 400 MB of text,
	// which Postgres stores compressed.
	imageLogAge   = 14 * 24 * time.Hour
	imageLogBytes = 512 << 20
	// At most imageLogBatch logs are deleted in a pass; every imageLogEvery,
	// and in the next pass while more are owed.
	imageLogBatch = 200
	imageLogEvery = 10 * time.Minute
)

// keepLog keeps the log of command, which b's build ran and which ended: once
// in this process, as a pass that fails after it comes here again.
func (sb *SystemImageBuilds) keepLog(ctx context.Context, b ImageBuild, ownerRef, command string) {
	if sb.DB == nil {
		return
	}
	sb.mu.Lock()
	run := sb.runs[ownerRef]
	if run == nil {
		run = &imageRun{leaseID: command}
		sb.runs[ownerRef] = run
	}
	kept := run.kept == command
	run.kept = command
	sb.mu.Unlock()
	if !kept {
		sb.storeLog(ctx, store.KeepImageBuildLogParams{RequestID: b.RequestID, Version: b.Version, Generation: b.Generation, Name: b.Name, Command: command}, imageLogRead, "")
	}
}

// keepCutLog keeps the log so far of row's command, which is ended for why.
func (sb *SystemImageBuilds) keepCutLog(ctx context.Context, row store.ReleaseImageBuild, why string) {
	sb.storeLog(ctx, store.KeepImageBuildLogParams{RequestID: row.RequestID, Version: row.Version, Generation: row.Generation, Name: row.Name, Command: *row.LeaseID}, imageLogCut,
		"qits-release: it was ended before it was done: "+why+"\n")
}

// KeepLogs keeps the logs so far of the request's image builds, as the
// container they run in is ended for why. A push runs in the preparer, and
// goes on.
func (sb *SystemImageBuilds) KeepLogs(ctx context.Context, requestID, why string) {
	if sb.DB == nil {
		return
	}
	rows, err := store.Open(sb.DB).ListBuildingImageBuilds(ctx, requestID)
	if err != nil {
		sb.log().Warn("the logs of a request's image builds were not kept", "request", requestID, "error", err)
		return
	}
	for _, row := range rows {
		if row.LeaseID != nil && !imagePushRefRule.MatchString(*row.LeaseID) {
			sb.keepCutLog(ctx, row, why)
		}
	}
}

// storeLog reads the log of p's command within limit and stores it, with last
// as its last line. What cannot be read is a line in its place, and in this service's log.
func (sb *SystemImageBuilds) storeLog(ctx context.Context, p store.KeepImageBuildLogParams, limit time.Duration, last string) {
	if sb.DB == nil {
		return
	}
	read, cancel := context.WithTimeout(ctx, limit)
	text, err := readImageLog(read, sb.System, p.Command)
	cancel()
	p.Shared, p.WasRead = !seekableOf(sb.System, p.Command), true
	switch {
	case text == "" && err != nil:
		p.WasRead, text = false, clip("qits-release: the output of this command was not kept: "+err.Error())+"\n"
	case text == "":
		text = "qits-release: this command wrote nothing.\n"
	}
	if err != nil {
		level := slog.LevelWarn
		if errors.Is(err, system.ErrNoLog) {
			level = slog.LevelInfo
		}
		sb.log().Log(ctx, level, "an image build's log was not read whole, so not all of it is kept", "image", p.Name, "version", p.Version, "command", p.Command, "error", err)
	}
	p.Text = text + last
	write, cancel := context.WithTimeout(ctx, imageLogWrite)
	defer cancel()
	if err := store.Open(sb.DB).KeepImageBuildLog(write, p); err != nil {
		sb.log().Warn("an image build's log was not kept", "image", p.Name, "version", p.Version, "command", p.Command, "error", err)
	}
}

func (sb *SystemImageBuilds) log() *slog.Logger {
	if sb.Log != nil {
		return sb.Log
	}
	return slog.Default()
}

// readImageLog reads the log of command as it is kept: redacted, whole up to
// about 1 MiB, else its first and last lines, the error lines between them and
// lines that say how much is missing. The middle of a command's long log is
// never read. With an error it answers what was read before it.
func readImageLog(ctx context.Context, sys system.System, command string) (string, error) {
	k := logKeeper{bounds: keepBounds{head: imageLogHead, tail: imageLogTail, marks: imageLogMarks}}
	seekable := seekableOf(sys, command)
	var pages tool.Pages
	text := func() string {
		k.write(pages.End())
		if seekable {
			return k.text()
		}
		return lineStamp.ReplaceAllString(k.text(), "[$1]$2") // as imagePage does
	}
	after, sought, inside := "", false, false
	for range maxLogPages {
		p, err := sys.LogPage(ctx, command, after)
		if err != nil {
			k.unread = after != ""
			return text(), err
		}
		if inside {
			// The first line after the gap starts inside one.
			pages, p.Text = pagesFromLine(p.Text)
			inside = false
		}
		k.write(pages.Next(p.Text))
		if !p.Truncated || p.Next == "" || p.Next == after {
			return text(), nil
		}
		after = p.Next
		from, ok := byteCursor(after)
		if !seekable || sought || !ok || from < imageLogHead+imageLogTail {
			continue
		}
		sought = true
		end, err := logEndOf(ctx, sys, command, from)
		if err != nil {
			k.unread = true
			return text(), err
		}
		// end is up to a page before the end.
		if start := end - (imageLogTail - logPageBytes); start > from {
			k.gap(cutLine(fmt.Sprintf("%d bytes, unread,", start-from)))
			after, inside = strconv.FormatInt(start, 10), true
		}
	}
	k.unread = true
	return text(), nil
}

// keptLog is what is stored of a run's log.
type keptLog struct {
	// images are the kept logs of the image builds an ended publish
	// artifacts step waited for, each led by the line that names it.
	images string
	// own is the step's own log, and hasOwn says that one is stored.
	own    string
	hasOwn bool
	cut    bool
}

// page is the page of the whole from the byte offset from.
func (k keptLog) page(run store.ReleaseStepRun, from int) LogPage {
	text := k.images
	if text != "" && k.hasOwn {
		text += "\n" + imageLogLine(run.Phase+"/"+run.Step+": the step's own output")
	}
	return storedPage(run.ID, text+k.own, k.cut, from)
}

// keptImageLogs are the kept logs of the image builds run waited for, "" for
// any other step and while it has not ended.
func (s *Service) keptImageLogs(ctx context.Context, run store.ReleaseStepRun) (string, error) {
	if !isPublishArtifacts(run) || slices.Contains(liveStates, run.State) {
		return "", nil
	}
	logs, err := s.queries().ListImageBuildLogs(ctx, store.ListImageBuildLogsParams{WorktreeID: run.WorktreeID, Generation: run.Generation})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, l := range logs {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(imageLogHeading(l.Name, l.Version, l.Command) + l.Text)
	}
	return b.String(), nil
}

// pruneImageLogs deletes the kept logs past their limits, a batch a pass. A
// failure is logged only.
func (s *Service) pruneImageLogs(ctx context.Context) error {
	s.mu.Lock()
	due := s.now().Sub(s.logsPruned) >= imageLogEvery
	if due {
		s.logsPruned = s.now()
	}
	s.mu.Unlock()
	if !due {
		return nil
	}
	limited, cancel := context.WithTimeout(ctx, imageLogWrite)
	defer cancel()
	n, err := s.queries().PruneImageBuildLogs(limited, store.PruneImageBuildLogsParams{
		Before: s.now().Add(-imageLogAge), MaxBytes: imageLogBytes, Batch: imageLogBatch})
	if err != nil {
		s.log().Warn("the kept logs of image builds were not pruned; a later pass tries again", "error", err)
	}
	if n == imageLogBatch {
		s.mu.Lock()
		s.logsPruned = time.Time{}
		s.mu.Unlock()
	}
	return nil
}
