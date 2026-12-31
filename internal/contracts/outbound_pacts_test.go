package contracts_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	maintenancegoldenmasters "qits.wohlben.eu/qits-maintenance-golden-masters"
	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/deployments"
	"qits.wohlben.eu/qits-release-service/internal/holdings"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/maintenance"
	"qits.wohlben.eu/qits-release-service/internal/publish"
)

// The calls whose providers once published no Go golden masters
// (qits-4217): each row is a recorded (state, operation), made through the
// real client.

// recordedText is a recorded non-JSON request body, each {param} its example.
func recordedText(t *testing.T, op contracts.Operation) string {
	var text string
	if err := json.Unmarshal(op.Body, &text); err != nil {
		t.Fatalf("golden master %s/%s: the request body is no text: %v", op.State, op.OperationID, err)
	}
	return op.Example(text)
}

// publishRows are the publish step's calls to qits-artifacts' store
// (internal/publish, the qits CLI's `artifacts publish`): the content-hash
// and release-origin reads that decide a publish, the uploads, the SBOM,
// and the daemon and docs publishes.
//
// Not pacted, for want of a recording: the apk upload (qits-artifacts
// records no putApk); an npm package's PUT (the one recording carries an
// access field and an integrity this service does not send); and the
// second request of a 409 (the daemon's HEAD, the docs' GET), which no row
// of one request can hold.
func publishRows(t *testing.T, gm *contracts.GoldenMasters) []contracts.GoldenRow {
	const once = "internal/publish.registry.once"
	trigger := contracts.Trigger{Kind: "command", Key: "command", Value: publish.PublishCommand}
	const docsRepository, docsProject = "contract-docs-repository", "qits"
	hashRow := func(state, operationID, which string, found bool) contracts.GoldenRow {
		r := contracts.GoldenRow{Trigger: trigger, State: state, OperationID: operationID, Client: once,
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				at := op.Params["version"]
				if which == "newest" {
					at = "newest"
				}
				version, hash, ok, err := publish.PactHashOf(base, op.Params["type"], op.Params["name"], at)
				switch {
				case err != nil:
					return err
				case ok != found:
					return fmt.Errorf("found %v, want %v", ok, found)
				case found && (version == "" || hash == ""):
					return errors.New("no version or content hash")
				}
				return nil
			}}
		if found {
			r.Consumes = []string{"version", "contentHash"}
		}
		return r
	}
	put := func(state, operationID, path string, ctype string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: operationID, Client: once,
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				body := op.BinaryBody
				if body == nil {
					body = []byte(recordedText(t, op))
				}
				return publish.PactPut(base, op.Example(path), body, ctype)
			}}
	}
	// A go.mod goes as text/plain, where the recording sent a charset too.
	goMod := put("no go module with the given path", "putGoModuleMod", "/artifacts/go/go/{module}/@v/{version}.mod", "text/plain")
	modOp, err := gm.Operation(goMod.State, goMod.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	goMod.Body, goMod.BodyType = []byte(recordedText(t, modOp)), "text/plain"
	return []contracts.GoldenRow{
		hashRow("a content hash recorded for the coordinate", "getContentHash", "version", true),
		hashRow("no maven artifact published at the version", "getContentHash", "version", false),
		hashRow("a content hash recorded for the coordinate", "getNewestContentHash", "newest", true),
		hashRow("no maven artifact published at the version", "getNewestContentHash", "newest", false),
		{Trigger: trigger, State: "a release origin recorded for a version", OperationID: "listReleaseOrigins", Client: once,
			Consumes: []string{"origins[].version", "origins[].repositoryName"},
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				why, err := publish.PactForeign(base, op.Params["packageType"], op.Params["packageName"], op.Params["version"], "qits-contract-origin-service")
				if err == nil && why != "" {
					err = fmt.Errorf("the newest version reads as foreign: %s", why)
				}
				return err
			}},
		put("no maven jar published at the version", "putMavenFile", "/artifacts/maven/maven/{groupPath}/{artifact}/{version}/{artifact}-{version}.jar", "application/java-archive"),
		put("no maven artifact published at the version", "putMavenFile", "/artifacts/maven/maven/{groupPath}/{artifact}/{version}/{artifact}-{version}.pom", "application/xml"),
		goMod,
		put("a go module version with its go.mod published and no zip yet", "putGoModuleZip", "/artifacts/go/go/{module}/@v/{version}.zip", "application/zip"),
		put("an npm package published at a version", "putNpmDistTag", "/artifacts/npm/npm/-/package/{package}/dist-tags/{tag}", "application/json"),
		{Trigger: trigger, State: "no sbom published for the coordinate", OperationID: "putSbom", Client: once,
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				return publish.PactSbom(base, op.Params["packageType"], op.Params["packageName"], op.Params["version"], op.Body)
			}},
		// The image SBOM backfill's list of the versions still held (qits-5233),
		// with no page size where the recording has one: the list comes whole.
		{Trigger: trigger, State: "an image pushed under a tag", OperationID: "listImageTags", Client: once, Query: map[string]string{},
			Consumes: []string{"tags"},
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				tags, err := publish.PactImageTags(base, op.Params["name"])
				if err == nil && len(tags) == 0 {
					err = errors.New("no tag of an image pushed under one")
				}
				return err
			}},
		{Trigger: trigger, State: "no image with the given name", OperationID: "listImageTags", Client: once, Query: map[string]string{},
			Consumes: []string{"tags"},
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				tags, err := publish.PactImageTags(base, op.Params["name"])
				if err == nil && len(tags) != 0 {
					err = fmt.Errorf("the tags %v of an image the store does not hold", tags)
				}
				return err
			}},
		{Trigger: trigger, State: "a daemon nothing has published", OperationID: "putDaemon", Client: once,
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				outcome, err := publish.PactPublishDaemon(base, op.Params["daemon"], op.Params["version"], []byte(recordedText(t, op)))
				if err == nil && outcome != publish.OutcomePublished {
					err = fmt.Errorf("outcome %s", outcome)
				}
				return err
			}},
		{Trigger: trigger, State: "no docs bundle published for the coordinate", OperationID: "putDocs", Client: once,
			// Whose site it is (qits-5116); the recording holds neither.
			RequestHeaders: map[string]string{
				"X-Artifacts-Meta-git.repository.name": docsRepository,
				"X-Artifacts-Meta-qits.project.slug":   docsProject,
			},
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				outcome, err := publish.PactPublishDocs(base, docsRepository, docsProject, op.Params["site"], op.Params["version"], op.BinaryBody)
				if err == nil && outcome != publish.OutcomePublished {
					err = fmt.Errorf("outcome %s", outcome)
				}
				return err
			}},
		{Trigger: trigger, State: "a docs site published with a content hash", OperationID: "listDocsVersions", Client: once,
			// The metadata whole: its key content.hash holds a dot, which no
			// path can name.
			Consumes: []string{"versions[].version", "versions[].metadata"},
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				version, hash, found, err := publish.PactNewestDocs(base, op.Params["site"])
				if err == nil && (!found || version == "" || hash == "") {
					err = fmt.Errorf("the newest docs read %q %q %v", version, hash, found)
				}
				return err
			}},
		{Trigger: trigger, State: "no docs bundle published for the coordinate", OperationID: "listDocsVersions", Client: once,
			Call: func(_ context.Context, base string, op contracts.Operation) error {
				_, _, found, err := publish.PactNewestDocs(base, op.Params["site"])
				if err == nil && found {
					err = errors.New("a docs version where the store holds none")
				}
				return err
			}},
	}
}

