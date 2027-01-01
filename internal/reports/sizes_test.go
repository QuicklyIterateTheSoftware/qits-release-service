package reports

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

func gzipSize(t *testing.T, s string) int64 {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return int64(buf.Len())
}

func TestAngularEsbuildSizeParser(t *testing.T) {
	mainJS := strings.Repeat("console.log('main');", 40)
	sharedJS := strings.Repeat("export const shared=1;", 20)
	lazyJS := strings.Repeat("export const lazy=2;", 25)
	stylesCSS := strings.Repeat("body{color:black}", 15)
	swaggerCSS := strings.Repeat(".swagger-ui{margin:0}", 10)
	logoSVG := "<svg><circle r='10'/></svg>"
	serverMJS := strings.Repeat("export function reqHandler(){}", 30)

	meta := fmt.Sprintf(`{
		"inputs": {"src/main.ts": {"bytes": 100}},
		"outputs": {
			"main-ABC12345.js": {
				"bytes": %d,
				"entryPoint": "/work/repo/src/main.ts",
				"imports": [
					{"path": "chunk-SHRD1234.js", "kind": "import-statement"},
					{"path": "chunk-LAZY5678.js", "kind": "dynamic-import"}
				],
				"inputs": {
					"/work/repo/src/main.ts": {"bytesInOutput": 120},
					"/work/repo/src/app/patterns/release-requests/release-sizes.ts": {"bytesInOutput": 280},
					"/work/repo/node_modules/.pnpm/@angular+core@22.2.2/node_modules/@angular/core/fesm2022/core.mjs": {"bytesInOutput": 400}
				}
			},
			"chunk-SHRD1234.js": {
				"bytes": %d,
				"imports": [],
				"inputs": {
					"node_modules/rxjs/dist/esm/internal/Observable.js": {"bytesInOutput": 440}
				}
			},
			"chunk-LAZY5678.js": {
				"bytes": %d,
				"entryPoint": "src/app/pages/settings/settings.routes.ts",
				"imports": [],
				"inputs": {
					"src/app/pages/settings/settings.page.ts": {"bytesInOutput": 500}
				}
			},
			"styles-7X4K2M9P.css": {
				"bytes": %d,
				"entryPoint": "angular:styles/global:styles",
				"imports": [
					{"path": "media/logo-a1b2c3d4.svg", "kind": "url-token"}
				],
				"inputs": {
					"src/styles.css": {"bytesInOutput": 255}
				}
			},
			"swagger-ui-99887766.css": {
				"bytes": %d,
				"entryPoint": "angular:styles/global:swagger-ui",
				"imports": [],
				"inputs": {
					"node_modules/swagger-ui-dist/swagger-ui.css": {"bytesInOutput": 210}
				}
			},
			"media/logo-a1b2c3d4.svg": {
				"bytes": %d,
				"imports": [],
				"inputs": {}
			},
			"server/server.mjs": {
				"bytes": %d,
				"entryPoint": "src/server.ts",
				"imports": [],
				"inputs": {
					"node_modules/@angular/ssr/fesm2022/ssr.mjs": {"bytesInOutput": 700},
					"src/server.ts": {"bytesInOutput": 200}
				}
			},
			"main-ABC12345.js.map": {
				"bytes": 999999,
				"imports": [],
				"inputs": {}
			}
		}
	}`, len(mainJS), len(sharedJS), len(lazyJS), len(stylesCSS), len(swaggerCSS), len(logoSVG), len(serverMJS))

	angularJSON := `{
		"projects": {
			"app": {
				"architect": {
					"build": {
						"options": {
							"styles": [
								"src/styles.css",
								{"input": "node_modules/swagger-ui-dist/swagger-ui.css", "bundleName": "swagger-ui", "inject": false}
							]
						}
					}
				}
			}
		}
	}`

	fsys := fstest.MapFS{
		"angular.json":                             file(angularJSON),
		"dist/app/stats.json":                      file(meta),
		"dist/app/browser/main-ABC12345.js":        file(mainJS),
		"dist/app/browser/chunk-SHRD1234.js":       file(sharedJS),
		"dist/app/browser/chunk-LAZY5678.js":       file(lazyJS),
		"dist/app/browser/styles-7X4K2M9P.css":     file(stylesCSS),
		"dist/app/browser/swagger-ui-99887766.css": file(swaggerCSS),
		"dist/app/browser/media/logo-a1b2c3d4.svg": file(logoSVG),
		"dist/app/server/server.mjs":               file(serverMJS),
		"node_modules/ignored/dist/pkg/stats.json": file(`{"outputs":{"x.js":{"bytes":1}}}`),
	}

	full := &Full{Worktree: "/work/repo"}
	var warned []string
	summary := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || summary.Warnings != 0 {
		t.Fatalf("unexpected warnings: %v", warned)
	}
	if summary.Sizes == nil || summary.Sizes.Producer != "angular-esbuild" || summary.Sizes.Entries != 7 {
		t.Fatalf("summary sizes: %+v", summary.Sizes)
	}
	lines := strings.Join(summary.Lines(), "\n")
	if !strings.Contains(lines, "build-sizes: collected (angular-esbuild, 7 entries,") {
		t.Fatalf("missing build-sizes line:\n%s", lines)
	}

	r, err := full.finish(summary)
	if err != nil {
		t.Fatal(err)
	}
	sz := r.Sizes
	if sz == nil || sz.Producer != "angular-esbuild" {
		t.Fatalf("full sizes: %+v", sz)
	}

	byFile := map[string]apigen.BuildSizeEntryDto{}
	for _, e := range sz.Entries {
		byFile[e.File] = e
	}
	check := func(filePath, wantName, wantCat string, wantRaw, wantGzip int64) {
		t.Helper()
		e, ok := byFile[filePath]
		if !ok {
			t.Fatalf("missing entry %q in %v", filePath, sz.Entries)
		}
		if e.Name != wantName || e.Category != wantCat || e.RawBytes != wantRaw {
			t.Errorf("%s: got name=%q cat=%q raw=%d; want %q %q %d", filePath, e.Name, e.Category, e.RawBytes, wantName, wantCat, wantRaw)
		}
		if e.CompressedBytes == nil || *e.CompressedBytes != wantGzip {
			t.Errorf("%s: got gzip=%v, want %d", filePath, e.CompressedBytes, wantGzip)
		}
	}

	check("browser/main-ABC12345.js", "main.js", "initial", int64(len(mainJS)), gzipSize(t, mainJS))
	check("browser/chunk-SHRD1234.js", "chunk.js", "initial", int64(len(sharedJS)), gzipSize(t, sharedJS))
	check("browser/styles-7X4K2M9P.css", "styles.css", "initial", int64(len(stylesCSS)), gzipSize(t, stylesCSS))
	check("browser/chunk-LAZY5678.js", "settings.routes.js", "lazy", int64(len(lazyJS)), gzipSize(t, lazyJS))
	check("browser/swagger-ui-99887766.css", "swagger-ui.css", "lazy", int64(len(swaggerCSS)), gzipSize(t, swaggerCSS))
	check("browser/media/logo-a1b2c3d4.svg", "media/logo.svg", "asset", int64(len(logoSVG)), gzipSize(t, logoSVG))
	check("server/server.mjs", "server/server.mjs", "server", int64(len(serverMJS)), gzipSize(t, serverMJS))

	// Check normalized paths and groups on main.js.
	mainEntry := byFile["browser/main-ABC12345.js"]
	if mainEntry.EntryPoint != "src/main.ts" {
		t.Errorf("entryPoint = %q, want src/main.ts", mainEntry.EntryPoint)
	}
	wantGroups := map[string]string{
		"node_modules/.pnpm/@angular+core@22.2.2/node_modules/@angular/core/fesm2022/core.mjs": "@angular/core",
		"src/app/patterns/release-requests/release-sizes.ts":                                   "src/app/patterns",
		"src/main.ts": "src",
	}
	for _, in := range mainEntry.Inputs {
		if want, ok := wantGroups[in.Path]; !ok || in.Group != want {
			t.Errorf("input %+v, want group %q", in, want)
		}
		delete(wantGroups, in.Path)
	}
	if len(wantGroups) != 0 {
		t.Errorf("missing inputs: %v", wantGroups)
	}

	// Categories sorted deterministically: initial, lazy, asset, server.
	var cats []string
	for _, c := range sz.Categories {
		cats = append(cats, c.Category)
	}
	if strings.Join(cats, ",") != "initial,lazy,asset,server" {
		t.Errorf("categories = %v", cats)
	}

	// Compact summary preserves all unique (category, name) entries without inputs.
	compact := BuildCompactSizeSummary(sz)
	if compact.Totals.RawBytes != sz.Totals.RawBytes || len(compact.Entries) != 7 {
		t.Fatalf("compact summary: %+v", compact)
	}
}

