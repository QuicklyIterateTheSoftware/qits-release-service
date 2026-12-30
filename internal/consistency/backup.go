package consistency

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The backup declaration (qits-6000), with its variants backup.<variant>.yml.
const backupStem = "backup"

// BackupDeclaration reports whether name, a file of ConfigDir, is a backup
// declaration (backup.yml or backup.<variant>.yml), and returns its variant
// (empty for backup.yml).
func BackupDeclaration(name string) (string, bool) {
	if name == backupStem+".yml" {
		return "", true
	}
	if rest, ok := strings.CutPrefix(name, backupStem+"."); ok {
		if variant, ok := strings.CutSuffix(rest, ".yml"); ok &&
			variant != "" &&
			!strings.HasPrefix(variant, ".") &&
			!strings.HasSuffix(variant, ".") &&
			!strings.Contains(variant, "..") {
			return variant, true
		}
	}
	return "", false
}

// deploymentsFileFor returns the deployments file name in ConfigDir that
// corresponds to a backup declaration variant.
func deploymentsFileFor(variant string) string {
	if variant == "" {
		return "deployments.yml"
	}
	return "deployments." + variant + ".yml"
}

// backupOf reads the backup declarations of ConfigDir in the worktree and
// answers how many there are and the sentences of BackupRefusals joined by
// "; ". An error is a file it cannot read.
func backupOf(root *os.Root) (int, string, error) {
	names, err := tool.ReadDirNames(root, ConfigDir)
	if err != nil {
		return 0, "", err
	}
	sort.Strings(names)
	count := 0
	var refusals []string
	for _, name := range names {
		variant, ok := BackupDeclaration(name)
		if !ok {
			continue
		}
		raw, err := tool.ReadFile(root, ConfigDir+"/"+name, maxFile)
		if err != nil {
			return 0, "", err
		}
		if raw == nil {
			continue
		}
		count++
		depName := deploymentsFileFor(variant)
		depRaw, err := tool.ReadFile(root, ConfigDir+"/"+depName, maxFile)
		if err != nil {
			return 0, "", err
		}
		refusals = append(refusals, BackupRefusals(name, raw, depName, depRaw)...)
	}
	return count, strings.Join(refusals, "; "), nil
}

// BackupRefusals validates a backup[.variant].yml declaration against its
// corresponding deployments[.variant].yml file and returns one refusal
// sentence per problem.
func BackupRefusals(name string, raw []byte, depName string, depRaw []byte) []string {
	path := ConfigDir + "/" + name
	depPath := ConfigDir + "/" + depName
	if depRaw == nil {
		return []string{fmt.Sprintf("%s declares backup settings, but %s is not in the worktree", path, depPath)}
	}

	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	err := dec.Decode(&doc)
	if errors.Is(err, io.EOF) {
		// Empty or comment-only file: defaults apply.
		return nil
	}
	if err != nil {
		return []string{fmt.Sprintf("%s does not parse: %v", path, err)}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return []string{fmt.Sprintf("%s must contain a single YAML document", path)}
	} else if !errors.Is(err, io.EOF) {
		return []string{fmt.Sprintf("%s does not parse: %v", path, err)}
	}

	root := deref(&doc)
	if root == nil {
		return nil
	}
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil
		}
		root = deref(root.Content[0])
	}
	if root == nil || (root.Kind == yaml.ScalarNode && root.Tag == "!!null") {
		return nil
	}
	if root.Kind != yaml.MappingNode {
		return []string{fmt.Sprintf("%s must be a YAML mapping", path)}
	}

	var refusals []string
	seen := map[string]bool{}
	var (
		hasBackup    bool
		backupVal    bool
		hasReason    bool
		reasonVal    string
		hasCopies    bool
		hasDatabases bool
		hasFiles     bool
		filesNode    *yaml.Node
	)

	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode, vNode := root.Content[i], deref(root.Content[i+1])
		key := kNode.Value
		if seen[key] {
			refusals = append(refusals, fmt.Sprintf("%s has duplicate key `%s`", path, key))
			continue
		}
		seen[key] = true

		switch key {
		case "backup":
			b, ok := decodeBool(vNode)
			if !ok {
				refusals = append(refusals, fmt.Sprintf("%s: `backup` must be a boolean", path))
				continue
			}
			hasBackup = true
			backupVal = b
		case "reason":
			s, ok := decodeNonEmptyString(vNode)
			if !ok {
				refusals = append(refusals, fmt.Sprintf("%s: `reason` must be a non-empty string", path))
				continue
			}
			hasReason = true
			reasonVal = s
		case "copies":
			hasCopies = true
			refusals = append(refusals, validateCopies(path, "copies", vNode)...)
		case "databases":
			hasDatabases = true
			refusals = append(refusals, validateDatabases(path, vNode)...)
		case "files":
			hasFiles = true
			filesNode = vNode
		default:
			refusals = append(refusals, fmt.Sprintf("%s has unknown field `%s`", path, key))
		}
	}

	if hasBackup && !backupVal {
		if !hasReason || strings.TrimSpace(reasonVal) == "" {
			if !seen["reason"] {
				refusals = append(refusals, fmt.Sprintf("%s sets `backup: false` without a non-empty `reason`", path))
			}
		}
		if hasCopies {
			refusals = append(refusals, fmt.Sprintf("%s sets `backup: false` and cannot also set `copies`", path))
		}
		if hasDatabases {
			refusals = append(refusals, fmt.Sprintf("%s sets `backup: false` and cannot also set `databases`", path))
		}
		if hasFiles {
			refusals = append(refusals, fmt.Sprintf("%s sets `backup: false` and cannot also set `files`", path))
		}
	} else if seen["reason"] {
		refusals = append(refusals, fmt.Sprintf("%s sets `reason` without `backup: false`", path))
	}

	if hasFiles {
		privateVols := parsePrivateVolumes(depRaw)
		refusals = append(refusals, validateFiles(path, depPath, filesNode, privateVols)...)
	}

	return refusals
}

