package controller

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/registry"
	"github.com/sozercan/copacabana/internal/worker"
)

// These tests install config/ in a real API server, which they download once, and act as the controller, with the
// objects its code makes.

const (
	controllerUser = "system:serviceaccount:copa-system:copa-rollout-controller"
	zeros          = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	ones           = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	nginx          = "index.docker.io/library/nginx"
	patchedNginx   = "registry.test:5000/patched/docker.io/library/nginx@" + ones
)

// placeholders are what hack/deploy.sh fills in.
var placeholders = strings.NewReplacer(
	"CONTROLLER_IMAGE", "registry.test:5000/copa/controller@"+zeros, "WORKER_IMAGE", "registry.test:5000/copa/worker@"+zeros,
	"REGISTRY_HOST", "registry.test:5000", "INSECURE_REGISTRIES", "", "ALLOW_EMULATION", "false", "PLATFORMS", "linux/amd64",
	"REPLICAS", "2", "MODE", "builder", "NODE_CIDRS", "192.0.2.1/32")

// manifests reads the objects in a file under config/.
func manifests(path string) (out []*unstructured.Unstructured, err error) {
	raw, err := os.ReadFile("../../config/" + path)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewBufferString(placeholders.Replace(string(raw))), 4096)
	for {
		o := &unstructured.Unstructured{}
		if err := decoder.Decode(o); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		if len(o.Object) > 0 {
			out = append(out, o)
		}
	}
}

// deployedConfig returns the configuration that the flags in config/manager/controller.yaml give the controller.
func deployedConfig(t *testing.T) *Config {
	t.Helper()
	objects, err := manifests("manager/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	containers, _, _ := unstructured.NestedSlice(objects[0].Object, "spec", "template", "spec", "containers")
	args, _, _ := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
	cfg, flags := &Config{}, flag.NewFlagSet("controller", flag.ContinueOnError)
	cfg.BindFlags(flags)
	platforms := flags.String("platforms", "", "") // cmd/controller parses these two
	flags.String("attestation-public-key", "", "")
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	cfg.Platforms = strings.Split(*platforms, ",")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

var testServer = &envtest.Environment{
	CRDDirectoryPaths: []string{"../../config/crd"}, ErrorIfCRDPathMissing: true,
	DownloadBinaryAssets: true, DownloadBinaryAssetsVersion: "v1.37.0",
}

// startServer starts the API server and installs config/ in it, once.
var startServer = sync.OnceValues(func() (*rest.Config, error) {
	dir, err := envtest.SetupEnvtestDefaultBinaryAssetsDirectory()
	if err != nil {
		return nil, err
	}
	testServer.BinaryAssetsDirectory = dir
	cfg, err := testServer.Start()
	if err != nil {
		return nil, err
	}
	admin, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil, err
	}
	for _, path := range []string{"manager/namespaces.yaml", "rbac/controller.yaml", "builder/builder.yaml", "manager/controller.yaml",
		"admission/controller-scope.yaml", "admission/mutating-policy.yaml", "admission/validating-swaplist.yaml"} {
		objects, err := manifests(path)
		if err != nil {
			return nil, err
		}
		for _, o := range objects {
			if err := admin.Create(context.Background(), o); err != nil {
				return nil, err
			}
		}
	}
	return cfg, nil
})

func TestMain(m *testing.M) {
	code := m.Run()
	if testServer.Config != nil {
		_ = testServer.Stop()
	}
	os.Exit(code)
}

// connect returns a function that connects to the API server as a user, or as an administrator.
func connect(t *testing.T) (as func(user string, groups ...string) client.Client) {
	t.Helper()
	cfg, err := startServer()
	if err != nil {
		t.Fatal(err)
	}
	return func(user string, groups ...string) client.Client {
		t.Helper()
		cfg := rest.CopyConfig(cfg)
		if user != "" {
			cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: append(groups, groupsOf(user)...)}
		}
		c, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
}

// groupsOf returns the groups that the API server puts a user in when it authenticates.
func groupsOf(user string) []string {
	if account, ok := strings.CutPrefix(user, "system:serviceaccount:"); ok {
		ns, _, _ := strings.Cut(account, ":")
		return []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"}
	}
	return []string{"system:authenticated"}
}

// The cache leaves out other teams' pods, and has all that rollouts, missed swaps and Jobs are checked with.
func TestCachedPods(t *testing.T) {
	cfg, admin := deployedConfig(t), connect(t)("")
	optedIn := map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	a, b := newNamespace(t, admin, true), newNamespace(t, admin, false)
	names := map[string]bool{}
	for _, tc := range []struct {
		name, namespace string
		labels          map[string]string
		cached          bool
	}{
		{"cached-opted-in", a, optedIn, true},
		{"cached-after-opting-out", b, optedIn, true}, // the namespace; recovery can still be waiting for it
		{"cached-build", cfg.BuilderNamespace, map[string]string{batchv1.JobNameLabel: "build"}, true},
		{"cached-verify", cfg.VerifierNamespace, map[string]string{batchv1.JobNameLabel: "verify"}, true},
		{"cached-not", a, map[string]string{"app": "web"}, false},
	} {
		pod := &corev1.Pod{Name: tc.name, Namespace: tc.namespace, Labels: tc.labels, Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{Name: "c", Image: "example.com/app:1", SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}}}}
		if err := admin.Create(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), pod) })
		if tc.cached {
			names[tc.name] = true
		}
	}
	server, err := startServer()
	if err != nil {
		t.Fatal(err)
	}
	options := cfg.CacheOptions()
	options.Scheme = testScheme(t)
	pods, err := cache.New(server, options)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = pods.Start(t.Context()) }()
	var found corev1.PodList
	if !pods.WaitForCacheSync(t.Context()) {
		t.Fatal("the cache didn't start")
	}
	if err := pods.List(t.Context(), &found); err != nil {
		t.Fatal(err)
	}
	for _, pod := range found.Items {
		if strings.HasPrefix(pod.Name, "cached-") && !names[pod.Name] {
			t.Errorf("%s/%s is cached, or twice", pod.Namespace, pod.Name)
		}
		delete(names, pod.Name)
	}
	if len(names) > 0 {
		t.Errorf("not cached: %v", names)
	}
}