func TestAngularEsbuildMissingEmittedFilesAndMalformedStats(t *testing.T) {
	// Missing emitted files on disk leave compressedBytes nil without warning.
	fsys := fstest.MapFS{
		"dist/stats.json": file(`{"outputs":{"main-ABC12345.js":{"bytes":500,"entryPoint":"src/main.ts","imports":[],"inputs":{"src/main.ts":{"bytesInOutput":500}}}}}`),
	}
	full := &Full{}
	var warned []string
	s := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || s.Sizes == nil || s.Sizes.CompressedBytes != nil {
		t.Fatalf("missing emitted file: warned=%v sizes=%+v", warned, s.Sizes)
	}
	if full.report.Sizes.Entries[0].CompressedBytes != nil || full.report.Sizes.Totals.CompressedBytes != nil {
		t.Fatalf("expected nil compressedBytes: %+v", full.report.Sizes)
	}

	// Malformed or non-metafile stats.json files warn and skip without failing.
	for name, content := range map[string]string{
		"invalid json":    `{broken`,
		"not an object":   `[]`,
		"missing outputs": `{"inputs":{}}`,
		"empty outputs":   `{"outputs":{}}`,
		"trailing tokens": `{"outputs":{"a.js":{"bytes":1}}} {}`,
		"too deep":        strings.Repeat(`{"a":`, maxNesting+5) + `1` + strings.Repeat(`}`, maxNesting+5),
	} {
		var w []string
		got := Collect(fstest.MapFS{"dist/app/stats.json": file(content)}, func(msg string) { w = append(w, msg) })
		if got.Sizes != nil || got.Warnings != 1 || len(w) != 1 {
			t.Errorf("%s: sizes=%+v warnings=%d warned=%v", name, got.Sizes, got.Warnings, w)
		}
	}
}

func TestSizeCapsRollUpTailIntoRemainder(t *testing.T) {
	// Build a single entry with more than maxSizeInputsPerEntry inputs.
	inputs := make([]apigen.BuildSizeInputDto, maxSizeInputsPerEntry+50)
	var wantSum int64
	for i := range inputs {
		b := int64(len(inputs) - i)
		wantSum += b
		inputs[i] = apigen.BuildSizeInputDto{
			Path:  fmt.Sprintf("src/app/mod/file-%04d.ts", i),
			Group: "src/app/mod",
			Bytes: b,
		}
	}
	sz := finalizeSizes("angular-esbuild", []apigen.BuildSizeEntryDto{{
		Name:     "main.js",
		File:     "browser/main-ABC12345.js",
		Category: "initial",
		RawBytes: wantSum,
		Inputs:   inputs,
	}}, maxSizeReportBytes)

	if len(sz.Entries) != 1 || len(sz.Entries[0].Inputs) != maxSizeInputsPerEntry {
		t.Fatalf("entries=%d inputs=%d", len(sz.Entries), len(sz.Entries[0].Inputs))
	}
	if sz.Entries[0].TruncatedInputs != 51 {
		t.Fatalf("truncatedInputs=%d, want 51", sz.Entries[0].TruncatedInputs)
	}
	last := sz.Entries[0].Inputs[len(sz.Entries[0].Inputs)-1]
	if last.Path != remainderLabel || last.Group != remainderLabel {
		t.Fatalf("last input=%+v, want %q", last, remainderLabel)
	}
	var gotSum int64
	for _, in := range sz.Entries[0].Inputs {
		gotSum += in.Bytes
	}
	if gotSum != wantSum {
		t.Fatalf("input byte sum=%d, want %d", gotSum, wantSum)
	}

	// Strict byte cap shrinks inputs into remainder while preserving serialized size <= limit.
	tight := finalizeSizes("angular-esbuild", []apigen.BuildSizeEntryDto{{
		Name:     "main.js",
		File:     "browser/main-ABC12345.js",
		Category: "initial",
		RawBytes: wantSum,
		Inputs:   inputs,
	}}, 2048)
	if n := sizeOf(tight); n > 2048 {
		t.Fatalf("serialized size %d exceeds tight limit 2048", n)
	}
	if tight.Entries[0].TruncatedInputs == 0 {
		t.Fatalf("expected truncatedInputs > 0 under tight limit")
	}
	var tightSum int64
	for _, in := range tight.Entries[0].Inputs {
		tightSum += in.Bytes
	}
	if len(tight.Entries[0].Inputs) > 0 && tightSum != wantSum {
		t.Fatalf("tight input sum=%d, want %d", tightSum, wantSum)
	}

	// More than maxSizeEntries entries fold into a single remainder entry preserving total rawBytes.
	many := make([]apigen.BuildSizeEntryDto, maxSizeEntries+20)
	var totalRaw int64
	for i := range many {
		raw := int64(1000 + i)
		totalRaw += raw
		many[i] = apigen.BuildSizeEntryDto{
			Name:     fmt.Sprintf("chunk-%04d.js", i),
			File:     fmt.Sprintf("browser/chunk-%04d.js", i),
			Category: "lazy",
			RawBytes: raw,
			Inputs:   []apigen.BuildSizeInputDto{},
		}
	}
	capped := finalizeSizes("angular-esbuild", many, maxSizeReportBytes)
	if len(capped.Entries) != maxSizeEntries || capped.Totals.RawBytes != totalRaw {
		t.Fatalf("capped entries=%d total=%d want %d", len(capped.Entries), capped.Totals.RawBytes, totalRaw)
	}
	if capped.Entries[len(capped.Entries)-1].Name != remainderLabel {
		t.Fatalf("last entry=%+v", capped.Entries[len(capped.Entries)-1])
	}
}

