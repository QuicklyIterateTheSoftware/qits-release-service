package consistency

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupDeclaration(t *testing.T) {
	cases := []struct {
		name    string
		variant string
		ok      bool
	}{
		{"backup.yml", "", true},
		{"backup.edge.yml", "edge", true},
		{"backup.a.b.yml", "a.b", true},
		{"backup..yml", "", false},
		{"backup...yml", "", false},
		{"backup.a..b.yml", "", false},
		{"backup.yaml", "", false},
		{"backupx.yml", "", false},
		{"backup", "", false},
		{"backup.yml.bak", "", false},
		{"deployments.yml", "", false},
		{"endpoints.yml", "", false},
	}
	for _, c := range cases {
		variant, ok := BackupDeclaration(c.name)
		if ok != c.ok || variant != c.variant {
			t.Errorf("BackupDeclaration(%q) = (%q, %v), want (%q, %v)", c.name, variant, ok, c.variant, c.ok)
		}
	}
}

func TestBackupRefusalsValid(t *testing.T) {
	depWithVols := []byte("application: qits-photos\nvolumes: private:pictures:/pictures, private:thumbnails:/thumbnails, shared:qits_shared_m2:/m2:ro\n")
	depWithRO := []byte("application: qits-ro\nvolumes: private:data:/data:ro\n")
	depNoVols := []byte("application: qits-plain\n")

	cases := []struct {
		name    string
		file    string
		raw     string
		depName string
		depRaw  []byte
	}{
		{
			name:    "top-level backup false with reason",
			file:    "backup.yml",
			raw:     "backup: false\nreason: images and packages are built again from git\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
		},
		{
			name: "copies, databases true, and per-file policies",
			file: "backup.yml",
			raw: `copies: { daily: 7, weekly: 4 }
databases: true
files:
  pictures: { copies: { daily: 7, monthly: 12 } }
  thumbnails: { backup: false, reason: made again from the pictures }
`,
			depName: "deployments.yml",
			depRaw:  depWithVols,
		},
		{
			name: "databases object with backup false and reason",
			file: "backup.yml",
			raw: `databases:
  backup: false
  reason: ephemeral cache rebuilt on startup
`,
			depName: "deployments.yml",
			depRaw:  depNoVols,
		},
		{
			name: "databases object with copies including yearly",
			file: "backup.yml",
			raw: `databases:
  backup: true
  copies:
    daily: 7
    weekly: 4
    monthly: 12
    yearly: 2
`,
			depName: "deployments.yml",
			depRaw:  depNoVols,
		},
		{
			name:    "private volume mounted read-only",
			file:    "backup.yml",
			raw:     "files:\n  data: { copies: { daily: 3 } }\n",
			depName: "deployments.yml",
			depRaw:  depWithRO,
		},
		{
			name:    "empty or comment-only file",
			file:    "backup.yml",
			raw:     "# defaults apply\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
		},
		{
			name:    "variant backup validated against variant deployments",
			file:    "backup.edge.yml",
			raw:     "files:\n  data: { backup: false, reason: edge cache }\n",
			depName: "deployments.edge.yml",
			depRaw:  depWithRO,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := BackupRefusals(c.file, []byte(c.raw), c.depName, c.depRaw); len(got) > 0 {
				t.Fatalf("unexpected refusals: %v", got)
			}
		})
	}
}

