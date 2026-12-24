package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An in-place resize has to survive the next restores, whether it happened
// while the container was scaled down or running.
func TestResize(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping e2e test")
	}
	e2e := setupOnce(t)
	ctx := context.Background()

	for name, boost := range map[string]string{"without cpu boost": "false", "with cpu boost": "true"} {
		t.Run(name, func(t *testing.T) {
			pod := testPod(
				annotations(map[string]string{"zeropod.ctrox.dev/restore-cpu-boost": boost}),
				scaleDownAfter(5*time.Second),
			)
			pod.Spec.Containers[0].Resources = limitResources("500m", "128Mi")
			cleanup := createPodAndWait(t, ctx, e2e.client, pod)
			defer cleanup()

			// lives in memory only, a restart would lose it
			_, _, err := podExec(e2e.cfg, pod, "echo kept > /dev/shm/marker")
			require.NoError(t, err)

			check := func(cpu, memory string) {
				t.Helper()
				assert.EventuallyWithT(t, func(c *assert.CollectT) {
					out, _, err := podExec(e2e.cfg, pod, "cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/memory.max /dev/shm/marker")
					if assert.NoError(c, err) {
						assert.Equal(c, []string{cpu, "100000", memory, "kept"}, strings.Fields(out))
					}
				}, 30*time.Second, 2*time.Second)
				require.NoError(t, e2e.client.Get(ctx, objectName(pod), pod))
				assert.Zero(t, pod.Status.ContainerStatuses[0].RestartCount)
			}
			resize := func(cpu, memory string) {
				t.Helper()
				requestResize(t, ctx, e2e.client, pod, limitResources(cpu, memory))
				require.Eventually(t, func() bool {
					if err := e2e.client.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
						return false
					}
					applied := pod.Status.ContainerStatuses[0].Resources
					return applied != nil && applied.Limits.Cpu().Cmp(resource.MustParse(cpu)) == 0 &&
						applied.Limits.Memory().Cmp(resource.MustParse(memory)) == 0
				}, time.Minute, time.Second, "waiting for the resize")
			}

			waitUntilScaledDown(t, ctx, e2e.client, pod)
			resize("200m", "192Mi")
			check("20000", "201326592")
			waitUntilScaledDown(t, ctx, e2e.client, pod)
			check("20000", "201326592")

			resize("300m", "256Mi")
			check("30000", "268435456")
			waitUntilScaledDown(t, ctx, e2e.client, pod)
			check("30000", "268435456")
		})
	}
}

// Both containers share the pod cgroup, which a CPU boost lifts while one of
// them is restored. A resize of one must not be undone by the other's boost.
func TestResizeMultipleContainers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping e2e test")
	}
	e2e := setupOnce(t)
	ctx := context.Background()

	pod := testPod(
		annotations(map[string]string{"zeropod.ctrox.dev/restore-cpu-boost": "true"}),
		scaleDownAfter(5*time.Second),
		agnContainer("one", 8080),
		agnContainer("two", 8081),
	)
	for i := range pod.Spec.Containers {
		pod.Spec.Containers[i].Resources = limitResources("500m", "128Mi")
	}
	cleanup := createPodAndWait(t, ctx, e2e.client, pod)
	defer cleanup()

	check := func(container, cpu, memory string) {
		t.Helper()
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			out, _, err := containerExec(e2e.cfg, pod, container, "cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/memory.max")
			if assert.NoError(c, err) {
				assert.Equal(c, []string{cpu, "100000", memory}, strings.Fields(out))
			}
		}, 30*time.Second, 2*time.Second)
		require.NoError(t, e2e.client.Get(ctx, objectName(pod), pod))
		for _, s := range pod.Status.ContainerStatuses {
			assert.Zero(t, s.RestartCount, s.Name)
		}
	}

	waitUntilScaledDown(t, ctx, e2e.client, pod)
	requestResize(t, ctx, e2e.client, pod, limitResources("200m", "192Mi"))

	check("one", "20000", "201326592")
	check("two", "50000", "134217728")
	waitUntilScaledDown(t, ctx, e2e.client, pod)
	check("two", "50000", "134217728")
	check("one", "20000", "201326592")
}

// requestResize resizes the first container. The pod's status labels change
// all the time, so a conflict is retried.
func requestResize(t *testing.T, ctx context.Context, c client.Client, pod *corev1.Pod, r corev1.ResourceRequirements) {
	t.Helper()
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, objectName(pod), pod); err != nil {
			return err
		}
		pod.Spec.Containers[0].Resources = r
		return c.SubResource("resize").Update(ctx, pod)
	}))
}

func limitResources(cpu, memory string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(memory),
		},
	}
}
