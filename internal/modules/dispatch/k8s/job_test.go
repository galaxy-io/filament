package k8s

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/galaxy-io/filament"
)

func TestJobFinishedRequiresTerminalCondition(t *testing.T) {
	for _, tt := range []struct {
		name string
		job  batchv1.Job
		want bool
	}{
		{name: "controller gap", job: batchv1.Job{}, want: false},
		{name: "active", job: batchv1.Job{Status: batchv1.JobStatus{Active: 1}}, want: false},
		{name: "complete", job: batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}}, want: true},
		{name: "failed", job: batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}}, want: true},
		{name: "failed with a terminating pod", job: batchv1.Job{Status: batchv1.JobStatus{Terminating: new(int32(1)), Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}}, want: false},
		{name: "failed with an active pod", job: batchv1.Job{Status: batchv1.JobStatus{Active: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}}, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobFinished(&tt.job); got != tt.want {
				t.Fatalf("jobFinished() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A pod that has not stopped keeps the attempt Active when its Job is gone or
// already carries a terminal condition. Another attempt's Job does not answer
// for it.
func TestAttemptWorkloadReadsOnlyThatAttempt(t *testing.T) {
	labels := func(exec string) map[string]string {
		return map[string]string{"filament.getgalaxy.io/run-id": "r", "filament.getgalaxy.io/execution-id": executionToken(exec)}
	}
	job := func(exec string, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job-" + exec, Namespace: "ns", Labels: labels(exec)}, Status: status}
	}
	pod := func(exec string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-" + exec, Namespace: "ns", Labels: labels(exec)}, Status: corev1.PodStatus{Phase: phase}}
	}
	failed := batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	for _, tt := range []struct {
		name    string
		objects []runtime.Object
		want    filament.Workload
	}{
		{name: "nothing left", want: filament.WorkloadAbsent},
		{name: "job running", objects: []runtime.Object{job("e", batchv1.JobStatus{Active: 1}), pod("e", corev1.PodRunning)}, want: filament.WorkloadActive},
		{name: "job finished and pod stopped", objects: []runtime.Object{job("e", failed), pod("e", corev1.PodFailed)}, want: filament.WorkloadFinished},
		{name: "job finished and pod still up", objects: []runtime.Object{job("e", failed), pod("e", corev1.PodRunning)}, want: filament.WorkloadActive},
		{name: "job deleted and pod still up", objects: []runtime.Object{pod("e", corev1.PodRunning)}, want: filament.WorkloadActive},
		{name: "job deleted and pod stopped", objects: []runtime.Object{pod("e", corev1.PodSucceeded)}, want: filament.WorkloadAbsent},
		{name: "earlier attempt still pending", objects: []runtime.Object{job("old", batchv1.JobStatus{Active: 1}), pod("old", corev1.PodPending), job("e", failed), pod("e", corev1.PodFailed)}, want: filament.WorkloadFinished},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := &Module{cfg: Config{Namespace: "ns"}, client: &client{clientset: fake.NewClientset(tt.objects...)}}
			got, err := m.AttemptWorkload(context.Background(), "r", "e")
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("AttemptWorkload() = %s, want %s", got, tt.want)
			}
		})
	}
}

// The reaper's probe reads Jobs alone, so it answers under a Role that cannot
// list pods.
func TestWorkloadNeedsNoPodAccess(t *testing.T) {
	failed := batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	cs := fake.NewClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "ns", Labels: map[string]string{"filament.getgalaxy.io/run-id": "r"}}, Status: failed})
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("pods is forbidden")
	})
	m := &Module{cfg: Config{Namespace: "ns"}, client: &client{clientset: cs}}
	got, err := m.Workload(context.Background(), "r")
	if err != nil || got != filament.WorkloadFinished {
		t.Fatalf("Workload() = %s, %v, want finished", got, err)
	}
}