func newNamespace(t *testing.T, admin client.Client, optedIn bool) string {
	t.Helper()
	ns := &corev1.Namespace{GenerateName: "team-"}
	if optedIn {
		ns.Labels = map[string]string{v1alpha1.LabelNamespaceOptIn: v1alpha1.OptInValue}
	}
	if err := admin.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// eventually retries while a change to a policy or its parameters reaches admission.
func eventually(t *testing.T, check func() string) {
	t.Helper()
	problem := ""
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if problem = check(); problem == "" {
			return
		}
	}
	t.Error(problem)
}

// expect checks that a request is allowed (want is ""), or denied with a message that contains want.
func expect(t *testing.T, name, want string, request func() error) {
	t.Helper()
	eventually(t, func() string {
		err := request()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			return name + ": want " + quoted(want) + ", got " + errText(err)
		}
		return ""
	})
}

func quoted(want string) string {
	if want == "" {
		return "allowed"
	}
	return "denied with " + want
}

func errText(err error) string {
	if err == nil {
		return "allowed"
	}
	return err.Error()
}

// nginxSwaps returns the SwapList the controller writes when it selects a patch for nginx:1.25.3.
func nginxSwaps(ns string) *v1alpha1.SwapList {
	source, _ := imageref.Parse("nginx:1.25.3")
	e := v1alpha1.SwapEntry{Source: source.Canonical(), Aliases: imageref.Aliases(source)}
	e.Select(v1alpha1.PatchRef{Ref: patchedNginx, Digest: ones}, source.Repository, zeros)
	swaps := &v1alpha1.SwapList{Name: v1alpha1.SwapListName, Namespace: ns, Spec: v1alpha1.SwapListSpec{Entries: []v1alpha1.SwapEntry{e}}}
	swaps.RebuildImages()
	return swaps
}

func testPod(ns string, annotations map[string]string, init, main string) *corev1.Pod {
	pod := &corev1.Pod{GenerateName: "web-", Namespace: ns, Annotations: annotations, Labels: map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}}
	pod.Spec.Containers = []corev1.Container{{Name: "web", Image: main}, {Name: "sidecar", Image: "envoy:1.30.0"}}
	if init != "" {
		pod.Spec.InitContainers = []corev1.Container{{Name: "init", Image: init}}
	}
	return pod
}

