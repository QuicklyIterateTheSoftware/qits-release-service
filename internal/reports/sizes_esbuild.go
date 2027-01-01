package reports

import (
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

const angularEsbuildProducer = "angular-esbuild"

// Bounds on a single esbuild metafile to keep memory bounded even on malicious
// inputs well under maxFile (64 MiB).
const (
	maxMetaOutputs = 50_000
	maxMetaImports = 100_000
	maxMetaInputs  = 200_000
)

var (
	esbuildStatsRule = regexp.MustCompile(`^dist/(.+/)?(stats|browser-stats|server-stats)\.json$`)
	// Angular esbuild emits 8-char uppercase alphanumeric hashes (-ABC12345).
	// Angular 22's Rolldown chunk optimizer emits 8-char base64url hashes
	// (-WgH4fXoK, -BE5Tco5_, --dirp7TD, -7-xQ_EJn).
	// Also strip lowercase hex hashes of 8+ chars containing at least one digit.
	esbuildHashUpper  = regexp.MustCompile(`-[A-Z0-9]{8}$`)
	esbuildHashBase64 = regexp.MustCompile(`-[A-Za-z0-9_-]{8}$`)
	esbuildHashHex    = regexp.MustCompile(`[.-][0-9a-f]{8,}$`)
)

type angularEsbuildSizeParser struct{}

func (angularEsbuildSizeParser) Producer() string { return angularEsbuildProducer }

func (angularEsbuildSizeParser) Match(p string) bool { return esbuildStatsRule.MatchString(p) }

type esbuildOutput struct {
	bytes      int64
	entryPoint string
	imports    []esbuildImport
	inputs     map[string]int64
}

type esbuildImport struct {
	path string
	kind string
}

func (angularEsbuildSizeParser) Parse(src *source, worktree string, files []string, skip func(p string, err error)) *apigen.StepReportSizes {
	if len(files) == 0 {
		return nil
	}
	nonInjected := readAngularNonInjected(src)
	// Parse Angular 22 split metafiles (browser-stats.json, server-stats.json)
	// before legacy stats.json so a directory carrying both browser-stats.json
	// and stats.json does not double-count browser outputs.
	ordered := slices.Clone(files)
	slices.SortFunc(ordered, func(a, b string) int {
		if c := cmp.Compare(statsFilePriority(a), statsFilePriority(b)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	type parsedMeta struct {
		statsPath string
		isServer  bool
		outputs   map[string]*esbuildOutput
	}
	var parsed []parsedMeta
	browserDirs := map[string]bool{}
	for _, p := range ordered {
		dir := path.Dir(p)
		base := path.Base(p)
		if base == "stats.json" && browserDirs[dir] {
			continue
		}
		outputs, err := readEsbuildMetafile(src, p)
		if err != nil {
			skip(p, err)
			continue
		}
		if len(outputs) == 0 {
			skip(p, errors.New("esbuild metafile holds no outputs"))
			continue
		}
		if base == "browser-stats.json" {
			browserDirs[dir] = true
		}
		parsed = append(parsed, parsedMeta{
			statsPath: p,
			isServer:  base == "server-stats.json",
			outputs:   outputs,
		})
	}
	if len(parsed) == 0 {
		return nil
	}
	dirs := map[string]struct{}{}
	for _, m := range parsed {
		dirs[path.Dir(m.statsPath)] = struct{}{}
	}
	multi := len(dirs) > 1
	var entries []apigen.BuildSizeEntryDto
	for _, m := range parsed {
		dir := path.Dir(m.statsPath)
		prefix := ""
		if multi {
			rel := strings.TrimPrefix(dir, "dist")
			rel = strings.TrimPrefix(rel, "/")
			if rel != "" {
				prefix = rel + "/"
			}
		}
		entries = append(entries, buildEsbuildEntries(src, worktree, dir, prefix, m.outputs, nonInjected, m.isServer)...)
	}
	return finalizeSizes(angularEsbuildProducer, entries, maxSizeReportBytes)
}

func statsFilePriority(p string) int {
	switch path.Base(p) {
	case "browser-stats.json":
		return 0
	case "server-stats.json":
		return 1
	default:
		return 2
	}
}

// readEsbuildMetafile stream-parses an esbuild metafile JSON object, skipping
// the large top-level "inputs" graph and bounding nesting, output count, and
// input count.
func readEsbuildMetafile(src *source, p string) (map[string]*esbuildOutput, error) {
	f, _, err := src.open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	notMeta := func(err error) (map[string]*esbuildOutput, error) {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("it is not an esbuild metafile: %w", err)
	}
	dec := json.NewDecoder(f)
	var outputs map[string]*esbuildOutput
	seenOutputs := false
	totalInputs := 0
	err = members(dec, func(key string) error {
		if key != "outputs" {
			return skip(dec)
		}
		seenOutputs = true
		outputs = map[string]*esbuildOutput{}
		return members(dec, func(outKey string) error {
			if len(outputs) >= maxMetaOutputs {
				return fmt.Errorf("it names more than %d outputs", maxMetaOutputs)
			}
			out := &esbuildOutput{inputs: map[string]int64{}}
			if err := members(dec, func(field string) error {
				switch field {
				case "bytes":
					return dec.Decode(&out.bytes)
				case "entryPoint":
					return dec.Decode(&out.entryPoint)
				case "imports":
					return readEsbuildImports(dec, &out.imports)
				case "inputs":
					return members(dec, func(inKey string) error {
						if totalInputs >= maxMetaInputs {
							return skip(dec)
						}
						var bytesInOutput int64
						if err := members(dec, func(inField string) error {
							if inField == "bytesInOutput" {
								return dec.Decode(&bytesInOutput)
							}
							return skip(dec)
						}); err != nil {
							return err
						}
						if bytesInOutput > 0 {
							out.inputs[inKey] += bytesInOutput
							totalInputs++
						}
						return nil
					})
				default:
					return skip(dec)
				}
			}); err != nil {
				return err
			}
			clean := cleanRelPath(outKey)
			if clean == "" || strings.HasSuffix(strings.ToLower(clean), ".map") {
				return nil
			}
			outputs[clean] = out
			return nil
		})
	})
	if err != nil {
		return notMeta(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return notMeta(errors.New("it holds more after its object"))
	}
	if !seenOutputs {
		return nil, errors.New("it is not an esbuild metafile: missing outputs")
	}
	return outputs, nil
}

func readEsbuildImports(dec *json.Decoder, into *[]esbuildImport) error {
	t, err := dec.Token()
	if err != nil || t == nil {
		return err
	}
	if t != json.Delim('[') {
		return fmt.Errorf("imports holds %T where an array belongs", t)
	}
	for dec.More() {
		if len(*into) >= maxMetaImports {
			if err := skip(dec); err != nil {
				return err
			}
			continue
		}
		var imp esbuildImport
		if err := members(dec, func(field string) error {
			switch field {
			case "path":
				return dec.Decode(&imp.path)
			case "kind":
				return dec.Decode(&imp.kind)
			default:
				return skip(dec)
			}
		}); err != nil {
			return err
		}
		if imp.path != "" {
			*into = append(*into, imp)
		}
	}
	_, err = dec.Token()
	return err
}

// buildEsbuildEntries classifies every output in outputs, computes gzip sizes
// from emitted files beside stats.json / browser-stats.json / server-stats.json,
// and normalizes contributing inputs.
func buildEsbuildEntries(src *source, worktree, statsDir, prefix string, outputs map[string]*esbuildOutput, nonInjected map[string]bool, forceServer bool) []apigen.BuildSizeEntryDto {
	categories := classifyEsbuildOutputs(outputs, nonInjected, forceServer)
	type measuredOutput struct {
		outKey     string
		out        *esbuildOutput
		cat        string
		isServer   bool
		emittedRel string
		comp       *int64
	}
	measured := make([]measuredOutput, 0, len(outputs))
	hasEmittedFiles := false
	for outKey, out := range outputs {
		if isVirtualAngularComponentStyle(outKey, out) {
			continue
		}
		cat := categories[outKey]
		isServer := cat == "server"
		emittedRel, comp := measureEmittedGzip(src, statsDir, outKey, isServer)
		if comp == nil && isUnemittedAngularVirtualStyle(outKey, out) {
			continue
		}
		if comp != nil {
			hasEmittedFiles = true
		}
		measured = append(measured, measuredOutput{
			outKey:     outKey,
			out:        out,
			cat:        cat,
			isServer:   isServer,
			emittedRel: emittedRel,
			comp:       comp,
		})
	}
	entries := make([]apigen.BuildSizeEntryDto, 0, len(measured))
	for _, m := range measured {
		if hasEmittedFiles && m.comp == nil && isUnemittedComponentStyle(m.outKey, m.out) {
			continue
		}
		normEntry := normalizeInputPath(m.out.entryPoint, worktree)
		logicalName := logicalOutputNameForEntry(m.outKey, normEntry, m.isServer)
		if prefix != "" {
			logicalName = prefix + logicalName
			m.emittedRel = prefix + m.emittedRel
		}
		inputs := buildEsbuildInputs(m.out.inputs, worktree)
		rawBytes := m.out.bytes
		if rawBytes < 0 {
			rawBytes = 0
		}
		entries = append(entries, apigen.BuildSizeEntryDto{
			Name:            logicalName,
			File:            m.emittedRel,
			Category:        m.cat,
			RawBytes:        rawBytes,
			CompressedBytes: m.comp,
			EntryPoint:      normEntry,
			Inputs:          inputs,
			TruncatedInputs: 0,
		})
	}
	return entries
}

// isVirtualAngularComponentStyle reports whether an output is an Angular
// virtual component stylesheet (inlined into JS chunks by Angular and never
// emitted as a standalone .css file on disk).
func isVirtualAngularComponentStyle(outKey string, out *esbuildOutput) bool {
	if !strings.EqualFold(path.Ext(outKey), ".css") {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(out.entryPoint), "angular:styles/component:") {
		return true
	}
	if len(out.inputs) == 0 {
		return false
	}
	for inKey := range out.inputs {
		if !strings.HasPrefix(strings.TrimSpace(inKey), "angular:styles/component:") {
			return false
		}
	}
	return true
}

// isUnemittedAngularVirtualStyle reports whether a missing-on-disk .css output
// consists exclusively of virtual angular:styles/ inputs.
func isUnemittedAngularVirtualStyle(outKey string, out *esbuildOutput) bool {
	if !strings.EqualFold(path.Ext(outKey), ".css") || len(out.inputs) == 0 {
		return false
	}
	for inKey := range out.inputs {
		if !strings.HasPrefix(strings.TrimSpace(inKey), "angular:styles/") {
			return false
		}
	}
	return true
}

// isUnemittedComponentStyle reports whether a missing-on-disk .css output
// alongside real emitted build artifacts is an external Angular component
// stylesheet (styleUrl / styleUrls). Angular 22 records these as .css outputs
// with an empty entryPoint and source CSS inputs (no angular:styles/ prefix)
// while inlining the CSS into JS chunks and never writing a standalone .css
// file to disk.
func isUnemittedComponentStyle(outKey string, out *esbuildOutput) bool {
	return strings.EqualFold(path.Ext(outKey), ".css") && strings.TrimSpace(out.entryPoint) == ""
}

// classifyEsbuildOutputs partitions outputs into "server", "initial", "lazy",
// and "asset":
//   - "server": all outputs from server-stats.json or under server/ (Angular SSR builds)
//   - "asset": non-JS/CSS browser outputs (fonts, images, html, etc.)
//   - "initial": browser JS/CSS entry points (not dynamic-import targets and
//     not inject:false bundles) plus their transitive non-dynamic-import
//     JS/CSS closure
//   - "lazy": all remaining browser JS/CSS chunks
func classifyEsbuildOutputs(outputs map[string]*esbuildOutput, nonInjected map[string]bool, forceServer bool) map[string]string {
	cats := make(map[string]string, len(outputs))
	browserCode := map[string]bool{}
	dynamicTargets := map[string]bool{}

	for k := range outputs {
		if forceServer || isServerOutput(k) {
			cats[k] = "server"
			continue
		}
		if isCodeOutput(k) {
			browserCode[k] = true
		} else {
			cats[k] = "asset"
		}
	}

	resolveImport := func(from, impPath string) (string, bool) {
		c := cleanRelPath(impPath)
		if _, ok := outputs[c]; ok {
			return c, true
		}
		joined := cleanRelPath(path.Join(path.Dir(from), impPath))
		if _, ok := outputs[joined]; ok {
			return joined, true
		}
		if trimmed, ok := strings.CutPrefix(c, "browser/"); ok {
			if _, ok := outputs[trimmed]; ok {
				return trimmed, true
			}
		} else if _, ok := outputs["browser/"+c]; ok {
			return "browser/" + c, true
		}
		return "", false
	}

	for k := range browserCode {
		for _, imp := range outputs[k].imports {
			if imp.kind == "dynamic-import" {
				if target, ok := resolveImport(k, imp.path); ok {
					dynamicTargets[target] = true
				}
			}
		}
	}

	initial := map[string]bool{}
	var queue []string
	for k := range browserCode {
		out := outputs[k]
		base := bundleStem(logicalOutputName(k, false))
		if nonInjected[base] {
			continue
		}
		if dynamicTargets[k] && !isWellKnownInitialStem(base) {
			continue
		}
		if out.entryPoint != "" || isWellKnownInitialStem(base) {
			initial[k] = true
			queue = append(queue, k)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, imp := range outputs[cur].imports {
			if imp.kind == "dynamic-import" {
				continue
			}
			target, ok := resolveImport(cur, imp.path)
			if !ok || !browserCode[target] || initial[target] {
				continue
			}
			initial[target] = true
			queue = append(queue, target)
		}
	}

	for k := range browserCode {
		if initial[k] {
			cats[k] = "initial"
		} else {
			cats[k] = "lazy"
		}
	}
	return cats
}

func isServerOutput(p string) bool {
	return strings.HasPrefix(p, "server/")
}

func isCodeOutput(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".js", ".mjs", ".cjs", ".css":
		return true
	}
	return false
}

func isWellKnownInitialStem(stem string) bool {
	switch stem {
	case "main", "polyfills", "styles", "scripts":
		return true
	}
	return false
}

func bundleStem(logicalName string) string {
	base := path.Base(logicalName)
	ext := path.Ext(base)
	return strings.TrimSuffix(base, ext)
}

// logicalOutputName strips any leading "browser/" prefix for browser outputs,
// ensures server outputs carry a single "server/" prefix, and strips bundler
// content hashes from the filename so releases match across builds.
func logicalOutputName(outKey string, isServer bool) string {
	p := outKey
	if isServer {
		if !strings.HasPrefix(p, "server/") {
			p = "server/" + p
		}
	} else {
		p = strings.TrimPrefix(p, "browser/")
	}
	dir := path.Dir(p)
	base := path.Base(p)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	stripped := stripContentHash(stem)
	if stripped == "" {
		stripped = stem
	}
	name := stripped + ext
	if dir != "." && dir != "" {
		return dir + "/" + name
	}
	return name
}

// logicalOutputNameForEntry refines anonymous hash-stripped chunk names
// ("chunk.js", "chunk.mjs", "server/chunk.mjs", etc.) using a stable stem
// derived from normEntryPoint when available (e.g. a lazy Angular route like
// "src/app/routes/.../release-request.page.ts" -> "release-request.page.js" or
// "server/release-request.page.mjs"), preserving directory prefixes and file
// extensions.
func logicalOutputNameForEntry(outKey, normEntryPoint string, isServer bool) string {
	name := logicalOutputName(outKey, isServer)
	if bundleStem(name) != "chunk" || normEntryPoint == "" {
		return name
	}
	stem := entryPointStem(normEntryPoint)
	if stem == "" {
		return name
	}
	dir := path.Dir(name)
	ext := path.Ext(path.Base(name))
	derived := stem + ext
	if dir != "." && dir != "" {
		return dir + "/" + derived
	}
	return derived
}

func entryPointStem(entryPoint string) string {
	p := strings.TrimSpace(entryPoint)
	if p == "" {
		return ""
	}
	// Skip virtual namespaces (e.g. "angular:...") which are not source file paths.
	if colon := strings.IndexByte(p, ':'); colon > 0 && !strings.Contains(p[:colon], "/") {
		return ""
	}
	if q := strings.IndexByte(p, '?'); q >= 0 {
		p = p[:q]
	}
	p = path.Clean(p)
	if p == "." || p == "/" || p == ".." {
		return ""
	}
	base := path.Base(p)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if strings.EqualFold(stem, "index") {
		dir := path.Dir(p)
		for dir != "." && dir != "/" && dir != ".." && dir != "" {
			seg := path.Base(dir)
			if !isGenericEntryDir(seg) {
				stem = seg
				break
			}
			next := path.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
	}
	if stem == "" || stem == "." || stem == ".." || stem == "chunk" {
		return ""
	}
	return stem
}

func isGenericEntryDir(seg string) bool {
	switch strings.ToLower(seg) {
	case "src", "dist", "lib", "libs", "esm", "cjs", "es", "build", "out", "fesm2022", "fesm2020", "node_modules":
		return true
	}
	return false
}

func stripContentHash(stem string) string {
	if loc := esbuildHashUpper.FindStringIndex(stem); loc != nil && loc[0] > 0 {
		return stem[:loc[0]]
	}
	if loc := esbuildHashBase64.FindStringIndex(stem); loc != nil && loc[0] > 0 {
		prefix := stem[:loc[0]]
		hash := stem[loc[0]+1:]
		if prefix == "chunk" || looksLikeBase64Hash(hash) {
			return prefix
		}
	}
	if loc := esbuildHashHex.FindStringIndex(stem); loc != nil && loc[0] > 0 {
		// Require at least one digit so hyphenated lowercase words like
		// "-component" or "-polyfills" are never mistaken for a hex hash.
		if strings.ContainsAny(stem[loc[0]+1:], "0123456789") {
			return stem[:loc[0]]
		}
	}
	return stem
}

// looksLikeBase64Hash distinguishes random 8-char Rolldown base64url hashes
// (mixed case, digits, or _/- with uppercase) from ordinary lowercase or
// TitleCase hyphenated words like "vendor-polyfill", "angular-app-manifest",
// or "app-Settings".
func looksLikeBase64Hash(h string) bool {
	upper, digits := 0, 0
	hasSym := false
	upperAfterFirst := false
	for i := 0; i < len(h); i++ {
		c := h[i]
		switch {
		case c >= 'A' && c <= 'Z':
			upper++
			if i > 0 {
				upperAfterFirst = true
			}
		case c >= '0' && c <= '9':
			digits++
		case c == '_' || c == '-':
			hasSym = true
		}
	}
	if digits > 0 {
		return true
	}
	return upper >= 2 || (upper == 1 && (upperAfterFirst || hasSym))
}

// measureEmittedGzip locates the emitted file on disk beside the stats file
// (checking <dir>/server/<outKey> and <dir>/<outKey> for server outputs, or
// <dir>/<outKey> and <dir>/browser/<outKey> for browser outputs), streams it
// through gzip without buffering the output, and returns the relative emitted
// path and compressed byte count (nil if absent or unreadable).
func measureEmittedGzip(src *source, statsDir, outKey string, isServer bool) (string, *int64) {
	type candidate struct {
		rel      string
		fullPath string
	}
	var candidates []candidate
	defaultRel := outKey
	if isServer {
		if !strings.HasPrefix(outKey, "server/") {
			defaultRel = path.Join("server", outKey)
			candidates = append(candidates,
				candidate{rel: defaultRel, fullPath: path.Join(statsDir, "server", outKey)},
				candidate{rel: outKey, fullPath: path.Join(statsDir, outKey)},
			)
		} else {
			candidates = append(candidates,
				candidate{rel: outKey, fullPath: path.Join(statsDir, outKey)},
			)
		}
	} else {
		candidates = append(candidates,
			candidate{rel: outKey, fullPath: path.Join(statsDir, outKey)},
		)
		if !strings.HasPrefix(outKey, "browser/") {
			candidates = append(candidates,
				candidate{rel: path.Join("browser", outKey), fullPath: path.Join(statsDir, "browser", outKey)},
			)
		}
	}
	for _, c := range candidates {
		f, _, err := src.open(c.fullPath)
		if err != nil {
			continue
		}
		var n counter
		gz := gzip.NewWriter(&n)
		_, copyErr := io.Copy(gz, f)
		closeErr := gz.Close()
		_ = f.Close()
		if copyErr == nil && closeErr == nil {
			v := int64(n)
			return c.rel, &v
		}
		return c.rel, nil
	}
	return defaultRel, nil
}

func buildEsbuildInputs(raw map[string]int64, worktree string) []apigen.BuildSizeInputDto {
	if len(raw) == 0 {
		return []apigen.BuildSizeInputDto{}
	}
	merged := map[string]int64{}
	for p, b := range raw {
		if b <= 0 {
			continue
		}
		norm := normalizeInputPath(p, worktree)
		if norm == "" {
			continue
		}
		merged[norm] += b
	}
	out := make([]apigen.BuildSizeInputDto, 0, len(merged))
	for p, b := range merged {
		out = append(out, apigen.BuildSizeInputDto{
			Path:  p,
			Group: deriveInputGroup(p),
			Bytes: b,
		})
	}
	return out
}

func cleanRelPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if p == "" {
		return ""
	}
	c := path.Clean(p)
	c = strings.TrimPrefix(c, "./")
	if c == "." || c == "/" {
		return ""
	}
	return strings.TrimPrefix(c, "/")
}

// normalizeInputPath strips any worktree prefix or embedded worktree path
// (e.g. inside virtual prefixes like "angular:styles/component:css;<hash>;<worktree>/...")
// and redundant path segments while preserving esbuild virtual namespaces intact.
func normalizeInputPath(p, worktree string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if p == "" {
		return ""
	}
	if worktree != "" {
		wt := strings.TrimRight(strings.ReplaceAll(worktree, "\\", "/"), "/")
		if wt != "" {
			p = strings.ReplaceAll(p, wt+"/", "")
			if p == wt {
				p = "."
			}
		}
	}
	// Preserve esbuild virtual namespaces (e.g. "angular:styles/global:styles").
	if colon := strings.IndexByte(p, ':'); colon > 0 && !strings.Contains(p[:colon], "/") {
		return p
	}
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "./")
	return p
}

// deriveInputGroup extracts the npm package name (@scope/pkg or pkg) for
// node_modules inputs (including pnpm nested store paths), the namespace for
// virtual modules, or the leading repo directories for application source.
func deriveInputGroup(p string) string {
	if idx := strings.LastIndex(p, "node_modules/"); idx >= 0 {
		rest := p[idx+len("node_modules/"):]
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 && strings.HasPrefix(parts[0], "@") {
			return parts[0] + "/" + parts[1]
		}
		if len(parts) >= 1 && parts[0] != "" {
			return parts[0]
		}
	}
	if colon := strings.IndexByte(p, ':'); colon > 0 && !strings.Contains(p[:colon], "/") {
		return p[:colon]
	}
	dir := path.Dir(p)
	if dir == "." || dir == "" || dir == "/" {
		return "."
	}
	parts := strings.Split(strings.TrimPrefix(dir, "/"), "/")
	maxSegs := 2
	if len(parts) >= 2 && parts[0] == "src" && parts[1] == "app" {
		maxSegs = 3
	}
	if len(parts) > maxSegs {
		parts = parts[:maxSegs]
	}
	return strings.Join(parts, "/")
}

// readAngularNonInjected inspects angular.json (when present) to discover
// styles or scripts configured with "inject": false so they classify as "lazy"
// rather than "initial".
func readAngularNonInjected(src *source) map[string]bool {
	out := map[string]bool{}
	f, size, err := src.open("angular.json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return out
		}
		return out
	}
	defer f.Close()
	if size > 4<<20 {
		return out
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(f, b); err != nil {
		return out
	}
	var cfg struct {
		Projects map[string]struct {
			Architect struct {
				Build struct {
					Options struct {
						Styles  []json.RawMessage `json:"styles"`
						Scripts []json.RawMessage `json:"scripts"`
					} `json:"options"`
				} `json:"build"`
			} `json:"architect"`
		} `json:"projects"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return out
	}
	inspect := func(items []json.RawMessage) {
		for _, raw := range items {
			var obj struct {
				Input      string `json:"input"`
				BundleName string `json:"bundleName"`
				Inject     *bool  `json:"inject"`
			}
			if json.Unmarshal(raw, &obj) != nil || obj.Inject == nil || *obj.Inject {
				continue
			}
			name := obj.BundleName
			if name == "" && obj.Input != "" {
				base := path.Base(obj.Input)
				name = strings.TrimSuffix(base, path.Ext(base))
			}
			if name != "" {
				out[name] = true
			}
		}
	}
	for _, proj := range cfg.Projects {
		inspect(proj.Architect.Build.Options.Styles)
		inspect(proj.Architect.Build.Options.Scripts)
	}
	return out
}
