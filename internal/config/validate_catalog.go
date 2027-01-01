package config

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

func NotificationEvents() []string {
	return []string{
		"deploy.queued",
		"deploy.started",
		"deploy.retrying",
		"deploy.succeeded",
		"deploy.failed",
		"deploy.rolled_back",
		"deploy.cancelled",
		"deploy.superseded",
		"deploy.skipped",
		"lock.changed",
		"lock.reminder",
		"merge.misplaced",
	}
}

func DefaultNotificationEvents() []string {
	return []string{
		"deploy.started",
		"deploy.retrying",
		"deploy.succeeded",
		"deploy.failed",
		"deploy.rolled_back",
		"lock.changed",
		"lock.reminder",
		"merge.misplaced",
	}
}

type reporter struct {
	prefix string
	errs   *[]error
}

func newReporter(errs *[]error, list string, index int, name string) reporter {
	prefix := fmt.Sprintf("%s[%d]", list, index)
	if name != "" {
		prefix += " (" + name + ")"
	}
	return reporter{prefix: prefix, errs: errs}
}

func (r reporter) check(field string, err error) {
	if err != nil {
		*r.errs = append(*r.errs, fmt.Errorf("%s: %s: %w", r.prefix, field, err))
	}
}

func (r reporter) addf(field, format string, args ...any) {
	r.check(field, fmt.Errorf(format, args...))
}

func (c Catalog) Validate() error {
	var errs []error

	notifications := make(map[string]bool, len(c.Notifications))
	firstNotification := make(map[string]int, len(c.Notifications))
	for i, n := range c.Notifications {
		r := newReporter(&errs, "notifications", i, n.Name)
		if first, dup := firstNotification[n.Name]; dup && n.Name != "" {
			r.addf("name", "duplicate of notifications[%d]", first)
		} else {
			firstNotification[n.Name] = i
		}
		notifications[n.Name] = true
		validateNotification(r, n)
	}

	servers := make([]string, 0, len(c.Prometheus))
	firstServer := make(map[string]int, len(c.Prometheus))
	for i, s := range c.Prometheus {
		r := newReporter(&errs, prometheusServerList, i, s.Name)
		if first, dup := firstServer[s.Name]; dup && s.Name != "" {
			r.addf("name", "duplicate of %s[%d]", prometheusServerList, first)
		} else {
			firstServer[s.Name] = i
			servers = append(servers, s.Name)
		}
		validatePrometheusServer(r, s)
	}

	kustomizePins := make(map[string]int, len(c.Apps))
	for i, a := range c.Apps {
		if dir, ok := a.kustomizationDir(); ok && a.firstPin().Strategy() == PinKustomize {
			if _, seen := kustomizePins[dir]; !seen {
				kustomizePins[dir] = i
			}
		}
	}

	firstApp := make(map[string]int, len(c.Apps))
	pinOwners := make(map[string]int, len(c.Apps))
	sourceRefOwners := make(map[string]int, len(c.Apps))
	for i, a := range c.Apps {
		r := newReporter(&errs, "apps", i, a.Name)
		if first, dup := firstApp[a.Name]; dup && a.Name != "" {
			r.addf("name", "duplicate of apps[%d]", first)
		} else {
			firstApp[a.Name] = i
		}
		validateApp(r, a, notifications, servers)
		for k, img := range a.ImageList() {
			target, ok := img.Pin.target(a.GitOps)
			if !ok {
				continue
			}
			field := "pin"
			if len(a.Images) > 0 {
				field = fmt.Sprintf("images[%d].pin", k)
			}
			if first, dup := pinOwners[target]; dup {
				other := c.Apps[first]
				r.addf(field, "writes the same image pin as apps[%d] (%s) in %s on branch %s", first, other.Name, a.GitOps.Repo, a.GitOps.Branch)
			} else {
				pinOwners[target] = i
			}
		}
		if dir, ok := a.kustomizationDir(); ok && a.GitOps.PinSourceRef && a.firstPin().Strategy() == PinKustomize {
			if first, dup := sourceRefOwners[dir]; dup {
				r.addf("gitops.pin_source_ref", "apps[%d] (%s) already pins the source ref in this kustomization", first, c.Apps[first].Name)
			} else {
				sourceRefOwners[dir] = i
			}
		}
		if file, ok := a.pinFile(); ok {
			for j, other := range c.Apps {
				if other.Promoted() && strings.EqualFold(string(other.Source.Repo), string(a.GitOps.Repo)) &&
					other.Source.Branch == a.GitOps.Branch && other.PathCovered(file) {
					r.addf("pin", "writes %s, inside the promote.paths of apps[%d] (%s)", file, j, other.Name)
				}
			}
		}
		if a.Promoted() {
			for k, img := range a.Promote.Images {
				for _, pin := range img.PinList() {
					file, ok := pin.File()
					if !ok {
						continue
					}
					target := strings.Join([]string{strings.ToLower(string(a.Source.Repo)), a.Source.Branch, file, pinKey(pin.Pin())}, "\x00")
					first, dup := pinOwners[target]
					switch {
					case !dup:
						pinOwners[target] = i
					case first == i, sharesImage(c.Apps[first], img):
					default:
						r.addf(fmt.Sprintf("promote.images[%d]", k), "writes the same image pin as apps[%d] (%s) in %s on branch %s; apps may share a pin only by declaring the same image", first, c.Apps[first].Name, a.Source.Repo, a.Source.Branch)
					}
				}
			}
		}
		if dir, ok := a.kustomizationDir(); ok && a.firstPin().Strategy() == PinYAML {
			if owner, found := kustomizePins[dir]; found {
				r.addf("pin.yaml.file", "writes the kustomization that apps[%d] (%s) pins with kustomize; use pin.kustomize instead", owner, c.Apps[owner].Name)
			}
		}
	}

	validateStagingBranches(&errs, c.Apps)
	validatePromotedApplications(&errs, c.Apps)
	validatePromoteOrder(&errs, c.Apps)
	validateDelegatedMerge(&errs, c, notifications)
	errs = append(errs, c.Auth.validate()...)
	return errors.Join(errs...)
}

