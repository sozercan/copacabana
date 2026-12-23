package controller

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/internal/worker"
)

// Patching runs scripts from the image, so what each Job can reach decides what a bad image can do.
func TestJobIsolation(t *testing.T) {
	c := newController(t)
	c.config = deployedConfig(t)
	jobs := testJobs(newPass(c))
	mounts := func(c corev1.Container) (names []string) {
		for _, m := range c.VolumeMounts {
			names = append(names, m.Name)
		}
		return names
	}
	accounts := map[string]string{}
	for stage, job := range jobs {
		spec := job.Spec.Template.Spec
		if *spec.AutomountServiceAccountToken || *job.Spec.BackoffLimit != 0 {
			t.Errorf("%s: has a token, or retries by itself", stage)
		}
		if signs := slices.Contains(mounts(spec.Containers[0]), "signing-key"); signs != (stage == "verify") {
			t.Errorf("%s: has the signing key: %v", stage, signs)
		}
		if untrusted := spec.NodeSelector[builderPoolLabel] == builderPoolValue; untrusted != (stage != "verify") {
			t.Errorf("%s: on the builder pool: %v", stage, untrusted)
		}
		accounts[stage] = job.Namespace + "/" + spec.ServiceAccountName
	}
	if accounts["scan"] == accounts["build"] || strings.HasPrefix(accounts["verify"], c.config.BuilderNamespace+"/") {
		t.Errorf("steps share an identity: %v", accounts)
	}

	build := jobs["build"].Spec.Template.Spec
	if got := mounts(build.InitContainers[0]); !slices.Equal(got, []string{"buildkit-run", "buildkit-state", "buildkit-config"}) {
		t.Errorf("BuildKit, which runs the image's scripts, sees %v", got)
	}
	var task worker.BuildTask
	if err := json.Unmarshal([]byte(build.Containers[0].Args[1]), &task); err != nil {
		t.Fatal(err)
	}
	// Never on top of an earlier patch: layers would pile up, and verification compares with the source.
	if task.Source != nginx+"@"+zeros || !strings.HasPrefix(task.Target, c.config.StagingPrefix+"/") {
		t.Errorf("builds %s from %s", task.Target, task.Source)
	}
	var verify worker.VerifyTask
	if err := json.Unmarshal([]byte(jobs["verify"].Spec.Template.Spec.Containers[0].Args[1]), &verify); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(verify.PatchedRepository, c.config.PatchedPrefix+"/") {
		t.Errorf("publishes to %s", verify.PatchedRepository)
	}
}

// Build Jobs can only write staging images, and only the verify Job can write the ones that clusters run.
func TestRegistryAccounts(t *testing.T) {
	objects, err := manifests("registry/zot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(objects, func(o *unstructured.Unstructured) bool { return client.Object(o).GetName() == "zot-config" })
	raw, _, _ := unstructured.NestedString(objects[i].Object, "data", "config.json")
	var config struct {
		HTTP struct{ AccessControl json.RawMessage }
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatal(err)
	}
	type policy struct{ Users, Actions []string }
	var access struct {
		Repositories map[string]struct {
			Policies                       []policy
			DefaultPolicy, AnonymousPolicy []string
		}
		AdminPolicy policy
	}
	decoder := json.NewDecoder(bytes.NewReader(config.HTTP.AccessControl))
	decoder.DisallowUnknownFields() // Zot has other ways to give access, such as groups, which this doesn't check
	if err := decoder.Decode(&access); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(access.AdminPolicy.Users, []string{"admin"}) {
		t.Errorf("%v may %v everything", access.AdminPolicy.Users, access.AdminPolicy.Actions)
	}
	repositories := access.Repositories
	if len(repositories) != 2 {
		t.Errorf("%d repository rules, want staging and patched", len(repositories))
	}
	for repository, writer := range map[string]string{"staging/**": "builder", "patched/**": "verifier"} {
		rule, writable := repositories[repository], false
		for _, p := range rule.Policies {
			// Deleting counts: pods need the images they were patched to.
			if isWriter := slices.Equal(p.Users, []string{writer}); isWriter {
				writable = writable || slices.Contains(p.Actions, "create")
			} else if !slices.Equal(p.Actions, []string{"read"}) {
				t.Errorf("%v may %v %s", p.Users, p.Actions, repository)
			}
		}
		if !writable { // or there's no such rule
			t.Errorf("%s can't write %s", writer, repository)
		}
		for _, action := range slices.Concat(rule.DefaultPolicy, rule.AnonymousPolicy) {
			if action != "read" || writer == "builder" {
				t.Errorf("anyone may %s %s", action, repository)
			}
		}
	}
}
