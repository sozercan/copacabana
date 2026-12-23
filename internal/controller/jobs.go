package controller

import (
	"encoding/json"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/worker"
)

// Service accounts and objects the Jobs use. Each step has its own identity.
const (
	scanServiceAccount   = "copa-scan"
	buildServiceAccount  = "copa-build"
	verifyServiceAccount = "copa-verify"
	buildkitConfigMap    = "buildkitd-config"
	signingKeySecret     = "copa-signing-key"
	// registryAuthSecret is an optional dockerconfigjson Secret in the builder and verifier namespaces. Each
	// namespace holds its own account: builder Jobs can write staging/**, the verify Job can write patched/**.
	registryAuthSecret  = "copa-registry-credentials" //nolint:gosec // the name of a Secret, not a secret
	caBundleConfigMap   = "copa-ca-bundle"
	builderPoolLabel    = "copa.sh/pool"
	builderPoolValue    = "builder"
	builderTaint        = "copa.sh/builder"
	labelStage          = "copa.sh/stage"
	workerContainerName = "worker"

	workerUID   int64 = 65532
	buildkitUID int64 = 1000
)

func platformSlug(p string) string { return strings.ReplaceAll(p, "/", "-") }

func jobName(pb *v1alpha1.PatchBuild, stage, platform string) string {
	return imageref.ObjectName(pb.Namespace+"/"+pb.Name+"/"+stage+"/"+platform, stage, platformSlug(platform))
}

// mounted is a volume and where the container that uses it sees it.
type mounted struct {
	name, path string
	source     corev1.VolumeSource
}

// mount adds volumes to a pod and mounts them in one of its containers.
func mount(spec *corev1.PodSpec, c *corev1.Container, volumes ...mounted) {
	for _, v := range volumes {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: v.name, VolumeSource: v.source})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: v.name, MountPath: v.path, ReadOnly: v.source.EmptyDir == nil})
	}
}

func emptyDir() corev1.VolumeSource {
	return corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
}

func configMap(name string, optional *bool) corev1.VolumeSource {
	return corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		Name: name, Optional: optional,
	}}
}

// workerJob returns a Job that has the worker run one step on a task.
func workerJob[T any](p *pass, pb *v1alpha1.PatchBuild, namespace, stage, platform, serviceAccount, step string, input T) *batchv1.Job {
	var raw []byte
	p.do(func() (err error) {
		raw, err = json.Marshal(input)
		return err
	})
	labels := map[string]string{v1alpha1.LabelPatchBuild: pb.Name, labelStage: stage}
	container := corev1.Container{
		Name:    workerContainerName,
		Image:   p.config.WorkerImage,
		Command: []string{"/usr/local/bin/copa-worker"},
		Args:    []string{step, string(raw)},
		Env: []corev1.EnvVar{
			{Name: "COPA_INSECURE_REGISTRIES", Value: p.config.InsecureRegistries},
			{Name: "COPA_TRIVY_SERVER", Value: p.config.TrivyServer},
			{Name: "HOME", Value: "/tmp"},
			{Name: "TRIVY_CACHE_DIR", Value: "/tmp/trivy"},
			// Copa, Trivy and go-containerregistry all read registry credentials from $DOCKER_CONFIG/config.json.
			{Name: "DOCKER_CONFIG", Value: "/docker"},
			// System roots plus the in-cluster registry's CA (optional ConfigMap; see hack/deploy.sh).
			{Name: "SSL_CERT_FILE", Value: "/etc/copa-ca/ca-bundle.crt"},
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             new(true),
			RunAsUser:                new(workerUID),
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
	spec := corev1.PodSpec{
		ServiceAccountName:           serviceAccount,
		AutomountServiceAccountToken: new(false),
		RestartPolicy:                corev1.RestartPolicyNever,
		EnableServiceLinks:           new(false),
	}
	mount(&spec, &container,
		mounted{"tmp", "/tmp", emptyDir()},
		mounted{"work", "/work", emptyDir()},
		mounted{"registry-auth", "/docker", corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  registryAuthSecret,
			Optional:    new(true),
			DefaultMode: new(int32(0o444)),
			Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
		}}},
		mounted{"ca-bundle", "/etc/copa-ca", configMap(caBundleConfigMap, new(true))})
	spec.Containers = []corev1.Container{container}
	return &batchv1.Job{
		Name: jobName(pb, stage, platform), Namespace: namespace, Labels: labels,
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(int64(p.config.BuildTimeout.Seconds())),
			TTLSecondsAfterFinished: new(int32(24 * 3600)), // its result must outlive a controller outage
			Template:                corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
		},
	}
}

