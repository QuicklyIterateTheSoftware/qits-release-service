package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// EnvEarlier is what this release's earlier publish attempts left on
// record, as the service read it from their step runs (the same request,
// the same release worktree, so the same version). A daemon version the
// store holds with other bytes than this attempt's is adopted only when
// this record says an earlier attempt of this release is what stored it:
// a native rebuild is not byte-for-byte reproducible, and the store never
// overwrites, so a retry could otherwise never finish. Without a record
// the other bytes are someone else's and the release stops.
const EnvEarlier = "QITS_PUBLISH_EARLIER"

// StoredPrefix starts the line the publish step prints, bound to its
// nonce, the moment the store took an artifact's bytes: it survives in
// the step's log tail when a later artifact fails the step, before the
// summary is printed.
const StoredPrefix = "qits-release-stored: "

// Stored is one artifact an attempt uploaded, with the digest the store
// took.
type Stored struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Digest  string `json:"digest"`
}

// Earlier is the record of this release's earlier publish attempts.
type Earlier struct {
	// Completed says an earlier attempt exited 0: every artifact of the
	// release stands in the store as that attempt left it, even when its
	// log (and so its summary) could not be read.
	Completed bool `json:"completed,omitempty"`
	// Stored are the uploads the earlier attempts' logs record.
	Stored []Stored `json:"stored,omitempty"`
}

// Empty says there is nothing on record.
func (e Earlier) Empty() bool { return !e.Completed && len(e.Stored) == 0 }

// ParseStored reads every StoredPrefix line of a step's log (the lines
// bound to its nonce).
func ParseStored(log string) []Stored {
	var out []Stored
	for _, line := range strings.Split(log, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), StoredPrefix)
		if !ok {
			continue
		}
		var s Stored
		if json.Unmarshal([]byte(rest), &s) != nil || s.Type == "" || s.Name == "" || s.Version == "" {
			continue
		}
		if d, ok := normalizeSha256(s.Digest); ok {
			s.Digest = d
			out = append(out, s)
		}
	}
	return out
}

// earlierOf reads EnvEarlier; empty is no record.
func earlierOf(raw string) (Earlier, error) {
	var e Earlier
	if strings.TrimSpace(raw) == "" {
		return e, nil
	}
	if err := strict.JSON([]byte(raw)); err != nil {
		return e, err
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return e, errors.New("it is no record of earlier publish attempts")
	}
	return e, nil
}

// storedBy says why stored, the digest the store holds for typ name@version,
// is this release's own from an earlier attempt; ok is false when nothing
// on record says so.
func (e Earlier) storedBy(typ, name, version, stored string) (why string, ok bool) {
	for _, s := range e.Stored {
		if s.Type == typ && s.Name == name && s.Version == version && s.Digest == stored {
			return "an earlier publish attempt of this release uploaded " + stored, true
		}
	}
	if e.Completed {
		return "an earlier publish attempt of this release exited 0, so what the store holds is what this release published", true
	}
	return "", false
}

// recordStored prints the StoredPrefix line for an upload.
func (r registry) recordStored(s Stored) {
	if r.record == nil {
		return
	}
	b, _ := json.Marshal(s)
	fmt.Fprintln(r.record, r.bound+StoredPrefix+string(b))
}