func validatePromotedApplications(errs *[]error, apps []App) {
	for i, a := range apps {
		for j, other := range apps {
			if i == j || (!a.Promoted() && !other.Promoted()) || a.CheckSynced() || other.CheckSynced() {
				continue
			}
			if a.ArgoCD.Namespace == other.ArgoCD.Namespace && a.ArgoCD.Application == other.ArgoCD.Application {
				newReporter(errs, "apps", i, a.Name).addf("argocd.application", "%s/%s is also the Application of apps[%d] (%s); a promoted app must have an Application of its own", a.ArgoCD.Namespace, a.ArgoCD.Application, j, other.Name)
				break
			}
		}
	}
}

func validateStagingBranches(errs *[]error, apps []App) {
	for i, a := range apps {
		if !a.Staging.Enabled {
			continue
		}
		for j, other := range apps {
			if i == j || !strings.EqualFold(string(a.GitOpsRepo()), string(other.GitOpsRepo())) {
				continue
			}
			field, branch := "gitops.branch", other.GitOps.Branch
			if other.Promoted() {
				field, branch = "source.branch", other.Source.Branch
			}
			if a.Staging.Branch == branch {
				newReporter(errs, "apps", i, a.Name).addf("staging.branch", "%s is the %s of apps[%d] (%s) in %s", a.Staging.Branch, field, j, other.Name, a.GitOpsRepo())
			}
		}
	}
}

type field struct {
	name  string
	value string
}

func validateNotification(r reporter, n Notification) {
	r.check("name", validateName(n.Name))
	switch n.Type {
	case NotifySlack:
		exactlyOne(r, []field{{"webhook_url_env", n.WebhookURLEnv}, {"webhook_url_file", n.WebhookURLFile}})
		forbidFields(r, n.Type, []field{
			{"url", n.URL},
			{"url_env", n.URLEnv},
			{"url_file", n.URLFile},
			{"secret_env", n.SecretEnv},
			{"secret_file", n.SecretFile},
		})
		if len(n.Headers) > 0 {
			r.addf("headers", "not allowed for type %s", n.Type)
		}
		if n.AllowHTTPAuth {
			r.addf("allow_http_auth", "not allowed for type %s", n.Type)
		}
	case NotifyWebhook:
		exactlyOne(r, []field{{"url", n.URL}, {"url_env", n.URLEnv}, {"url_file", n.URLFile}})
		if n.SecretEnv != "" && n.SecretFile != "" {
			r.addf("secret_env, secret_file", "set at most one")
		}
		forbidFields(r, n.Type, []field{{"webhook_url_env", n.WebhookURLEnv}, {"webhook_url_file", n.WebhookURLFile}})
		if n.URL != "" {
			r.check("url", validateURL(n.URL, "url_env or url_file"))
		}
		validateHeaders(r, n)
	case "":
		r.addf("type", "is required (want slack or webhook)")
	default:
		r.addf("type", "unknown type %q (want slack or webhook)", n.Type)
	}
	validateEvents(r, n.Events)
	for _, f := range []field{{"webhook_url_env", n.WebhookURLEnv}, {"url_env", n.URLEnv}, {"secret_env", n.SecretEnv}} {
		if f.value != "" {
			r.check(f.name, validateEnvName(f.value))
		}
	}
	for _, f := range []field{{"webhook_url_file", n.WebhookURLFile}, {"url_file", n.URLFile}, {"secret_file", n.SecretFile}} {
		if f.value != "" {
			r.check(f.name, validateSecretFile(f.value))
		}
	}
}

func validateEvents(r reporter, events []string) {
	if events == nil {
		return
	}
	if len(events) == 0 {
		r.addf("events", "must not be empty; leave it out for the default events")
		return
	}
	known := NotificationEvents()
	seen := make(map[string]bool, len(events))
	for i, event := range events {
		field := fmt.Sprintf("events[%d]", i)
		switch {
		case !slices.Contains(known, event):
			r.addf(field, "unknown event %q (want one of %s)", event, strings.Join(known, ", "))
		case seen[event]:
			r.addf(field, "duplicate event %q", event)
		}
		seen[event] = true
	}
}

func exactlyOne(r reporter, fields []field) {
	names := make([]string, 0, len(fields))
	set := 0
	for _, f := range fields {
		names = append(names, f.name)
		if f.value != "" {
			set++
		}
	}
	if set != 1 {
		r.addf(strings.Join(names, ", "), "set exactly one")
	}
}

