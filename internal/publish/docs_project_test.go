package publish

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A repository name is unique within its project only, so both docs
// publishes name the project beside it (qits-5116), and name none they were
// not told.
func TestADocsPublishNamesTheProjectOfItsRepository(t *testing.T) {
	const header = "X-Artifacts-Meta-Qits.project.slug"
	bundle, err := writeDeterministicTarGz([]entry{{name: "index.html", data: []byte("docs")}})
	if err != nil {
		t.Fatal(err)
	}
	publishes := map[string]func(r registry, m Manifest) error{
		"a docs site": func(r registry, m Manifest) error {
			_, err := r.publishDocs(Artifact{ID: "a1", Type: TypeDocs, Name: "@apidocs/qits-demo"}, m,
				map[string][]byte{"a1.tgz": bundle}, "", io.Discard)
			return err
		},
		"the contract docs": func(r registry, m Manifest) error {
			_, err := r.publishContractDocs(&ContractDocsSpec{Application: "qits-demo", Entities: "docs/entities"}, m, bundle, nil, io.Discard)
			return err
		},
	}
	for what, publish := range publishes {
		for name, slug := range map[string]string{"with a slug": "qits", "without a slug": ""} {
			t.Run(what+" "+name, func(t *testing.T) {
				var sent []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sent = r.Header.Values(header)
					w.WriteHeader(http.StatusCreated)
				}))
				defer srv.Close()
				m := Manifest{Version: version, Repository: "qits-demo-repo", ProjectSlug: slug}
				if err := publish(registry{base: srv.URL, token: "step-token"}, m); err != nil {
					t.Fatal(err)
				}
				switch {
				case slug == "" && sent != nil:
					t.Fatalf("sent %s: %q with no slug", header, sent)
				case slug != "" && (len(sent) != 1 || sent[0] != slug):
					t.Fatalf("sent %s: %q, want %q", header, sent, slug)
				}
			})
		}
	}
}