// The Job is the entire contract between dispatch and the worker, so an unset
// map must be absent rather than empty: an empty request list is still a
// request list, and it would override whatever a namespace LimitRange supplies.
func TestWorkerResources(t *testing.T) {
	got, err := workerResources(filament.WorkerResources{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Requests != nil || got.Limits != nil {
		t.Fatalf("empty resources must map to nil lists, got %+v", got)
	}

	got, err = workerResources(filament.WorkerResources{
		Requests: map[string]string{"cpu": "500m"},
		Limits:   map[string]string{"memory": "2Gi", "nvidia.com/gpu": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if q := got.Requests[corev1.ResourceCPU]; q.String() != "500m" {
		t.Fatalf("cpu request = %q", q.String())
	}
	if _, ok := got.Requests[corev1.ResourceMemory]; ok {
		t.Fatal("unset memory request must be absent")
	}
	if q := got.Limits[corev1.ResourceMemory]; q.String() != "2Gi" {
		t.Fatalf("memory limit = %q", q.String())
	}
	if q := got.Limits["nvidia.com/gpu"]; q.String() != "1" {
		t.Fatalf("gpu limit = %q", q.String())
	}

	if _, err := workerResources(filament.WorkerResources{Limits: map[string]string{"cpu": "lots"}}); err == nil {
		t.Fatal("want error for an unparseable quantity")
	}
}

func TestJobAndPodLabelsMatch(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerSecretName: "filament-secret", JobNamePrefix: "filament", WorkerInstance: "prod"}}
	job, err := m.jobForSpec(filament.RunSpec{
		Tenant: "acme", Run: "run-1", ExecutionID: "attempt-1", PipelineID: "pipeline-1",
		SourceConnectionID: "source-connection", SinkConnectionID: "sink-connection",
	})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Labels
	if !maps.Equal(job.Labels, pod) {
		t.Fatalf("job labels %v != pod labels %v", job.Labels, pod)
	}
	if got := pod["filament.getgalaxy.io/tenant"]; got != "acme" {
		t.Fatalf("pod tenant label = %q, want acme", got)
	}
	if got := pod["filament.getgalaxy.io/run-id"]; got != "run-1" {
		t.Fatalf("pod run-id label = %q, want run-1", got)
	}
	if got := pod["app.kubernetes.io/part-of"]; got != "filament" {
		t.Fatalf("pod part-of label = %q, want filament", got)
	}
	if got := pod["app.kubernetes.io/instance"]; got != "prod" {
		t.Fatalf("pod instance label = %q, want prod", got)
	}
	if got := pod["filament.getgalaxy.io/pipeline-id"]; got != "pipeline-1" {
		t.Fatalf("pod pipeline-id label = %q, want pipeline-1", got)
	}
	if got := pod["filament.getgalaxy.io/execution-id"]; got != executionToken("attempt-1") {
		t.Fatalf("pod execution-id label = %q", got)
	}
	if got := pod["filament.getgalaxy.io/source-connection-id"]; got != "source-connection" {
		t.Fatalf("pod source connection label = %q", got)
	}
	if got := pod["filament.getgalaxy.io/sink-connection-id"]; got != "sink-connection" {
		t.Fatalf("pod sink connection label = %q", got)
	}
}

func TestInvalidConnectionIDUsesStableLabelToken(t *testing.T) {
	value := "connection/id/that/is/not/a/kubernetes/label/value"
	got := k8sLabelValue(value)
	if got != executionToken(value) {
		t.Fatalf("label value = %q, want stable token", got)
	}
}

func TestJobNameIsStablePerExecutionAndChangesOnResume(t *testing.T) {
	first := jobName("filament", "run-1", "attempt-1")
	redelivery := jobName("filament", "run-1", "attempt-1")
	resumed := jobName("filament", "run-1", "attempt-2")
	if first != redelivery {
		t.Fatalf("redelivery name = %q, want %q", redelivery, first)
	}
	if first == resumed {
		t.Fatalf("resumed execution reused job name %q", first)
	}
	if !isDNS1123Label(resumed) {
		t.Fatalf("job name %q is not DNS-1123", resumed)
	}
}

// jobForSpec carries the run's resolved configuration onto the container, and
// refuses the run rather than silently sizing it wrong.
func TestJobForSpecResources(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerSecretName: "filament-secret", JobNamePrefix: "filament"}}
	spec := filament.RunSpec{
		Tenant: "acme", Run: "run-1",
		WorkerConfiguration: filament.WorkerConfiguration{
			Resources: filament.WorkerResources{Limits: map[string]string{"cpu": "2", "memory": "8Gi"}},
		},
	}
	job, err := m.jobForSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	limits := job.Spec.Template.Spec.Containers[0].Resources.Limits
	if q := limits[corev1.ResourceCPU]; q.String() != "2" {
		t.Fatalf("cpu limit = %q, want 2", q.String())
	}
	if q := limits[corev1.ResourceMemory]; q.String() != "8Gi" {
		t.Fatalf("memory limit = %q, want 8Gi", q.String())
	}

	spec.WorkerConfiguration.Resources.Limits["memory"] = "8 gigabytes"
	if _, err := m.jobForSpec(spec); err == nil {
		t.Fatal("want error for an unparseable stored quantity")
	}
}

func TestJobForSpecRestrictedSecurity(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerSecretName: "filament-secret", JobNamePrefix: "filament"}}
	job, err := m.jobForSpec(filament.RunSpec{Tenant: "acme", Run: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("worker pod must not mount a service account token")
	}
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot ||
		pod.SecurityContext.SeccompProfile == nil || pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("pod security context = %+v, want non-root with runtime default seccomp", pod.SecurityContext)
	}
	sc := pod.Containers[0].SecurityContext
	if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.Capabilities == nil || !reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) {
		t.Fatalf("container security context = %+v, want restricted profile", sc)
	}
	mounts := pod.Containers[0].VolumeMounts
	if len(mounts) != 1 || mounts[0].MountPath != "/tmp" || len(pod.Volumes) != 1 || pod.Volumes[0].EmptyDir == nil {
		t.Fatalf("worker must mount an emptyDir at /tmp for sinks that stage to disk, got mounts=%+v volumes=%+v", mounts, pod.Volumes)
	}
}

