package core

import "testing"

func TestPodStatusRuns(t *testing.T) {
	t.Parallel()

	const digest = Digest("sha256:2222222222222222222222222222222222222222222222222222222222222222")
	tests := []struct {
		name   string
		images []string
		digest Digest
		want   bool
	}{
		{name: "pinned by digest", images: []string{"ghcr.io/example-user/blog@" + string(digest)}, digest: digest, want: true},
		{name: "tag and digest", images: []string{"ghcr.io/example-user/blog:v1@" + string(digest)}, digest: digest, want: true},
		{name: "runtime image id", images: []string{"busybox:1", "docker-pullable://ghcr.io/example-user/blog@" + string(digest)}, digest: digest, want: true},
		{name: "other digest", images: []string{"ghcr.io/example-user/blog@sha256:1111111111111111111111111111111111111111111111111111111111111111"}, digest: digest},
		{name: "tag only", images: []string{"ghcr.io/example-user/blog:2222"}, digest: digest},
		{name: "no images", digest: digest},
		{name: "no digest", images: []string{"ghcr.io/example-user/blog@"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := (PodStatus{Images: tt.images}).Runs(tt.digest); got != tt.want {
				t.Errorf("Runs(%s) = %v, want %v", tt.digest, got, tt.want)
			}
		})
	}
}

func TestPodStatusHealthy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pod  PodStatus
		want bool
	}{
		{name: "ready", pod: PodStatus{Ready: true}, want: true},
		{name: "not ready", pod: PodStatus{}},
		{name: "ready but terminating", pod: PodStatus{Ready: true, Terminating: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.pod.Healthy(); got != tt.want {
				t.Errorf("Healthy() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPodStatusCrashing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		pod       PodStatus
		container ContainerStatus
		want      bool
	}{
		{name: "crash loop", container: ContainerStatus{Waiting: "CrashLoopBackOff", Terminated: "Error", ExitCode: 1, Restarts: 3}, want: true},
		{name: "restarting after an OOM kill", container: ContainerStatus{Terminated: "OOMKilled", ExitCode: 137, Restarts: 2}, want: true},
		{name: "OOM killed before any restart", container: ContainerStatus{Terminated: "OOMKilled", ExitCode: 137}},
		{name: "running again after an OOM kill", pod: PodStatus{Ready: true}, container: ContainerStatus{Ready: true, Terminated: "OOMKilled", Restarts: 1}},
		{name: "image pull back-off", container: ContainerStatus{Waiting: "ImagePullBackOff"}},
		{name: "creating", container: ContainerStatus{Waiting: "ContainerCreating"}},
		{name: "terminating", pod: PodStatus{Terminating: true}, container: ContainerStatus{Waiting: "CrashLoopBackOff", Restarts: 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pod := tt.pod
			pod.Containers = []ContainerStatus{tt.container}
			if got := pod.Crashing(); got != tt.want {
				t.Errorf("Crashing() = %v, want %v", got, tt.want)
			}
		})
	}
}
