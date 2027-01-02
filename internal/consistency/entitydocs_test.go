package consistency

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupEntityDocsFold(t *testing.T) (string, func(rel, content string), func() (int, string, string)) {
	t.Helper()
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	if err := os.MkdirAll(fold, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(fold, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": "qits-sample-goservice"}
	run := func() (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		return code, out.String(), errs.String()
	}
	return fold, write, run
}

const validGoServiceRelease = `archetype: go-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  application: qits-sample-goservice
  entities: docs/entities.json
  database: docs/database/
`

const goServiceReleaseWithoutReports = `archetype: go-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  application: qits-sample-goservice
`

const sampleDeployments = "application: qits-sample-goservice\nroutes: /sample\n"

const validEntitiesJSON = `{"formatVersion":3,"application":"qits-sample-goservice","entities":[]}`

func TestEntityDocsValidMigratedGoService(t *testing.T) {
	_, write, run := setupEntityDocsFold(t)
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	write(ReleasePath, validGoServiceRelease)
	write(DeploymentsPath, sampleDeployments)
	write("docs/entities.json", validEntitiesJSON)
	write("docs/database/sample.md", "# Database\n")

	code, out, errs := run()
	if code != 0 {
		t.Fatalf("expected pass, got code=%d out=%q errs=%q", code, out, errs)
	}
	if !strings.Contains(out, "entity and database reports are declared and present") {
		t.Fatalf("expected confirmation line on stdout, got %q", out)
	}
}

func TestEntityDocsCustomPaths(t *testing.T) {
	_, write, run := setupEntityDocsFold(t)
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("internal/store/migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	write(ReleasePath, `archetype: go-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  application: qits-sample-goservice
  entities: api/entities.json
  database: api/db
`)
	write(DeploymentsPath, sampleDeployments)
	write("api/entities.json", validEntitiesJSON)
	write("api/db/schema.md", "# Schema\n")

	code, out, errs := run()
	if code != 0 {
		t.Fatalf("expected pass with custom paths and nested migrations/, got code=%d out=%q errs=%q", code, out, errs)
	}
	if !strings.Contains(out, "entity and database reports are declared and present") {
		t.Fatalf("expected confirmation line on stdout, got %q", out)
	}
}

func TestEntityDocsMissingBothSettingsAndFiles(t *testing.T) {
	_, write, run := setupEntityDocsFold(t)
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	write(ReleasePath, goServiceReleaseWithoutReports)
	write(DeploymentsPath, sampleDeployments)

	code, _, errs := run()
	if code != 1 {
		t.Fatalf("expected refusal (exit 1), got %d errs=%q", code, errs)
	}
	for _, want := range []string{
		".config/qits/release.yml is missing contracts.entities",
		"docs/entities.json is missing",
		".config/qits/release.yml is missing contracts.database",
		"docs/database/ (docs/database/*.md) is missing",
		"entitydocs.CheckExposure",
		"TestEntityExposure",
		"entitydocs.CheckDiagrams",
		"TestEntityDiagram",
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("refusal %q missing expected text %q", errs, want)
		}
	}
}

func TestEntityDocsMissingSettingsOnlyWhenFilesExist(t *testing.T) {
	_, write, run := setupEntityDocsFold(t)
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	write(ReleasePath, goServiceReleaseWithoutReports)
	write(DeploymentsPath, sampleDeployments)
	write("docs/entities.json", validEntitiesJSON)
	write("docs/database/sample.md", "# Database\n")

	code, _, errs := run()
	if code != 1 {
		t.Fatalf("expected refusal (exit 1), got %d errs=%q", code, errs)
	}
	if !strings.Contains(errs, ".config/qits/release.yml is missing contracts.entities") ||
		!strings.Contains(errs, ".config/qits/release.yml is missing contracts.database") {
		t.Fatalf("expected missing setting diagnostics, got %q", errs)
	}
	if strings.Contains(errs, "docs/entities.json is missing") ||
		strings.Contains(errs, "docs/database/ (docs/database/*.md) is missing") {
		t.Fatalf("should not report files missing when default files exist, got %q", errs)
	}
}

func TestEntityDocsDeclaredButMissingOrInvalidFiles(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(fold string, write func(rel, content string))
		wantSubs []string
	}{
		{
			name: "missing both declared files",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, validGoServiceRelease)
			},
			wantSubs: []string{
				"docs/entities.json (declared by contracts.entities in .config/qits/release.yml) is missing",
				"docs/database/ (declared by contracts.database in .config/qits/release.yml) is missing",
				"entitydocs.CheckExposure",
				"entitydocs.CheckDiagrams",
			},
		},
		{
			name: "empty entities.json",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, validGoServiceRelease)
				write("docs/entities.json", "   \n")
				write("docs/database/sample.md", "# ok\n")
			},
			wantSubs: []string{
				"docs/entities.json (declared by contracts.entities in .config/qits/release.yml) is empty",
				"TestEntityExposure",
			},
		},
		{
			name: "invalid JSON in entities.json",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, validGoServiceRelease)
				write("docs/entities.json", "{not valid json")
				write("docs/database/sample.md", "# ok\n")
			},
			wantSubs: []string{
				"docs/entities.json (declared by contracts.entities in .config/qits/release.yml) is not valid JSON",
				"TestEntityExposure",
			},
		},
		{
			name: "entities path points to directory",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, validGoServiceRelease)
				if err := os.MkdirAll(filepath.Join(fold, "docs/entities.json"), 0o755); err != nil {
					t.Fatal(err)
				}
				write("docs/database/sample.md", "# ok\n")
			},
			wantSubs: []string{
				"docs/entities.json (declared by contracts.entities in .config/qits/release.yml) is not a regular file",
			},
		},
		{
			name: "database directory exists with no markdown files",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, validGoServiceRelease)
				write("docs/entities.json", validEntitiesJSON)
				write("docs/database/README.txt", "not markdown\n")
				if err := os.MkdirAll(filepath.Join(fold, "docs/database/subdir.md"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantSubs: []string{
				"docs/database/ (declared by contracts.database in .config/qits/release.yml) has no .md diagram files",
				"TestEntityDiagram",
			},
		},
		{
			name: "database path is a regular file",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, `archetype: go-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  application: qits-sample-goservice
  entities: docs/entities.json
  database: docs/database
`)
				write("docs/entities.json", validEntitiesJSON)
				write("docs/database", "not a directory\n")
			},
			wantSubs: []string{
				"docs/database (declared by contracts.database in .config/qits/release.yml) is not a directory",
			},
		},
		{
			name: "path traversal in both keys",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, `archetype: go-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  application: qits-sample-goservice
  entities: ../outside/entities.json
  database: ../outside/database/
`)
			},
			wantSubs: []string{
				".config/qits/release.yml has invalid contracts.entities",
				".config/qits/release.yml has invalid contracts.database",
			},
		},
		{
			name: "absolute paths and non-string values",
			setup: func(fold string, write func(rel, content string)) {
				write(ReleasePath, `archetype: go-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  application: qits-sample-goservice
  entities: /etc/passwd
  database: { dir: docs/database }
`)
			},
			wantSubs: []string{
				".config/qits/release.yml has invalid contracts.entities",
				".config/qits/release.yml has invalid contracts.database",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fold, write, run := setupEntityDocsFold(t)
			write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
			write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
			write(DeploymentsPath, sampleDeployments)
			c.setup(fold, write)

			code, _, errs := run()
			if code != 1 {
				t.Fatalf("expected refusal (exit 1), got code=%d errs=%q", code, errs)
			}
			for _, sub := range c.wantSubs {
				if !strings.Contains(errs, sub) {
					t.Errorf("errs %q missing expected substring %q", errs, sub)
				}
			}
		})
	}
}

func TestEntityDocsSymlinkOutsideWorktreeRefusedAsUnreadable(t *testing.T) {
	fold, write, run := setupEntityDocsFold(t)
	outside := filepath.Join(filepath.Dir(fold), "outside.json")
	if err := os.WriteFile(outside, []byte(validEntitiesJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	write(ReleasePath, validGoServiceRelease)
	write(DeploymentsPath, sampleDeployments)
	write("docs/database/sample.md", "# ok\n")
	if err := os.MkdirAll(filepath.Join(fold, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(fold, "docs/entities.json")); err != nil {
		t.Fatal(err)
	}

	code, _, errs := run()
	if code != 1 || !strings.Contains(errs, "cannot read the fold") {
		t.Fatalf("expected unreadable fold error for symlink escape, got code=%d errs=%q", code, errs)
	}
}

func TestEntityDocsSkippedCases(t *testing.T) {
	cases := []struct {
		name  string
		setup func(write func(rel, content string))
	}{
		{
			name: "go-library with migrations like qits-eventstream-golib",
			setup: func(write func(rel, content string)) {
				write("go.mod", "module qits.wohlben.eu/qits-eventstream-golib\n\ngo 1.27.0\n")
				write(ReleasePath, "archetype: go-library\n")
				write("migrations/V0001__eventstream.sql", "CREATE TABLE outbox (id INT);\n")
				write("migrations/V0002__outbox_keep.sql", "ALTER TABLE outbox ADD COLUMN kept BOOL;\n")
			},
		},
		{
			name: "go-service without migrations",
			setup: func(write func(rel, content string)) {
				write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
				write(ReleasePath, goServiceReleaseWithoutReports)
				write(DeploymentsPath, sampleDeployments)
				write("migrations/README.md", "no sql migrations here\n")
			},
		},
		{
			name: "go-service with migrations only in testdata and nested go module",
			setup: func(write func(rel, content string)) {
				write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
				write(ReleasePath, goServiceReleaseWithoutReports)
				write(DeploymentsPath, sampleDeployments)
				write("testdata/migrations/V0001__fixture.sql", "CREATE TABLE f (id INT);\n")
				write("tools/helper/go.mod", "module example.com/helper\n\ngo 1.27.0\n")
				write("tools/helper/migrations/V0001__helper.sql", "CREATE TABLE h (id INT);\n")
			},
		},
		{
			name: "non-Go service without go.mod",
			setup: func(write func(rel, content string)) {
				write(ReleasePath, `archetype: java-service
artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
`)
				write(DeploymentsPath, sampleDeployments)
				write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT);\n")
			},
		},
		{
			name: "go daemon without deployments.yml and without migrations",
			setup: func(write func(rel, content string)) {
				write("go.mod", "module qits.wohlben.eu/qits-sample-godaemon\n\ngo 1.27.0\n")
				write(ReleasePath, "archetype: go-service\n")
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, write, run := setupEntityDocsFold(t)
			c.setup(write)
			code, out, errs := run()
			if code != 0 {
				t.Fatalf("expected skip/pass, got code=%d out=%q errs=%q", code, out, errs)
			}
			if strings.Contains(out, "entity and database reports are declared and present") {
				t.Fatalf("expected check to be skipped, but stdout reported it ran: %q", out)
			}
		})
	}
}

func TestEntityDocsCustomRecipeGoService(t *testing.T) {
	_, write, run := setupEntityDocsFold(t)
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	// No archetype: go-service, but has deployments.yml + go.mod + migrations.
	write(ReleasePath, `artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
`)
	write(DeploymentsPath, sampleDeployments)

	code, _, errs := run()
	if code != 1 || !strings.Contains(errs, "contracts.entities") || !strings.Contains(errs, "contracts.database") {
		t.Fatalf("expected custom-recipe Go service to be refused, got code=%d errs=%q", code, errs)
	}

	// Adding contracts.entities, contracts.database, and files makes it pass.
	write(ReleasePath, `artifacts:
  - { type: docker, name: qits/qits-sample-goservice, sbom: .sbom/sbom.json }
contracts:
  entities: docs/entities.json
  database: docs/database/
`)
	write("docs/entities.json", validEntitiesJSON)
	write("docs/database/sample.md", "# Sample\n")
	code, out, errs := run()
	if code != 0 || !strings.Contains(out, "entity and database reports are declared and present") {
		t.Fatalf("expected custom-recipe Go service to pass once reports added, got code=%d out=%q errs=%q", code, out, errs)
	}
}

func TestEntityDocsCombinedWithOtherRefusals(t *testing.T) {
	_, write, run := setupEntityDocsFold(t)
	write("go.mod", "module qits.wohlben.eu/qits-sample-goservice\n\ngo 1.27.0\n")
	write("migrations/V0001__init.sql", "CREATE TABLE sample (id INT PRIMARY KEY);\n")
	write(ReleasePath, goServiceReleaseWithoutReports)
	write(DeploymentsPath, "application: other-app\n")

	code, _, errs := run()
	if code != 1 {
		t.Fatalf("expected refusal, got code=%d errs=%q", code, errs)
	}
	if !strings.Contains(errs, "they must move together (qits/other-app); ") ||
		!strings.Contains(errs, "contracts.entities") ||
		!strings.Contains(errs, "contracts.database") {
		t.Fatalf("expected both docker mismatch and entitydocs refusals joined by `; `, got %q", errs)
	}
}
