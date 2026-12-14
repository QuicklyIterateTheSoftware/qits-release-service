package store_test

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// qits-3882: an image build's lease is recorded while it builds, a null push
// token keeps the stored one, and a BUILT or FAILED outcome is never written
// again, by a lease or by another outcome. An outcome needs no row before it.
func TestImageBuildOutcomesStay(t *testing.T) {
	pool := testkit.Database(t)
	q := store.New(pool)
	insert(t, q, "a", "r", 1, "RELEASED")
	lease := func(ref, id string, cred *string) {
		t.Helper()
		if err := q.UpsertImageBuildLease(ctx, store.UpsertImageBuildLeaseParams{OwnerRef: ref, RequestID: "a", Version: "1", Generation: 1, Name: "qits/x", LeaseID: &id, CredentialID: cred}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(ref, state, digest string) {
		t.Helper()
		if err := q.FinishImageBuild(ctx, store.FinishImageBuildParams{OwnerRef: ref, RequestID: "a", Version: "1", Generation: 1, Name: "qits/x", State: state, Detail: state + " detail", Digest: digest}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(ref string) store.ReleaseImageBuild {
		t.Helper()
		row, err := q.GetImageBuild(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	lease("img-1", "lease-1", ptr("tok-1"))
	lease("img-1", "lease-2", nil)
	if row := get("img-1"); row.State != "BUILDING" || *row.LeaseID != "lease-2" || row.CredentialID == nil || *row.CredentialID != "tok-1" {
		t.Fatalf("%+v", row)
	}
	finish("img-1", "BUILT", "sha256:abc")
	lease("img-1", "lease-3", ptr("tok-3"))
	finish("img-1", "FAILED", "")
	if row := get("img-1"); row.State != "BUILT" || row.Digest != "sha256:abc" || *row.LeaseID != "lease-2" || *row.CredentialID != "tok-1" {
		t.Fatalf("a BUILT row was written again: %+v", row)
	}
	finish("img-2", "FAILED", "")
	finish("img-2", "BUILT", "sha256:def")
	lease("img-2", "lease-4", nil)
	if row := get("img-2"); row.State != "FAILED" || row.Detail != "FAILED detail" || row.LeaseID != nil {
		t.Fatalf("a FAILED row was written again: %+v", row)
	}
}
