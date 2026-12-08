package kustomize_test

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"

	"go.yaml.in/yaml/v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/kustomize/kyaml/openapi"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestMain(m *testing.M) {
	openapi.SchemaForResourceType(kyaml.TypeMeta{})
	os.Exit(m.Run())
}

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
	overlaysWithoutDoorstep := []string{"examples/self-hosted-staging"}
	bindings := map[string][]string{
		"examples/homelab":     {"doorstep-applications-reader"},
		"examples/self-hosted": {"doorstep-applications-reader", "doorstep-jobs-reader"},
		"examples/staging":     nil,
	}
	overlays, err := filepath.Glob("examples/*")
	if err != nil || len(overlays) == 0 {
		t.Fatalf("no example overlays found: %v", err)
	}
	if want := slices.Sorted(slices.Values(append(slices.Collect(maps.Keys(examples)), overlaysWithoutDoorstep...))); !slices.Equal(overlays, want) {
		t.Fatalf("example overlays = %v, want %v", overlays, want)
	}
	for _, overlay := range overlays {
		if slices.Contains(overlaysWithoutDoorstep, overlay) {
			continue
		}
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

func stagingApplication(t *testing.T, params map[string]any) document {
	t.Helper()
	set := findDocument(t, "examples/self-hosted-staging/applicationset.yaml", "ApplicationSet", "doorstep-staging-doorstep")
	raw, err := yaml.Marshal(set.lookup(t, "spec", "template"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := template.New("application").Option("missingkey=error").Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, params); err != nil {
		t.Fatalf("execute template: %v", err)
	}
	var application map[string]any
	if err := yaml.Unmarshal(out.Bytes(), &application); err != nil {
		t.Fatalf("parse rendered application: %v", err)
	}
	return document(application)
}

func TestSelfHostedStagingRendersAStagedDoorstep(t *testing.T) {
	t.Parallel()

	const namespace = "doorstep-stage-42-a1b2c3"
	params := map[string]any{
		"app":         "doorstep",
		"environment": namespace,
		"namespace":   namespace,
		"image":       map[string]any{"repository": doorstepImage, "digest": "sha256:" + strings.Repeat("2", 64)},
		"overlay":     map[string]any{"repository": "example-user/homelab", "path": "apps/doorstep-staging", "revision": strings.Repeat("0", 40)},
		"source":      map[string]any{"repository": "sharpintelligence/doorstep", "commit": strings.Repeat("8", 40), "pin_ref": true},
	}
	application := stagingApplication(t, params)

	sources := application.lookup(t, "spec", "sources").([]any)
	if len(sources) != 2 {
		t.Fatalf("got %d sources, want the base at the deployed commit and the overlay", len(sources))
	}
	base := sources[0].(map[string]any)
	if base["repoURL"] != "https://github.com/sharpintelligence/doorstep.git" || base["targetRevision"] != strings.Repeat("8", 40) || base["path"] != "deploy/kustomize/base" {
		t.Errorf("base source = %v, want deploy/kustomize/base of source.repository at source.commit", base)
	}
	if overlay := sources[1].(map[string]any); overlay["path"] != "apps/doorstep-staging" || overlay["targetRevision"] != strings.Repeat("0", 40) {
		t.Errorf("overlay source = %v, want overlay.path at overlay.revision", overlay)
	}
	baseKustomize := base["kustomize"].(map[string]any)
	if got := namesFromStrings(baseKustomize["images"]); !slices.Equal(got, []string{doorstepImage + "@sha256:" + strings.Repeat("2", 64)}) {
		t.Errorf("base images = %v, want the candidate", got)
	}
	var components []string
	for _, component := range namesFromStrings(baseKustomize["components"]) {
		components = append(components, filepath.ToSlash(filepath.Join("..", "base", component)))
	}
	if !slices.Equal(components, []string{"../components/staged-doorstep", "../components/staging-safety"}) {
		t.Fatalf("base components = %v, want staged-doorstep and staging-safety from the deployed commit", components)
	}

	documents := render(t, writeOverlay(t, map[string]any{
		"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind":       "Kustomization",
		"namespace":  namespace,
		"resources":  []string{"../base"},
		"components": components,
		"patches":    baseKustomize["patches"],
	}))
	overlayDocuments := render(t, writeOverlay(t, map[string]any{
		"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind":       "Kustomization",
		"namespace":  namespace,
		"resources":  []string{"../examples/self-hosted-staging"},
	}))
	documents = append(documents, overlayDocuments...)

	podSpec := findRendered(t, renderedOfKind(documents, "Deployment"), "doorstep").lookup(t, "spec", "template", "spec").(map[string]any)
	if got := podSpec["automountServiceAccountToken"]; got != false {
		t.Errorf("doorstep automountServiceAccountToken = %v, want false", got)
	}
	env := envValues(t, podSpec)
	if env["DOORSTEP_STAGED"] != "true" {
		t.Errorf("DOORSTEP_STAGED = %q, want true", env["DOORSTEP_STAGED"])
	}
	if _, ok := env["DOORSTEP_DATABASE_URL_FILE"]; ok {
		t.Error("staged doorstep still reads the production database URL file")
	}
	if want := "postgres://doorstep@doorstep-db:5432/doorstep?sslmode=disable"; env["DOORSTEP_DATABASE_URL"] != want {
		t.Errorf("DOORSTEP_DATABASE_URL = %q, want %q", env["DOORSTEP_DATABASE_URL"], want)
	}
	_, configMaps := volumeNamesAndConfigMaps(podSpec)
	for _, item := range podSpec["volumes"].([]any) {
		volume := item.(map[string]any)
		for _, forbidden := range []string{"secret", "projected", "csi"} {
			if _, ok := volume[forbidden]; ok {
				t.Errorf("staged doorstep mounts a %s volume: %v", forbidden, volume)
			}
		}
	}
	for name := range env {
		if strings.HasSuffix(name, "_FILE") {
			t.Errorf("staged doorstep reads %s: no credential file exists in staging", name)
		}
	}
	for _, item := range podSpec["containers"].([]any) {
		container := item.(map[string]any)
		if _, ok := container["envFrom"]; ok {
			t.Errorf("staged doorstep container %v uses envFrom", container["name"])
		}
		for _, entry := range container["env"].([]any) {
			if from, ok := entry.(map[string]any)["valueFrom"].(map[string]any); ok {
				if _, ok := from["secretKeyRef"]; ok {
					t.Errorf("staged doorstep reads a Secret through env %v", entry)
				}
			}
		}
	}
	staged := findRendered(t, overlayDocuments, configMaps["config"]).lookup(t, "data", "config.yaml").(string)
	assertStagedConfigOptsIn(t, staged)

	database := findRendered(t, renderedOfKind(overlayDocuments, "Deployment"), "doorstep-db")
	databaseWave := syncWave(database)
	if doorstepWave := syncWave(findRendered(t, renderedOfKind(documents, "Deployment"), "doorstep")); databaseWave >= doorstepWave {
		t.Errorf("database sync wave %d is not before doorstep's %d: doorstep must start after the restore", databaseWave, doorstepWave)
	}
	for _, kind := range []string{"Namespace", "ConfigMap", "NetworkPolicy"} {
		for _, doc := range renderedOfKind(documents, kind) {
			if syncWave(doc) >= databaseWave {
				t.Errorf("%s %v sync wave %d is not before the database's %d", kind, doc.lookup(t, "metadata", "name"), syncWave(doc), databaseWave)
			}
		}
	}
	for _, doc := range renderedOfKind(overlayDocuments, "Service") {
		if doc.lookup(t, "metadata", "name") == "doorstep-db" && doc.lookup(t, "spec", "ports", 0, "port") != 5432 {
			t.Errorf("database service port = %v, want 5432", doc.lookup(t, "spec", "ports", 0, "port"))
		}
	}
	databasePod := database.lookup(t, "spec", "template", "spec").(map[string]any)
	for _, item := range databasePod["volumes"].([]any) {
		volume := item.(map[string]any)
		if source, ok := volume["nfs"].(map[string]any); ok && source["readOnly"] != true {
			t.Errorf("backup volume %v is writable", volume)
		}
	}

	smoke := findRendered(t, overlayDocuments, "doorstep-staging-smoke")
	if got := smoke.lookup(t, "metadata", "annotations", "argocd.argoproj.io/hook"); got != "PostSync" {
		t.Errorf("smoke Job hook = %v, want PostSync", got)
	}
	if got := smoke.lookup(t, "metadata", "annotations", "argocd.argoproj.io/hook-delete-policy"); got != "BeforeHookCreation" {
		t.Errorf("smoke Job delete policy = %v, want BeforeHookCreation", got)
	}
	script := smoke.lookup(t, "spec", "template", "spec", "containers", 0, "command", 2).(string)
	for _, want := range []string{"/healthz", "/readyz", "Authorization: Bearer", "/api/v1/apps/doorstep/deployments"} {
		if !strings.Contains(script, want) {
			t.Errorf("smoke script does not check %s", want)
		}
	}

	var namespaces []string
	for _, doc := range documents {
		kind := doc["kind"].(string)
		if kind == "Namespace" {
			namespaces = append(namespaces, doc.lookup(t, "metadata", "name").(string))
			continue
		}
		if strings.HasPrefix(kind, "Cluster") || kind == "PersistentVolume" || kind == "StorageClass" || kind == "Role" || kind == "RoleBinding" {
			t.Errorf("staged doorstep renders %s %v", kind, doc.lookup(t, "metadata", "name"))
		}
		if pod, ok := podTemplateSpec(doc); ok && pod["automountServiceAccountToken"] != false {
			t.Errorf("%s %v mounts a service account token", kind, doc.lookup(t, "metadata", "name"))
		}
	}
	if len(namespaces) != 1 || namespaces[0] != namespace {
		t.Errorf("namespaces = %v, want exactly %s, renamed by the ApplicationSet", namespaces, namespace)
	}
	findRendered(t, documents, "staging-default-deny")
	findRendered(t, documents, "staging-app-pods")
}

func syncWave(doc document) int {
	metadata, _ := doc["metadata"].(map[string]any)
	annotations, _ := metadata["annotations"].(map[string]any)
	wave, _ := annotations["argocd.argoproj.io/sync-wave"].(string)
	n, err := strconv.Atoi(cmp.Or(wave, "0"))
	if err != nil {
		return 0
	}
	return n
}

func podTemplateSpec(doc document) (map[string]any, bool) {
	spec, _ := doc["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	pod, ok := template["spec"].(map[string]any)
	return pod, ok
}

func assertStagedConfigOptsIn(t *testing.T, staged string) {
	t.Helper()
	var stagedConfig, production map[string]any
	if err := yaml.Unmarshal([]byte(staged), &stagedConfig); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("examples/self-hosted/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &production); err != nil {
		t.Fatal(err)
	}
	app := stagedConfig["apps"].([]any)[0].(map[string]any)
	staging := app["staging"].(map[string]any)
	if staging["enabled"] != true || staging["path"] == nil {
		t.Errorf("staged config staging = %v, want enabled with a path", staging)
	}
	gates := app["gates"].(map[string]any)
	var smoke any
	for _, item := range gates["staging"].([]any) {
		if gate := item.(map[string]any); gate["type"] == "job" {
			smoke = gate["job"].(map[string]any)["name"]
		}
	}
	if smoke != "doorstep-staging-smoke" {
		t.Errorf("staging job gate reads %v, want doorstep-staging-smoke", smoke)
	}
	delete(app, "staging")
	delete(gates, "staging")
	if !reflect.DeepEqual(stagedConfig, production) {
		t.Error("staged config.yaml is not examples/self-hosted/config.yaml plus staging and gates.staging: stage the production configuration")
	}
}

func TestSelfHostedStagingRestoreMarkerAgrees(t *testing.T) {
	t.Parallel()

	const marker = "/var/lib/postgresql/.doorstep-restored"
	script, err := os.ReadFile("examples/self-hosted-staging/restore.sh")
	if err != nil {
		t.Fatal(err)
	}
	database := findDocument(t, "examples/self-hosted-staging/database.yaml", "Deployment", "doorstep-db")
	container := database.lookup(t, "spec", "template", "spec", "containers", 0)
	places := map[string]string{
		"restore.sh":        string(script),
		"container command": strings.Join(namesFromStrings(container.(map[string]any)["command"]), " "),
		"readiness probe":   strings.Join(namesFromStrings(database.lookup(t, "spec", "template", "spec", "containers", 0, "readinessProbe", "exec", "command")), " "),
	}
	pattern := regexp.MustCompile(`/var/lib/postgresql/\S*restored`)
	for place, text := range places {
		found := pattern.FindAllString(text, -1)
		if len(found) == 0 {
			t.Errorf("%s names no restore marker", place)
		}
		for _, path := range found {
			if path != marker {
				t.Errorf("%s uses marker %s, want %s", place, path, marker)
			}
		}
	}
}