func TestAdmissionSwapsOnlyWhatIsSelected(t *testing.T) {
	as := connect(t)
	admin, ctx := as(""), t.Context()
	ns, left, empty := newNamespace(t, admin, true), newNamespace(t, admin, true), newNamespace(t, admin, true)
	if err := errors.Join(as(controllerUser).Create(ctx, nginxSwaps(ns)), as(controllerUser).Create(ctx, nginxSwaps(left))); err != nil {
		t.Fatal(err)
	}
	images := func(pod *corev1.Pod) string {
		if err := admin.Create(ctx, pod, client.DryRunAll); err != nil {
			return err.Error()
		}
		var out []string
		for _, c := range containers(&pod.Spec) {
			out = append(out, c.Image)
		}
		return strings.Join(out, " ")
	}
	const envoy = " envoy:1.30.0"
	expectImages := func(name string, pod *corev1.Pod, want string) {
		t.Helper()
		eventually(t, func() string {
			if got := images(pod.DeepCopy()); got != want {
				return name + ": runs " + got + ", want " + want
			}
			return ""
		})
	}
	// First, so that a pod that isn't swapped below isn't just too early.
	for _, ns := range []string{ns, left} {
		expectImages("short name", testPod(ns, nil, "", "nginx:1.25.3"), patchedNginx+envoy)
	}
	if err := admin.Patch(ctx, &corev1.Namespace{Name: left}, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":null}}`))); err != nil {
		t.Fatal(err)
	}
	notOptedIn := testPod(ns, nil, "", "nginx:1.25.3")
	notOptedIn.Labels = nil
	for name, tc := range map[string]struct {
		pod  *corev1.Pod
		want string
	}{
		"long name":            {testPod(ns, nil, "", "docker.io/library/nginx:1.25.3"), patchedNginx + envoy},
		"init container":       {testPod(ns, nil, "nginx:1.25.3", "redis:7.2.3"), patchedNginx + " redis:7.2.3" + envoy},
		"another tag":          {testPod(ns, nil, "", "nginx:1.25.4"), "nginx:1.25.4" + envoy},
		"pod not opted in":     {notOptedIn, "nginx:1.25.3" + envoy},
		"namespace opted out":  {testPod(left, nil, "", "nginx:1.25.3"), "nginx:1.25.3" + envoy},
		"no SwapList":          {testPod(empty, nil, "", "nginx:1.25.3"), "nginx:1.25.3" + envoy},
		"already swapped once": {testPod(ns, map[string]string{v1alpha1.AnnotationSwapped: "web=redis:7.2.3"}, "", "nginx:1.25.3"), "nginx:1.25.3" + envoy},
	} {
		expectImages(name, tc.pod, tc.want)
	}
	pod := testPod(ns, nil, "nginx:1.25.3", "nginx:1.25.3")
	if err := admin.Create(ctx, pod, client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	if got := pod.Annotations[v1alpha1.AnnotationSwapped]; got != "init=nginx:1.25.3,web=nginx:1.25.3" || pod.Annotations[v1alpha1.AnnotationSwapListGeneration] != "1" {
		t.Errorf("annotations = %v", pod.Annotations)
	}

	// A pod from before the selection keeps its image when it's updated: changing it would restart a running container.
	old := testPod(empty, nil, "", "nginx:1.25.3")
	if err := errors.Join(admin.Create(ctx, old), as(controllerUser).Create(ctx, nginxSwaps(empty))); err != nil {
		t.Fatal(err)
	}
	expectImages("new pod", testPod(empty, nil, "", "nginx:1.25.3"), patchedNginx+envoy) // the SwapList is in use
	before := client.MergeFrom(old.DeepCopy())
	old.Labels["touched"] = "true"
	if err := admin.Patch(ctx, old, before); err != nil || old.Spec.Containers[0].Image != "nginx:1.25.3" {
		t.Errorf("an update changed the image to %s, %v", old.Spec.Containers[0].Image, err)
	}

	// The controller finds out the same way whether a selection works.
	ctl := New(as(controllerUser), as(controllerUser), deployedConfig(t), registry.New(""), events.NewFakeRecorder(10))
	ro := &v1alpha1.PatchRollout{Name: "r", Namespace: ns, Spec: v1alpha1.PatchRolloutSpec{Source: nginx + ":1.25.3"}}
	r := look(t, ctl, ro)
	if got := r.dryRun(patchedNginx); r.err != nil || got != patchedNginx {
		t.Errorf("dry run returned %s, %v", got, r.err)
	}
}

func TestSwapListGuard(t *testing.T) {
	as := connect(t)
	ns := newNamespace(t, as(""), true)
	stored := nginxSwaps(newNamespace(t, as(""), true))
	expect(t, "storing a SwapList", "", func() error { return as(controllerUser).Create(t.Context(), stored) })
	entry := func(source, fallback, alias string) func(*v1alpha1.SwapList) {
		return func(s *v1alpha1.SwapList) {
			s.Spec.Entries = []v1alpha1.SwapEntry{{Source: source, SourceDigest: zeros, Fallback: fallback, Aliases: []string{alias}}}
			s.RebuildImages()
		}
	}
	selected := func(ref string) func(*v1alpha1.SwapList) {
		return func(s *v1alpha1.SwapList) {
			s.Spec.Entries[0].Selected.Ref = ref
			s.RebuildImages()
		}
	}
	const (
		badTarget  = "digest-pinned images under the patched prefix"
		badAlias   = "every alias must name its entry's source"
		badMapping = "every swap must be an alias of an entry"
	)
	pinned := nginx + "@" + zeros
	for name, tc := range map[string]struct {
		user, want string
		change     func(*v1alpha1.SwapList)
	}{
		"what the controller writes": {controllerUser, "", func(*v1alpha1.SwapList) {}},
		"after going back":           {controllerUser, "", func(s *v1alpha1.SwapList) { s.Spec.Entries[0].GoBack(); s.RebuildImages() }},
		"written by a team":          {"alice", "only the copa controller", func(*v1alpha1.SwapList) {}},
		"tag, not digest":            {controllerUser, badTarget, selected("registry.test:5000/patched/evil:latest")},
		"outside patched":            {controllerUser, badTarget, selected("docker.io/evil/nginx@" + ones)},
		"staging":                    {controllerUser, badTarget, selected("registry.test:5000/staging/nginx@" + ones)},
		"path traversal":             {controllerUser, badTarget, selected("registry.test:5000/patched/../evil@" + ones)},
		"previous outside patched": {controllerUser, badTarget, func(s *v1alpha1.SwapList) {
			s.Spec.Entries[0].Previous = &v1alpha1.PatchRef{Ref: "evil@" + ones, Digest: ones}
		}},
		"fallback not pinned":       {controllerUser, badTarget, entry(nginx+":1.25.3", nginx+":1.25.3", "nginx:1.25.3")},
		"fallback elsewhere":        {controllerUser, badTarget, entry(nginx+":1.25.3", "evil.example/nginx@"+zeros, "nginx:1.25.3")},
		"half-long alias":           {controllerUser, "", entry(nginx+":1.25.3", pinned, "library/nginx:1.25.3")},
		"tag@digest alias":          {controllerUser, "", entry(pinned, pinned, "nginx:1.25.3@"+zeros)},
		"digest alias":              {controllerUser, "", entry(pinned, pinned, "nginx@"+zeros)},
		"other registry":            {controllerUser, "", entry("kind-registry:5000/library/nginx:1", "kind-registry:5000/library/nginx@"+zeros, "kind-registry:5000/library/nginx:1")},
		"alias of another image":    {controllerUser, badAlias, entry(nginx+":1.25.3", pinned, "redis:7.2.3")},
		"alias of another registry": {controllerUser, badAlias, entry("evil.example/nginx:1.25.3", "evil.example/nginx@"+zeros, "nginx:1.25.3")},
		"alias of another user":     {controllerUser, badAlias, entry("index.docker.io/evil/nginx:1.25.3", "index.docker.io/evil/nginx@"+zeros, "nginx:1.25.3")},
		"alias of another digest":   {controllerUser, badAlias, entry(pinned, pinned, "nginx@"+ones)},
		"redis with nginx's digest": {controllerUser, badAlias, entry(pinned, pinned, "redis:1.25.3@"+zeros)},
		"stray key":                 {controllerUser, badMapping, func(s *v1alpha1.SwapList) { s.Spec.Images["x"] = patchedNginx }},
		"key with another target": {controllerUser, badMapping, func(s *v1alpha1.SwapList) {
			s.Spec.Images["nginx:1.25.3"] = strings.ReplaceAll(patchedNginx, ones, zeros)
		}},
		"alias without a key": {controllerUser, badMapping, func(s *v1alpha1.SwapList) { delete(s.Spec.Images, "nginx:1.25.3") }},
	} {
		swaps := nginxSwaps(ns)
		tc.change(swaps)
		as := as(tc.user, "system:masters") // so that only the policy can say no
		expect(t, name, tc.want, func() error { return as.Create(t.Context(), swaps.DeepCopy(), client.DryRunAll) })
		update := stored.DeepCopy()
		update.Spec = swaps.Spec
		expect(t, name+", as an update", tc.want, func() error { return as.Update(t.Context(), update.DeepCopy(), client.DryRunAll) })
	}
	many := nginxSwaps(ns) // a check that isn't linear exceeds the CEL budget
	for i := range 500 {
		e := many.Spec.Entries[0]
		e.Source = strings.Replace(e.Source, ":1.25.3", ":1.25.3-"+strings.Repeat("a", 1+i%50)+strings.Repeat("b", 1+i/50), 1)
		e.Aliases = []string{e.Source}
		many.Spec.Entries = append(many.Spec.Entries, e)
	}
	many.RebuildImages()
	expect(t, "500 entries", "", func() error { return as(controllerUser).Create(t.Context(), many.DeepCopy(), client.DryRunAll) })
}

func TestControllerCanOnlyRestartOptedInDeployments(t *testing.T) {
	as := connect(t)
	admin, ctl, ctx := as(""), as(controllerUser), t.Context()
	ns, closed := newNamespace(t, admin, true), newNamespace(t, admin, false)
	expect(t, "dry-run pod", "", func() error { return ctl.Create(ctx, testPod(ns, nil, "", "nginx:1.25.3"), client.DryRunAll) })
	expect(t, "real pod", "only create pods as a dry run", func() error { return ctl.Create(ctx, testPod(ns, nil, "", "nginx:1.25.3")) })
	expect(t, "pod elsewhere", "namespaces labelled", func() error { return ctl.Create(ctx, testPod(closed, nil, "", "nginx:1.25.3"), client.DryRunAll) })
	expect(t, "SwapList elsewhere", "namespaces labelled", func() error { return ctl.Create(ctx, nginxSwaps(closed), client.DryRunAll) })
	left := newNamespace(t, admin, true) // it opts out later, and keeps its SwapList
	swaps := nginxSwaps(left)
	expect(t, "SwapList", "", func() error { return ctl.Create(ctx, swaps) })
	if err := admin.Patch(ctx, &corev1.Namespace{Name: left}, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":null}}`))); err != nil {
		t.Fatal(err)
	}
	expect(t, "SwapList of a namespace that opted out", "namespaces labelled", func() error { return ctl.Update(ctx, swaps.DeepCopy(), client.DryRunAll) })

	const onlyRestart = "may only set the kubectl.kubernetes.io/restartedAt"
	for name, tc := range map[string]struct {
		ns, want string
		change   func(*appsv1.Deployment)
	}{
		"restart":           {ns, "", func(*appsv1.Deployment) {}},
		"restart elsewhere": {closed, "namespaces labelled", func(*appsv1.Deployment) {}},
		"image":             {ns, onlyRestart, func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = "evil" }},
		"opt-in label":      {ns, onlyRestart, func(d *appsv1.Deployment) { d.Spec.Template.Labels["x"] = "y" }},
		"other annotation":  {ns, onlyRestart, func(d *appsv1.Deployment) { d.Spec.Template.Annotations["x"] = "y" }},
		"replicas":          {ns, onlyRestart, func(d *appsv1.Deployment) { d.Spec.Replicas = new(int32(0)) }},
		"paused":            {ns, onlyRestart, func(d *appsv1.Deployment) { d.Spec.Paused = true }},
		"own annotation":    {ns, onlyRestart, func(d *appsv1.Deployment) { d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: "true"} }},
	} {
		pod := testPod(tc.ns, map[string]string{"team": "a"}, "", "nginx:1.25.3")
		pod.Labels["app"] = "web"
		d := &appsv1.Deployment{GenerateName: "web-", Namespace: tc.ns, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: pod.Labels, Annotations: pod.Annotations}, Spec: pod.Spec},
		}}
		if err := admin.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		before := client.MergeFromWithOptions(d.DeepCopy(), client.MergeFromWithOptimisticLock{})
		d.Spec.Template.Annotations = maps.Clone(d.Spec.Template.Annotations)
		d.Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt] = nextRestart()
		tc.change(d)
		expect(t, name, tc.want, func() error { return ctl.Patch(ctx, d.DeepCopy(), before, client.DryRunAll) })
	}
}

