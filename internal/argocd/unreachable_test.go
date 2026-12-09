package argocd

import "testing"

const (
	targetState = "Failed to load target state: failed to generate manifest for source 1 of 1: "
	refsTimeout = "rpc error: code = Unknown desc = failed to list refs: dial tcp 10.0.0.1:22: connect: connection timed out"
)

func TestRepositoryUnreachable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		message string
		want    bool
	}{
		{"ssh connect timeout listing refs", targetState + refsTimeout, true},
		{"revision resolution", targetState + "rpc error: code = Internal desc = unable to resolve git revision : failed to list refs: dial tcp 10.0.0.1:22: connect: connection timed out", true},
		{"dns server failing", targetState + "rpc error: code = Unknown desc = failed to list refs: dial tcp: lookup github.com on 10.43.0.10:53: server misbehaving", true},
		{"helm dependency build timeout", targetState + "rpc error: code = Unknown desc = error building helm chart dependencies: failed to build helm dependencies: failed to build dependencies: failed running helm: `helm dependency build` failed timeout after 1m30s", true},
		{"helm repo add timeout", targetState + "rpc error: code = Unknown desc = error building helm chart dependencies: failed to add helm repository https://nvidia.github.io/k8s-device-plugin: failed to add repository: failed running helm: `helm repo add https:--nvidia.github.io-k8s-device-plugin https://nvidia.github.io/k8s-device-plugin` failed timeout after 1m30s", true},
		{"https listing refs", targetState + `rpc error: code = Unknown desc = failed to list refs: Get "https://github.com/acme/gitops.git/info/refs?service=git-upload-pack": dial tcp 140.82.112.3:443: i/o timeout`, true},
		{"git fetch over ssh", "rpc error: code = Unknown desc = failed to fetch default: `git fetch origin --tags --force --prune` failed exit status 128: ssh: connect to host github.com port 22: Connection timed out\r\nfatal: Could not read from remote repository.", true},
		{"no route", targetState + "rpc error: code = Unknown desc = failed to list refs: dial tcp 140.82.112.3:22: connect: no route to host", true},
		{"deploy key rejected", targetState + "rpc error: code = Unknown desc = failed to list refs: ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey], no supported methods remain", false},
		{"repository missing", targetState + "rpc error: code = Unknown desc = failed to list refs: repository not found", false},
		{"authentication required", targetState + "rpc error: code = Unknown desc = failed to list refs: authentication required", false},
		{"misspelt host", targetState + "rpc error: code = Unknown desc = failed to list refs: dial tcp: lookup gihtub.com: no such host", false},
		{"port closed", targetState + "rpc error: code = Unknown desc = failed to list refs: dial tcp 10.0.0.9:22: connect: connection refused", false},
		{"manifest does not build", targetState + "rpc error: code = Unknown desc = Manifest generation error (cached): `kustomize build .` failed exit status 1: Error: accumulating resources", false},
		{"chart does not render", targetState + "rpc error: code = Unknown desc = `helm template . --name-template blog` failed exit status 1: Error: template: blog/templates/web.yaml:3:5: executing", false},
		{"destination cluster unreachable", `failed to get cluster info for "https://10.0.0.5:6443": dial tcp 10.0.0.5:6443: i/o timeout`, false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := repositoryUnreachable(tt.message); got != tt.want {
				t.Errorf("repositoryUnreachable(%q) = %t, want %t", tt.message, got, tt.want)
			}
		})
	}
}
