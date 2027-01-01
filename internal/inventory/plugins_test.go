package inventory

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// pluginPod is a pod made by the DaemonSet name (uid name-uid), whose one
// container mounts a hostPath.
func pluginPod(name string, c corev1.Container) corev1.Pod {
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "plugins", MountPath: "/plugins"})
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "gpu", Name: name + "-abcde", OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "apps/v1", Kind: "DaemonSet", Name: name, UID: types.UID(name + "-uid"), Controller: new(true)}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{c}, Volumes: []corev1.Volume{{Name: "plugins",
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/any/path"}}}}},
	}
}

// nvidiaArgs is, word for word, the script of the container gpus.
const nvidiaArgs = `# Conditionally mask the params file to prevent this container from
# recreating any missing GPU device nodes. This is necessary, for
# example, when running under nvkind to limit the set GPUs governed
# by the plugin even though it has cgroup access to all of them.
if [ "${MASK_NVIDIA_DRIVER_PARAMS}" = "true" ]; then
  cp /proc/driver/nvidia/params /root/gpu-params
  sed -i 's/^ModifyDeviceFiles: 1$/ModifyDeviceFiles: 0/' /root/gpu-params
  mount --bind /root/gpu-params /proc/driver/nvidia/params
fi
gpu-kubelet-plugin -v $(LOG_VERBOSITY)`

// nvidiaContainer and nvidiaPod: the container as read from a running v0.5.1
// DaemonSet; the volumes from chart 0.5.1, at its default paths.
func nvidiaContainer() corev1.Container {
	return corev1.Container{Name: "gpus", Command: []string{"bash", "-c"}, Args: []string{nvidiaArgs},
		Env: []corev1.EnvVar{{Name: "NVIDIA_MIG_CONFIG_DEVICES", Value: "all"}, {Name: "HEALTHCHECK_PORT", Value: "51516"}}}
}

func nvidiaPod() corev1.Pod {
	p := pluginPod("dra", nvidiaContainer())
	c := &p.Spec.Containers[0]
	p.Spec.Volumes, c.VolumeMounts = nil, nil
	for _, v := range []struct{ name, host, mount string }{
		{"plugins-registry", "/var/lib/kubelet/plugins_registry", "/var/lib/kubelet/plugins_registry"},
		{"plugins", "/var/lib/kubelet/plugins", "/var/lib/kubelet/plugins"},
		{"cdi", "/var/run/cdi", "/var/run/cdi"},
		{"driver-root", "/", "/driver-root"},
	} {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: v.name,
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: v.host}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: v.name, MountPath: v.mount})
	}
	return p
}

func simulatedContainer(driver string) corev1.Container {
	return corev1.Container{Name: "plugin", Env: []corev1.EnvVar{{Name: "DRIVER_NAME", Value: driver}}}
}

