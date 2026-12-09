package store

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Text drops NUL bytes and replaces bytes that are not UTF-8; clean text
// comes back as it is (qits-3634).
func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"plain ü text\n":         "plain ü text\n",
		"a\x00b\x00":             "ab",
		"bad \xff\xfe bytes":     "bad � bytes",
		"cut é"[:len("cut é")-1]: "cut �",
		"\x00\xff":               "�",
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

// JSON replaces every escaped NUL, which jsonb refuses, and keeps a
// \u0000 that is escaped text.
func TestJSON(t *testing.T) {
	nul, _ := json.Marshal(map[string]string{"log": "a\x00b"})
	for in, want := range map[string]string{
		`{"a":"b"}`:          `{"a":"b"}`,
		string(nul):          `{"log":"a�b"}`,
		`["\\u0000"]`:        `["\\u0000"]`,
		`["\\\u0000"]`:       `["\\�"]`,
		`["\"\u0000"]`:       `["\"�"]`,
		"[\"\xff\"]":         "[\"�\"]",
		`{"x":"\u00001"}`:    `{"x":"�1"}`,
		`{"x":"trailing\\"}`: `{"x":"trailing\\"}`,
	} {
		if got := string(JSON([]byte(in))); got != want {
			t.Errorf("JSON(%s) = %s, want %s", in, got, want)
		}
	}
	if JSON(nil) != nil {
		t.Error("nil is not kept")
	}
}

// recorder is a DBTX that keeps the arguments it was given.
type recorder struct{ args []interface{} }

func (r *recorder) Exec(_ context.Context, _ string, args ...interface{}) (pgconn.CommandTag, error) {
	r.args = args
	return pgconn.CommandTag{}, nil
}

func (r *recorder) Query(_ context.Context, _ string, args ...interface{}) (pgx.Rows, error) {
	r.args = args
	return nil, nil
}

func (r *recorder) QueryRow(_ context.Context, _ string, args ...interface{}) pgx.Row {
	r.args = args
	return nil
}

// Every text, text pointer, text array and jsonb argument a query made by
// Open sends is cleaned; the others pass as they are, and the caller's
// value is not changed.
func TestOpenCleansEveryArgument(t *testing.T) {
	r := &recorder{}
	db := clean{r}
	detail := "log \x00 tail"
	var none *string
	for _, call := range []func(args ...interface{}){
		func(args ...interface{}) { _, _ = db.Exec(context.Background(), "", args...) },
		func(args ...interface{}) { _, _ = db.Query(context.Background(), "", args...) },
		func(args ...interface{}) { _ = db.QueryRow(context.Background(), "", args...) },
	} {
		call("a\x00", &detail, none, []string{"x\xff", "y"}, []byte(`"\u0000"`), int64(7))
		got := r.args
		if got[0] != "a" || *got[1].(*string) != "log  tail" || got[2].(*string) != nil ||
			got[3].([]string)[0] != "x�" || string(got[4].([]byte)) != `"�"` || got[5] != int64(7) {
			t.Fatalf("%#v", got)
		}
	}
	if detail != "log \x00 tail" {
		t.Fatalf("the caller's value changed: %q", detail)
	}
	if Open(r).db.(clean).db != r {
		t.Fatal("Open does not clean")
	}
}

// Nothing outside this package makes its queries with New: every query
// goes through Open, so no argument reaches Postgres uncleaned.
func TestEveryQueryIsOpened(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "store.New(") {
			t.Errorf("%s makes queries with store.New; use store.Open", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