// The Jobs as the code makes them, with the flags in config/manager, have to pass the policy that limits them.
func TestControllerJobsPassTheirPolicy(t *testing.T) {
	as := connect(t)
	ctl, ctx := as(controllerUser), t.Context()
	p := &pass{Controller: New(ctl, ctl, deployedConfig(t), registry.New(""), events.NewFakeRecorder(10)), ctx: ctx}
	jobs := testJobs(p)
	for stage, job := range jobs {
		expect(t, stage, "", func() error { return ctl.Create(ctx, job.DeepCopy(), client.DryRunAll) })
	}
	keys := corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: signingKeySecret}}
	for name, tc := range map[string]struct {
		want   string
		change func(*corev1.PodTemplateSpec)
	}{
		"no stage label": {"copa.sh/stage label", func(t *corev1.PodTemplateSpec) { t.Labels = nil }},
		"privileged": {"privileged containers", func(t *corev1.PodTemplateSpec) {
			t.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: new(true)}
		}},
		"host path": {"only mount", func(t *corev1.PodTemplateSpec) {
			t.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}
		}},
		"signing key":        {"only mount", func(t *corev1.PodTemplateSpec) { t.Spec.Volumes[0].VolumeSource = keys }},
		"token volume":       {"only mount", func(t *corev1.PodTemplateSpec) { t.Spec.Volumes[0].VolumeSource = tokenVolume() }},
		"host PID":           {"host's namespaces", func(t *corev1.PodTemplateSpec) { t.Spec.HostPID = true }},
		"named node":         {"host's namespaces", func(t *corev1.PodTemplateSpec) { t.Spec.NodeName = "control-plane" }},
		"another image":      {"only run the worker", func(t *corev1.PodTemplateSpec) { t.Spec.Containers[0].Image = "busybox:1.36.1" }},
		"another command":    {"only run the worker", func(t *corev1.PodTemplateSpec) { t.Spec.Containers[0].Command = []string{"sh"} }},
		"another identity":   {"Job identity", func(t *corev1.PodTemplateSpec) { t.Spec.ServiceAccountName = "default" }},
		"verifier's":         {"Job identity", func(t *corev1.PodTemplateSpec) { t.Spec.ServiceAccountName = verifyServiceAccount }},
		"its identity token": {"Job identity", func(t *corev1.PodTemplateSpec) { t.Spec.AutomountServiceAccountToken = nil }},
	} {
		job := jobs["scan"].DeepCopy()
		tc.change(&job.Spec.Template)
		expect(t, name, tc.want, func() error { return ctl.Create(ctx, job.DeepCopy(), client.DryRunAll) })
	}
}

