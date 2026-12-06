package kustomize_test

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

func render(t *testing.T, dir string) []document {
	t.Helper()
	resources, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		t.Fatalf("build %s: %v", dir, err)
	}
	data, err := resources.AsYaml()
	if err != nil {
		t.Fatalf("render %s: %v", dir, err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var documents []document
	for {
		var doc map[string]any
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return documents
		}
		if err != nil {
			t.Fatalf("parse rendered %s: %v", dir, err)
		}
		documents = append(documents, document(doc))
	}
}

func renderedOfKind(documents []document, kind string) []document {
	var found []document
	for _, doc := range documents {
		if doc["kind"] == kind {
			found = append(found, doc)
		}
	}
	return found
}

func renderedPodSpec(t *testing.T, documents []document) map[string]any {
	t.Helper()
	deployments := renderedOfKind(documents, "Deployment")
	if len(deployments) != 1 {
		t.Fatalf("got %d deployments, want 1", len(deployments))
	}
	return deployments[0].lookup(t, "spec", "template", "spec").(map[string]any)
}

func envValues(t *testing.T, podSpec map[string]any) map[string]string {
	t.Helper()
	container := podSpec["containers"].([]any)[0].(map[string]any)
	values := map[string]string{}
	for _, item := range container["env"].([]any) {
		entry := item.(map[string]any)
		name := entry["name"].(string)
		if _, duplicate := values[name]; duplicate {
			t.Errorf("env %s is defined twice", name)
		}
		values[name], _ = entry["value"].(string)
	}
	return values
}

func volumeNamesAndConfigMaps(podSpec map[string]any) ([]string, map[string]string) {
	var names []string
	configMaps := map[string]string{}
	for _, item := range podSpec["volumes"].([]any) {
		volume := item.(map[string]any)
		name := volume["name"].(string)
		names = append(names, name)
		if source, ok := volume["configMap"].(map[string]any); ok {
			configMaps[name] = source["name"].(string)
		}
	}
	return names, configMaps
}

func assertRenderedPod(t *testing.T, documents []document, wantEnv map[string]string) {
	t.Helper()
	podSpec := renderedPodSpec(t, documents)
	volumeNames, configMapVolumes := volumeNamesAndConfigMaps(podSpec)

	seen := map[string]bool{}
	for _, name := range volumeNames {
		if seen[name] {
			t.Errorf("volume %s is defined twice", name)
		}
		seen[name] = true
	}

	container := podSpec["containers"].([]any)[0].(map[string]any)
	for _, mount := range container["volumeMounts"].([]any) {
		name := mount.(map[string]any)["name"].(string)
		if !seen[name] {
			t.Errorf("mount %s has no volume", name)
		}
	}

	env := envValues(t, podSpec)
	for name, want := range wantEnv {
		if got := env[name]; got != want {
			t.Errorf("env %s = %q, want %q", name, got, want)
		}
	}

	configMaps := renderedOfKind(documents, "ConfigMap")
	if len(configMaps) != 1 {
		t.Fatalf("got %d config maps, want 1", len(configMaps))
	}
	generated := configMaps[0].lookup(t, "metadata", "name").(string)
	if !regexp.MustCompile(`^doorstep-config-[a-z0-9]+$`).MatchString(generated) {
		t.Errorf("config map name %q has no content hash", generated)
	}
	if got := configMapVolumes["config"]; got != generated {
		t.Errorf("config volume references %q, want %q", got, generated)
	}
}

func assertClusterBindingsInDoorstep(t *testing.T, documents []document, want ...string) {
	t.Helper()
	assertBindingSubjectsNamespaced(t, documents, "doorstep", want...)
}