// storedDocsRow is a docs publish that names files ci-baselines holds instead
// of sending them (qits-5507). It is written by hand, as qits-artifacts has
// released no recording of it yet: build it from that recording, as a
// GoldenRow, once it is there. The page is the one the provider's state holds.
func storedDocsRow() contracts.Row {
	const (
		repository, project = "contract-docs-repository", "qits"
		site, version, file = "@routes/contract-baselines-app", "2100.1.0", "pages/index.html"
		content             = "<!doctype html><title>contract page</title>\n"
	)
	sum := sha256.Sum256([]byte(content))
	digest, size := hex.EncodeToString(sum[:]), int64(len(content))
	return contracts.Row{
		Trigger: contracts.Trigger{Kind: "command", Key: "command", Value: publish.PublishCommand},
		State:   "ci-baselines holds the listed blobs", OperationID: "putDocs", Variant: "(stored files)",
		Params: map[string]any{"site": site, "version": version, "pageSha256": digest},
		Client: "internal/publish.registry.once",
		Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
			return i.WithRequestPathMatcher("PUT", matchers.FromProviderState("/artifacts/docs/docs/${site}/-/${version}", "/artifacts/docs/docs/"+site+"/-/"+version),
				func(b *consumer.V4RequestBuilder) {
					b.Header("Content-Type", matchers.S("application/json"))
					b.Header("X-Artifacts-Meta-git.repository.name", matchers.S(repository))
					b.Header("X-Artifacts-Meta-qits.project.slug", matchers.S(project))
					b.JSONBody(map[string]any{"files": []any{map[string]any{"path": file, "sha256": digest, "size": size}}})
				}).WillRespondWith(http.StatusCreated)
		},
		Call: func(_ context.Context, base string) error {
			outcome, err := publish.PactPublishStoredDocs(base, repository, project, site, version, file, digest, size)
			if err == nil && outcome != publish.OutcomePublished {
				err = fmt.Errorf("outcome %s", outcome)
			}
			return err
		},
	}
}

