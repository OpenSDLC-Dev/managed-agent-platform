package k8s

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

var errPackagePull = errors.New("k8s: package image unavailable")

// Only the sandbox container's first pull can trigger fallback. A failed
// init container, gate, restart or unknown admission outcome cannot.
func failedPackagePull(pod *corev1.Pod, image string) bool {
	if image == "" || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodPending {
		return false
	}
	if sb := sandboxContainer(pod); sb == nil || sb.Image != image {
		return false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != containerName {
			continue
		}
		wait := cs.State.Waiting
		return wait != nil && (wait.Reason == "ErrImagePull" || wait.Reason == "ImagePullBackOff") &&
			!cs.Ready && cs.ContainerID == "" && cs.RestartCount == 0 && cs.LastTerminationState.Terminated == nil &&
			(cs.Started == nil || !*cs.Started)
	}
	return false
}

// The UID pins the attempt. The version also protects a pod whose pull
// recovered before deletion. Never retry creation after an uncertain cleanup.
func (p *Provider) retirePackageAttempt(ctx context.Context, pod *corev1.Pod, spec sandbox.Spec, token string) error {
	if pod.UID == "" || pod.ResourceVersion == "" || hasGateSidecar(pod) != (spec.Gate != nil) {
		return fmt.Errorf("k8s: cannot confirm package pod identity: %w", sandbox.ErrSpecMismatch)
	}
	if err := ours(pod, spec.SessionID); err != nil {
		return err
	}
	if err := checkGuard(pod); err != nil {
		return err
	}
	if spec.Gate != nil {
		if err := spec.Gate.TokenMinter.RevokeIfCurrent(ctx, spec.SessionID, token); err != nil {
			return fmt.Errorf("k8s: retire package pod gate: %w", err)
		}
	}
	if err := p.deletePodVersion(ctx, pod.Name, pod.UID, &pod.ResourceVersion); err != nil {
		return err
	}
	_, err := p.client.cs.CoreV1().Pods(p.client.namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("k8s: package pod replaced during fallback: %w", sandbox.ErrSpecMismatch)
}