// onBuilderPool puts a Job that handles untrusted images on the nodes set aside for that.
func onBuilderPool(job *batchv1.Job) *batchv1.Job {
	job.Spec.Template.Spec.NodeSelector = map[string]string{builderPoolLabel: builderPoolValue}
	job.Spec.Template.Spec.Tolerations = []corev1.Toleration{{Key: builderTaint, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	return job
}

func (p *pass) scanJob(pb *v1alpha1.PatchBuild, stage, platform string, input worker.ScanTask) *batchv1.Job {
	return onBuilderPool(workerJob(p, pb, p.config.BuilderNamespace, stage, platform, scanServiceAccount, "scan", input))
}

func (p *pass) buildJob(pb *v1alpha1.PatchBuild, b *v1alpha1.PlatformBuild) *batchv1.Job {
	job := onBuilderPool(workerJob(p, pb, p.config.BuilderNamespace, "build", b.Platform, buildServiceAccount, "build", worker.BuildTask{
		Source: pb.Spec.Repository + "@" + b.SourceDigest, ReportRef: b.ReportRef, Timeout: metav1.Duration{Duration: p.config.BuildTimeout},
		Target: fmt.Sprintf("%s:%s-%s", p.config.stagingRepository(pb.Spec.Repository), pb.Name, platformSlug(b.Platform)),
	}))
	spec := &job.Spec.Template.Spec
	if !p.config.AllowEmulation {
		spec.NodeSelector["kubernetes.io/arch"] = strings.Split(b.Platform, "/")[1]
	}
	// BuildKit runs as a native sidecar with no identity. Package scripts from the image run inside its sandbox.
	buildkit := corev1.Container{
		Name:          "buildkitd",
		Image:         p.config.BuildKitImage,
		RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
		Args:          []string{"--addr", worker.BuildKitSocket, "--oci-worker-no-process-sandbox", "--config", "/etc/buildkit/buildkitd.toml"},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:       new(buildkitUID),
			RunAsGroup:      new(buildkitUID),
			SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
		},
	}
	mount(spec, &buildkit,
		mounted{"buildkit-run", "/run/buildkit", emptyDir()},
		mounted{"buildkit-state", "/home/user/.local/share/buildkit", emptyDir()},
		mounted{"buildkit-config", "/etc/buildkit", configMap(buildkitConfigMap, nil)})
	spec.InitContainers = []corev1.Container{buildkit}
	// Copa talks to BuildKit over the shared socket, so it must run as the same user as rootless BuildKit.
	copa := &spec.Containers[0]
	copa.SecurityContext.RunAsUser = new(buildkitUID)
	copa.VolumeMounts = append(copa.VolumeMounts, corev1.VolumeMount{Name: "buildkit-run", MountPath: "/run/buildkit"})
	return job
}

func (p *pass) verifyJob(pb *v1alpha1.PatchBuild) *batchv1.Job {
	job := workerJob(p, pb, p.config.VerifierNamespace, "verify", "", verifyServiceAccount, "verify", worker.VerifyTask{
		PatchBuild:              pb.Name,
		SourceRepository:        pb.Spec.Repository,
		SourceDigest:            pb.Spec.SourceDigest,
		SourceReference:         pb.Spec.Reference,
		TagBase:                 tagBase(pb.Spec.Reference),
		PatchedRepository:       p.config.patchedRepository(pb.Spec.Repository),
		AllowNewVulnerabilities: p.config.AllowNewVulnerabilities,
		Platforms:               pb.Status.Platforms,
	})
	spec := &job.Spec.Template.Spec
	spec.SecurityContext = &corev1.PodSecurityContext{FSGroup: new(workerUID)}
	mount(spec, &spec.Containers[0], mounted{"signing-key", "/keys", corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: signingKeySecret, DefaultMode: new(int32(0o440)),
	}}})
	return job
}