func tokenVolume() corev1.VolumeSource {
	return corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
		{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
	}}}
}

// testJobs returns the Jobs of a build that has a current patch, by stage.
func testJobs(p *pass) map[string]*batchv1.Job {
	b := v1alpha1.PlatformBuild{Platform: "linux/amd64", SourceDigest: zeros, ReportRef: "registry.test:5000/staging/reports/x@" + zeros}
	pb := &v1alpha1.PatchBuild{Name: "nginx-1", Namespace: p.config.BuilderNamespace, Spec: v1alpha1.PatchBuildSpec{
		Repository: nginx, SourceDigest: zeros, Reference: nginx + ":1.25.3",
		Baseline: &v1alpha1.PatchRef{Ref: patchedNginx, Digest: ones, Platforms: []v1alpha1.PlatformPatch{{Platform: b.Platform, PatchedDigest: ones}}},
	}}
	pb.Status.Platforms = []v1alpha1.PlatformBuild{b}
	return map[string]*batchv1.Job{
		"rescan": p.scanJob(pb, "rescan", b.Platform, worker.ScanTask{Image: patchedNginx}),
		"scan":   p.scanJob(pb, "scan", b.Platform, worker.ScanTask{Image: nginx + "@" + zeros}),
		"build":  p.buildJob(pb, &b),
		"verify": p.verifyJob(pb),
	}
}