func forbidFields(r reporter, t NotificationType, fields []field) {
	for _, f := range fields {
		if f.value != "" {
			r.addf(f.name, "not allowed for type %s", t)
		}
	}
}

func validateApp(r reporter, a App, notifications map[string]bool, servers []string) {
	r.check("name", validateName(a.Name))

	r.check("source.repo", validateRepo(a.Source.Repo))
	r.check("source.branch", validateBranch(a.Source.Branch))
	validateRequiredChecks(r, "source.required_checks", a.Source.RequiredChecks)
	validatePatterns(r, "source.ignore_paths", a.Source.IgnorePaths, MaxIgnorePaths)

	if a.Promoted() {
		validatePromote(r, a)
	} else {
		if len(a.Images) > 0 {
			validateImages(r, a)
		} else {
			r.check("image.repository", validateImageRepository(a.Image.Repository))
			validatePin(r, a.Pin)
		}

		r.check("gitops.repo", validateRepo(a.GitOps.Repo))
		r.check("gitops.branch", validateBranch(a.GitOps.Branch))
		r.check("gitops.path", validateRelativePath(a.GitOps.Path))

		if a.GitOps.PinSourceRef && a.firstPin().Strategy() == PinYAML {
			r.addf("gitops.pin_source_ref", "needs a kustomize pin; a yaml pin cannot rewrite remote resources")
		}

		switch a.Deploy.Mode {
		case DeployCommit, DeployPullRequest:
		default:
			r.addf("deploy.mode", "unknown mode %q (want commit or pull_request)", a.Deploy.Mode)
		}
	}
	if n := a.Deploy.BatchLimit(); n < 1 || n > MaxMaxBatch {
		r.addf("deploy.max_batch", "%d is out of range (want 1 to %d)", n, MaxMaxBatch)
	}

	if a.CheckSynced() {
		validateCheckSync(r, a)
	} else {
		r.check("argocd.application", validateDNSSubdomain(a.ArgoCD.Application))
		if a.ArgoCD.Namespace == "" {
			r.addf("argocd.namespace", "is required")
		} else if !isDNSLabel(a.ArgoCD.Namespace) {
			r.addf("argocd.namespace", "%q must be a DNS label", a.ArgoCD.Namespace)
		}
		if a.ArgoCD.SyncTimeout != nil && *a.ArgoCD.SyncTimeout <= 0 {
			r.addf("argocd.sync_timeout", "must be positive")
		}
	}

	validateGates(r, a.Gates, servers)
	validateStaging(r, a)
	validateMigrations(r, a.Migrations)
	validateRetry(r, a.RetryPolicy())

	validateNotify(r, a.Notify, notifications)
}

func validateRequiredChecks(r reporter, name string, required []string) {
	checks := make(map[string]bool, len(required))
	for i, check := range required {
		field := fmt.Sprintf("%s[%d]", name, i)
		switch {
		case strings.TrimSpace(check) == "":
			r.addf(field, "must not be empty")
		case checks[check]:
			r.addf(field, "duplicate check %q", check)
		case core.IsDoorstepStatusContext(check):
			r.addf(field, "%q uses the %s prefix that doorstep reserves for its own commit statuses", check, core.StatusContextPrefix)
		}
		checks[check] = true
	}
}

func validateNotify(r reporter, names []string, notifications map[string]bool) {
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		field := fmt.Sprintf("notify[%d]", i)
		switch {
		case !notifications[name]:
			r.addf(field, "unknown notification %q", name)
		case seen[name]:
			r.addf(field, "duplicate notification %q", name)
		}
		seen[name] = true
	}
}

func validateImages(r reporter, a App) {
	if a.Image.Repository != "" {
		r.addf("image", "set either image or images, not both")
	}
	if a.Pin.Kustomize != nil || a.Pin.YAML != nil {
		r.addf("pin", "not allowed with images; give each image its own pin")
	}
	if n := len(a.Images); n < core.MinImages || n > core.MaxImages {
		r.addf("images", "has %d images (want %d to %d; use image for one)", n, core.MinImages, core.MaxImages)
	}
	seen := make(map[string]int, len(a.Images))
	for i, img := range a.Images {
		ir := reporter{prefix: fmt.Sprintf("%s: images[%d]", r.prefix, i), errs: r.errs}
		ir.check("repository", validateImageRepository(img.Repository))
		if first, dup := seen[img.Repository]; dup {
			ir.addf("repository", "duplicate of images[%d]", first)
		} else {
			seen[img.Repository] = i
		}
		validateImagePaths(ir, img.Paths)
		validatePin(ir, img.Pin)
		if first := a.Images[0].Pin; img.Pin.Strategy() != first.Strategy() || img.Pin.YAML != nil && first.YAML != nil && img.Pin.YAML.File != first.YAML.File {
			ir.addf("pin", "is not in the file images[0] is pinned in; all images of an app are pinned in one file, so that one commit changes them together")
		}
		validateResolveTimeout(ir, img.ResolveTimeout)
	}
}