func validateDatabases(path string, node *yaml.Node) []string {
	if node == nil || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		return []string{fmt.Sprintf("%s: `databases` must be a boolean or mapping", path)}
	}
	if b, ok := decodeBool(node); ok {
		if !b {
			return []string{fmt.Sprintf("%s: `databases: false` needs a reason; write `databases: { backup: false, reason: ... }`", path)}
		}
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return []string{fmt.Sprintf("%s: `databases` must be a boolean or mapping", path)}
	}
	return validateTargetMapping(path, "databases", node)
}

func validateFiles(path, depPath string, node *yaml.Node, privateVols map[string]bool) []string {
	if node == nil || node.Kind != yaml.MappingNode {
		return []string{fmt.Sprintf("%s: `files` must be a mapping of private volume names", path)}
	}
	var refusals []string
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		kNode, vNode := node.Content[i], deref(node.Content[i+1])
		vol := kNode.Value
		if seen[vol] {
			refusals = append(refusals, fmt.Sprintf("%s: `files` has duplicate volume `%s`", path, vol))
			continue
		}
		seen[vol] = true
		if !privateVols[vol] {
			refusals = append(refusals, fmt.Sprintf("%s: `files.%s` is not a private volume declared in %s (%s)", path, vol, depPath, describePrivateVolumes(privateVols)))
		}
		if vNode == nil || vNode.Kind != yaml.MappingNode {
			refusals = append(refusals, fmt.Sprintf("%s: `files.%s` must be a mapping", path, vol))
			continue
		}
		refusals = append(refusals, validateTargetMapping(path, "files."+vol, vNode)...)
	}
	return refusals
}

func validateTargetMapping(path, field string, node *yaml.Node) []string {
	var refusals []string
	seen := map[string]bool{}
	var (
		hasBackup bool
		backupVal bool
		hasReason bool
		reasonVal string
		hasCopies bool
	)
	for i := 0; i+1 < len(node.Content); i += 2 {
		kNode, vNode := node.Content[i], deref(node.Content[i+1])
		key := kNode.Value
		if seen[key] {
			refusals = append(refusals, fmt.Sprintf("%s: `%s` has duplicate key `%s`", path, field, key))
			continue
		}
		seen[key] = true
		switch key {
		case "backup":
			b, ok := decodeBool(vNode)
			if !ok {
				refusals = append(refusals, fmt.Sprintf("%s: `%s.backup` must be a boolean", path, field))
				continue
			}
			hasBackup = true
			backupVal = b
		case "reason":
			s, ok := decodeNonEmptyString(vNode)
			if !ok {
				refusals = append(refusals, fmt.Sprintf("%s: `%s.reason` must be a non-empty string", path, field))
				continue
			}
			hasReason = true
			reasonVal = s
		case "copies":
			hasCopies = true
			refusals = append(refusals, validateCopies(path, field+".copies", vNode)...)
		default:
			refusals = append(refusals, fmt.Sprintf("%s: `%s` has unknown field `%s`", path, field, key))
		}
	}
	if hasBackup && !backupVal {
		if !hasReason || strings.TrimSpace(reasonVal) == "" {
			if !seen["reason"] {
				refusals = append(refusals, fmt.Sprintf("%s: `%s` sets `backup: false` without a non-empty `reason`", path, field))
			}
		}
		if hasCopies {
			refusals = append(refusals, fmt.Sprintf("%s: `%s` sets `backup: false` and cannot also set `copies`", path, field))
		}
	} else if seen["reason"] {
		refusals = append(refusals, fmt.Sprintf("%s: `%s` sets `reason` without `backup: false`", path, field))
	}
	return refusals
}