// Pods still start when the swap can't be applied, and nothing gets past a guard that can't be evaluated.
func TestAdmissionFailureModes(t *testing.T) {
	for path, want := range map[string]string{"mutating-policy": "Ignore", "controller-scope": "Fail", "validating-swaplist": "Fail"} {
		objects, err := manifests("admission/" + path + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objects {
			if strings.HasSuffix(o.GetKind(), "Binding") {
				continue
			}
			if got, _, _ := unstructured.NestedString(o.Object, "spec", "failurePolicy"); got != want {
				t.Errorf("%s: failurePolicy is %q, want %q", o.GetName(), got, want)
			}
		}
	}
}

func TestPermissions(t *testing.T) {
	admin := connect(t)("")
	const (
		yes, no = true, false
		scan    = "system:serviceaccount:copa-builder:copa-scan"
		build   = "system:serviceaccount:copa-builder:copa-build"
		verify  = "system:serviceaccount:copa-verifier:copa-verify"
	)
	type access struct {
		user, verb, resource, ns string
		want                     bool
	}
	cases := []access{
		{controllerUser, "patch", "apps/deployments", "team", yes}, // first, so that the roles are in use when others are denied
		{controllerUser, "update", "apps/deployments", "team", no},
		{controllerUser, "delete", "apps/deployments", "team", no},
		{controllerUser, "patch", "apps/statefulsets", "team", no},
		{controllerUser, "create", "batch/jobs", "copa-builder", yes},
		{controllerUser, "create", "batch/jobs", "copa-verifier", yes},
		{controllerUser, "create", "batch/jobs", "team", no},
		{controllerUser, "create", "pods/exec", "team", no},
		{controllerUser, "create", "rollout.copa.sh/patchapprovals", "team", no}, // it can't approve its own patches
		{controllerUser, "update", "rollout.copa.sh/patchrollouts", "team", yes},
		{controllerUser, "patch", "admissionregistration.k8s.io/mutatingadmissionpolicies", "", no},
		{build, "get", "pods", "copa-builder", no},
		{scan, "get", "configmaps", "copa-builder", no},
	}
	// Nobody reads Secrets, such as the signing key, through the API. A review without a namespace is only about access to
	// all of them, so each one that has Secrets is asked about too.
	for _, user := range []string{controllerUser, scan, build, verify} {
		for _, ns := range []string{"", "copa-system", "copa-builder", "copa-verifier", "copa-registry"} {
			for _, verb := range []string{"get", "list", "watch"} {
				cases = append(cases, access{user, verb, "secrets", ns, no})
			}
		}
	}
	for _, tc := range cases {
		group, resource, ok := strings.Cut(tc.resource, "/")
		if !ok || group == "pods" {
			group, resource = "", tc.resource
		}
		resource, sub, _ := strings.Cut(resource, "/")
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: tc.user, Groups: groupsOf(tc.user), ResourceAttributes: &authorizationv1.ResourceAttributes{
			Verb: tc.verb, Group: group, Resource: resource, Subresource: sub, Namespace: tc.ns,
		}}}
		eventually(t, func() string {
			if err := admin.Create(t.Context(), review); err != nil {
				return err.Error()
			}
			if review.Status.Allowed != tc.want {
				return tc.user + " " + tc.verb + " " + tc.resource + " in " + tc.ns + ": " + review.Status.Reason
			}
			return ""
		})
	}
}

// Whoever writes a SwapList decides what runs in a namespace, so no role but the controller's may, and nothing here may
// be folded into the built-in admin and edit roles.
func TestOnlyTheControllerRoleWritesSwapLists(t *testing.T) {
	objects, err := manifests("rbac/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		for label := range o.GetLabels() {
			if strings.HasPrefix(label, "rbac.authorization.k8s.io/aggregate-to-") {
				t.Errorf("%s is aggregated with %s", o.GetName(), label)
			}
		}
		rules, _, _ := unstructured.NestedSlice(o.Object, "rules")
		for _, rule := range rules {
			resources, _, _ := unstructured.NestedStringSlice(rule.(map[string]any), "resources")
			verbs, _, _ := unstructured.NestedStringSlice(rule.(map[string]any), "verbs")
			for _, verb := range verbs {
				readOnly := verb == "get" || verb == "list" || verb == "watch"
				if !readOnly && strings.Contains(strings.Join(resources, " "), "swaplists") && o.GetName() != "copa-rollout-controller" {
					t.Errorf("%s may %s SwapLists", o.GetName(), verb)
				}
			}
		}
	}
}
