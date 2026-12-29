package daemontarget

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The shared image builders (qits-5760, internal/imagebuilder) are the third kind of
// container with a step daemon, beside a request's and the preparers. They are no
// leases: nodes-control has them, and only their commands go through here. A
// builder's daemon has a token of its own, bound to the container's id.

// builderOwner begins the owner ref of a builder's daemon token.
const builderOwner = "image-builder/"

// BuilderEnv is the environment of the step daemon in the builder containerID, its
// token apart. Asked again, it is the same.
func (t *Target) BuilderEnv(ctx context.Context, containerID string) (env, secrets map[string]string, err error) {
	owner := builderOwner + containerID
	tok, err := t.token(ctx, owner)
	if err != nil {
		return nil, nil, err
	}
	if tok.LeaseID == nil || *tok.LeaseID != containerID {
		if err := t.q().SetDaemonTokenLease(ctx, store.SetDaemonTokenLeaseParams{OwnerRef: owner, LeaseID: &containerID}); err != nil {
			return nil, nil, err
		}
	}
	return map[string]string{daemonproto.EnvURL: t.URL}, map[string]string{daemonproto.EnvToken: tok.Token}, nil
}

// DaemonConnected says whether the step daemon of a container is connected to this
// process.
func (t *Target) DaemonConnected(containerID string) bool {
	return t.Hub != nil && t.Hub.Connected(containerID)
}

// ForgetCommand has the daemon delete an ended command and its log, and deletes its
// row: a builder lives for weeks, and its commands are looked at once.
func (t *Target) ForgetCommand(ctx context.Context, containerID, key string) {
	if t.Hub == nil {
		return
	}
	if err := t.Hub.Forget(ctx, containerID, key); err != nil && ctx.Err() == nil {
		t.log().Info("a command of an image builder was not forgotten", "container", containerID, "command", key, "error", err)
	}
}

// ForgetBuilder deletes the token and the rows of a builder that was given up.
func (t *Target) ForgetBuilder(ctx context.Context, containerID string) error {
	return t.forget(ctx, containerID)
}