// deployedPacts is the deployed pacts step's client against base, with no
// second try.
func deployedPacts(base string) *deployedpacts.Client {
	return &deployedpacts.Client{Maintenance: base, Artifacts: base, Token: "pact-token", HTTP: http.DefaultClient, Log: io.Discard}
}

// deployedPactsRows are the deployed pacts step's downloads of a pact
// package's jar (qits-4715), published and not. The recording keeps the
// jar's length, not its bytes: internal/deployedpacts tests what is read.
func deployedPactsRows() []contracts.GoldenRow {
	row := func(state string, published bool) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: contracts.Trigger{Kind: "command", Key: "command", Value: deployedpacts.Command},
			State: state, OperationID: "getMavenFile", Client: "internal/deployedpacts.Client.once",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := deployedPacts(base).Jar(ctx, deployedpacts.Pact{GroupID: strings.ReplaceAll(op.Params["groupPath"], "/", "."),
					ArtifactID: op.Params["artifact"], PactVersion: op.Params["version"]})
				if !published {
					if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
						return fmt.Errorf("got %v, want HTTP 404", err)
					}
					return nil
				}
				return err
			}}
	}
	return []contracts.GoldenRow{row("a maven jar published at a version", true), row("no maven jar published at the version", false)}
}

// imagePinsRows are a step image's tag pinned to the digest the registry
// names for it now (the OCI manifest HEAD), and a tag it has not.
func imagePinsRows() []contracts.GoldenRow {
	trigger := contracts.OnSchedule("checkout.Service.Pass")
	const client = "internal/imagepins.Registry.Pin"
	on := func(base string) *imagepins.Registry {
		return &imagepins.Registry{Origin: base, HTTP: http.DefaultClient}
	}
	return []contracts.GoldenRow{
		{Trigger: trigger, State: "an image pushed under a tag", OperationID: "headImageManifest", Client: client,
			ReadsHeaders: []string{imagepins.DigestHeader},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				ref, err := on(base).Pin(ctx, op.Params["name"]+":"+op.Params["tag"])
				if err == nil && !strings.HasPrefix(ref, op.Params["name"]+"@sha256:") {
					err = fmt.Errorf("pinned to %q", ref)
				}
				return err
			}},
		{Trigger: trigger, State: "no image with the given name", OperationID: "headImageManifest", Client: client,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Pin(ctx, op.Params["name"]+":"+op.Params["tag"])
				if !errors.Is(err, imagepins.ErrNoImage) {
					return fmt.Errorf("got %v, want %v", err, imagepins.ErrNoImage)
				}
				return nil
			}},
	}
}

