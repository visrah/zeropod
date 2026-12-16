package manager

import (
	"context"
	"log/slog"
	"path"

	v1 "github.com/laravel/zeropod/api/shim/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	StatusLabelKeyPrefix = "status.zeropod.ctrox.dev"
)

type PodLabeller struct {
	log *slog.Logger
}

// DisableStatusLabelsAnnotation can be set to "true" on a pod to skip the
// status labels for it even if the manager runs with -status-labels.
const DisableStatusLabelsAnnotation = "zeropod.ctrox.dev/disable-status-labels"

func NewPodLabeller(log *slog.Logger) *PodLabeller {
	log = log.With("component", "podlabeller")
	log.Info("init")
	return &PodLabeller{log: log}
}

func (pl *PodLabeller) Handle(ctx context.Context, status *v1.ContainerStatus, pod *corev1.Pod) error {
	clog := pl.log.With("container", status.Name, "pod", status.PodName,
		"namespace", status.PodNamespace, "phase", status.Phase.String(),
		"duration", status.EventDuration.AsDuration().String())
	if pod.Annotations[DisableStatusLabelsAnnotation] == "true" {
		// Controllers that reconcile on every pod update, like the
		// CloudNativePG operator, would wake the container on each label
		// change. The status is still available as event.
		return nil
	}
	switch status.Phase {
	case v1.ContainerPhase_RUNNING, v1.ContainerPhase_SCALED_DOWN:
		clog.Info("status event")
		pl.setLabel(pod, status)
	}
	return nil
}

func (pl *PodLabeller) setLabel(pod *corev1.Pod, status *v1.ContainerStatus) {
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[path.Join(StatusLabelKeyPrefix, status.Name)] = status.Phase.String()
}