func TestBackupRefusalsInvalid(t *testing.T) {
	depWithVols := []byte("application: qits-photos\nvolumes: private:pictures:/pictures, shared:qits_shared_m2:/m2:ro\n")
	depNoVols := []byte("application: qits-plain\n")

	cases := []struct {
		name    string
		file    string
		raw     string
		depName string
		depRaw  []byte
		wantSub string
	}{
		{
			name:    "backup.yml without deployments.yml",
			file:    "backup.yml",
			raw:     "backup: false\nreason: nothing\n",
			depName: "deployments.yml",
			depRaw:  nil,
			wantSub: ".config/qits/deployments.yml is not in the worktree",
		},
		{
			name:    "variant backup without variant deployments",
			file:    "backup.edge.yml",
			raw:     "backup: false\nreason: nothing\n",
			depName: "deployments.edge.yml",
			depRaw:  nil,
			wantSub: ".config/qits/deployments.edge.yml is not in the worktree",
		},
		{
			name:    "top-level backup false without reason",
			file:    "backup.yml",
			raw:     "backup: false\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "without a non-empty `reason`",
		},
		{
			name:    "top-level backup false with blank reason",
			file:    "backup.yml",
			raw:     "backup: false\nreason: \"   \"\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`reason` must be a non-empty string",
		},
		{
			name:    "top-level backup false with copies",
			file:    "backup.yml",
			raw:     "backup: false\nreason: rebuilt\ncopies: { daily: 7 }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "cannot also set `copies`",
		},
		{
			name:    "top-level backup false with databases",
			file:    "backup.yml",
			raw:     "backup: false\nreason: rebuilt\ndatabases: true\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "cannot also set `databases`",
		},
		{
			name:    "top-level backup false with files",
			file:    "backup.yml",
			raw:     "backup: false\nreason: rebuilt\nfiles:\n  pictures: { copies: { daily: 1 } }\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
			wantSub: "cannot also set `files`",
		},
		{
			name:    "top-level reason without backup false",
			file:    "backup.yml",
			raw:     "reason: not excluded\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "sets `reason` without `backup: false`",
		},
		{
			name:    "unknown top-level field",
			file:    "backup.yml",
			raw:     "retention: 7\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "unknown field `retention`",
		},
		{
			name:    "empty copies mapping",
			file:    "backup.yml",
			raw:     "copies: {}\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "must specify at least one unit",
		},
		{
			name:    "null copies",
			file:    "backup.yml",
			raw:     "copies:\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`copies` must be a mapping",
		},
		{
			name:    "copies with zero",
			file:    "backup.yml",
			raw:     "copies: { daily: 0 }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`copies.daily` must be a positive integer",
		},
		{
			name:    "copies with negative",
			file:    "backup.yml",
			raw:     "copies: { weekly: -2 }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`copies.weekly` must be a positive integer",
		},
		{
			name:    "copies with string number",
			file:    "backup.yml",
			raw:     "copies: { daily: \"7\" }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`copies.daily` must be a positive integer",
		},
		{
			name:    "copies with unknown unit",
			file:    "backup.yml",
			raw:     "copies: { hourly: 12 }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "unknown unit `hourly`",
		},
		{
			name:    "databases false shorthand without reason",
			file:    "backup.yml",
			raw:     "databases: false\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`databases: false` needs a reason",
		},
		{
			name:    "databases mapping backup false without reason",
			file:    "backup.yml",
			raw:     "databases: { backup: false }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`databases` sets `backup: false` without a non-empty `reason`",
		},
		{
			name:    "databases mapping backup false with copies",
			file:    "backup.yml",
			raw:     "databases: { backup: false, reason: cache, copies: { daily: 1 } }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`databases` sets `backup: false` and cannot also set `copies`",
		},
		{
			name:    "databases mapping reason without backup false",
			file:    "backup.yml",
			raw:     "databases: { backup: true, reason: why }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`databases` sets `reason` without `backup: false`",
		},
		{
			name:    "databases mapping unknown field",
			file:    "backup.yml",
			raw:     "databases: { extra: true }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "`databases` has unknown field `extra`",
		},
		{
			name:    "files references unknown volume",
			file:    "backup.yml",
			raw:     "files:\n  unknown: { copies: { daily: 3 } }\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
			wantSub: "`files.unknown` is not a private volume declared in .config/qits/deployments.yml (declared private volumes: `pictures`)",
		},
		{
			name:    "files references shared volume",
			file:    "backup.yml",
			raw:     "files:\n  qits_shared_m2: { backup: false, reason: shared }\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
			wantSub: "`files.qits_shared_m2` is not a private volume declared in .config/qits/deployments.yml",
		},
		{
			name:    "files references volume when deployments declares none",
			file:    "backup.yml",
			raw:     "files:\n  data: { copies: { daily: 3 } }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "it declares no private volumes",
		},
		{
			name:    "files entry backup false without reason",
			file:    "backup.yml",
			raw:     "files:\n  pictures: { backup: false }\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
			wantSub: "`files.pictures` sets `backup: false` without a non-empty `reason`",
		},
		{
			name:    "files entry backup false with copies",
			file:    "backup.yml",
			raw:     "files:\n  pictures: { backup: false, reason: cache, copies: { daily: 2 } }\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
			wantSub: "`files.pictures` sets `backup: false` and cannot also set `copies`",
		},
		{
			name:    "files entry unknown field",
			file:    "backup.yml",
			raw:     "files:\n  pictures: { bogus: 1 }\n",
			depName: "deployments.yml",
			depRaw:  depWithVols,
			wantSub: "`files.pictures` has unknown field `bogus`",
		},
		{
			name:    "non-mapping root",
			file:    "backup.yml",
			raw:     "- daily: 7\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "must be a YAML mapping",
		},
		{
			name:    "malformed YAML",
			file:    "backup.yml",
			raw:     "copies: [unclosed\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "does not parse",
		},
		{
			name:    "multi-document YAML",
			file:    "backup.yml",
			raw:     "copies: { daily: 7 }\n---\ncopies: { daily: 3 }\n",
			depName: "deployments.yml",
			depRaw:  depNoVols,
			wantSub: "single YAML document",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(BackupRefusals(c.file, []byte(c.raw), c.depName, c.depRaw), "; ")
			if got == "" {
				t.Fatalf("expected refusal containing %q, got none", c.wantSub)
			}
			if !strings.Contains(got, c.wantSub) {
				t.Fatalf("got  %q\nwant substring %q", got, c.wantSub)
			}
		})
	}
}