func TestJobForSpecPlacement(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerSecretName: "filament-secret", JobNamePrefix: "filament"}}
	spec := filament.RunSpec{Tenant: "acme", Run: "run-1"}

	job, err := m.jobForSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	if pod := job.Spec.Template.Spec; pod.NodeSelector != nil || pod.Tolerations != nil {
		t.Fatalf("unplaced run must leave placement off the Job, got selector=%v tolerations=%v", pod.NodeSelector, pod.Tolerations)
	}
	if got := job.Spec.Template.Annotations; got != nil {
		t.Fatalf("a run with no annotations must set none on the pod, got %v", got)
	}

	spec.WorkerConfiguration.NodeSelector = map[string]string{"tier": "workers"}
	spec.WorkerConfiguration.Tolerations = []filament.WorkerToleration{{Key: "dedicated", Operator: "Equal", Value: "filament", Effect: "NoSchedule"}}
	spec.WorkerConfiguration.Annotations = map[string]string{"karpenter.sh/do-not-disrupt": "true"}
	job, err = m.jobForSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Spec.Template.Annotations; !maps.Equal(got, spec.WorkerConfiguration.Annotations) {
		t.Fatalf("pod annotations = %v", got)
	}
	if job.Annotations != nil {
		t.Fatalf("annotations belong on the pod, not the Job, got %v", job.Annotations)
	}
	pod := job.Spec.Template.Spec
	if !maps.Equal(pod.NodeSelector, spec.WorkerConfiguration.NodeSelector) {
		t.Fatalf("NodeSelector = %v", pod.NodeSelector)
	}
	want := []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "filament", Effect: corev1.TaintEffectNoSchedule}}
	if !reflect.DeepEqual(pod.Tolerations, want) {
		t.Fatalf("Tolerations = %+v, want %+v", pod.Tolerations, want)
	}
}