func validateImagePaths(r reporter, paths []string) {
	if len(paths) > MaxPromotePaths {
		r.addf("paths", "has %d paths, more than the limit of %d", len(paths), MaxPromotePaths)
	}
	seen := make(map[string]int, len(paths))
	for i, p := range paths {
		field := fmt.Sprintf("paths[%d]", i)
		first, dup := seen[p]
		switch {
		case p == "":
			r.addf(field, "must name a directory or file below the repository root; leave paths out to always take the new image")
		case strings.ContainsAny(p, "*?[\\"):
			r.addf(field, "%q must name a directory or file, not a pattern", p)
		case strings.ContainsFunc(p, unicode.IsControl):
			r.addf(field, "must not contain control characters")
		case dup:
			r.addf(field, "duplicate of paths[%d]", first)
		default:
			r.check(field, validateRelativePath(p))
		}
		if !dup {
			seen[p] = i
		}
	}
}

func validateResolveTimeout(r reporter, t *Duration) {
	if t != nil && (*t <= 0 || t.Std() > MaxImageResolveTimeout) {
		r.addf("resolve_timeout", "must be positive and at most %s", MaxImageResolveTimeout)
	}
}

func validatePromote(r reporter, a App) {
	for _, f := range []field{
		{"image.repository", a.Image.Repository},
		{"gitops.repo", string(a.GitOps.Repo)},
		{"gitops.branch", a.GitOps.Branch},
		{"gitops.path", a.GitOps.Path},
		{"deploy.mode", string(a.Deploy.Mode)},
	} {
		if f.value != "" {
			r.addf(f.name, "not allowed with promote; a promoted app deploys from source.repo")
		}
	}
	if len(a.Images) > 0 {
		r.addf("images", "not allowed with promote; list the images the repository builds under promote.images")
	}
	if a.GitOps.PinSourceRef {
		r.addf("gitops.pin_source_ref", "not allowed with promote; a promoted app deploys from source.repo")
	}
	if a.Pin.Kustomize != nil || a.Pin.YAML != nil {
		r.addf("pin", "not allowed with promote; doorstep promotes the paths instead of pinning a digest")
	}
	paths := a.Promote.Paths
	switch {
	case len(paths) == 0:
		r.addf("promote.paths", "is required")
	case len(paths) > MaxPromotePaths:
		r.addf("promote.paths", "has %d paths, more than the limit of %d", len(paths), MaxPromotePaths)
	}
	validatePromoteAfter(r, a)
	validatePromoteImages(r, a)
	seen := make(map[string]int, len(paths))
	for i, p := range paths {
		field := fmt.Sprintf("promote.paths[%d]", i)
		if err := validatePromotePath(p); err != nil {
			r.check(field, err)
			continue
		}
		if first, dup := seen[p]; dup {
			r.addf(field, "duplicate of promote.paths[%d]", first)
			continue
		}
		seen[p] = i
	}
}

func validatePromoteImages(r reporter, a App) {
	images := a.Promote.Images
	if len(images) > MaxPromoteImages {
		r.addf("promote.images", "has %d images, more than the limit of %d", len(images), MaxPromoteImages)
	}
	pins := make(map[string]int, len(images))
	var files []string
	for _, img := range images {
		for _, pin := range img.PinList() {
			if file, ok := pin.File(); ok {
				files = append(files, file)
			}
		}
	}
	for i, img := range images {
		field := fmt.Sprintf("promote.images[%d]", i)
		ir := reporter{prefix: r.prefix + ": " + field, errs: r.errs}
		ir.check("repository", validateImageRepository(img.Repository))
		switch {
		case len(img.Paths) == 0:
			ir.addf("paths", "is required: the files the image is built from")
		case len(img.Paths) > MaxPromotePaths:
			ir.addf("paths", "has %d paths, more than the limit of %d", len(img.Paths), MaxPromotePaths)
		}
		for k, p := range img.Paths {
			pf := fmt.Sprintf("paths[%d]", k)
			if err := validatePromotePath(p); err != nil {
				ir.check(pf, err)
				continue
			}
			for _, file := range files {
				if pathCovers(p, file) {
					ir.addf(pf, "covers the pin file %s; the image's build inputs must not include a file doorstep pins", file)
				}
			}
		}
		if len(img.Pins) > 0 && img.Pin.set() {
			ir.addf("pins", "set either pin or pins, not both")
		}
		if len(img.Pins) > MaxPromotePaths {
			ir.addf("pins", "has %d pins, more than the limit of %d", len(img.Pins), MaxPromotePaths)
		}
		for k, pin := range img.PinList() {
			field := "pin"
			if len(img.Pins) > 0 {
				field = fmt.Sprintf("pins[%d]", k)
			}
			pr := ir
			if len(img.Pins) > 0 {
				pr = reporter{prefix: ir.prefix + ": " + field, errs: ir.errs}
			}
			if pin.Path != "" {
				pr.check("pin.path", validateRelativePath(pin.Path))
			}
			validatePin(pr, pin.Pin())
			file, ok := pin.File()
			if !ok {
				continue
			}
			if !promotePathsCover(a.Promote.Paths, file) {
				ir.addf(field, "writes %s, outside promote.paths; the pin must be part of what the app promotes", file)
			}
			key := file + "\x00" + pinKey(pin.Pin())
			if first, dup := pins[key]; dup {
				ir.addf(field, "writes the same image pin as promote.images[%d]", first)
			} else {
				pins[key] = i
			}
		}
		validateResolveTimeout(ir, img.ResolveTimeout)
	}
}

