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
	check("browser/chunk-LAZY5678.js", "chunk.js", "lazy", int64(len(lazyJS)), gzipSize(t, lazyJS))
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

	// Compact summary folds duplicate (chunk.js, ...) cleanly without inputs.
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