func TestReceiveSizesValidationAndRedaction(t *testing.T) {
	secret := "qits_" + "tok_" + strings.Repeat("z", 40)
	good := fmt.Sprintf(`{"tests":[],"warnings":0,"sizes":{"producer":"angular-esbuild","totals":{"rawBytes":100,"compressedBytes":40},"categories":[{"category":"initial","rawBytes":100,"compressedBytes":40,"count":1}],"entries":[{"name":"main.js","file":"browser/main-%s.js","category":"initial","rawBytes":100,"compressedBytes":40,"entryPoint":"src/main.ts","inputs":[{"path":"src/main.ts","group":"src","bytes":100}],"truncatedInputs":0}]}}`, secret)
	got, err := Read(strings.NewReader(good), false)
	if err != nil {
		t.Fatalf("valid sizes rejected: %v", err)
	}
	if got.Sizes == nil || strings.Contains(got.Sizes.Entries[0].File, secret) {
		t.Fatalf("expected redacted file, got %+v", got.Sizes)
	}

	for name, bad := range map[string]string{
		"negative total":      `{"tests":[],"warnings":0,"sizes":{"producer":"p","totals":{"rawBytes":-1,"compressedBytes":null},"categories":[],"entries":[]}}`,
		"negative compressed": `{"tests":[],"warnings":0,"sizes":{"producer":"p","totals":{"rawBytes":10,"compressedBytes":-5},"categories":[],"entries":[]}}`,
		"negative category":   `{"tests":[],"warnings":0,"sizes":{"producer":"p","totals":{"rawBytes":10,"compressedBytes":null},"categories":[{"category":"initial","rawBytes":10,"compressedBytes":null,"count":-1}],"entries":[]}}`,
		"negative entry":      `{"tests":[],"warnings":0,"sizes":{"producer":"p","totals":{"rawBytes":10,"compressedBytes":null},"categories":[],"entries":[{"name":"a","file":"a","category":"initial","rawBytes":-1,"compressedBytes":null,"entryPoint":"","inputs":[],"truncatedInputs":0}]}}`,
		"negative input":      `{"tests":[],"warnings":0,"sizes":{"producer":"p","totals":{"rawBytes":10,"compressedBytes":null},"categories":[],"entries":[{"name":"a","file":"a","category":"initial","rawBytes":10,"compressedBytes":null,"entryPoint":"","inputs":[{"path":"a","group":"g","bytes":-2}],"truncatedInputs":0}]}}`,
		"unknown field":       `{"tests":[],"warnings":0,"sizes":{"producer":"p","extra":1,"totals":{"rawBytes":0,"compressedBytes":null},"categories":[],"entries":[]}}`,
	} {
		if _, err := Read(strings.NewReader(bad), false); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}

	// Summary Parse round-trip with Sizes populated.
	comp := int64(40)
	s := Summary{Sizes: &SizesSummary{Producer: "angular-esbuild", Entries: 1, RawBytes: 100, CompressedBytes: &comp}}
	raw, _ := json.Marshal(s)
	parsed, ok := Parse(SummaryPrefix + string(raw))
	if !ok || parsed.Sizes == nil || parsed.Sizes.RawBytes != 100 || parsed.Sizes.CompressedBytes == nil || *parsed.Sizes.CompressedBytes != 40 {
		t.Fatalf("Parse summary with sizes: ok=%v got=%+v", ok, parsed.Sizes)
	}
}

