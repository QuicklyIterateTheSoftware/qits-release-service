package store

import (
	"bytes"
	"context"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Text is s as a Postgres text value takes it: every NUL byte dropped and
// every byte that is not UTF-8 replaced with U+FFFD (qits-3634). A step's
// log, git's output or an error may carry either, and Postgres refuses the
// whole statement for one (SQLSTATE 22021). Clean text comes back as it is.
func Text(s string) string {
	if utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "")
}

// escapedNUL is the JSON escape of a NUL, which jsonb refuses.
var escapedNUL = []byte(`\u0000`)

// JSON is a jsonb value as Postgres takes it: every escaped NUL (\u0000)
// becomes U+FFFD's escape, and bytes that are not UTF-8 are replaced too. A
// \u0000 that is itself escaped text (\\u0000) stays.
func JSON(b []byte) []byte {
	if b == nil || utf8.Valid(b) && !bytes.Contains(b, escapedNUL) {
		return b
	}
	b = bytes.ToValidUTF8(b, []byte("�"))
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			out = append(out, b[i])
			continue
		}
		// An escape: the backslash and the byte it escapes go together.
		if bytes.HasPrefix(b[i:], escapedNUL) {
			out = append(out, `�`...)
			i += len(escapedNUL) - 1
			continue
		}
		out = append(out, b[i])
		if i+1 < len(b) {
			out = append(out, b[i+1])
			i++
		}
	}
	return out
}

// clean is a DBTX whose every text argument goes through Text, and every
// []byte (every one is jsonb here) through JSON, before it reaches
// Postgres: the one place a value from outside is made storable.
type clean struct{ db DBTX }

// Open is New over db with every argument cleaned (Text, JSON). Every
// query this service runs goes through it rather than New.
func Open(db DBTX) *Queries { return New(clean{db}) }

func (c clean) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	return c.db.Exec(ctx, sql, cleanArgs(args)...)
}

func (c clean) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	return c.db.Query(ctx, sql, cleanArgs(args)...)
}

func (c clean) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	return c.db.QueryRow(ctx, sql, cleanArgs(args)...)
}

func cleanArgs(args []interface{}) []interface{} {
	for i, a := range args {
		switch v := a.(type) {
		case string:
			args[i] = Text(v)
		case *string:
			if v != nil {
				t := Text(*v)
				args[i] = &t
			}
		case []string:
			if v != nil {
				c := make([]string, len(v))
				for j, s := range v {
					c[j] = Text(s)
				}
				args[i] = c
			}
		case []byte:
			args[i] = JSON(v)
		}
	}
	return args
}
