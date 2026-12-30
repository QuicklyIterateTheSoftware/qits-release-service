package system_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/system"
)

// Where a new request goes (qits-5342): the least work per CPU among the nodes that have the
// memory, and with as much work the most free memory.
func TestForNew(t *testing.T) {
	node := func(name string, freeMB, work, cpus int) system.Room {
		return system.Room{TargetID: name, Name: name, FreeMB: freeMB, Work: work, CPUs: cpus}
	}
	for _, c := range []struct {
		name    string
		largest int
		rooms   []system.Room
		want    []string
	}{
		{"2026-12-30: four requests on the large node", 6000, []system.Room{node("workstation", 25000, 4, 24), node("ws-proof", 17000, 0, 12)}, []string{"ws-proof", "workstation"}},
		{"both idle: the larger one", 6000, []system.Room{node("ws-proof", 28000, 0, 12), node("workstation", 25000, 0, 24)}, []string{"workstation", "ws-proof"}},
		{"as much work: the most memory", 6000, []system.Room{node("ws-proof", 17000, 0, 12), node("workstation", 25000, 1, 24)}, []string{"workstation", "ws-proof"}},
		{"not enough memory for the largest step", 6000, []system.Room{node("laptop", 5999, 0, 12), node("workstation", 6000, 5, 24)}, []string{"workstation", "laptop"}},
		{"no memory at all, and no step known", 0, []system.Room{node("laptop", 0, 0, 12), node("workstation", 1, 5, 24)}, []string{"workstation", "laptop"}},
		{"none has the memory: the most of it", 9000, []system.Room{node("laptop", 5000, 0, 12), node("workstation", 6000, 5, 24)}, []string{"workstation", "laptop"}},
		{"unknown work is not preferred", 0, []system.Room{node("ws-proof", 45000, 0, 0), node("workstation", 6000, 5, 24)}, []string{"workstation", "ws-proof"}},
		{"all unknown: the most memory", 0, []system.Room{node("a", 1000, 0, 0), node("b", 2000, 0, 0)}, []string{"b", "a"}},
	} {
		for range 2 {
			if got := names(system.ForNew(c.rooms, nil, c.largest)); !slices.Equal(got, c.want) {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
			slices.Reverse(c.rooms)
		}
	}
}

// A node of qits-system says only how much memory it has for releases in all: a step that needs
// more would wait there for good (qits-5342).
func TestForNewLeavesOutALeaseNodeThatIsTooSmall(t *testing.T) {
	proof := system.Room{Name: "ws-proof", FreeMB: 17000, TotalMB: 17000, CPUs: 12}
	busy := system.Room{Name: "workstation", FreeMB: 9000, TotalMB: 45000, FitsMB: 40000, SizeMB: 44000, CPUs: 24, Work: 5, BeginsMB: 2048}
	unknown := system.Room{Name: "unknown", FreeMB: 100}
	for _, c := range []struct {
		name    string
		largest int
		rooms   []system.Room
		want    []string
	}{
		{"larger than all its memory", 20000, []system.Room{proof, busy}, []string{"workstation"}},
		{"just as large", 17000, []system.Room{proof, busy}, []string{"ws-proof", "workstation"}},
		{"how much it has is not known", 20000, []system.Room{proof, unknown}, []string{"unknown"}},
		{"too large for every node: its step says so", 50000, []system.Room{proof, busy}, []string{"ws-proof", "workstation"}},
	} {
		if got := names(system.ForNew(c.rooms, nil, c.largest)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func names(rooms []system.Room) (out []string) {
	for _, r := range rooms {
		out = append(out, r.Name)
	}
	return out
}

// A request's container begins with more than a small step needs (qits-5342): where that is
// not free no request begins, however little it has to do.
func TestForNewCountsWhatARequestBeginsWith(t *testing.T) {
	second := system.Room{Name: "second", FreeMB: 1780, SizeMB: 2300, FitsMB: 2300, CPUs: 24, BeginsMB: 2048}
	laptop := system.Room{Name: "laptop", FreeMB: 2100, SizeMB: 3800, FitsMB: 3800, CPUs: 12, Work: 2, BeginsMB: 2048}
	lease := system.Room{Name: "lease", FreeMB: 1600, CPUs: 12, Work: 2}
	small := system.Room{Name: "small", FreeMB: 1900, SizeMB: 1900, FitsMB: 1900, CPUs: 24, BeginsMB: 2048}
	for _, c := range []struct {
		name  string
		rooms []system.Room
		want  []string
	}{
		{"idle, and not enough free to begin", []system.Room{second, laptop}, []string{"laptop"}},
		{"it waits for the first that is free", []system.Room{second}, nil},
		{"a lease begins with less", []system.Room{second, lease}, []string{"lease"}},
		{"never on this one", []system.Room{small, second, laptop}, []string{"laptop"}},
		{"never on this one, and not now on the other", []system.Room{small, second}, nil},
		{"never on any: its step says so", []system.Room{small}, []string{"small"}},
	} {
		if got := names(system.ForNew(c.rooms, nil, 1500)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
