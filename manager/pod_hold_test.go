package manager

import (
	"context"
	"log/slog"
	"os"
	"testing"

	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/runtime/v1"
	shimv1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSyncHold(t *testing.T) {
	nodev1.SetImageBasePath(t.TempDir())
	t.Cleanup(func() { nodev1.SetImageBasePath("/var/lib/zeropod/") })
	t.Setenv(nodev1.NodeNameEnvKey, "node1")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	pod := newMigratePod("node1", v1.RuntimeClassName, shimv1.ContainerPhase_RUNNING)
	pod.UID, pod.Name = "uid-1", "held"
	pod.Annotations = map[string]string{shimv1.HoldAnnotationKey: "true"}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	r, err := newPodReconciler(kube, slog.Default())
	require.NoError(t, err)
	name := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
	ctx := context.Background()

	require.NoError(t, r.syncHold(ctx, name))
	_, err = os.Stat(nodev1.HoldPath("uid-1"))
	assert.NoError(t, err, "annotated pod is held")

	require.NoError(t, kube.Get(ctx, name, pod))
	delete(pod.Annotations, shimv1.HoldAnnotationKey)
	require.NoError(t, kube.Update(ctx, pod))
	require.NoError(t, r.syncHold(ctx, name))
	_, err = os.Stat(nodev1.HoldPath("uid-1"))
	assert.ErrorIs(t, err, os.ErrNotExist, "hold removed with the annotation")
}