func sharesImage(other App, img PromoteImage) bool {
	if !other.Promoted() {
		return false
	}
	for _, o := range other.Promote.Images {
		if reflect.DeepEqual(o, img) {
			return true
		}
	}
	return false
}

func promotePathsCover(paths []string, p string) bool {
	for _, dir := range paths {
		if dir != "" && pathCovers(dir, p) {
			return true
		}
	}
	return false
}

func pinKey(p Pin) string {
	switch p.Strategy() {
	case PinKustomize:
		return "kustomize image " + p.Kustomize.Image
	case PinYAML:
		return "yaml path " + p.YAML.Path
	default:
		return ""
	}
}

func validatePromoteAfter(r reporter, a App) {
	after := a.Promote.After
	if len(after) > MaxPromoteAfter {
		r.addf("promote.after", "names %d apps, more than the limit of %d", len(after), MaxPromoteAfter)
	}
	seen := make(map[string]int, len(after))
	for i, name := range after {
		field := fmt.Sprintf("promote.after[%d]", i)
		if first, dup := seen[name]; dup {
			r.addf(field, "duplicate of promote.after[%d]", first)
			continue
		}
		seen[name] = i
		if name == a.Name {
			r.addf(field, "names the app itself")
		}
	}
	switch {
	case a.Promote.AfterTimeout == nil:
	case len(after) == 0:
		r.addf("promote.after_timeout", "only applies with promote.after")
	case *a.Promote.AfterTimeout <= 0:
		r.addf("promote.after_timeout", "must be positive")
	}
}

func validatePromoteOrder(errs *[]error, apps []App) {
	index := make(map[string]int, len(apps))
	for i, a := range apps {
		if _, dup := index[a.Name]; !dup {
			index[a.Name] = i
		}
	}
	for i, a := range apps {
		if !a.Promoted() {
			continue
		}
		r := newReporter(errs, "apps", i, a.Name)
		for k, name := range a.Promote.After {
			field := fmt.Sprintf("promote.after[%d]", k)
			j, ok := index[name]
			switch {
			case name == a.Name:
			case !ok:
				r.addf(field, "names no app: %q", name)
			case !apps[j].Promoted():
				r.addf(field, "apps[%d] (%s) is not a promoted app", j, name)
			case !strings.EqualFold(string(apps[j].Source.Repo), string(a.Source.Repo)) || apps[j].Source.Branch != a.Source.Branch:
				r.addf(field, "apps[%d] (%s) promotes merges to %s branch %s, not %s branch %s", j, name, apps[j].Source.Repo, apps[j].Source.Branch, a.Source.Repo, a.Source.Branch)
			}
		}
		if cycle := promoteCycle(apps, index, i); cycle != nil {
			r.addf("promote.after", "waits for itself: %s", strings.Join(cycle, " -> "))
		}
	}
}

func promoteCycle(apps []App, index map[string]int, start int) []string {
	visited := map[int]bool{}
	var walk func(i int, path []string) []string
	walk = func(i int, path []string) []string {
		path = append(path, apps[i].Name)
		if !apps[i].Promoted() {
			return nil
		}
		for _, name := range apps[i].Promote.After {
			j, ok := index[name]
			switch {
			case !ok || name == apps[i].Name:
			case j == start:
				return append(slices.Clone(path), name)
			case !visited[j]:
				visited[j] = true
				if cycle := walk(j, path); cycle != nil {
					return cycle
				}
			}
		}
		return nil
	}
	return walk(start, nil)
}

func validateCheckSync(r reporter, a App) {
	sync := a.Promote.Sync
	switch {
	case strings.TrimSpace(sync.Check) == "":
		r.addf("promote.sync.check", "is required: the full name of the apply job's check run, such as %q", "converge / apply")
	case strings.ContainsFunc(sync.Check, unicode.IsControl):
		r.addf("promote.sync.check", "must not contain control characters")
	case strings.TrimSpace(sync.Check) != sync.Check:
		r.addf("promote.sync.check", "%q must not start or end with spaces", sync.Check)
	}
	if sync.Timeout != nil && *sync.Timeout <= 0 {
		r.addf("promote.sync.timeout", "must be positive")
	}
	const noApplication = "not allowed with promote.sync; the app is synced by a check run and has no Argo CD Application"
	for _, f := range []field{{"argocd.application", a.ArgoCD.Application}, {"argocd.namespace", a.ArgoCD.Namespace}} {
		if f.value != "" {
			r.addf(f.name, noApplication)
		}
	}
	if a.ArgoCD.SyncTimeout != nil {
		r.addf("argocd.sync_timeout", "not allowed with promote.sync; set promote.sync.timeout")
	}
	if a.Staging.Enabled {
		r.addf("staging.enabled", noApplication+" to stage")
	}
	if a.Retry != nil {
		r.addf("retry", "not allowed with promote.sync; a sync by a check run is never retried")
	}
	for _, phase := range []struct {
		phase GatePhase
		gates []Gate
	}{{PhaseBefore, a.Gates.Before}, {PhaseStaging, a.Gates.Staging}, {PhaseAfter, a.Gates.After}} {
		for i, gate := range phase.gates {
			if slices.Contains([]GateType{GateHealth, GateSoak, GateJob}, gate.Type) {
				r.addf(fmt.Sprintf("gates.%s[%d].type", phase.phase, i), "%s gates read an Argo CD Application or Kubernetes objects, which an app synced by promote.sync.check does not have; use prometheus or external gates", gate.Type)
			}
		}
	}
}

