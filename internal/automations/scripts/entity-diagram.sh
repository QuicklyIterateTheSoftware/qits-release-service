# A GO SERVICE's own TestEntityDiagram (qits-3182), from qits-integrations-golib's entitydocs
# package, writes the diagrams from the migrations and the sqlc models, in update mode.
# Only the packages that hold the test run, with CGO on as in go-service's QA step (a package
# may link pact-go). A Go repository without the test has nothing that writes the file, which
# is a failure, not an empty run.
#
# Any other repository keeps its diagram by hand (qits-4716), so there is nothing to run.
if [ ! -f go.mod ]; then
  echo "no Go repository: its diagrams are kept by hand"
  exit 0
fi

packages=$(grep -rlE --include='*_test.go' '^func TestEntityDiagram\(' . | sed 's#/[^/]*$##' | sort -u)
if [ -z "$packages" ]; then
  echo "a Go repository with no TestEntityDiagram: nothing writes the diagrams (qits-integrations-golib entitydocs)" >&2
  exit 1
fi
export CGO_ENABLED=1
QITS_GOLDEN_UPDATE=true go test -count=1 -run '^TestEntityDiagram$' $packages
