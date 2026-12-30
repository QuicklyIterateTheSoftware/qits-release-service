package consistency

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigDir is the directory of the public declarations, relative to the
// worktree.
const ConfigDir = ".config/qits"

// The public declaration (qits-5197), with its variants
// endpoints.<variant>.yml, as qits-deployments names them (endpoints PathOf).
const endpointsStem = "endpoints"

// accessFix is what a refusal tells the owner to write.
const accessFix = "write `access: key`, or `access: open` with the reason in a comment beside it"

// PublicDeclaration reports whether name, a file of ConfigDir, is a public
// declaration this check reads: endpoints.yml or a variant of it.
func PublicDeclaration(name string) bool {
	if name == endpointsStem+".yml" {
		return true
	}
	if variant, ok := strings.CutPrefix(name, endpointsStem+"."); ok {
		if variant, ok = strings.CutSuffix(variant, ".yml"); ok && variant != "" {
			return true
		}
	}
	return false
}

// AccessRefusals says, one sentence each, which https endpoint of the file
// name (a name of ConfigDir, PublicDeclaration) leaves its access out or
// names one that is neither key nor open. A file or an entry of a shape this
// check does not know answers nothing: qits-deployments refuses it itself. A
// port endpoint has no access and is not looked at.
func AccessRefusals(name string, raw []byte) []string {
	path := ConfigDir + "/" + name
	var root map[string]any
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil
	}
	entries, _ := root["endpoints"].([]any)
	var refusals []string
	for _, e := range entries {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		target, ok := m["https"]
		if !ok {
			continue
		}
		subject := fmt.Sprintf("%s's https endpoint `%v`", path, target)
		access := m["access"] // an empty `access:` says nothing either
		switch {
		case access == nil:
			refusals = append(refusals, subject+" does not say its access: "+accessFix)
		case access != "key" && access != "open":
			refusals = append(refusals, fmt.Sprintf("%s has the access `%v`, which is neither key nor open: %s", subject, access, accessFix))
		}
	}
	return refusals
}