func TestStripContentHashAndDeriveGroup(t *testing.T) {
	for in, want := range map[string]string{
		"main-ABC12345.js":                "main.js",
		"browser/main-ABC12345.js":        "main.js",
		"styles-7X4K2M9P.css":             "styles.css",
		"swagger-ui-7X4K2M9P.css":         "swagger-ui.css",
		"media/logo-a1b2c3d4.svg":         "media/logo.svg",
		"chunk-WgH4fXoK.js":               "chunk.js",
		"chunk-BE5Tco5_.js":               "chunk.js",
		"chunk--dirp7TD.js":               "chunk.js",
		"chunk-7-xQ_EJn.js":               "chunk.js",
		"chunk-BUv07Mz-.js":               "chunk.js",
		"chunk-BGHGtsTg.js":               "chunk.js",
		"chunk-BdooqScg.js":               "chunk.js",
		"chunk-BffjoSL-.js":               "chunk.js",
		"chunk-C_jhegho.js":               "chunk.js",
		"chunk-fganj28e.js":               "chunk.js",
		"chunk-_QtgM0sD.js":               "chunk.js",
		"chunk-abcdefgh.js":               "chunk.js",
		"browser/chunk-7-xQ_EJn.js":       "chunk.js",
		"feature-WgH4fXoK.js":             "feature.js",
		"vendor-polyfill.js":              "vendor-polyfill.js",
		"main-app.js":                     "main-app.js",
		"app-component.js":                "app-component.js",
		"browser/app-polyfills.js":        "app-polyfills.js",
		"angular-app-manifest.mjs":        "angular-app-manifest.mjs",
		"angular-app-engine-manifest.mjs": "angular-app-engine-manifest.mjs",
		"apple-touch-icon.png":            "apple-touch-icon.png",
		"ngsw-worker.js":                  "ngsw-worker.js",
		"safety-worker.js":                "safety-worker.js",
		"swagger-ui.css":                  "swagger-ui.css",
		"app-Settings.js":                 "app-Settings.js",
		"foo-bar-bazz.js":                 "foo-bar-bazz.js",
	} {
		if got := logicalOutputName(in, false); got != want {
			t.Errorf("logicalOutputName(%q, false) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"server.mjs":                   "server/server.mjs",
		"main.server.mjs":              "server/main.server.mjs",
		"chunk-4TKHJ5WF.mjs":           "server/chunk.mjs",
		"server/server.mjs":            "server/server.mjs",
		"server/chunk-7X4K2M9P.mjs":    "server/chunk.mjs",
		"assets-chunks/a-WgH4fXoK.mjs": "server/assets-chunks/a.mjs",
	} {
		if got := logicalOutputName(in, true); got != want {
			t.Errorf("logicalOutputName(%q, true) = %q, want %q", in, got, want)
		}
	}

	for in, want := range map[string]string{
		"node_modules/@angular/core/fesm2022/core.mjs":                                     "@angular/core",
		"node_modules/.pnpm/@angular+common@22.0.0/node_modules/@angular/common/index.mjs": "@angular/common",
		"node_modules/rxjs/dist/esm/index.js":                                              "rxjs",
		"src/app/patterns/release-requests/release-sizes.ts":                               "src/app/patterns",
		"src/app/app.ts":               "src/app",
		"src/main.ts":                  "src",
		"angular:styles/global:styles": "angular",
		"index.ts":                     ".",
	} {
		if got := deriveInputGroup(in); got != want {
			t.Errorf("deriveInputGroup(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAngular22SplitBrowserAndServerStats(t *testing.T) {
	mainJS := strings.Repeat("console.log('main');", 40)
	initChunkJS := strings.Repeat("export const init=1;", 20)
	lazyDashJS := strings.Repeat("export const lazy1=1;", 22)
	lazyUnderscoreJS := strings.Repeat("export const lazy2=2;", 18)
	stylesCSS := strings.Repeat("body{color:black}", 15)
	swaggerCSS := strings.Repeat(".swagger-ui{margin:0}", 12)
	logoSVG := "<svg><circle r='10'/></svg>"
	serverMJS := strings.Repeat("export function reqHandler(){}", 30)
	mainServerMJS := strings.Repeat("export default bootstrap;", 25)
	serverChunkMJS := strings.Repeat("export const srvChunk=1;", 16)
	alreadyPrefixedMJS := strings.Repeat("export const prefixed=1;", 14)

	browserMeta := fmt.Sprintf(`{
		"inputs": {"src/main.ts": {"bytes": 100}},
		"outputs": {
			"main-DMZWBZAG.js": {
				"bytes": %d,
				"entryPoint": "/work/repo/src/main.ts",
				"imports": [
					{"path": "chunk-WgH4fXoK.js", "kind": "import-statement"},
					{"path": "chunk--dirp7TD.js", "kind": "dynamic-import"},
					{"path": "chunk-7-xQ_EJn.js", "kind": "dynamic-import"}
				],
				"inputs": {
					"/work/repo/src/main.ts": {"bytesInOutput": 300}
				}
			},
			"chunk-WgH4fXoK.js": {
				"bytes": %d,
				"imports": [],
				"inputs": {
					"node_modules/@angular/core/fesm2022/core.mjs": {"bytesInOutput": 400}
				}
			},
			"chunk--dirp7TD.js": {
				"bytes": %d,
				"imports": [],
				"inputs": {
					"src/app/pages/a/a.page.ts": {"bytesInOutput": 420}
				}
			},
			"chunk-7-xQ_EJn.js": {
				"bytes": %d,
				"imports": [],
				"inputs": {
					"src/app/pages/b/b.page.ts": {"bytesInOutput": 360}
				}
			},
			"styles-ZREEIJR6.css": {
				"bytes": %d,
				"entryPoint": "angular:styles/global:styles",
				"imports": [],
				"inputs": {
					"src/styles.css": {"bytesInOutput": 255}
				}
			},
			"swagger-ui.css": {
				"bytes": %d,
				"entryPoint": "angular:styles/global:swagger-ui",
				"imports": [],
				"inputs": {
					"node_modules/swagger-ui-dist/swagger-ui.css": {"bytesInOutput": 240}
				}
			},
			"media/logo-a1b2c3d4.svg": {
				"bytes": %d,
				"imports": [],
				"inputs": {}
			}
		}
	}`, len(mainJS), len(initChunkJS), len(lazyDashJS), len(lazyUnderscoreJS), len(stylesCSS), len(swaggerCSS), len(logoSVG))

	serverMeta := fmt.Sprintf(`{
		"inputs": {"src/server.ts": {"bytes": 100}},
		"outputs": {
			"server.mjs": {
				"bytes": %d,
				"entryPoint": "/work/repo/src/server.ts",
				"imports": [{"path": "chunk-4TKHJ5WF.mjs", "kind": "import-statement"}],
				"inputs": {
					"/work/repo/src/server.ts": {"bytesInOutput": 500}
				}
			},
			"main.server.mjs": {
				"bytes": %d,
				"entryPoint": "src/main.server.ts",
				"imports": [],
				"inputs": {
					"src/main.server.ts": {"bytesInOutput": 400}
				}
			},
			"chunk-4TKHJ5WF.mjs": {
				"bytes": %d,
				"imports": [],
				"inputs": {
					"node_modules/@angular/ssr/fesm2022/ssr.mjs": {"bytesInOutput": 350}
				}
			},
			"server/already-prefixed.mjs": {
				"bytes": %d,
				"imports": [],
				"inputs": {}
			},
			"missing-on-disk.mjs": {
				"bytes": 123,
				"imports": [],
				"inputs": {}
			}
		}
	}`, len(serverMJS), len(mainServerMJS), len(serverChunkMJS), len(alreadyPrefixedMJS))

	angularJSON := `{
		"projects": {
			"qits-landing-app": {
				"architect": {
					"build": {
						"options": {
							"styles": [
								"src/styles.css",
								{"input": "node_modules/swagger-ui-dist/swagger-ui.css", "bundleName": "swagger-ui", "inject": false}
							]
						}
					}
				}
			}
		}
	}`

	fsys := fstest.MapFS{
		"angular.json": file(angularJSON),
		"dist/qits-landing-app/browser-stats.json":              file(browserMeta),
		"dist/qits-landing-app/server-stats.json":               file(serverMeta),
		"dist/qits-landing-app/browser/main-DMZWBZAG.js":        file(mainJS),
		"dist/qits-landing-app/browser/chunk-WgH4fXoK.js":       file(initChunkJS),
		"dist/qits-landing-app/browser/chunk--dirp7TD.js":       file(lazyDashJS),
		"dist/qits-landing-app/browser/chunk-7-xQ_EJn.js":       file(lazyUnderscoreJS),
		"dist/qits-landing-app/browser/styles-ZREEIJR6.css":     file(stylesCSS),
		"dist/qits-landing-app/browser/swagger-ui.css":          file(swaggerCSS),
		"dist/qits-landing-app/browser/media/logo-a1b2c3d4.svg": file(logoSVG),
		"dist/qits-landing-app/server/server.mjs":               file(serverMJS),
		"dist/qits-landing-app/server/main.server.mjs":          file(mainServerMJS),
		"dist/qits-landing-app/server/chunk-4TKHJ5WF.mjs":       file(serverChunkMJS),
		"dist/qits-landing-app/server/already-prefixed.mjs":     file(alreadyPrefixedMJS),
	}

	full := &Full{Worktree: "/work/repo"}
	var warned []string
	summary := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || summary.Warnings != 0 {
		t.Fatalf("unexpected warnings: %v", warned)
	}
	if summary.Sizes == nil || summary.Sizes.Producer != "angular-esbuild" || summary.Sizes.Entries != 12 {
		t.Fatalf("summary sizes: %+v", summary.Sizes)
	}
	r, err := full.finish(summary)
	if err != nil {
		t.Fatal(err)
	}
	sz := r.Sizes
	byFile := map[string]apigen.BuildSizeEntryDto{}
	for _, e := range sz.Entries {
		if strings.HasPrefix(e.Name, "qits-landing-app/") || strings.HasPrefix(e.File, "qits-landing-app/") {
			t.Errorf("single project with split metafiles should not prepend project dir: name=%q file=%q", e.Name, e.File)
		}
		if strings.HasPrefix(e.Name, "server/server/") || strings.HasPrefix(e.File, "server/server/") {
			t.Errorf("double server/ prefix: name=%q file=%q", e.Name, e.File)
		}
		byFile[e.File] = e
	}

	check := func(filePath, wantName, wantCat string, wantRaw int64, wantGzip *int64) {
		t.Helper()
		e, ok := byFile[filePath]
		if !ok {
			t.Fatalf("missing entry %q in %v", filePath, sz.Entries)
		}
		if e.Name != wantName || e.Category != wantCat || e.RawBytes != wantRaw {
			t.Errorf("%s: got name=%q cat=%q raw=%d; want %q %q %d", filePath, e.Name, e.Category, e.RawBytes, wantName, wantCat, wantRaw)
		}
		if wantGzip == nil {
			if e.CompressedBytes != nil {
				t.Errorf("%s: got gzip=%d, want nil", filePath, *e.CompressedBytes)
			}
		} else if e.CompressedBytes == nil || *e.CompressedBytes != *wantGzip {
			t.Errorf("%s: got gzip=%v, want %d", filePath, e.CompressedBytes, *wantGzip)
		}
	}
	ptr := func(v int64) *int64 { return &v }

	check("browser/main-DMZWBZAG.js", "main.js", "initial", int64(len(mainJS)), ptr(gzipSize(t, mainJS)))
	check("browser/chunk-WgH4fXoK.js", "chunk.js", "initial", int64(len(initChunkJS)), ptr(gzipSize(t, initChunkJS)))
	check("browser/chunk--dirp7TD.js", "chunk.js", "lazy", int64(len(lazyDashJS)), ptr(gzipSize(t, lazyDashJS)))
	check("browser/chunk-7-xQ_EJn.js", "chunk.js", "lazy", int64(len(lazyUnderscoreJS)), ptr(gzipSize(t, lazyUnderscoreJS)))
	check("browser/styles-ZREEIJR6.css", "styles.css", "initial", int64(len(stylesCSS)), ptr(gzipSize(t, stylesCSS)))
	check("browser/swagger-ui.css", "swagger-ui.css", "lazy", int64(len(swaggerCSS)), ptr(gzipSize(t, swaggerCSS)))
	check("browser/media/logo-a1b2c3d4.svg", "media/logo.svg", "asset", int64(len(logoSVG)), ptr(gzipSize(t, logoSVG)))
	check("server/server.mjs", "server/server.mjs", "server", int64(len(serverMJS)), ptr(gzipSize(t, serverMJS)))
	check("server/main.server.mjs", "server/main.server.mjs", "server", int64(len(mainServerMJS)), ptr(gzipSize(t, mainServerMJS)))
	check("server/chunk-4TKHJ5WF.mjs", "server/chunk.mjs", "server", int64(len(serverChunkMJS)), ptr(gzipSize(t, serverChunkMJS)))
	check("server/already-prefixed.mjs", "server/already-prefixed.mjs", "server", int64(len(alreadyPrefixedMJS)), ptr(gzipSize(t, alreadyPrefixedMJS)))
	check("server/missing-on-disk.mjs", "server/missing-on-disk.mjs", "server", 123, nil)
}

func TestAngular22AvoidsDoubleCountingStatsAndBrowserStats(t *testing.T) {
	browserMeta := `{"outputs":{"main-DMZWBZAG.js":{"bytes":1000,"entryPoint":"src/main.ts","imports":[],"inputs":{"src/main.ts":{"bytesInOutput":1000}}}}}`
	serverMeta := `{"outputs":{"server.mjs":{"bytes":500,"entryPoint":"src/server.ts","imports":[],"inputs":{"src/server.ts":{"bytesInOutput":500}}}}}`
	legacyMeta := `{"outputs":{"main-DMZWBZAG.js":{"bytes":1000,"entryPoint":"src/main.ts","imports":[],"inputs":{}},"server/server.mjs":{"bytes":500,"imports":[],"inputs":{}}}}`

	fsys := fstest.MapFS{
		"dist/app/browser-stats.json": file(browserMeta),
		"dist/app/server-stats.json":  file(serverMeta),
		"dist/app/stats.json":         file(legacyMeta),
	}
	full := &Full{}
	var warned []string
	summary := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || summary.Warnings != 0 {
		t.Fatalf("unexpected warnings: %v", warned)
	}
	if summary.Sizes == nil || summary.Sizes.Entries != 2 || summary.Sizes.RawBytes != 1500 {
		t.Fatalf("expected 2 entries / 1500 B without double-counting stats.json, got %+v", summary.Sizes)
	}

	// If browser-stats.json is malformed, warn on it and fall back to stats.json.
	fallbackFS := fstest.MapFS{
		"dist/app/browser-stats.json": file(`{broken`),
		"dist/app/stats.json":         file(browserMeta),
	}
	var fallbackWarned []string
	fallbackSummary := Collect(fallbackFS, func(w string) { fallbackWarned = append(fallbackWarned, w) })
	if len(fallbackWarned) != 1 || fallbackSummary.Sizes == nil || fallbackSummary.Sizes.Entries != 1 || fallbackSummary.Sizes.RawBytes != 1000 {
		t.Fatalf("fallback: warned=%v sizes=%+v", fallbackWarned, fallbackSummary.Sizes)
	}
}

func TestAngularEsbuildMultiProjectPrefix(t *testing.T) {
	mainA := "console.log('a');"
	serverA := "export const a=1;"
	mainB := "console.log('b');"

	fsys := fstest.MapFS{
		"dist/app-a/browser-stats.json":       file(fmt.Sprintf(`{"outputs":{"main-AAAAAAAA.js":{"bytes":%d,"entryPoint":"apps/a/main.ts","imports":[],"inputs":{}}}}`, len(mainA))),
		"dist/app-a/server-stats.json":        file(fmt.Sprintf(`{"outputs":{"server.mjs":{"bytes":%d,"entryPoint":"apps/a/server.ts","imports":[],"inputs":{}}}}`, len(serverA))),
		"dist/app-a/browser/main-AAAAAAAA.js": file(mainA),
		"dist/app-a/server/server.mjs":        file(serverA),
		"dist/app-b/browser-stats.json":       file(fmt.Sprintf(`{"outputs":{"main-BBBBBBBB.js":{"bytes":%d,"entryPoint":"apps/b/main.ts","imports":[],"inputs":{}}}}`, len(mainB))),
		"dist/app-b/browser/main-BBBBBBBB.js": file(mainB),
	}
	full := &Full{}
	var warned []string
	summary := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || summary.Sizes == nil || summary.Sizes.Entries != 3 {
		t.Fatalf("warned=%v sizes=%+v", warned, summary.Sizes)
	}
	r, err := full.finish(summary)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range r.Sizes.Entries {
		got[e.File] = e.Name + "|" + e.Category
	}
	want := map[string]string{
		"app-a/browser/main-AAAAAAAA.js": "app-a/main.js|initial",
		"app-a/server/server.mjs":        "app-a/server/server.mjs|server",
		"app-b/browser/main-BBBBBBBB.js": "app-b/main.js|initial",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("entry %q = %q, want %q (all=%v)", k, got[k], w, got)
		}
	}
}

func TestAngular22VirtualComponentStylesAndEmbeddedWorktreeSanitization(t *testing.T) {
	const worktree = "/workspace/agents/01a2d134-test/qits-landing-app"
	mainJS := strings.Repeat("console.log('main');", 30)
	stylesCSS := strings.Repeat("body{margin:0}", 20)
	lazyA := strings.Repeat("export const a=1;", 25)
	lazyB := strings.Repeat("export const b=2;", 18)

	// Build a metafile with:
	// - real JS & global CSS outputs emitted on disk
	// - virtual angular:styles/component: .css outputs NOT emitted on disk
	// - an unemitted angular:styles/ virtual .css output NOT emitted on disk
	// - embedded worktree path inside an angular:styles/component:... input on a JS chunk
	// - > maxSizeEntries lazy entries so "(other)" remainder is exercised too
	var outParts []string
	outParts = append(outParts, fmt.Sprintf(`"main-DMZWBZAG.js": {
		"bytes": %d,
		"entryPoint": %q,
		"imports": [{"path": "chunk-LAZY0001.js", "kind": "dynamic-import"}],
		"inputs": {
			%q: {"bytesInOutput": 300},
			%q: {"bytesInOutput": 120}
		}
	}`, len(mainJS), worktree+"/src/main.ts", worktree+"/src/main.ts",
		"angular:styles/component:css;b7d8e29e82d3f2d9;"+worktree+"/src/app/ui/components/work-refs/release-request-ref.ts"))
	outParts = append(outParts, fmt.Sprintf(`"styles-ZREEIJR6.css": {
		"bytes": %d,
		"entryPoint": "angular:styles/global:styles",
		"imports": [],
		"inputs": {%q: {"bytesInOutput": 200}}
	}`, len(stylesCSS), worktree+"/src/styles.css"))
	outParts = append(outParts, fmt.Sprintf(`"chunk-LAZY0001.js": {
		"bytes": %d,
		"entryPoint": %q,
		"imports": [],
		"inputs": {%q: {"bytesInOutput": 250}}
	}`, len(lazyA), worktree+"/src/app/routes/release-requests/release-request.page.ts",
		worktree+"/src/app/routes/release-requests/release-request.page.ts"))
	// Virtual Angular 22 component stylesheets (never emitted as .css files on disk).
	outParts = append(outParts, fmt.Sprintf(`"release-request-ref-W73YCECL.css": {
		"bytes": 2596,
		"imports": [],
		"inputs": {
			%q: {"bytesInOutput": 2596}
		}
	}`, "angular:styles/component:css;b7d8e29e82d3f2d9;"+worktree+"/src/app/ui/components/work-refs/release-request-ref.ts"))
	outParts = append(outParts, `"badge-EGAOBK5Y.css": {
		"bytes": 949,
		"entryPoint": "angular:styles/component:css;1122334455667788;/workspace/agents/01a2d134-test/qits-landing-app/src/app/ui/badge.ts",
		"imports": [],
		"inputs": {}
	}`)
	// Unemitted virtual angular:styles/ CSS output (non-component prefix).
	outParts = append(outParts, `"virtual-theme-ABCD1234.css": {
		"bytes": 300,
		"imports": [],
		"inputs": {
			"angular:styles/virtual:theme": {"bytesInOutput": 300}
		}
	}`)

	fsys := fstest.MapFS{
		"dist/app/browser/main-DMZWBZAG.js":    file(mainJS),
		"dist/app/browser/styles-ZREEIJR6.css": file(stylesCSS),
		"dist/app/browser/chunk-LAZY0001.js":   file(lazyA),
	}
	// Add enough real emitted lazy chunks so capEntries produces an "(other)" entry
	// and verify its compressedBytes remains populated (non-nil).
	for i := 0; i < maxSizeEntries+5; i++ {
		fname := fmt.Sprintf("extra-%04d-ABCD1234.js", i)
		outParts = append(outParts, fmt.Sprintf(`%q: {"bytes": %d, "imports": [], "inputs": {}}`, fname, len(lazyB)))
		fsys["dist/app/browser/"+fname] = file(lazyB)
	}
	browserMeta := `{"outputs":{` + strings.Join(outParts, ",") + `}}`
	fsys["dist/app/browser-stats.json"] = file(browserMeta)

	full := &Full{Worktree: worktree}
	var warned []string
	summary := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || summary.Warnings != 0 {
		t.Fatalf("unexpected warnings: %v", warned)
	}
	if summary.Sizes == nil || summary.Sizes.CompressedBytes == nil {
		t.Fatalf("expected non-nil summary CompressedBytes, got %+v", summary.Sizes)
	}
	r, err := full.finish(summary)
	if err != nil {
		t.Fatal(err)
	}
	sz := r.Sizes
	if sz == nil {
		t.Fatal("nil sizes")
	}
	if sz.Totals.CompressedBytes == nil || *sz.Totals.CompressedBytes <= 0 {
		t.Fatalf("totals.compressedBytes = %v, want non-nil > 0", sz.Totals.CompressedBytes)
	}
	wantRaw := int64(len(mainJS) + len(stylesCSS) + len(lazyA) + (maxSizeEntries+5)*len(lazyB))
	if sz.Totals.RawBytes != wantRaw {
		t.Errorf("totals.rawBytes = %d, want %d (virtual component CSS must not be double-counted)", sz.Totals.RawBytes, wantRaw)
	}
	catByName := map[string]apigen.BuildSizeCategoryDto{}
	for _, c := range sz.Categories {
		catByName[c.Category] = c
	}
	for _, catName := range []string{"initial", "lazy"} {
		c, ok := catByName[catName]
		if !ok {
			t.Fatalf("missing category %q in %+v", catName, sz.Categories)
		}
		if c.CompressedBytes == nil || *c.CompressedBytes <= 0 {
			t.Errorf("category %q compressedBytes = %v, want non-nil > 0", catName, c.CompressedBytes)
		}
	}
	// Verify "(other)" remainder entry exists and has non-nil gzip.
	foundOther := false
	for _, e := range sz.Entries {
		if strings.HasPrefix(e.Name, "release-request-ref") || strings.HasPrefix(e.Name, "badge") || strings.HasPrefix(e.Name, "virtual-theme") {
			t.Errorf("virtual Angular stylesheet should have been skipped: %+v", e)
		}
		if e.Name == remainderLabel {
			foundOther = true
			if e.CompressedBytes == nil || *e.CompressedBytes <= 0 {
				t.Errorf("(other) remainder compressedBytes = %v, want non-nil > 0", e.CompressedBytes)
			}
		}
	}
	if !foundOther {
		t.Fatalf("expected %q remainder entry when exceeding %d entries", remainderLabel, maxSizeEntries)
	}

	// Verify embedded worktree path is never leaked anywhere in serialized StepReport.sizes.
	rawJSON, err := json.Marshal(sz)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), worktree) || strings.Contains(string(rawJSON), "/workspace/agents/") {
		t.Fatalf("worktree path leaked into StepReport.sizes JSON: %s", rawJSON)
	}
	// Verify the virtual angular:styles/component:... input on main.js preserved its namespace and relative path.
	wantVirtualInput := "angular:styles/component:css;b7d8e29e82d3f2d9;src/app/ui/components/work-refs/release-request-ref.ts"
	foundSanitized := false
	for _, e := range sz.Entries {
		if e.Name != "main.js" {
			continue
		}
		for _, in := range e.Inputs {
			if in.Path == wantVirtualInput && in.Group == "angular" {
				foundSanitized = true
			}
		}
	}
	if !foundSanitized {
		t.Errorf("expected sanitized virtual input %q with group 'angular' on main.js", wantVirtualInput)
	}
}

func TestNormalizeInputPathStripsEmbeddedWorktree(t *testing.T) {
	const wt = "/workspace/agents/abc-123/repo"
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   wt + "/src/main.ts",
			want: "src/main.ts",
		},
		{
			in:   "angular:styles/component:css;b7d8e29e82d3f2d9;" + wt + "/src/app/ui/foo.ts",
			want: "angular:styles/component:css;b7d8e29e82d3f2d9;src/app/ui/foo.ts",
		},
		{
			in:   "angular:script/global;" + wt + "/src/a.js;" + wt + "/src/b.js",
			want: "angular:script/global;src/a.js;src/b.js",
		},
		{
			in:   "angular:styles/global:styles",
			want: "angular:styles/global:styles",
		},
		{
			in:   wt,
			want: ".",
		},
	}
	for _, tc := range cases {
		if got := normalizeInputPath(tc.in, wt); got != tc.want {
			t.Errorf("normalizeInputPath(%q, %q) = %q, want %q", tc.in, wt, got, tc.want)
		}
		if got := normalizeInputPath(tc.in, wt+"/"); got != tc.want {
			t.Errorf("normalizeInputPath(%q, %q) = %q, want %q", tc.in, wt+"/", got, tc.want)
		}
	}
}

