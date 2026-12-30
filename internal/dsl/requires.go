package dsl

import (
	"fmt"
	"slices"
	"strings"
)

// Capabilities is the closed set of values of release.yml's requires: what a node must have
// to take the request (qits-4173).
var Capabilities = []string{"kvm"}

// ValidateRequires refuses a value outside Capabilities, or one named twice.
func ValidateRequires(req []string) error {
	known := strings.Join(Capabilities, ", ")
	for i, v := range req {
		if !slices.Contains(Capabilities, v) {
			return fmt.Errorf("unknown capability %q (known: %s)", v, known)
		}
		if slices.Contains(req[:i], v) {
			return fmt.Errorf("duplicate capability %q in requires (known: %s)", v, known)
		}
	}
	return nil
}
