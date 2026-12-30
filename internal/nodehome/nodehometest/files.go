package nodehometest

import (
	"context"
	"maps"
	"slices"
	"sync"

	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/room"
)

// Files stands in for the files of the requests (nodehome.Files): a request with a tmpfs,
// a directory for each request, and a preparer that somebody else has put.
type Files struct {
	mu sync.Mutex
	// NotReady, PrepareWaits and DeleteWaits are why the node, a directory or its removal has to
	// wait; "" when nothing does.
	NotReady, PrepareWaits, DeleteWaits string
	// PreparerID is the container of a node's preparer, by the node.
	PreparerID map[string]string
	Replacing  bool
	// Before is called ahead of each call with its name ("prepare", "request", "delete").
	Before func(call string) error
	dirs   map[string]bool
	synced int
}

var _ nodehome.Files = (*Files)(nil)

func (f *Files) before(call string) error {
	if f.Before != nil {
		return f.Before(call)
	}
	return nil
}

// Request implements nodehome.Files. The step daemon's token is a secret.
func (f *Files) Request(_ context.Context, a nodehome.Ask) (nodescontrol.Request, error) {
	if err := f.before("request"); err != nil {
		return nodescontrol.Request{}, err
	}
	env := maps.Clone(a.Spec.Env)
	delete(env, "TOKEN")
	env["QITS_RELEASE_NO_RUNNER_BUILDER"] = "1"
	return nodescontrol.Request{Consumer: "qits-release", Reference: a.OwnerRef, Image: a.Spec.Image, User: a.Spec.User, Environment: env, Job: true,
		Secrets: map[string]string{"TOKEN": a.Spec.Env["TOKEN"]}, Tmpfs: []nodescontrol.Tmpfs{{Path: "/tmp", SizeMB: room.BeginMB}},
		Directories: []nodescontrol.Directory{{Source: nodehome.Directory(a.WorkKey), Path: "/work/" + a.WorkKey}}}, nil
}

// Prepare implements nodehome.Files.
func (f *Files) Prepare(_ context.Context, a nodehome.Ask) error {
	if err := f.before("prepare"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.PrepareWaits != "" {
		return &nodehome.NotReady{Why: f.PrepareWaits}
	}
	if f.dirs == nil {
		f.dirs = map[string]bool{}
	}
	f.dirs[a.NodeID+" "+a.WorkKey] = true
	return nil
}

// Delete implements nodehome.Files.
func (f *Files) Delete(_ context.Context, node, workKey string) error {
	if err := f.before("delete"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DeleteWaits != "" {
		return &nodehome.NotReady{Why: f.DeleteWaits}
	}
	delete(f.dirs, node+" "+workKey)
	return nil
}

// Directories are the directories that are there, as "<node> <work key>".
func (f *Files) Directories() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.dirs))
}

// Ready implements nodehome.Files.
func (f *Files) Ready(context.Context, string) error {
	if f.NotReady != "" {
		return &nodehome.NotReady{Why: f.NotReady}
	}
	return nil
}

// Preparer implements nodehome.Files.
func (f *Files) Preparer(_ context.Context, node string) (nodehome.Preparer, error) {
	return nodehome.Preparer{NodeID: node, ContainerID: f.PreparerID[node], Replacing: f.Replacing}, nil
}

// Preparers implements nodehome.Files.
func (f *Files) Preparers(ctx context.Context) (out []nodehome.Preparer, _ error) {
	for _, node := range slices.Sorted(maps.Keys(f.PreparerID)) {
		p, _ := f.Preparer(ctx, node)
		out = append(out, p)
	}
	return out, nil
}

// Sync implements nodehome.Files.
func (f *Files) Sync(context.Context, func(string) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced++
	return nil
}

// Synced is how often Sync was called.
func (f *Files) Synced() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.synced
}

// Pending implements nodehome.Files.
func (f *Files) Pending(context.Context, string) bool { return false }