func TestLogicalOutputNameDerivedFromEntryPoint(t *testing.T) {
	cases := []struct {
		outKey     string
		entryPoint string
		isServer   bool
		want       string
	}{
		{
			outKey:     "chunk-CCfC_Fjl.js",
			entryPoint: "src/app/routes/release-requests/release-request.page.ts",
			isServer:   false,
			want:       "release-request.page.js",
		},
		{
			outKey:     "browser/chunk-LAZY5678.js",
			entryPoint: "src/app/routes/release-requests/release-request.page.ts",
			isServer:   false,
			want:       "release-request.page.js",
		},
		{
			outKey:     "chunk-YNLDLXTH.mjs",
			entryPoint: "src/app/routes/release-requests/release-request.page.ts",
			isServer:   true,
			want:       "server/release-request.page.mjs",
		},
		{
			outKey:     "server/chunk-YNLDLXTH.mjs",
			entryPoint: "node_modules/swagger-ui-dist/swagger-ui-es-bundle.js",
			isServer:   true,
			want:       "server/swagger-ui-es-bundle.mjs",
		},
		{
			outKey:     "chunk-7-xQ_EJn.js",
			entryPoint: "src/app/routes/settings/index.ts",
			isServer:   false,
			want:       "settings.js",
		},
		{
			outKey:     "chunk-7-xQ_EJn.js",
			entryPoint: "node_modules/@scope/xterm/dist/index.mjs",
			isServer:   false,
			want:       "xterm.js",
		},
		{
			outKey:     "chunk-7-xQ_EJn.js",
			entryPoint: "",
			isServer:   false,
			want:       "chunk.js",
		},
		{
			outKey:     "chunk-4TKHJ5WF.mjs",
			entryPoint: "",
			isServer:   true,
			want:       "server/chunk.mjs",
		},
		{
			outKey:     "chunk-7-xQ_EJn.js",
			entryPoint: "angular:styles/component:css;hash;src/foo.ts",
			isServer:   false,
			want:       "chunk.js",
		},
		{
			outKey:     "main-DMZWBZAG.js",
			entryPoint: "src/app/custom-bootstrap.ts",
			isServer:   false,
			want:       "main.js",
		},
	}
	for _, tc := range cases {
		if got := logicalOutputNameForEntry(tc.outKey, tc.entryPoint, tc.isServer); got != tc.want {
			t.Errorf("logicalOutputNameForEntry(%q, %q, %v) = %q, want %q", tc.outKey, tc.entryPoint, tc.isServer, got, tc.want)
		}
	}
}