func TestTheCommandWithBackup(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	write := func(rel string, content string) {
		t.Helper()
		p := filepath.Join(fold, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": repo}
	run := func() (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		return code, out.String(), errs.String()
	}

	write(ReleasePath, string(release("qits/foo", "")))
	write(DeploymentsPath, "application: foo\nvolumes: private:data:/data\n")
	write(ConfigDir+"/backup.yml", "copies: { daily: 7 }\nfiles:\n  data: { copies: { daily: 14 } }\n")

	if code, out, errs := run(); code != 0 || !strings.Contains(out, "every backup declaration is valid") {
		t.Fatalf("valid backup.yml: code=%d out=%q errs=%q", code, out, errs)
	}

	// Unknown volume in backup.yml is refused.
	write(ConfigDir+"/backup.yml", "files:\n  missing: { copies: { daily: 7 } }\n")
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "`files.missing` is not a private volume") {
		t.Fatalf("unknown volume: code=%d errs=%q", code, errs)
	}

	// Restore valid backup.yml and add an invalid variant backup.edge.yml without deployments.edge.yml.
	write(ConfigDir+"/backup.yml", "backup: false\nreason: rebuilt from git\n")
	write(ConfigDir+"/backup.edge.yml", "copies: { daily: 7 }\n")
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, ".config/qits/deployments.edge.yml is not in the worktree") {
		t.Fatalf("variant without deployments.edge.yml: code=%d errs=%q", code, errs)
	}

	// Add deployments.edge.yml matching backup.edge.yml.
	write(ConfigDir+"/deployments.edge.yml", "application: foo-edge\nvolumes: private:cache:/cache\n")
	write(ConfigDir+"/backup.edge.yml", "files:\n  cache: { backup: false, reason: edge cache }\n")
	if code, out, errs := run(); code != 0 || !strings.Contains(out, "every backup declaration is valid") {
		t.Fatalf("valid variant: code=%d out=%q errs=%q", code, out, errs)
	}
}
