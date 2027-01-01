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
		"angular.json":                                    file(angularJSON),
		"dist/app/stats.json":                             file(meta),
		"dist/app/browser/main-ABC12345.js":               file(mainJS),
		"dist/app/browser/chunk-SHRD1234.js":              file(sharedJS),
		"dist/app/browser/chunk-LAZY5678.js":              file(lazyJS),
		"dist/app/browser/styles-7X4K2M9P.css":            file(stylesCSS),
		"dist/app/browser/swagger-ui-99887766.css":        file(swaggerCSS),
		"dist/app/browser/media/logo-a1b2c3d4.svg":        file(logoSVG),
		"dist/app/server/server.mjs":                      file(serverMJS),
		"node_modules/ignored/dist/pkg/stats.json":        file(`{"outputs":{"x.js":{"bytes":1}}}`),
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
		"src/main.ts":                                                                          "src",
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
		"main-ABC12345.js":           "main.js",
		"browser/main-ABC12345.js":   "main.js",
		"styles-7X4K2M9P.css":        "styles.css",
		"swagger-ui-7X4K2M9P.css":    "swagger-ui.css",
		"media/logo-a1b2c3d4.svg":    "media/logo.svg",
		"app-component.js":           "app-component.js",
		"browser/app-polyfills.js":   "app-polyfills.js",
	} {
		if got := logicalOutputName(in, false); got != want {
			t.Errorf("logicalOutputName(%q, false) = %q, want %q", in, got, want)
		}
	}
	if got := logicalOutputName("server/server.mjs", true); got != "server/server.mjs" {
		t.Errorf("server output = %q", got)
	}
	if got := logicalOutputName("server/chunk-7X4K2M9P.mjs", true); got != "server/chunk.mjs" {
		t.Errorf("server chunk = %q", got)
	}

	for in, want := range map[string]string{
		"node_modules/@angular/core/fesm2022/core.mjs":                                        "@angular/core",
		"node_modules/.pnpm/@angular+common@22.0.0/node_modules/@angular/common/index.mjs":    "@angular/common",
		"node_modules/rxjs/dist/esm/index.js":                                                 "rxjs",
		"src/app/patterns/release-requests/release-sizes.ts":                                  "src/app/patterns",
		"src/app/app.ts":                                                                      "src/app",
		"src/main.ts":                                                                         "src",
		"angular:styles/global:styles":                                                        "angular",
		"index.ts":                                                                            ".",
	} {
		if got := deriveInputGroup(in); got != want {
			t.Errorf("deriveInputGroup(%q) = %q, want %q", in, got, want)
		}
	}
}