func TestBuildCompactSizeSummaryOmitsAmbiguousDuplicateKeys(t *testing.T) {
	ptr := func(v int64) *int64 { return &v }
	sz := finalizeSizes("angular-esbuild", []apigen.BuildSizeEntryDto{
		{Name: "main.js", File: "browser/main-AAAAAAAA.js", Category: "initial", RawBytes: 1000, CompressedBytes: ptr(400)},
		{Name: "chunk.js", File: "browser/chunk-INIT0001.js", Category: "initial", RawBytes: 500, CompressedBytes: ptr(200)},
		{Name: "release-request.page.js", File: "browser/chunk-PAGE0001.js", Category: "lazy", RawBytes: 800, CompressedBytes: ptr(300), EntryPoint: "src/app/routes/release-request.page.ts"},
		{Name: "chunk.js", File: "browser/chunk-LAZY0001.js", Category: "lazy", RawBytes: 600, CompressedBytes: ptr(250)},
		{Name: "chunk.js", File: "browser/chunk-LAZY0002.js", Category: "lazy", RawBytes: 400, CompressedBytes: ptr(150)},
		{Name: "server/server.mjs", File: "server/server.mjs", Category: "server", RawBytes: 900, CompressedBytes: ptr(350)},
		{Name: "server/chunk.mjs", File: "server/chunk-SRV00001.mjs", Category: "server", RawBytes: 700, CompressedBytes: ptr(280)},
		{Name: "server/chunk.mjs", File: "server/chunk-SRV00002.mjs", Category: "server", RawBytes: 300, CompressedBytes: ptr(120)},
	}, maxSizeReportBytes)

	compact := BuildCompactSizeSummary(sz)

	// Totals and Categories remain exact across all 8 entries (including omitted duplicates).
	if compact.Totals.RawBytes != 5200 {
		t.Fatalf("totals.rawBytes = %d, want 5200", compact.Totals.RawBytes)
	}
	if compact.Totals.CompressedBytes == nil || *compact.Totals.CompressedBytes != 2050 {
		t.Fatalf("totals.compressedBytes = %v, want 2050", compact.Totals.CompressedBytes)
	}
	wantCats := map[string][3]int64{
		"initial": {1500, 600, 2},
		"lazy":    {1800, 700, 3},
		"server":  {1900, 750, 3},
	}
	if len(compact.Categories) != len(wantCats) {
		t.Fatalf("categories = %+v", compact.Categories)
	}
	for _, c := range compact.Categories {
		w := wantCats[c.Category]
		if c.RawBytes != w[0] || c.CompressedBytes == nil || *c.CompressedBytes != w[1] || int64(c.Count) != w[2] {
			t.Errorf("category %q = %+v, want raw=%d comp=%d count=%d", c.Category, c, w[0], w[1], w[2])
		}
	}

	// Only unique (category, name) entries survive in compact.Entries; duplicate
	// ("lazy", "chunk.js") and ("server", "server/chunk.mjs") are omitted.
	type key struct{ cat, name string }
	baselineByKey := map[key]apigen.BuildSizeBaselineEntryDto{}
	for _, be := range compact.Entries {
		baselineByKey[key{be.Category, be.Name}] = be
	}
	if len(compact.Entries) != 4 {
		t.Fatalf("compact.Entries = %+v, want 4 unique entries", compact.Entries)
	}
	for _, absent := range []key{{"lazy", "chunk.js"}, {"server", "server/chunk.mjs"}} {
		if _, exists := baselineByKey[absent]; exists {
			t.Errorf("ambiguous duplicate key %+v should be omitted from compact.Entries", absent)
		}
	}
	// Comparing an identical build against compact.Entries produces 0 bogus per-row deltas.
	for _, e := range sz.Entries {
		be, ok := baselineByKey[key{e.Category, e.Name}]
		if !ok {
			continue
		}
		if e.RawBytes != be.RawBytes {
			t.Errorf("identical build raw delta != 0 for (%s, %s): current=%d baseline=%d", e.Category, e.Name, e.RawBytes, be.RawBytes)
		}
		if e.CompressedBytes == nil || be.CompressedBytes == nil || *e.CompressedBytes != *be.CompressedBytes {
			t.Errorf("identical build gzip delta != 0 for (%s, %s): current=%v baseline=%v", e.Category, e.Name, e.CompressedBytes, be.CompressedBytes)
		}
	}
}