// holdingsRows are what the checkout pass asks of a release whose publish
// step's log could not be read (qits-5285): whether the store holds each
// kind of artifact at its version. An image is asked for as a step image's
// tag is (imagePinsRows). Not pacted, for want of a recording: an APK the
// store does not hold, which answers an empty list as a daemon does.
func holdingsRows() []contracts.GoldenRow {
	row := func(state, operationID string, held bool, item func(op contracts.Operation) holdings.Item, consumes ...string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: contracts.OnSchedule("checkout.Service.Pass"), State: state, OperationID: operationID,
			Client: "internal/holdings.Registry.get", Consumes: consumes,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				it := item(op)
				got, _, err := (&holdings.Registry{Origin: base, HTTP: http.DefaultClient}).Holds(ctx, it)
				if err == nil && got != held {
					err = fmt.Errorf("%s: held %v, want %v", it, got, held)
				}
				return err
			}}
	}
	pkg := func(op contracts.Operation) holdings.Item {
		return holdings.Item{Type: op.Params["type"], Name: op.Params["name"], Version: op.Params["version"]}
	}
	docs := func(op contracts.Operation) holdings.Item {
		return holdings.Item{Type: publish.TypeDocs, Name: op.Params["site"], Version: op.Params["version"]}
	}
	daemon := func(op contracts.Operation) holdings.Item {
		return holdings.Item{Type: publish.TypeDaemon, Name: op.Params["daemon"], Version: op.Params["version"]}
	}
	sbom := func(op contracts.Operation) holdings.Item {
		return holdings.Item{Type: op.Params["packageType"], Name: op.Params["packageName"], Version: "2100.101.10101", Sbom: true}
	}
	const versions = "versions[].version"
	return []contracts.GoldenRow{
		row("a content hash recorded for the coordinate", "getContentHash", true, pkg),
		row("no maven artifact published at the version", "getContentHash", false, pkg),
		row("a docs site published with a content hash", "listDocsVersions", true, docs, versions),
		row("no docs bundle published for the coordinate", "listDocsVersions", false, docs),
		row("a daemon with two versions", "listDaemonVersions", true, daemon, versions),
		row("a daemon nothing has published", "listDaemonVersions", false, daemon, "versions"),
		row("an apk with two versions", "listApkVersions", true, func(op contracts.Operation) holdings.Item {
			return holdings.Item{Type: publish.TypeApk, Name: op.Params["apk"], Version: op.Params["version"]}
		}, versions),
		row("a go module with an sbom", "listSbomVersions", true, sbom, versions),
	}
}

// changelogsRows are a dependency bump's read of a released changelog
// (getDocsFile under @changelog), published and not, and a release's upload of
// its generated changelog bundle (putDocs, 201 and 409; qits-6109).
func changelogsRows() []contracts.GoldenRow {
	trigger := contracts.OnSchedule("automations.Service.Pass")
	publishTrigger := contracts.OnSchedule("requests.Service.ReleasePass")
	const readClient = "internal/changelogs.Client.read"
	const putClient = "internal/changelogs.Client.put"
	on := func(base string) *changelogs.Client {
		return &changelogs.Client{Origin: base, HTTP: http.DefaultClient}
	}
	meta := changelogs.PublishMeta{
		CommitHash:                "0000000000000000000000000000000000000001",
		RepositoryName:            "contract-docs-repository",
		ProjectSlug:               "qits",
		ReleaseRequestID:          "00000000-0000-4000-8000-000000000001",
		ReleaseRequestQualifiedID: "docs-rr-1",
	}
	metaHeaders := map[string]string{
		"X-Artifacts-Meta-git.commit.hash":              meta.CommitHash,
		"X-Artifacts-Meta-git.repository.name":          meta.RepositoryName,
		"X-Artifacts-Meta-qits.project.slug":            meta.ProjectSlug,
		"X-Artifacts-Meta-release.request.id":           meta.ReleaseRequestID,
		"X-Artifacts-Meta-release.request.qualified-id": meta.ReleaseRequestQualifiedID,
	}
	return []contracts.GoldenRow{
		{Trigger: trigger, State: "a repository with published changelogs", OperationID: "getDocsFile", Client: readClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Changelog(ctx, op.Params["repository"], op.Params["version"])
				return err
			}},
		{Trigger: trigger, State: "a repository with no changelog", OperationID: "getDocsFile", Client: readClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base).Changelog(ctx, op.Params["repository"], op.Params["version"])
				if !errors.Is(err, changelogs.ErrNotFound) {
					return fmt.Errorf("got %v, want %v", err, changelogs.ErrNotFound)
				}
				return nil
			}},
		{Trigger: publishTrigger, State: "no docs bundle published for the coordinate", OperationID: "putDocs", Client: putClient,
			RequestHeaders: metaHeaders,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return on(base).PublishBundle(ctx, op.Params["site"], op.Params["version"], op.BinaryBody, "ci-run-token", meta)
			}},
		{Trigger: publishTrigger, State: "a published docs site", OperationID: "putDocs", Variant: "(already published)", Client: putClient,
			RequestHeaders: metaHeaders,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return on(base).PublishBundle(ctx, op.Params["site"], op.Params["version"], op.BinaryBody, "ci-run-token", meta)
			}},
	}
}

