package daemonproto

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/target"
)

func TestAFrameDecodesToItsType(t *testing.T) {
	b, err := Encode(Run{Type: TypeRun, Key: "step-1-1", Script: "true", Env: map[string]string{"A": "b"}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := v.(*Run)
	if !ok || r.Key != "step-1-1" || r.Env["A"] != "b" {
		t.Fatalf("decoded %#v", v)
	}
}

func TestAnUnknownFrameIsSkippable(t *testing.T) {
	if _, err := Decode([]byte(`{"type":"later"}`)); !errors.Is(err, ErrUnknown) {
		t.Fatalf("err = %v, want ErrUnknown", err)
	}
}

// The step daemon tells a build the runner let in by the variable
// qits-release sets; the package does not take in target for it.
func TestTheSharedBuildersAddressIsTheTargets(t *testing.T) {
	if EnvSharedBuildHost != target.EnvSharedBuildHost {
		t.Fatalf("%s, not %s", EnvSharedBuildHost, target.EnvSharedBuildHost)
	}
}

// A refusal for the node mirror is the runner's reason on one short line, and
// never the refusal for a volume.
func TestARefusalForTheNodeMirrorIsShortAndOnOneLine(t *testing.T) {
	const own = "the node mirror is about to be replaced; a release step waits for that"
	for reason, want := range map[string]string{
		"the mirror goes":                   "the mirror goes",
		" the\n\tmirror\x00 goes\r\n":       "the mirror goes",
		"\x00":                              own,
		fmt.Sprintf(VolumeNotHeld, "rel-a"): own,
		"the work volume of rel-a is not\nheld on this target": own,
		strings.Repeat("é", 300):                               strings.Repeat("é", 300),
		strings.Repeat("é", 301):                               strings.Repeat("é", 299) + "…",
	} {
		if got := MirrorWaits(reason); got != want {
			t.Errorf("%q: %q, not %q", reason, got, want)
		}
	}
}