func TestAngular22ExternalComponentStyleUrlsSkippedWhenEmittedFilesExist(t *testing.T) {
	// Mirror real qits-idp-frontend (qidpf-rr-53) Angular 22.2.2 output:
	// - Emitted initial bundles: main-UL556MTD.js, styles-YID4SKZZ.css
	// - Emitted lazy chunks: register-page, login-page, cli-page, and shared chunks
	// - Unemitted inline component CSS with angular:styles/component: prefix
	// - Unemitted external styleUrls CSS (auth-4EMRRPAL.css) with entryPoint: ""
	//   and plain source input src/app/ui/auth.css (no angular:styles/ prefix)
	mainJS := strings.Repeat("console.log('idp-main');", 60)
	stylesCSS := strings.Repeat("body{font-family:sans-serif}", 8)
	registerJS := strings.Repeat("export const registerPage=1;", 30)
	loginJS := strings.Repeat("export const loginPage=2;", 22)
	cliJS := strings.Repeat("export const cliPage=3;", 16)
	sharedLazyJS := strings.Repeat("export const webauthn=4;", 14)

	browserMeta := fmt.Sprintf(`{
		"outputs": {
			"main-UL556MTD.js": {
				"bytes": %d,
				"entryPoint": "src/main.ts",
				"imports": [
					{"path": "chunk-DXjjOx_Z.js", "kind": "dynamic-import"},
					{"path": "chunk-AY1s9_1P.js", "kind": "dynamic-import"},
					{"path": "chunk-DB2u46Fo.js", "kind": "dynamic-import"}
				],
				"inputs": {
					"src/main.ts": {"bytesInOutput": %d}
				}
			},
			"styles-YID4SKZZ.css": {
				"bytes": %d,
				"entryPoint": "angular:styles/global:styles",
				"imports": [],
				"inputs": {
					"src/styles.css": {"bytesInOutput": %d}
				}
			},
			"chunk-DXjjOx_Z.js": {
				"bytes": %d,
				"entryPoint": "src/app/register/register-page.ts",
				"imports": [{"path": "chunk-D72n0erN.js", "kind": "import-statement"}],
				"inputs": {
					"src/app/register/register-page.ts": {"bytesInOutput": %d}
				}
			},
			"chunk-AY1s9_1P.js": {
				"bytes": %d,
				"entryPoint": "src/app/login/login-page.ts",
				"imports": [{"path": "chunk-D72n0erN.js", "kind": "import-statement"}],
				"inputs": {
					"src/app/login/login-page.ts": {"bytesInOutput": %d}
				}
			},
			"chunk-DB2u46Fo.js": {
				"bytes": %d,
				"entryPoint": "src/app/connect/cli-page.ts",
				"imports": [],
				"inputs": {
					"src/app/connect/cli-page.ts": {"bytesInOutput": %d}
				}
			},
			"chunk-D72n0erN.js": {
				"bytes": %d,
				"imports": [],
				"inputs": {
					"src/app/auth/webauthn.ts": {"bytesInOutput": %d}
				}
			},
			"auth-4EMRRPAL.css": {
				"bytes": 1184,
				"entryPoint": "",
				"imports": [],
				"inputs": {
					"src/app/ui/auth.css": {"bytesInOutput": 1183}
				}
			},
			"button-ABCD1234.css": {
				"bytes": 745,
				"imports": [],
				"inputs": {
					"angular:styles/component:css;1234abcd;src/app/ui/button.ts": {"bytesInOutput": 745}
				}
			}
		}
	}`,
		len(mainJS), len(mainJS),
		len(stylesCSS), len(stylesCSS),
		len(registerJS), len(registerJS),
		len(loginJS), len(loginJS),
		len(cliJS), len(cliJS),
		len(sharedLazyJS), len(sharedLazyJS),
	)

	fsys := fstest.MapFS{
		"dist/qits-idp-frontend/browser-stats.json":          file(browserMeta),
		"dist/qits-idp-frontend/browser/main-UL556MTD.js":    file(mainJS),
		"dist/qits-idp-frontend/browser/styles-YID4SKZZ.css": file(stylesCSS),
		"dist/qits-idp-frontend/browser/chunk-DXjjOx_Z.js":   file(registerJS),
		"dist/qits-idp-frontend/browser/chunk-AY1s9_1P.js":   file(loginJS),
		"dist/qits-idp-frontend/browser/chunk-DB2u46Fo.js":   file(cliJS),
		"dist/qits-idp-frontend/browser/chunk-D72n0erN.js":   file(sharedLazyJS),
	}

	full := &Full{}
	var warned []string
	summary := collect(fsys, full, func(w string) { warned = append(warned, w) })
	if len(warned) != 0 || summary.Warnings != 0 {
		t.Fatalf("unexpected warnings: %v", warned)
	}
	wantInitialRaw := int64(len(mainJS) + len(stylesCSS))
	wantInitialGzip := gzipSize(t, mainJS) + gzipSize(t, stylesCSS)
	wantLazyRaw := int64(len(registerJS) + len(loginJS) + len(cliJS) + len(sharedLazyJS))
	wantLazyGzip := gzipSize(t, registerJS) + gzipSize(t, loginJS) + gzipSize(t, cliJS) + gzipSize(t, sharedLazyJS)
	wantTotalRaw := wantInitialRaw + wantLazyRaw
	wantTotalGzip := wantInitialGzip + wantLazyGzip

	if summary.Sizes == nil || summary.Sizes.Entries != 6 || summary.Sizes.RawBytes != wantTotalRaw {
		t.Fatalf("summary sizes = %+v, want entries=6 raw=%d", summary.Sizes, wantTotalRaw)
	}
	if summary.Sizes.CompressedBytes == nil || *summary.Sizes.CompressedBytes != wantTotalGzip {
		t.Fatalf("summary compressedBytes = %v, want %d", summary.Sizes.CompressedBytes, wantTotalGzip)
	}

	r, err := full.finish(summary)
	if err != nil {
		t.Fatal(err)
	}
	sz := r.Sizes
	if sz.Totals.RawBytes != wantTotalRaw {
		t.Errorf("totals.rawBytes = %d, want %d", sz.Totals.RawBytes, wantTotalRaw)
	}
	if sz.Totals.CompressedBytes == nil || *sz.Totals.CompressedBytes != wantTotalGzip {
		t.Errorf("totals.compressedBytes = %v, want %d", sz.Totals.CompressedBytes, wantTotalGzip)
	}

	byName := map[string]apigen.BuildSizeEntryDto{}
	for _, e := range sz.Entries {
		if e.Name == "auth.css" || e.Name == "button.css" {
			t.Errorf("unemitted component stylesheet should be skipped: %+v", e)
		}
		byName[e.Name] = e
	}
	if _, ok := byName["styles.css"]; !ok {
		t.Fatalf("global styles.css must be kept, entries=%+v", sz.Entries)
	}

	catByName := map[string]apigen.BuildSizeCategoryDto{}
	for _, c := range sz.Categories {
		catByName[c.Category] = c
	}
	if c := catByName["initial"]; c.RawBytes != wantInitialRaw || c.CompressedBytes == nil || *c.CompressedBytes != wantInitialGzip || c.Count != 2 {
		t.Errorf("initial category = %+v, want raw=%d comp=%d count=2", c, wantInitialRaw, wantInitialGzip)
	}
	if c := catByName["lazy"]; c.RawBytes != wantLazyRaw || c.CompressedBytes == nil || *c.CompressedBytes != wantLazyGzip || c.Count != 4 {
		t.Errorf("lazy category = %+v, want raw=%d comp=%d count=4", c, wantLazyRaw, wantLazyGzip)
	}
}