// deploymentRequestsRow is a released version's deployment requests at
// qits-deployments: the pipeline's deploy phase and the release's live red
// deployments read them.
func deploymentRequestsRow(trigger contracts.Trigger, variant string) contracts.GoldenRow {
	return contracts.GoldenRow{Trigger: trigger, State: "an application deployed in an environment", OperationID: "listDeploymentRequests",
		Variant: variant, Client: "internal/deployments.Client.do",
		// The fields every recorded element fills: the empty and null ones
		// (variants, gateDetail, declinedBy, declinedAt) the Go kit cannot bind.
		Consumes: []string{"deploymentRequests[].id", "deploymentRequests[].deploymentStatus", "deploymentRequests[].createdAt",
			"deploymentRequests[].qualityGate", "deploymentRequests[].gateSettledAt", "deploymentRequests[].deployHold"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			rows, err := (&deployments.Client{BaseURL: base, HTTP: http.DefaultClient}).ForRelease(ctx, op.Params["repoId"], op.Params["version"])
			if err == nil && len(rows) != 1 {
				err = fmt.Errorf("want 1 deployment request, got %d", len(rows))
			}
			return err
		}}
}

// maintenancePact is this service's read of a repository's downstream
// closure at qits-maintenance (getRepositoryDownstream): the contract
// review and the upstream gate; of its memory-limit decisions; and of the
// released artifacts (listArtifacts), whose go and npm ones of other
// projects check lockfile origins is told (qits-5177).
func maintenancePact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, maintenancegoldenmasters.FS, "qits-maintenance-service")
	const client = "internal/maintenance.Client.do"
	row := func(trigger contracts.Trigger, state, param string, want int) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "getRepositoryDownstream", Client: client,
			Consumes: []string{"downstream[].repository"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				names, err := (&maintenance.Client{BaseURL: base, HTTP: http.DefaultClient}).Of(ctx, op.Params[param])
				if err == nil && len(names) != want {
					err = fmt.Errorf("want %d downstream repositories, got %q", want, names)
				}
				return err
			}}
	}
	// The memory-limit automation's read of one repository's decisions
	// (getMemoryLimits, qits-3831). heldBecause is read too, but null in
	// every recorded decision, which the Go kit cannot bind.
	limits := contracts.GoldenRow{Trigger: contracts.OnSchedule("automations.Service.Pass"), State: "the memory-limit decision of one repository",
		OperationID: "getMemoryLimits", Client: client,
		Consumes: []string{"decisions[].repository", "decisions[].file", "decisions[].application", "decisions[].current",
			"decisions[].proposed", "decisions[].step", "decisions[].reason", "decisions[].explanation", "decisions[].peakBytes",
			"decisions[].workingSetPeakBytes", "decisions[].effectivePeakBytes", "decisions[].oomKills", "decisions[].limitHits",
			"decisions[].squeezedDays", "decisions[].window.from", "decisions[].window.until", "decisions[].version"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			got, err := (&maintenance.Client{BaseURL: base, HTTP: http.DefaultClient}).MemoryLimits(ctx, op.Params["repository"])
			if err == nil && (len(got) != 1 || got[0].Proposed == nil || got[0].Current == nil) {
				err = fmt.Errorf("want 1 decision proposing a limit, got %+v", got)
			}
			return err
		}}
	// The deployed consumers' pact packages a build verifies (qits-4715).
	deployed := contracts.GoldenRow{Trigger: contracts.Trigger{Kind: "command", Key: "command", Value: deployedpacts.Command},
		State: "a provider whose deployed consumers publish pacts", OperationID: "listDeployedPacts", Client: "internal/deployedpacts.Client.once",
		Consumes: []string{"pacts[].consumerRepository", "pacts[].groupId", "pacts[].artifactId", "pacts[].pactVersion", "pacts[].deployedVersions"},
		// One package may serve several deployed versions, or a single one.
		AnyLength: []string{"pacts[].deployedVersions"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			got, err := deployedPacts(base).List(ctx, op.Params["provider"])
			if err == nil && len(got) != 2 {
				err = fmt.Errorf("want 2 pact packages, got %+v", got)
			}
			return err
		}}
	// The released artifacts, every one (no repository asked), with one npm
	// package among them; and none at all.
	artifacts := func(state string, want int) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: contracts.OnSchedule("checkout.Service.Pass"), State: state, OperationID: "listArtifacts", Client: client,
			Consumes: []string{"$[*].ecosystem", "$[*].name", "$[*].repository"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := (&maintenance.Client{BaseURL: base, HTTP: http.DefaultClient}).Artifacts(ctx)
				if err == nil && len(got) != want {
					err = fmt.Errorf("want %d artifacts, got %+v", want, got)
				}
				return err
			}}
	}
	// The packages a repository pins (getRepository): the upstream gate asks
	// whether it uses only another one's pact states (qits-5532).
	pins := contracts.GoldenRow{Trigger: contracts.OnCall("requests.Service.upstreamGate"), State: "a repository whose manifests pin golden masters",
		OperationID: "getRepository", Client: client, Consumes: []string{"pins[].ecosystem", "pins[].name"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			got, err := (&maintenance.Client{BaseURL: base, HTTP: http.DefaultClient}).Pins(ctx, op.Params["repoName"])
			if err == nil && len(got) != 2 {
				err = fmt.Errorf("want 2 pins, got %+v", got)
			}
			return err
		}}
	// The images that something still names, which the clean-up of an image builder
	// keeps (qits-5760).
	dockerPins := contracts.GoldenRow{Trigger: contracts.OnSchedule("imagebuilder.Service.Converge"), State: "manifests that pin artifacts",
		OperationID: "listDependencyPins", Client: client, Consumes: []string{"pins[].ecosystem", "pins[].name", "pins[].version"},
		Call: func(ctx context.Context, base string, _ contracts.Operation) error {
			// The pact answers each element as the first, which is of a daemon; that the images
			// are found is TestThePins (internal/maintenance).
			_, err := (&maintenance.Client{BaseURL: base, HTTP: http.DefaultClient}).DockerPins(ctx)
			return err
		}}
	pinnedImages := contracts.GoldenRow{Trigger: contracts.OnSchedule("imagebuilder.Service.Converge"), State: "manifests that pin artifacts",
		OperationID: "listImagePins", Client: client, Consumes: []string{"$[*].name", "$[*].version"},
		Call: func(ctx context.Context, base string, _ contracts.Operation) error {
			got, err := (&maintenance.Client{BaseURL: base, HTTP: http.DefaultClient}).PinnedImages(ctx)
			if err == nil && !slices.Contains(got, "hub/library/postgres:18.4") {
				err = fmt.Errorf("want the pinned images of other registries, got %q", got)
			}
			return err
		}}
	return gm.Pact(t, "qits-release-service", nil,
		dockerPins,
		pinnedImages,
		deployed,
		pins,
		artifacts("released artifacts, some behind", 5),
		artifacts("no released artifacts", 0),
		row(contracts.OnCall("requests.Service.readRequirements"), "a repository with downstream components", "repositoryId", 2),
		row(contracts.OnCall("requests.Service.upstreamGate"), "a repository with downstream components", "repositoryId", 2),
		row(contracts.OnCall("requests.Service.upstreamGate"), "a repository with nothing pinned", "repoName", 0),
		limits)
}