func validatePromotePath(p string) error {
	switch {
	case p == "":
		return errors.New("must name a directory or file below the repository root")
	case strings.ContainsFunc(p, unicode.IsControl):
		return errors.New("must not contain control characters")
	case pathCovers(p, WorkflowsPath) || pathCovers(WorkflowsPath, p):
		return fmt.Errorf("%q must not include %s, which doorstep never changes", p, WorkflowsPath)
	}
	return validateRelativePath(p)
}

func pathCovers(dir, p string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func (a App) PathCovered(p string) bool {
	if a.Promote == nil {
		return false
	}
	for _, dir := range a.Promote.Paths {
		if dir != "" && pathCovers(dir, p) {
			return true
		}
	}
	return false
}

func validatePin(r reporter, p Pin) {
	switch p.Strategy() {
	case PinKustomize:
		r.check("pin.kustomize.image", validateImageName(p.Kustomize.Image))
	case PinYAML:
		y := p.YAML
		switch {
		case y.File == "":
			r.addf("pin.yaml.file", "is required")
		case !strings.HasSuffix(y.File, ".yaml") && !strings.HasSuffix(y.File, ".yml"):
			r.addf("pin.yaml.file", "%q must end in .yaml or .yml", y.File)
		default:
			r.check("pin.yaml.file", validateRelativePath(y.File))
		}
		if y.Path == "" {
			r.addf("pin.yaml.path", "is required")
		} else if slices.ContainsFunc(y.Segments(), isBlankOrPadded) {
			r.addf("pin.yaml.path", "%q must be dot-separated keys without empty segments or surrounding whitespace", y.Path)
		}
		switch y.Format {
		case PinFormatDigest, PinFormatReference:
		default:
			r.addf("pin.yaml.format", "unknown format %q (want digest or reference)", y.Format)
		}
	default:
		r.addf("pin", "set exactly one of kustomize or yaml")
	}
}

func isBlankOrPadded(segment string) bool {
	return segment == "" || strings.TrimSpace(segment) != segment
}

func validateGates(r reporter, g Gates, servers []string) {
	specs := gateSpecs()
	known := slices.Sorted(maps.Keys(specs))
	names := make(map[string]string)
	for _, phase := range []struct {
		phase GatePhase
		gates []Gate
	}{{PhaseBefore, g.Before}, {PhaseStaging, g.Staging}, {PhaseAfter, g.After}} {
		for i, gate := range phase.gates {
			field := fmt.Sprintf("gates.%s[%d]", phase.phase, i)
			if err := validateName(gate.Name); err != nil {
				r.check(field+".name", err)
			} else if gate.Name == StagingLockGate {
				r.addf(field+".name", "%s is reserved for the freeze check doorstep adds to the staging phase", StagingLockGate)
			} else if other, dup := names[gate.Name]; dup {
				r.addf(field+".name", "duplicate of %s", other)
			} else {
				names[gate.Name] = field
			}

			spec, ok := specs[gate.Type]
			if !ok {
				if gate.Type == "" {
					r.addf(field+".type", "is required (want %s)", joinTypes(known))
				} else {
					r.addf(field+".type", "unknown type %q (want %s)", gate.Type, joinTypes(known))
				}
				continue
			}
			if !slices.Contains(spec.phases, phase.phase) {
				r.addf(field+".type", "%s gates run only in %s", gate.Type, phaseFields(spec.phases))
			}
			if spec.allowsTimeout && gate.Timeout != nil && *gate.Timeout <= 0 {
				r.addf(field+".timeout", "must be positive")
			}
			if spec.allowsTimeout && gate.Timeout == nil && phase.phase != PhaseStaging {
				r.addf(field+".timeout", "must be positive")
			}
			if !spec.allowsTimeout && gate.Timeout != nil {
				r.addf(field+".timeout", "not allowed for type %s", gate.Type)
			}
			if spec.requiresDuration && gate.Duration <= 0 {
				r.addf(field+".duration", "is required for type %s and must be positive", gate.Type)
			}
			if !spec.requiresDuration && gate.Duration != 0 {
				r.addf(field+".duration", "not allowed for type %s", gate.Type)
			}
			if spec.requiresDuration && spec.allowsTimeout && gate.Duration > 0 && gate.Timeout != nil && *gate.Timeout > 0 && *gate.Timeout <= gate.Duration {
				r.addf(field+".timeout", "%s must be longer than duration %s", gate.Timeout, gate.Duration)
			}
			if spec.requiresWindows {
				validateScheduleGate(r, field, gate)
			} else {
				forbidScheduleFields(r, field, gate, spec.allowsRollbackOptIn)
			}
			if spec.prometheus {
				validatePrometheusGate(r, field, gate, servers)
			} else {
				forbidPrometheusFields(r, field, gate)
			}
			if spec.allowsReporters {
				validateReporters(r, field+".reporters", gate.Reporters)
			} else if gate.Reporters != nil {
				r.addf(field+".reporters", "not allowed for type %s", gate.Type)
			}
			if spec.backup {
				validateBackupGate(r, field, gate)
			} else {
				forbidBackupFields(r, field, gate)
			}
			if spec.requiresJob {
				validateJobGate(r, field, gate, phase.phase)
			} else {
				forbidJobFields(r, field, gate)
			}
		}
	}
}

func phaseFields(phases []GatePhase) string {
	fields := make([]string, len(phases))
	for i, p := range phases {
		fields[i] = "gates." + string(p)
	}
	return strings.Join(fields, " and ")
}

func validateStaging(r reporter, a App) {
	s := a.Staging
	if !s.Enabled {
		if len(a.Gates.Staging) > 0 {
			r.addf("gates.staging", "needs staging.enabled")
		}
		return
	}
	if len(a.Name) > core.MaxStagingAppNameLen {
		r.addf("staging.enabled", "app name %q is longer than %d characters, which leaves no room for the staging environment name <app>-stage-<deployment>-<nonce>", a.Name, core.MaxStagingAppNameLen)
	}
	if err := validateBranch(s.Branch); err != nil {
		r.check("staging.branch", err)
	} else {
		switch {
		case a.Promoted() && s.Branch == a.Source.Branch:
			r.addf("staging.branch", "must differ from source.branch (%s), whose merges approve the app's changes", a.Source.Branch)
		case !a.Promoted() && s.Branch == a.GitOps.Branch:
			r.addf("staging.branch", "must differ from gitops.branch (%s)", a.GitOps.Branch)
		case s.Branch == "deploy" || strings.HasPrefix(s.Branch, "deploy/"):
			r.addf("staging.branch", "%q is under deploy/, which doorstep reserves for promoted apps' deploy branches", s.Branch)
		case s.Branch == "doorstep" || strings.HasPrefix(s.Branch, "doorstep/"):
			r.addf("staging.branch", "%q is under doorstep/, which doorstep reserves for pin pull request branches", s.Branch)
		}
	}
	switch {
	case s.Path == "":
		r.addf("staging.path", "is required when staging is enabled")
	case validateRelativePath(s.Path) != nil:
		r.check("staging.path", validateRelativePath(s.Path))
	case !a.Promoted() && s.Path == a.GitOps.Path:
		r.addf("staging.path", "must differ from gitops.path, which carries production credentials and hostnames")
	case a.Promoted() && slices.ContainsFunc(a.Promote.Paths, func(p string) bool { return pathCovers(p, s.Path) }):
		r.addf("staging.path", "must not be or lie under any of promote.paths, which are promoted to production with the app")
	}
	if s.Timeout != nil && *s.Timeout <= 0 {
		r.addf("staging.timeout", "must be positive")
	}
}

func joinTypes(types []GateType) string {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = string(t)
	}
	return strings.Join(names, ", ")
}

