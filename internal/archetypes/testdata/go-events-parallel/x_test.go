// Package x recorded ../go-events-parallel.json (qits-5630) with go1.27.4:
//
//	go test -c -trimpath -o x.test .
//	N=8 GOMAXPROCS=8 go tool test2json -t -p example.com/team/x1 ./x.test -test.v=test2json -test.parallel=10
//
// The file has several runs, each a package of its own, x1 and up. Which lines go
// test marks wrongly differs from run to run: record until
// TestParallelTestsHaveTheirOwnErrorLines finds every shape in the file.
package x

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"testing"
)

var (
	n, _     = strconv.Atoi(os.Getenv("N"))
	asserted sync.WaitGroup
)

// Each line says what it is: ERR<message>.<line> of an assertion, LOG of t.Log,
// OUT of stdout or stderr.
func asserts(t *testing.T) {
	t.Parallel()
	defer asserted.Done()
	for i := range 3 {
		t.Logf("LOG before %d", i)
	}
	t.Log("LOG two lines\nLOG its second line")
	slog.Info("OUT slog")
	fmt.Println("OUT stdout")
	t.Errorf("ERR0.0 values differ:\nERR0.1 got 1\nERR0.2 want 2")
	t.Logf("LOG between")
	t.Log("LOG two lines\nLOG its second line")
	slog.Info("OUT slog")
	t.Error("ERR1.0 one line")
	t.Logf("LOG between")
	t.Errorf("ERR2.0 again:\nERR2.1 got 1")
	t.Logf("LOG after")
	t.Log("LOG two lines\nLOG its second line")
}

func init() { asserted.Add(n) }

func TestP(t *testing.T) {
	t.Parallel()
	for i := range n {
		t.Run(strconv.Itoa(i), asserts)
	}
}

// logs logs beside the others' assertions: its tests have none of their own.
func logs(t *testing.T) {
	t.Parallel()
	for range 6 {
		t.Log("LOG two lines\nLOG its second line")
	}
	asserted.Wait()
}

func TestFails(t *testing.T) {
	logs(t)
	t.Fail()
}

func TestPanics(t *testing.T) {
	logs(t)
	panic("boom")
}