// TestDRAPlugins (design of the switch's proof, section 3): a pod is a pool
// driver's plugin by its DaemonSet, a hostPath and the driver its own
// container names; nothing the chart lets people rename counts.
func TestDRAPlugins(t *testing.T) {
	const simulated = "gpu-a.example.com"
	with := func(p corev1.Pod, change func(*corev1.Pod)) corev1.Pod { change(&p); return p }
	nvidia := nvidiaPod()
	own := func(name string) PluginOwner {
		return PluginOwner{Namespace: "gpu", Name: name, UID: types.UID(name + "-uid")}
	}
	tests := []struct {
		name string
		pods []corev1.Pod
		want map[string][]PluginOwner
	}{
		{name: "nvidia's chart", pods: []corev1.Pod{nvidia}, want: map[string][]PluginOwner{NVIDIADriver: {own("dra")}}},
		{name: "nvidia's program by its path", pods: []corev1.Pod{pluginPod("dra", corev1.Container{Command: []string{"/usr/bin/gpu-kubelet-plugin"}})},
			want: map[string][]PluginOwner{NVIDIADriver: {own("dra")}}},
		{name: "the simulated driver", pods: []corev1.Pod{pluginPod("sim", simulatedContainer(simulated))},
			want: map[string][]PluginOwner{simulated: {own("sim")}}},
		{name: "terminating and failed pods count", pods: []corev1.Pod{with(nvidia, func(p *corev1.Pod) {
			p.DeletionTimestamp, p.Status.Phase = &metav1.Time{}, corev1.PodFailed
		})}, want: map[string][]PluginOwner{NVIDIADriver: {own("dra")}}},
		{name: "renamed chart", pods: []corev1.Pod{pluginPod("something-else", nvidiaContainer())},
			want: map[string][]PluginOwner{NVIDIADriver: {own("something-else")}}},
		{name: "two pods of one daemonset are one owner", pods: []corev1.Pod{nvidia, nvidia},
			want: map[string][]PluginOwner{NVIDIADriver: {own("dra")}}},
		{name: "two daemonsets are two", pods: []corev1.Pod{nvidia, pluginPod("dra-2", nvidiaContainer())},
			want: map[string][]PluginOwner{NVIDIADriver: {own("dra"), own("dra-2")}}},
		{name: "compute domains only", pods: []corev1.Pod{pluginPod("dra", corev1.Container{
			Command: []string{"bash", "-c"}, Args: []string{"exec compute-domain-kubelet-plugin -v 4"}})}},
		{name: "another driver", pods: []corev1.Pod{pluginPod("sim", simulatedContainer("gpu-b.example.com"))}},
		{name: "no hostPath", pods: []corev1.Pod{with(pluginPod("dra", nvidiaContainer()), func(p *corev1.Pod) { p.Spec.Volumes[0].HostPath = nil })}},
		{name: "the hostPath in another container", pods: []corev1.Pod{with(pluginPod("dra", corev1.Container{Name: "side"}),
			func(p *corev1.Pod) { p.Spec.Containers = append(p.Spec.Containers, nvidiaContainer()) })}},
		{name: "no daemonset", pods: []corev1.Pod{with(pluginPod("dra", nvidiaContainer()), func(p *corev1.Pod) { p.OwnerReferences[0].Kind = "ReplicaSet" })}},
		{name: "a daemonset of another api", pods: []corev1.Pod{with(pluginPod("dra", nvidiaContainer()),
			func(p *corev1.Pod) { p.OwnerReferences[0].APIVersion = "example.com/v1" })}},
		{name: "a daemonset that does not control it", pods: []corev1.Pod{with(pluginPod("dra", nvidiaContainer()),
			func(p *corev1.Pod) { p.OwnerReferences[0].Controller = nil })}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DRAPlugins(tt.pods, []string{NVIDIADriver, simulated})
			if !maps.EqualFunc(got, tt.want, slices.Equal[[]PluginOwner]) {
				t.Errorf("plugins %v, want %v", got, tt.want)
			}
		})
	}
}

// readSample fills obj from the file of testdata; an unknown field fails.
func readSample(t *testing.T, name string, obj any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(raw, obj); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// TestDRAPluginsRealPod: the rule finds NVIDIA's plugin in its real pod, only
// there, and by nothing but its DaemonSet, its hostPath and its program.
func TestDRAPluginsRealPod(t *testing.T) {
	var sample corev1.Pod
	readSample(t, "nvidia-plugin-pod.yaml", &sample)
	owner := []PluginOwner{{Namespace: "gpu", Name: "dra", UID: "dra-uid"}}
	tests := []struct {
		name   string
		change func(*corev1.Pod)
		want   []PluginOwner
	}{
		{"as it is", func(*corev1.Pod) {}, owner},
		{"without its DaemonSet", func(p *corev1.Pod) { p.OwnerReferences = nil }, nil},
		{"without its hostPaths", func(p *corev1.Pod) {
			for i := range p.Spec.Volumes {
				p.Spec.Volumes[i].HostPath = nil
			}
		}, nil},
		{"without its program", func(p *corev1.Pod) { p.Spec.Containers[0].Args = nil }, nil},
		{"its init container alone", func(p *corev1.Pod) { p.Spec.Containers = p.Spec.InitContainers }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := sample.DeepCopy()
			tt.change(p)
			got := DRAPlugins([]corev1.Pod{*p}, []string{NVIDIADriver, "gpu-a.example.com"})
			if !slices.Equal(got[NVIDIADriver], tt.want) || len(got["gpu-a.example.com"]) != 0 {
				t.Errorf("plugins %v, want %v for %s only", got, tt.want, NVIDIADriver)
			}
		})
	}
}

// TestStaysOffRealDaemonSet: the guide's expression in each of the chart's
// terms counts; without it in any one of them, the rule is missing.
func TestStaysOffRealDaemonSet(t *testing.T) {
	var sample appsv1.DaemonSet
	readSample(t, "nvidia-plugin-daemonset.yaml", &sample)
	if !StaysOff(&sample) {
		t.Error("the real DaemonSet with the guide's rule is not recognised")
	}
	terms := func(ds *appsv1.DaemonSet) []corev1.NodeSelectorTerm {
		return ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	}
	for i := range terms(&sample) {
		ds := sample.DeepCopy()
		term := &terms(ds)[i]
		term.MatchExpressions = slices.DeleteFunc(term.MatchExpressions, func(r corev1.NodeSelectorRequirement) bool { return r.Key == v1alpha1.LabelGPUStack })
		if StaysOff(ds) {
			t.Errorf("term %d without the guide's expression still counts", i)
		}
	}
}