func assertBindingSubjectsNamespaced(t *testing.T, documents []document, namespace string, want ...string) {
	t.Helper()
	bindings := renderedOfKind(documents, "ClusterRoleBinding")
	var names []string
	for _, binding := range bindings {
		names = append(names, binding.lookup(t, "metadata", "name").(string))
		if got := binding.lookup(t, "subjects", 0, "namespace"); got != namespace {
			t.Errorf("%s subject namespace = %v, want %s", names[len(names)-1], got, namespace)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Errorf("bindings = %v, want %v", names, want)
	}
}

func TestRenderedExamples(t *testing.T) {
	t.Parallel()

	common := map[string]string{
		"DOORSTEP_CONFIG":            "/etc/doorstep/config/config.yaml",
		"DOORSTEP_DATABASE_URL_FILE": "/etc/doorstep/secrets/database-url",
	}
	examples := map[string]map[string]string{
		"examples/homelab": {
			"DOORSTEP_REGISTRY_CREDENTIALS_FILE": "/etc/doorstep/registry/.dockerconfigjson",
			"DOORSTEP_KUBE_POD_DIAGNOSTICS":      "true",
		},
		"examples/self-hosted": {
			"DOORSTEP_REGISTRY_CREDENTIALS_FILE": "",
			"DOORSTEP_KUBE_POD_DIAGNOSTICS":      "",
		},
		"examples/staging": {
			"DOORSTEP_REGISTRY_CREDENTIALS_FILE": "",
			"DOORSTEP_KUBE_POD_DIAGNOSTICS":      "",
		},
	}
	namespaces := map[string]string{"examples/staging": "doorstep-stage-example"}
	bindings := map[string][]string{
		"examples/homelab":     {"doorstep-applications-reader"},
		"examples/self-hosted": {"doorstep-applications-reader"},
		"examples/staging":     nil,
	}
	overlays, err := filepath.Glob("examples/*")
	if err != nil || len(overlays) == 0 {
		t.Fatalf("no example overlays found: %v", err)
	}
	if want := slices.Sorted(maps.Keys(examples)); !slices.Equal(overlays, want) {
		t.Fatalf("example overlays = %v, want %v", overlays, want)
	}
	for _, overlay := range overlays {
		t.Run(overlay, func(t *testing.T) {
			t.Parallel()
			documents := render(t, overlay)
			wantEnv := maps.Clone(common)
			maps.Copy(wantEnv, examples[overlay])
			assertRenderedPod(t, documents, wantEnv)
			assertBindingSubjectsNamespaced(t, documents, cmp.Or(namespaces[overlay], "doorstep"), bindings[overlay]...)
			assertRollingUpdateOnReadiness(t, documents)
		})
	}
}

func assertRollingUpdateOnReadiness(t *testing.T, documents []document) {
	t.Helper()
	deployments := renderedOfKind(documents, "Deployment")
	if len(deployments) != 1 {
		t.Fatalf("got %d deployments, want 1", len(deployments))
	}
	deployment := deployments[0]
	container := []any{"spec", "template", "spec", "containers", 0}
	checks := []struct {
		path []any
		want any
	}{
		{[]any{"spec", "strategy", "type"}, "RollingUpdate"},
		{[]any{"spec", "strategy", "rollingUpdate", "maxUnavailable"}, 0},
		{[]any{"spec", "strategy", "rollingUpdate", "maxSurge"}, 1},
		{append(slices.Clone(container), "readinessProbe", "httpGet", "path"), "/readyz"},
		{append(slices.Clone(container), "readinessProbe", "httpGet", "port"), "http"},
	}
	for _, c := range checks {
		if got := deployment.lookup(t, c.path...); got != c.want {
			t.Errorf("%v = %v, want %v: a self-deploy must keep the old version until the new one is ready", c.path, got, c.want)
		}
	}
}

const overlayPrefix = "render-"

func writeOverlay(t *testing.T, overlay map[string]any) string {
	t.Helper()
	data, err := yaml.Marshal(overlay)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(".", overlayPrefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestJobGateComponentRenders(t *testing.T) {
	t.Parallel()

	dir := writeOverlay(t, map[string]any{
		"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind":       "Kustomization",
		"namespace":  "doorstep",
		"resources":  []string{"../base"},
		"components": []string{"../components/job-gate"},
	})
	documents := render(t, dir)
	assertClusterBindingsInDoorstep(t, documents, "doorstep-applications-reader", "doorstep-jobs-reader")
	var roles []string
	for _, role := range renderedOfKind(documents, "ClusterRole") {
		roles = append(roles, role.lookup(t, "metadata", "name").(string))
	}
	slices.Sort(roles)
	if want := []string{"doorstep-applications-reader", "doorstep-jobs-reader"}; !slices.Equal(roles, want) {
		t.Errorf("cluster roles = %v, want %v", roles, want)
	}
}

func TestPodDiagnosticsComponentsRender(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		components   []string
		wantBindings []string
	}{
		{
			name:         "namespaced by default",
			components:   []string{"../components/pod-diagnostics"},
			wantBindings: []string{"doorstep-applications-reader"},
		},
		{
			name:         "cluster-wide opt-in",
			components:   []string{"../components/pod-diagnostics", "../components/pod-diagnostics-cluster-wide"},
			wantBindings: []string{"doorstep-applications-reader", "doorstep-pods-reader"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := writeOverlay(t, map[string]any{
				"apiVersion": "kustomize.config.k8s.io/v1beta1",
				"kind":       "Kustomization",
				"namespace":  "doorstep",
				"resources":  []string{"../base"},
				"components": tt.components,
			})
			documents := render(t, dir)
			assertClusterBindingsInDoorstep(t, documents, tt.wantBindings...)
			var roles []string
			for _, role := range renderedOfKind(documents, "ClusterRole") {
				roles = append(roles, role.lookup(t, "metadata", "name").(string))
			}
			slices.Sort(roles)
			if want := []string{"doorstep-applications-reader", "doorstep-pods-reader"}; !slices.Equal(roles, want) {
				t.Errorf("cluster roles = %v, want %v", roles, want)
			}
			if got := envValues(t, renderedPodSpec(t, documents))["DOORSTEP_KUBE_POD_DIAGNOSTICS"]; got != "true" {
				t.Errorf("DOORSTEP_KUBE_POD_DIAGNOSTICS = %q, want true", got)
			}
		})
	}
}

func TestDocumentedRoleBindingsMatchComponents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		role string
		file string
	}{
		{role: "doorstep-pods-reader", file: "components/pod-diagnostics/rbac.yaml"},
		{role: "doorstep-backup-runner", file: "components/backup-gate/rbac.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			t.Parallel()
			blocks := documentedKubernetesBlocks(t, tt.role)
			if len(blocks) != 1 {
				t.Fatalf("got %d documented blocks naming %s, want 1", len(blocks), tt.role)
			}
			var binding map[string]any
			if err := yaml.Unmarshal([]byte(blocks[0]), &binding); err != nil {
				t.Fatal(err)
			}
			doc := document(binding)
			if kind := doc.lookup(t, "kind"); kind != "RoleBinding" {
				t.Errorf("documented kind = %v, want RoleBinding", kind)
			}
			if ref := doc.lookup(t, "roleRef", "name"); ref != findDocument(t, tt.file, "ClusterRole", tt.role).lookup(t, "metadata", "name") {
				t.Errorf("documented roleRef = %v", ref)
			}
			if subject := doc.lookup(t, "subjects", 0, "name"); subject != "doorstep" {
				t.Errorf("documented subject = %v, want doorstep", subject)
			}
		})
	}
}

