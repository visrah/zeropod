package manager

import (
	"context"
	"log/slog"
	"testing"

	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodScalerDisabledByAnnotation(t *testing.T) {
	requests := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("100Mi"),
	}
	newPod := func(annotations map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", Annotations: annotations},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name:      "app",
				Resources: corev1.ResourceRequirements{Requests: requests.DeepCopy()},
			}}},
		}
	}

	for name, tc := range map[string]struct {
		annotations map[string]string
		scaledDown  bool
	}{
		"no annotation scales down":      {annotations: nil, scaledDown: true},
		"annotation false scales down":   {annotations: map[string]string{DisableInPlaceScalingAnnotation: "false"}, scaledDown: true},
		"annotation true leaves the pod": {annotations: map[string]string{DisableInPlaceScalingAnnotation: "true"}, scaledDown: false},
	} {
		t.Run(name, func(t *testing.T) {
			pod := newPod(tc.annotations)
			ps := NewPodScaler(slog.Default())
			status := &v1.ContainerStatus{Name: "app", Phase: v1.ContainerPhase_SCALED_DOWN}
			require.NoError(t, ps.Handle(context.Background(), status, pod))

			got := pod.Spec.Containers[0].Resources.Requests
			if tc.scaledDown {
				assert.True(t, got[corev1.ResourceCPU].Equal(ScaledDownCPU))
				return
			}
			assert.True(t, got[corev1.ResourceCPU].Equal(requests[corev1.ResourceCPU]), "requests must not change")
			assert.True(t, got[corev1.ResourceMemory].Equal(requests[corev1.ResourceMemory]), "requests must not change")
			_, hasAnnotation := pod.Annotations[CPUAnnotationKey]
			assert.False(t, hasAnnotation, "pod annotations must not change")
		})
	}
}