func TestContinuousJobHasOneAttemptAndNoDeadline(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerRestartPolicy: "OnFailure", JobNamePrefix: "filament"}}
	a := filament.AttemptRef{RunID: "run", ExecutionID: "attempt", StreamID: "stream", Generation: 1, Token: 1}
	spec := filament.RunSpec{Tenant: "tenant", Run: "run", ExecutionID: "attempt", StreamAttempt: &a, Options: filament.RunOptions{Execution: filament.ExecutionContinuous}}
	job, err := m.jobForSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.ActiveDeadlineSeconds != nil || job.Spec.Template.Spec.ActiveDeadlineSeconds != nil {
		t.Fatal("continuous job has bounded deadline")
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 || job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatal("job can restart an already claimed execution")
	}
	found := false
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "EXECUTION_ID" && e.Value == "attempt" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing execution identity")
	}
	spec.StreamAttempt = nil
	if _, err := m.jobForSpec(spec); err == nil {
		t.Fatal("dispatched continuous job without admitted attempt")
	}
}

func TestJobForSpecEncryptionKeys(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerSecretName: "filament-secret", JobNamePrefix: "filament", WorkerEncryptionKeysSecret: "filament-keys"}}
	job, err := m.jobForSpec(filament.RunSpec{Tenant: "acme", Run: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	volume := false
	for _, v := range pod.Volumes {
		volume = volume || (v.Name == "encryption-keys" && v.Secret != nil && v.Secret.SecretName == "filament-keys")
	}
	c := pod.Containers[0]
	mounted := false
	for _, vm := range c.VolumeMounts {
		mounted = mounted || (vm.Name == "encryption-keys" && vm.MountPath == encryptionKeysDir && vm.ReadOnly)
	}
	dir := ""
	for _, e := range c.Env {
		if e.Name == "ENCRYPTION_KEYS_DIR" {
			dir = e.Value
		}
	}
	if !volume || !mounted || dir != encryptionKeysDir {
		t.Fatalf("volumes = %+v, mounts = %+v, ENCRYPTION_KEYS_DIR = %q, want filament-keys read-only at %s", pod.Volumes, c.VolumeMounts, dir, encryptionKeysDir)
	}

	m.cfg.WorkerEncryptionKeysSecret = ""
	job, err = m.jobForSpec(filament.RunSpec{Tenant: "acme", Run: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "ENCRYPTION_KEYS_DIR" {
			t.Fatal("a Job without a keys Secret got ENCRYPTION_KEYS_DIR")
		}
	}
}

func TestJobForSpecAlchemyToken(t *testing.T) {
	m := &Module{cfg: Config{WorkerImage: "worker:test", WorkerSecretName: "filament-secret", JobNamePrefix: "filament", WorkerAlchemyTokenAudience: "alchemy"}}
	job, err := m.jobForSpec(filament.RunSpec{Tenant: "acme", Run: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("the Alchemy token must not bring the Kubernetes API token with it")
	}
	var projected *corev1.ServiceAccountTokenProjection
	for _, v := range pod.Volumes {
		if v.Name == "alchemy-token" && v.Projected != nil && len(v.Projected.Sources) == 1 {
			projected = v.Projected.Sources[0].ServiceAccountToken
		}
	}
	if projected == nil || projected.Audience != "alchemy" || projected.Path != "token" || projected.ExpirationSeconds == nil {
		t.Fatalf("volumes = %+v, want a projected token for audience alchemy", pod.Volumes)
	}
	c := pod.Containers[0]
	mounted := false
	for _, vm := range c.VolumeMounts {
		mounted = mounted || (vm.Name == "alchemy-token" && vm.MountPath == alchemyTokenDir && vm.ReadOnly)
	}
	if !mounted {
		t.Fatalf("mounts = %+v, want the token read-only at %s", c.VolumeMounts, alchemyTokenDir)
	}
	file := ""
	for _, e := range c.Env {
		if e.Name == "GALAXY_ALCHEMY_TOKEN_FILE" {
			file = e.Value
		}
	}
	if file != alchemyTokenDir+"/token" {
		t.Fatalf("GALAXY_ALCHEMY_TOKEN_FILE = %q", file)
	}

	m.cfg.WorkerAlchemyTokenAudience = ""
	job, err = m.jobForSpec(filament.RunSpec{Tenant: "acme", Run: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "GALAXY_ALCHEMY_TOKEN_FILE" {
			t.Fatal("a Job without an audience got an Alchemy token file")
		}
	}
	if n := len(job.Spec.Template.Spec.Volumes); n != 1 {
		t.Fatalf("a Job without an audience has %d volumes, want only /tmp", n)
	}
}