func TestBackupGateComponentRendersWithoutBinding(t *testing.T) {
	t.Parallel()

	dir := writeOverlay(t, map[string]any{
		"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind":       "Kustomization",
		"namespace":  "doorstep",
		"resources":  []string{"../base"},
		"components": []string{"../components/backup-gate"},
	})
	documents := render(t, dir)
	assertClusterBindingsInDoorstep(t, documents, "doorstep-applications-reader")
	if bindings := renderedOfKind(documents, "RoleBinding"); len(bindings) != 0 {
		t.Errorf("component renders %d RoleBindings; operators bind it per namespace", len(bindings))
	}
	var roles []string
	for _, role := range renderedOfKind(documents, "ClusterRole") {
		roles = append(roles, role.lookup(t, "metadata", "name").(string))
	}
	slices.Sort(roles)
	if want := []string{"doorstep-applications-reader", "doorstep-backup-runner"}; !slices.Equal(roles, want) {
		t.Errorf("cluster roles = %v, want %v", roles, want)
	}
}

func TestSelfHostedExampleBindsBackupRunner(t *testing.T) {
	t.Parallel()

	bindings := renderedOfKind(render(t, "examples/self-hosted"), "RoleBinding")
	if len(bindings) != 1 {
		t.Fatalf("got %d RoleBindings, want 1", len(bindings))
	}
	binding := bindings[0]
	checks := []struct {
		path []any
		want any
	}{
		{[]any{"metadata", "namespace"}, "doorstep"},
		{[]any{"roleRef", "kind"}, "ClusterRole"},
		{[]any{"roleRef", "name"}, "doorstep-backup-runner"},
		{[]any{"subjects", 0, "name"}, "doorstep"},
		{[]any{"subjects", 0, "namespace"}, "doorstep"},
	}
	for _, c := range checks {
		if got := binding.lookup(t, c.path...); got != c.want {
			t.Errorf("%v = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestBaseDoesNotReadPods(t *testing.T) {
	t.Parallel()

	documents := render(t, "base")
	for _, role := range renderedOfKind(documents, "ClusterRole") {
		for _, rule := range role.lookup(t, "rules").([]any) {
			if slices.Contains(namesFromStrings(rule.(map[string]any)["resources"]), "pods") {
				t.Errorf("base role %v grants pods", role.lookup(t, "metadata", "name"))
			}
		}
	}
	if _, ok := envValues(t, renderedPodSpec(t, documents))["DOORSTEP_KUBE_POD_DIAGNOSTICS"]; ok {
		t.Error("base turns pod diagnostics on")
	}
}

func documentedKubernetesBlocks(t *testing.T, marker string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	for _, block := range strings.Split(string(data), "```yaml kubernetes\n")[1:] {
		body, _, _ := strings.Cut(block, "```")
		if strings.Contains(body, marker) {
			blocks = append(blocks, body)
		}
	}
	return blocks
}

func TestDocumentedCloudNativePGPatchRenders(t *testing.T) {
	t.Parallel()

	blocks := documentedKubernetesBlocks(t, "pg-app")
	if len(blocks) != 1 {
		t.Fatalf("got %d documented blocks mentioning pg-app, want 1", len(blocks))
	}
	var documented map[string]any
	if err := yaml.Unmarshal([]byte(blocks[0]), &documented); err != nil {
		t.Fatal(err)
	}
	overlay := map[string]any{
		"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind":       "Kustomization",
		"resources":  []string{"../examples/homelab"},
		"patches":    documented["patches"],
	}
	documents := render(t, writeOverlay(t, overlay))
	assertRenderedPod(t, documents, map[string]string{
		"DOORSTEP_CONFIG":                    "/etc/doorstep/config/config.yaml",
		"DOORSTEP_DATABASE_URL_FILE":         "/etc/doorstep/database/database-url",
		"DOORSTEP_REGISTRY_CREDENTIALS_FILE": "/etc/doorstep/registry/.dockerconfigjson",
	})
	names, _ := volumeNamesAndConfigMaps(renderedPodSpec(t, documents))
	for _, want := range []string{"config", "secrets", "database", "registry-credentials"} {
		if !slices.Contains(names, want) {
			t.Errorf("volumes %v lack %s", names, want)
		}
	}
}

func TestRunAsIdentityMatchesDockerfile(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`(?m)^USER (\d+):(\d+)$`).FindStringSubmatch(string(data))
	if match == nil {
		t.Fatal("Dockerfile has no numeric USER user:group line")
	}
	securityContext := baseDeployment(t).lookup(t, "spec", "template", "spec", "securityContext").(map[string]any)
	for field, want := range map[string]string{"runAsUser": match[1], "runAsGroup": match[2], "fsGroup": match[2]} {
		if got := intString(securityContext[field]); got != want {
			t.Errorf("%s = %s, want %s from the Dockerfile", field, got, want)
		}
	}
}

func TestStagingSafetyComponent(t *testing.T) {
	t.Parallel()

	documents := render(t, "examples/staging")

	t.Run("pods do not mount a service account token", func(t *testing.T) {
		t.Parallel()
		if got := renderedPodSpec(t, documents)["automountServiceAccountToken"]; got != false {
			t.Errorf("deployment automountServiceAccountToken = %v, want false", got)
		}
		cronJobs := renderedOfKind(documents, "CronJob")
		if len(cronJobs) != 1 {
			t.Fatalf("got %d cron jobs, want 1", len(cronJobs))
		}
		if got := cronJobs[0].lookup(t, "spec", "jobTemplate", "spec", "template", "spec", "automountServiceAccountToken"); got != false {
			t.Errorf("cron job automountServiceAccountToken = %v, want false", got)
		}
		for _, account := range renderedOfKind(documents, "ServiceAccount") {
			if got := account.lookup(t, "automountServiceAccountToken"); got != false {
				t.Errorf("service account automountServiceAccountToken = %v, want false", got)
			}
		}
	})

	t.Run("no cluster-scoped resources besides the namespace", func(t *testing.T) {
		t.Parallel()
		for _, doc := range documents {
			kind := doc["kind"].(string)
			if strings.HasPrefix(kind, "Cluster") || kind == "PersistentVolume" || kind == "StorageClass" {
				t.Errorf("staging example renders cluster-scoped %s", kind)
			}
		}
		for _, kind := range []string{"Role", "RoleBinding"} {
			if got := len(renderedOfKind(documents, kind)); got != 0 {
				t.Errorf("staging example renders %d %s, want none", got, kind)
			}
		}
	})

	t.Run("cron jobs are suspended", func(t *testing.T) {
		t.Parallel()
		for _, cronJob := range renderedOfKind(documents, "CronJob") {
			if got := cronJob.lookup(t, "spec", "suspend"); got != true {
				t.Errorf("cron job suspend = %v, want true", got)
			}
		}
	})

	t.Run("services are cluster IP", func(t *testing.T) {
		t.Parallel()
		services := renderedOfKind(documents, "Service")
		if len(services) != 2 {
			t.Fatalf("got %d services, want 2", len(services))
		}
		for _, service := range services {
			if got := service.lookup(t, "spec", "type"); got != "ClusterIP" {
				t.Errorf("service %v type = %v, want ClusterIP", service.lookup(t, "metadata", "name"), got)
			}
		}
	})

	t.Run("network policies deny everything but the namespace and DNS", func(t *testing.T) {
		t.Parallel()
		policies := renderedOfKind(documents, "NetworkPolicy")
		if len(policies) != 2 {
			t.Fatalf("got %d network policies, want 2", len(policies))
		}
		deny := findRendered(t, policies, "staging-default-deny")
		if selector := deny.lookup(t, "spec", "podSelector").(map[string]any); len(selector) != 0 {
			t.Errorf("default deny selects %v, want every pod", selector)
		}
		if got := namesFromStrings(deny.lookup(t, "spec", "policyTypes")); !slices.Equal(got, []string{"Ingress", "Egress"}) {
			t.Errorf("default deny policy types = %v", got)
		}
		for _, key := range []string{"ingress", "egress"} {
			if _, ok := deny["spec"].(map[string]any)[key]; ok {
				t.Errorf("default deny allows %s", key)
			}
		}

		app := findRendered(t, policies, "staging-app-pods")
		if got := app.lookup(t, "spec", "podSelector", "matchExpressions", 0, "key"); got != "cnpg.io/cluster" {
			t.Errorf("app policy excludes label %v, want cnpg.io/cluster", got)
		}
		if got := app.lookup(t, "spec", "podSelector", "matchExpressions", 0, "operator"); got != "DoesNotExist" {
			t.Errorf("app policy operator = %v, want DoesNotExist", got)
		}
		for _, rule := range app.lookup(t, "spec", "egress").([]any) {
			for _, peer := range rule.(map[string]any)["to"].([]any) {
				if _, ok := peer.(map[string]any)["ipBlock"]; ok {
					t.Errorf("app policy egress allows an ipBlock: %v", peer)
				}
			}
		}
	})
}

func findRendered(t *testing.T, documents []document, name string) document {
	t.Helper()
	for _, doc := range documents {
		if doc.lookup(t, "metadata", "name") == name {
			return doc
		}
	}
	t.Fatalf("no rendered document named %s", name)
	return nil
}

func TestStagingAppProjectIsHardened(t *testing.T) {
	t.Parallel()

	project := findDocument(t, "examples/staging/appproject.yaml", "AppProject", "staging")
	spec := project.lookup(t, "spec").(map[string]any)

	if got := project.lookup(t, "spec", "destinations", 0, "namespace"); got != "*-stage-*" {
		t.Errorf("destination namespace = %v, want *-stage-*", got)
	}
	if got := len(spec["destinations"].([]any)); got != 1 {
		t.Errorf("got %d destinations, want 1", got)
	}
	whitelist := spec["clusterResourceWhitelist"].([]any)
	if len(whitelist) != 1 || whitelist[0].(map[string]any)["kind"] != "Namespace" {
		t.Errorf("clusterResourceWhitelist = %v, want only Namespace", whitelist)
	}
	if len(spec["sourceRepos"].([]any)) == 0 {
		t.Error("sourceRepos is empty")
	}

	var allowed []string
	for _, item := range spec["namespaceResourceWhitelist"].([]any) {
		entry := item.(map[string]any)
		allowed = append(allowed, entry["group"].(string)+"/"+entry["kind"].(string))
	}
	for _, refused := range []string{"/Secret", "rbac.authorization.k8s.io/Role", "rbac.authorization.k8s.io/RoleBinding", "external-secrets.io/ExternalSecret", "networking.k8s.io/Ingress"} {
		if slices.Contains(allowed, refused) {
			t.Errorf("namespaceResourceWhitelist allows %s", refused)
		}
	}

	var blacklisted []string
	for _, item := range spec["namespaceResourceBlacklist"].([]any) {
		entry := item.(map[string]any)
		blacklisted = append(blacklisted, entry["group"].(string)+"/"+entry["kind"].(string))
	}
	want := []string{
		"networking.k8s.io/Ingress",
		"gateway.networking.k8s.io/HTTPRoute",
		"gateway.networking.k8s.io/GRPCRoute",
		"gateway.networking.k8s.io/TLSRoute",
		"gateway.networking.k8s.io/TCPRoute",
		"traefik.io/IngressRoute",
		"cert-manager.io/Certificate",
		"externaldns.k8s.io/DNSEndpoint",
		"postgresql.cnpg.io/Backup",
		"postgresql.cnpg.io/ScheduledBackup",
	}
	slices.Sort(blacklisted)
	slices.Sort(want)
	if !slices.Equal(blacklisted, want) {
		t.Errorf("namespaceResourceBlacklist = %v, want %v", blacklisted, want)
	}
}
