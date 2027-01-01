package archetypes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// qits-6145: app and spa-frontend automatically pass --stats-json to Angular
// CLI builds (both ng build and node .../ng.js build) while leaving non-Angular
// and custom build scripts untouched.
func TestAngularArchetypesPassStatsJsonAutomatically(t *testing.T) {
	cases := []struct {
		name        string
		archetype   string
		lock        string
		tool        string
		angularJSON bool
		angularPkg  bool
		buildScript string
		wantBuild   string
	}{
		{
			name:        "app pnpm ng.js build",
			archetype:   "app",
			lock:        "pnpm-lock.yaml",
			tool:        "pnpm",
			angularJSON: true,
			angularPkg:  true,
			buildScript: "NG_BUILD_PARALLEL_TS=0 node --max-old-space-size=3072 node_modules/@angular/cli/bin/ng.js build",
			wantBuild:   "run build --stats-json",
		},
		{
			name:        "app npm ng build",
			archetype:   "app",
			lock:        "package-lock.json",
			tool:        "npm",
			angularJSON: true,
			angularPkg:  true,
			buildScript: "ng build --configuration production",
			wantBuild:   "run build -- --stats-json",
		},
		{
			name:        "app non-angular vite build",
			archetype:   "app",
			lock:        "pnpm-lock.yaml",
			tool:        "pnpm",
			angularJSON: false,
			angularPkg:  false,
			buildScript: "vite build",
			wantBuild:   "run build",
		},
		{
			name:        "app chained build script untouched",
			archetype:   "app",
			lock:        "pnpm-lock.yaml",
			tool:        "pnpm",
			angularJSON: true,
			angularPkg:  true,
			buildScript: "ng build && node scripts/postbuild.mjs",
			wantBuild:   "run build",
		},
		{
			name:        "app already passing stats-json untouched",
			archetype:   "app",
			lock:        "pnpm-lock.yaml",
			tool:        "pnpm",
			angularJSON: true,
			angularPkg:  true,
			buildScript: "ng build --stats-json",
			wantBuild:   "run build",
		},
		{
			name:        "spa-frontend npm ng build",
			archetype:   "spa-frontend",
			lock:        "package-lock.json",
			tool:        "npm",
			angularJSON: true,
			angularPkg:  true,
			buildScript: "ng build",
			wantBuild:   "run build -- --stats-json",
		},
		{
			name:        "spa-frontend without @angular/build untouched",
			archetype:   "spa-frontend",
			lock:        "package-lock.json",
			tool:        "npm",
			angularJSON: true,
			angularPkg:  false,
			buildScript: "ng build",
			wantBuild:   "run build",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := Plan([]byte("archetype: "+tc.archetype+"\n"), nil, false)
			if err != nil {
				t.Fatal(err)
			}
			step, _ := planStep(t, plan, dsl.Build, "build and test")
			dir := repoDir(t, "archetype: "+tc.archetype+"\n", false)
			bin := fakeTools(t, "npm", "pnpm")

			if err := os.WriteFile(filepath.Join(dir, tc.lock), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			pkg, _ := json.Marshal(map[string]any{
				"name":    "example-app",
				"scripts": map[string]string{"build": tc.buildScript},
			})
			if err := os.WriteFile(filepath.Join(dir, "package.json"), pkg, 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.angularJSON {
				if err := os.WriteFile(filepath.Join(dir, "angular.json"), []byte(`{"version":1}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.angularPkg {
				p := filepath.Join(dir, "node_modules", "@angular", "build")
				if err := os.MkdirAll(p, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(p, "package.json"), []byte(`{"name":"@angular/build"}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			if out, _, err := tryStep(t, step, dir, bin); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			b, err := os.ReadFile(filepath.Join(bin, tc.tool+".calls"))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			got := strings.TrimPrefix(lines[len(lines)-1], dir+": ")
			if got != tc.wantBuild {
				t.Errorf("build call = %q, want %q\nall calls:\n%s", got, tc.wantBuild, b)
			}
		})
	}
}
