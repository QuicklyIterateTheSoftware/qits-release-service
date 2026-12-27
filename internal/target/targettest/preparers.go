package targettest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"sync"

	"qits.wohlben.eu/qits-release-service/internal/target/systemtarget"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// PreparerSpecs is qits-system's half of a preparer exchange (qits-5451): it
// holds one spec and answers its hash, takes a new one at once, and keeps
// every lease RUNNING under its id. No other call of the leases API is served.
type PreparerSpecs struct {
	systemtarget.Leases
	// On are the preparers' leases, id by target.
	On map[string]string

	mu         sync.Mutex
	spec       *leases.LeaseSpec
	hash       string
	puts       int
	fail, lose bool
}

// Fail has every put fail: before it is taken, or, with lose, after it, so
// that only its answer is lost. Two false: puts succeed.
func (p *PreparerSpecs) Fail(fail, lose bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail, p.lose = fail, lose
}

// Take has qits-system take spec, as from a version that writes no mark.
func (p *PreparerSpecs) Take(spec leases.LeaseSpec) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, _ := json.Marshal(spec)
	sum := sha256.Sum256(b)
	p.spec, p.hash = &spec, hex.EncodeToString(sum[:])
}

// Env is a variable of the spec it holds, which its answers do not tell.
func (p *PreparerSpecs) Env(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.spec == nil {
		return ""
	}
	return p.spec.Env[name]
}

// Hash is the hash of the spec it holds.
func (p *PreparerSpecs) Hash() string { p.mu.Lock(); defer p.mu.Unlock(); return p.hash }

// Puts is how often a spec was put, taken or not.
func (p *PreparerSpecs) Puts() int { p.mu.Lock(); defer p.mu.Unlock(); return p.puts }

// GetReleasePreparer answers the spec it holds, its env values redacted.
func (p *PreparerSpecs) GetReleasePreparer(context.Context) (leases.ReleasePreparer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.spec == nil {
		return leases.ReleasePreparer{}, nil
	}
	spec := *p.spec
	spec.Env = maps.Clone(spec.Env)
	for k := range spec.Env {
		spec.Env[k] = "<redacted>"
	}
	out := leases.ReleasePreparer{OwnerApp: "qits-release", Spec: &spec, SpecHash: p.hash}
	for on, id := range p.On {
		out.Leases = append(out.Leases, leases.Lease{ID: id, TargetID: on, State: leases.StateRunning, Spec: &spec, SpecHash: p.hash})
	}
	return out, nil
}

// PutReleasePreparer takes spec, or fails (Fail).
func (p *PreparerSpecs) PutReleasePreparer(ctx context.Context, spec leases.LeaseSpec) (leases.ReleasePreparer, error) {
	p.mu.Lock()
	p.puts++
	fail, lose := p.fail, p.lose
	p.mu.Unlock()
	if fail && !lose {
		return leases.ReleasePreparer{}, errors.New("targettest: the put failed")
	}
	p.Take(spec)
	if fail {
		return leases.ReleasePreparer{}, errors.New("targettest: the put's answer was lost")
	}
	return p.GetReleasePreparer(ctx)
}

// FindExecs answers no command: a step here runs through its daemon.
func (p *PreparerSpecs) FindExecs(context.Context, string, string) ([]leases.Exec, error) {
	return nil, nil
}
