package daemonproto

import (
	"errors"
	"testing"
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
