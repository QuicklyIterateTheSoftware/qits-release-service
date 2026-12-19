package archetypes

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// qits-4187: only android-app plans the sign step, only in its publish
// phase (the release worktree's: no FOLD or SOURCE worktree runs it), after
// every step that runs the repository's code and before stage artifacts,
// which reads the APK, and publish artifacts.
func TestOnlyAnAndroidAppSignsAfterItsOwnPublishSteps(t *testing.T) {
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			release := "archetype: " + name + "\n"
			overrides := []byte("publish:\n  - name: the repository's last word\n    memory: 100\n    script: echo late\n")
			plan, err := Plan([]byte(release), overrides, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, ph := range plan.Phases {
				i := slices.IndexFunc(ph.Steps, func(s dsl.PlanStep) bool { return s.Name == dsl.SignApkStep })
				if name != "android-app" || ph.Phase != dsl.Publish {
					if i >= 0 {
						t.Fatalf("%s plans %s in its %s phase", name, dsl.SignApkStep, ph.Phase)
					}
					continue
				}
				if i < 0 {
					t.Fatalf("android-app plans no %s: %v", dsl.SignApkStep, names(ph.Steps))
				}
				sign := ph.Steps[i]
				if sign.Owner != dsl.OwnerPlatform || sign.Builtin != "" || sign.ScriptFile != "platform/sign-apk.sh" || sign.QitsCli || sign.Buildkit {
					t.Fatalf("the sign step is %+v", sign)
				}
				for _, s := range ph.Steps[:i] {
					if s.Owner == dsl.OwnerPlatform && s.Builtin != "" {
						t.Errorf("the platform's %s runs before the sign step", s.Name)
					}
				}
				for _, s := range ph.Steps[i+1:] {
					if s.Owner != dsl.OwnerPlatform {
						t.Errorf("the %s step %s runs after the sign step, with the key's APK on the volume", s.Owner, s.Name)
					}
				}
				want := []string{"assemble release", "the repository's last word", dsl.SignApkStep, dsl.StageArtifactsStep, dsl.PublishArtifactsStep}
				if got := names(ph.Steps); !slices.Equal(got, want) {
					t.Errorf("the publish phase is %v, want %v", got, want)
				}
			}
		})
	}
}

// A repository step never takes the sign step's name.
func TestTheSignStepsNameIsReserved(t *testing.T) {
	overrides := []byte("publish:\n  - name: sign apk\n    memory: 100\n    script: echo mine\n")
	if _, err := Plan([]byte("archetype: android-app\n"), overrides, true); err == nil {
		t.Fatal("a repository step took the name sign apk")
	}
}

func names(steps []dsl.PlanStep) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Name)
	}
	return out
}