var allowedCopyUnits = map[string]bool{
	"daily":   true,
	"weekly":  true,
	"monthly": true,
	"yearly":  true,
}

func validateCopies(path, field string, node *yaml.Node) []string {
	if node == nil || node.Kind != yaml.MappingNode {
		return []string{fmt.Sprintf("%s: `%s` must be a mapping with at least one positive integer (daily, weekly, monthly, or yearly)", path, field)}
	}
	var refusals []string
	seen := map[string]bool{}
	validCount := 0
	for i := 0; i+1 < len(node.Content); i += 2 {
		kNode, vNode := node.Content[i], deref(node.Content[i+1])
		unit := kNode.Value
		if seen[unit] {
			refusals = append(refusals, fmt.Sprintf("%s: `%s` has duplicate unit `%s`", path, field, unit))
			continue
		}
		seen[unit] = true
		if !allowedCopyUnits[unit] {
			refusals = append(refusals, fmt.Sprintf("%s: `%s` has unknown unit `%s` (allowed: daily, weekly, monthly, yearly)", path, field, unit))
			continue
		}
		n, ok := decodePositiveInt(vNode)
		if !ok || n <= 0 {
			refusals = append(refusals, fmt.Sprintf("%s: `%s.%s` must be a positive integer", path, field, unit))
			continue
		}
		validCount++
	}
	if len(seen) == 0 {
		refusals = append(refusals, fmt.Sprintf("%s: `%s` must specify at least one unit (daily, weekly, monthly, or yearly) with a positive integer", path, field))
	} else if validCount == 0 && len(refusals) == 0 {
		refusals = append(refusals, fmt.Sprintf("%s: `%s` must specify at least one positive integer", path, field))
	}
	return refusals
}

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func decodeBool(n *yaml.Node) (bool, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!bool" {
		return false, false
	}
	var b bool
	if err := n.Decode(&b); err != nil {
		return false, false
	}
	return b, true
}

func decodeNonEmptyString(n *yaml.Node) (string, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", false
	}
	var s string
	if err := n.Decode(&s); err != nil {
		return "", false
	}
	if strings.TrimSpace(s) == "" {
		return "", false
	}
	return s, true
}

func decodePositiveInt(n *yaml.Node) (int, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!int" {
		return 0, false
	}
	var v int
	if err := n.Decode(&v); err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// parsePrivateVolumes extracts private volume names from a deployments[.variant].yml
// file's `volumes:` field (comma-separated entries of the form `private:<name>:<path>[:ro]`).
func parsePrivateVolumes(depRaw []byte) map[string]bool {
	out := map[string]bool{}
	var root map[string]any
	if err := yaml.Unmarshal(depRaw, &root); err != nil {
		return out
	}
	addItem := func(item string) {
		item = strings.TrimSpace(item)
		if item == "" {
			return
		}
		parts := strings.Split(item, ":")
		if len(parts) >= 3 && parts[0] == "private" && parts[1] != "" {
			out[parts[1]] = true
		}
	}
	switch v := root["volumes"].(type) {
	case string:
		for _, item := range strings.Split(v, ",") {
			addItem(item)
		}
	case []any:
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				for _, item := range strings.Split(s, ",") {
					addItem(item)
				}
			}
		}
	}
	return out
}

func describePrivateVolumes(vols map[string]bool) string {
	if len(vols) == 0 {
		return "it declares no private volumes"
	}
	names := make([]string, 0, len(vols))
	for k := range vols {
		names = append(names, "`"+k+"`")
	}
	sort.Strings(names)
	return "declared private volumes: " + strings.Join(names, ", ")
}