func TestAngularEsbuildUnemittedCssEdgeCases(t *testing.T) {
	t.Run("synthetic stats-only without emitted files preserves plain css", func(t *testing.T) {
		meta := `{
			"outputs": {
				"main-ABC12345.js": {
					"bytes": 500,
					"entryPoint": "src/main.ts",
					"imports": [],
					"inputs": {"src/main.ts": {"bytesInOutput": 500}}
				},
				"extra-4EMRRPAL.css": {
					"bytes": 300,
					"entryPoint": "",
					"imports": [],
					"inputs": {"src/app/extra.css": {"bytesInOutput": 300}}
				},
				"inline-W73YCECL.css": {
					"bytes": 200,
					"imports": [],
					"inputs": {"angular:styles/component:css;abcd1234;src/app/c.ts": {"bytesInOutput": 200}}
				}
			}
		}`
		full := &Full{}
		summary := collect(fstest.MapFS{"dist/app/browser-stats.json": file(meta)}, full, func(string) {})
		r, err := full.finish(summary)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, e := range r.Sizes.Entries {
			got[e.Name] = true
		}
		if !got["main.js"] || !got["extra.css"] {
			t.Fatalf("expected main.js and extra.css to be kept when no emitted files exist on disk, got %v", got)
		}
		if got["inline.css"] {
			t.Fatalf("inline angular:styles/component: CSS should still be skipped, got %v", got)
		}
	})

	t.Run("unemitted global stylesheet with non-empty entryPoint is kept", func(t *testing.T) {
		mainJS := strings.Repeat("console.log('main');", 20)
		meta := fmt.Sprintf(`{
			"outputs": {
				"main-ABC12345.js": {
					"bytes": %d,
					"entryPoint": "src/main.ts",
					"imports": [],
					"inputs": {"src/main.ts": {"bytesInOutput": %d}}
				},
				"styles-7X4K2M9P.css": {
					"bytes": 420,
					"entryPoint": "angular:styles/global:styles",
					"imports": [],
					"inputs": {"src/styles.css": {"bytesInOutput": 420}}
				},
				"auth-4EMRRPAL.css": {
					"bytes": 1184,
					"entryPoint": "",
					"imports": [],
					"inputs": {"src/app/ui/auth.css": {"bytesInOutput": 1183}}
				}
			}
		}`, len(mainJS), len(mainJS))
		fsys := fstest.MapFS{
			"dist/app/browser-stats.json":       file(meta),
			"dist/app/browser/main-ABC12345.js": file(mainJS),
		}
		full := &Full{}
		summary := collect(fsys, full, func(string) {})
		r, err := full.finish(summary)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]apigen.BuildSizeEntryDto{}
		for _, e := range r.Sizes.Entries {
			got[e.Name] = e
		}
		if _, ok := got["main.js"]; !ok {
			t.Fatalf("expected main.js in %v", got)
		}
		styles, ok := got["styles.css"]
		if !ok {
			t.Fatalf("expected unemitted global styles.css with non-empty entryPoint to be kept, got %v", got)
		}
		if styles.CompressedBytes != nil {
			t.Errorf("expected nil compressedBytes for missing styles.css, got %d", *styles.CompressedBytes)
		}
		if _, leaked := got["auth.css"]; leaked {
			t.Fatalf("expected unemitted component auth.css with empty entryPoint to be skipped, got %v", got)
		}
	})

	t.Run("server-stats skips unemitted component css when emitted server files exist", func(t *testing.T) {
		serverMJS := strings.Repeat("export function handler(){}", 20)
		serverMeta := fmt.Sprintf(`{
			"outputs": {
				"server.mjs": {
					"bytes": %d,
					"entryPoint": "src/server.ts",
					"imports": [],
					"inputs": {"src/server.ts": {"bytesInOutput": %d}}
				},
				"auth-4EMRRPAL.css": {
					"bytes": 1184,
					"entryPoint": "",
					"imports": [],
					"inputs": {"src/app/ui/auth.css": {"bytesInOutput": 1183}}
				}
			}
		}`, len(serverMJS), len(serverMJS))
		fsys := fstest.MapFS{
			"dist/app/server-stats.json": file(serverMeta),
			"dist/app/server/server.mjs": file(serverMJS),
		}
		full := &Full{}
		summary := collect(fsys, full, func(string) {})
		r, err := full.finish(summary)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Sizes.Entries) != 1 || r.Sizes.Entries[0].Name != "server/server.mjs" {
			t.Fatalf("expected only server/server.mjs, got %+v", r.Sizes.Entries)
		}
		wantGzip := gzipSize(t, serverMJS)
		if r.Sizes.Totals.CompressedBytes == nil || *r.Sizes.Totals.CompressedBytes != wantGzip {
			t.Fatalf("server totals.compressedBytes = %v, want %d", r.Sizes.Totals.CompressedBytes, wantGzip)
		}
	})
}