func validateReporters(r reporter, field string, reporters []string) {
	if reporters != nil && len(reporters) == 0 {
		r.addf(field, "must not be empty; leave it out to accept any reporter")
	}
	seen := make(map[string]bool, len(reporters))
	for i, actor := range reporters {
		entry := fmt.Sprintf("%s[%d]", field, i)
		if err := validateReporterActor(actor); err != nil {
			r.check(entry, err)
			continue
		}
		if seen[actor] {
			r.addf(entry, "duplicate reporter %q", actor)
		}
		seen[actor] = true
	}
}

func validateReporterActor(actor string) error {
	kind, id, ok := strings.Cut(actor, ":")
	if !ok || (kind != string(core.ActorToken) && kind != string(core.ActorUser)) {
		return fmt.Errorf("%q must be token:<name> or user:<provider>:<subject>", actor)
	}
	return core.Actor{Kind: core.ActorKind(kind), ID: id}.Validate()
}

func validateBackupGate(r reporter, gateField string, g Gate) {
	switch g.When {
	case GateWhenMigration, GateWhenAlways:
	default:
		r.addf(gateField+".when", "unknown value %q (want %s or %s)", g.When, GateWhenMigration, GateWhenAlways)
	}
	sources := 0
	for _, set := range []bool{g.Webhook != nil, g.CronJob != "", g.CNPG != ""} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		r.addf(gateField, "set exactly one of webhook, cronjob or cnpg for type %s", g.Type)
	}
	if g.CronJob != "" {
		r.check(gateField+".cronjob", validateBackupRef(g.CronJob, maxCronJobName))
	}
	if g.CNPG != "" {
		r.check(gateField+".cnpg", validateBackupRef(g.CNPG, maxDNSSubdomain))
	}
	if g.Webhook != nil {
		validateWebhook(r, gateField+".webhook.", *g.Webhook)
	}
	switch {
	case g.Keep == nil:
	case g.CNPG == "":
		r.addf(gateField+".keep", "only allowed with cnpg")
	case *g.Keep < 0:
		r.addf(gateField+".keep", "must be 0 or more")
	}
}

const maxCronJobName = 52

