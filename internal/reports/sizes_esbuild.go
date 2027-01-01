package reports

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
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
	esbuildStatsRule = regexp.MustCompile(`^dist/(.+/)?stats\.json$`)
	// Angular esbuild emits 8-char uppercase alphanumeric hashes (-ABC12345).
	// Also strip lowercase hex hashes of 8+ chars containing at least one digit.
	esbuildHashUpper = regexp.MustCompile(`-[A-Z0-9]{8}$`)
	esbuildHashHex   = regexp.MustCompile(`[.-][0-9a-f]{8,}$`)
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
	type parsedMeta struct {
		statsPath string
		outputs   map[string]*esbuildOutput
	}
	var parsed []parsedMeta
	for _, p := range files {
		outputs, err := readEsbuildMetafile(src, p)
		if err != nil {
			skip(p, err)
			continue
		}
		if len(outputs) == 0 {
			skip(p, errors.New("esbuild metafile holds no outputs"))
			continue
		}
		parsed = append(parsed, parsedMeta{statsPath: p, outputs: outputs})
	}
	if len(parsed) == 0 {
		return nil
	}
	multi := len(parsed) > 1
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
		entries = append(entries, buildEsbuildEntries(src, worktree, dir, prefix, m.outputs, nonInjected)...)
	}
	return finalizeSizes(angularEsbuildProducer, entries, maxSizeReportBytes)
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
// from emitted files beside stats.json, and normalizes contributing inputs.
func buildEsbuildEntries(src *source, worktree, statsDir, prefix string, outputs map[string]*esbuildOutput, nonInjected map[string]bool) []apigen.BuildSizeEntryDto {
	categories := classifyEsbuildOutputs(outputs, nonInjected)
	entries := make([]apigen.BuildSizeEntryDto, 0, len(outputs))
	for outKey, out := range outputs {
		cat := categories[outKey]
		emittedRel, comp := measureEmittedGzip(src, statsDir, outKey, cat == "server")
		logicalName := logicalOutputName(outKey, cat == "server")
		if prefix != "" {
			logicalName = prefix + logicalName
			emittedRel = prefix + emittedRel
		}
		inputs := buildEsbuildInputs(out.inputs, worktree)
		rawBytes := out.bytes
		if rawBytes < 0 {
			rawBytes = 0
		}
		entries = append(entries, apigen.BuildSizeEntryDto{
			Name:            logicalName,
			File:            emittedRel,
			Category:        cat,
			RawBytes:        rawBytes,
			CompressedBytes: comp,
			EntryPoint:      normalizeInputPath(out.entryPoint, worktree),
			Inputs:          inputs,
			TruncatedInputs: 0,
		})
	}
	return entries
}

// classifyEsbuildOutputs partitions outputs into "server", "initial", "lazy",
// and "asset":
//   - "server": outputs under server/ (Angular SSR builds)
//   - "asset": non-JS/CSS browser outputs (fonts, images, html, etc.)
//   - "initial": browser JS/CSS entry points (not dynamic-import targets and
//     not inject:false bundles) plus their transitive non-dynamic-import
//     JS/CSS closure
//   - "lazy": all remaining browser JS/CSS chunks
func classifyEsbuildOutputs(outputs map[string]*esbuildOutput, nonInjected map[string]bool) map[string]string {
	cats := make(map[string]string, len(outputs))
	browserCode := map[string]bool{}
	dynamicTargets := map[string]bool{}

	for k := range outputs {
		if isServerOutput(k) {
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

// logicalOutputName strips any leading "browser/" prefix for browser outputs
// and strips bundler content hashes from the filename so releases match across
// builds.
func logicalOutputName(outKey string, isServer bool) string {
	p := outKey
	if !isServer {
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

func stripContentHash(stem string) string {
	if loc := esbuildHashUpper.FindStringIndex(stem); loc != nil && loc[0] > 0 {
		return stem[:loc[0]]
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

// measureEmittedGzip locates the emitted file on disk beside stats.json
// (checking both <dir>/<outKey> and <dir>/browser/<outKey>), streams it
// through gzip without buffering the output, and returns the relative emitted
// path and compressed byte count (nil if absent or unreadable).
func measureEmittedGzip(src *source, statsDir, outKey string, isServer bool) (string, *int64) {
	candidates := []struct {
		rel      string
		fullPath string
	}{{rel: outKey, fullPath: path.Join(statsDir, outKey)}}
	if !isServer && !strings.HasPrefix(outKey, "browser/") {
		candidates = append(candidates, struct {
			rel      string
			fullPath string
		}{rel: path.Join("browser", outKey), fullPath: path.Join(statsDir, "browser", outKey)})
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
	return outKey, nil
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

// normalizeInputPath strips any worktree prefix and redundant path segments
// while preserving esbuild virtual namespaces like "angular:..." intact.
func normalizeInputPath(p, worktree string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if p == "" {
		return ""
	}
	if worktree != "" {
		wt := strings.TrimRight(strings.ReplaceAll(worktree, "\\", "/"), "/")
		if rest, ok := strings.CutPrefix(p, wt+"/"); ok {
			p = rest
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