func validateBackupRef(ref string, maxName int) error {
	namespace, name, ok := strings.Cut(ref, "/")
	if !ok {
		return fmt.Errorf("%q must be <namespace>/<name>", ref)
	}
	if !isDNSLabel(namespace) {
		return fmt.Errorf("namespace %q must be a DNS label", namespace)
	}
	if err := validateDNSSubdomain(name); err != nil {
		return fmt.Errorf("name %q: %w", name, err)
	}
	if len(name) > maxName {
		return fmt.Errorf("name %q must be at most %d characters", name, maxName)
	}
	return nil
}

func validateWebhook(r reporter, prefix string, w GateWebhook) {
	exactlyOne(r, []field{{prefix + "url", w.URL}, {prefix + "url_env", w.URLEnv}, {prefix + "url_file", w.URLFile}})
	if w.URL != "" {
		r.check(prefix+"url", validateURL(w.URL, "url_env or url_file"))
	}
	exactlyOne(r, []field{{prefix + "secret_env", w.SecretEnv}, {prefix + "secret_file", w.SecretFile}})
	for _, f := range []field{{prefix + "url_env", w.URLEnv}, {prefix + "secret_env", w.SecretEnv}} {
		if f.value != "" {
			r.check(f.name, validateEnvName(f.value))
		}
	}
	for _, f := range []field{{prefix + "url_file", w.URLFile}, {prefix + "secret_file", w.SecretFile}} {
		if f.value != "" {
			r.check(f.name, validateSecretFile(f.value))
		}
	}
}

func forbidBackupFields(r reporter, field string, g Gate) {
	if g.When != "" {
		r.addf(field+".when", "not allowed for type %s", g.Type)
	}
	if g.Webhook != nil {
		r.addf(field+".webhook", "not allowed for type %s", g.Type)
	}
	if g.CronJob != "" {
		r.addf(field+".cronjob", "not allowed for type %s", g.Type)
	}
	if g.CNPG != "" {
		r.addf(field+".cnpg", "not allowed for type %s", g.Type)
	}
	if g.Keep != nil {
		r.addf(field+".keep", "not allowed for type %s", g.Type)
	}
}

func validatePatterns(r reporter, name string, patterns []string, limit int) {
	if len(patterns) > limit {
		r.addf(name, "has %d patterns, more than the limit of %d", len(patterns), limit)
	}
	seen := make(map[string]int, len(patterns))
	for i, p := range patterns {
		field := fmt.Sprintf("%s[%d]", name, i)
		if err := pathglob.Validate(p); err != nil {
			r.check(field, err)
			continue
		}
		if first, dup := seen[p]; dup {
			r.addf(field, "duplicate of %s[%d]", name, first)
			continue
		}
		seen[p] = i
	}
}

func validateMigrations(r reporter, m *Migrations) {
	if m == nil {
		return
	}
	if len(m.Labels) == 0 && len(m.Paths) == 0 && !m.TrailerEnabled() {
		r.addf("migrations", "set at least one label or path, or enable trailer")
	}
	validatePatterns(r, "migrations.paths", m.Paths, MaxMigrationPaths)
	if len(m.Labels) > MaxMigrationLabels {
		r.addf("migrations.labels", "has %d labels, more than the limit of %d", len(m.Labels), MaxMigrationLabels)
	}
	seen := make(map[string]int, len(m.Labels))
	for i, label := range m.Labels {
		field := fmt.Sprintf("migrations.labels[%d]", i)
		if err := validateLabel(label); err != nil {
			r.check(field, err)
			continue
		}
		key := strings.ToLower(label)
		if first, dup := seen[key]; dup {
			r.addf(field, "duplicate of migrations.labels[%d] (labels match case-insensitively)", first)
			continue
		}
		seen[key] = i
	}
}

func validateRetry(r reporter, p RetryPolicy) {
	if p.MaxAttempts < 1 || p.MaxAttempts > MaxRetryAttempts {
		r.addf("retry.max_attempts", "%d is out of range (want 1 to %d)", p.MaxAttempts, MaxRetryAttempts)
	}
	if p.Backoff < 0 || p.Backoff > MaxRetryBackoff {
		r.addf("retry.backoff", "%s is out of range (want 0s to %s)", p.Backoff, MaxRetryBackoff)
	}
	switch {
	case p.MaxBackoff < p.Backoff:
		r.addf("retry.max_backoff", "%s must not be shorter than retry.backoff (%s)", p.MaxBackoff, p.Backoff)
	case p.MaxBackoff > MaxRetryMaxBackoff:
		r.addf("retry.max_backoff", "%s is longer than the limit of %s", p.MaxBackoff, MaxRetryMaxBackoff)
	}
}

func validateLabel(label string) error {
	switch {
	case strings.TrimSpace(label) == "":
		return errors.New("must not be empty")
	case strings.TrimSpace(label) != label:
		return errors.New("must not start or end with whitespace")
	case !utf8.ValidString(label):
		return errors.New("must be valid UTF-8")
	case utf8.RuneCountInString(label) > MaxMigrationLabelLength:
		return fmt.Errorf("must be at most %d characters", MaxMigrationLabelLength)
	case strings.ContainsFunc(label, unicode.IsControl):
		return errors.New("must not contain control characters")
	}
	return nil
}
