package gitops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	DeployBranchPrefix = "deploy/"
	shortSHALength     = 12
	clockSkew          = time.Minute
)

var (
	ErrNoDeployBranch = errors.New("deploy branch does not exist")
	ErrForeignHead    = errors.New("deploy branch head was not written by doorstep")
	ErrPromoted       = errors.New("deploy branch already carries a promotion")
)

var workflowsPath = []string{".github", "workflows"}

type DeployBranch struct {
	App        string
	Repository string
	Main       string
}

func (b DeployBranch) Name() string {
	return DeployBranchPrefix + b.App
}

func (b DeployBranch) Validate() error {
	var errs []error
	if !isDNSLabel(b.App) {
		errs = append(errs, fmt.Errorf("app %q must be a DNS label", b.App))
	}
	if err := validateRepoName(b.Repository); err != nil {
		errs = append(errs, err)
	}
	if err := validateBranch(b.Main); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (b DeployBranch) Owns(t Trailers) bool {
	return t.App == b.App && t.Digest == "" && strings.EqualFold(t.AppCommit.Repository, b.Repository)
}

func (b DeployBranch) owner() (string, string) {
	owner, name, _ := strings.Cut(b.Repository, "/")
	return owner, name
}

type DeployHead struct {
	SHA       string
	Tree      string
	Carries   core.Commit
	Trailers  Trailers
	Doorstep  bool
	Foreign   bool
	Committed time.Time
}

type PromoteRequest struct {
	Branch           DeployBranch
	Deployment       core.DeploymentID
	Number           core.DeploymentNumber
	Kind             core.Kind
	AppCommit        core.Commit
	RollbackOf       *core.DeploymentID
	RollbackOfNumber core.DeploymentNumber
	Blocks           []core.Commit
	Unblocks         []core.Commit
	Since            time.Time
	BuildOnForeign   bool
	AlwaysCommit     bool
	Files            []File
	Images           []string
}

type PromoteResult struct {
	Commit   core.Commit
	Previous core.Commit
	Changed  bool
	Carried  core.BlockTrailers
}

func (r PromoteRequest) Validate() error {
	errs := []error{r.Branch.Validate(), r.AppCommit.Validate()}
	if r.Deployment <= 0 {
		errs = append(errs, errors.New("deployment id must be positive"))
	}
	if r.Since.IsZero() {
		errs = append(errs, errors.New("the time the deployment started pinning is required"))
	}
	if !r.Kind.Valid() {
		errs = append(errs, fmt.Errorf("unknown deployment kind %q", r.Kind))
	}
	if !strings.EqualFold(r.AppCommit.Repository, r.Branch.Repository) {
		errs = append(errs, fmt.Errorf("commit %s is not in %s", r.AppCommit, r.Branch.Repository))
	}
	for _, f := range r.Files {
		if err := validateRelative(f.Path); err != nil || f.Path == "" || strings.HasPrefix(f.Path, ".github/workflows/") {
			errs = append(errs, fmt.Errorf("file %q cannot be carried in a promotion", f.Path))
		}
	}
	return errors.Join(errs...)
}

func (h DeployHead) writtenFor(req PromoteRequest) bool {
	t := h.Trailers
	return h.Doorstep && t.Deployment == req.Deployment && t.AppCommit.SHA == req.AppCommit.SHA &&
		!h.Committed.Before(req.Since.Add(-clockSkew))
}

func (w *Writer) Head(ctx context.Context, b DeployBranch) (DeployHead, error) {
	repo, err := w.deployRepo(ctx, b)
	if err != nil {
		return DeployHead{}, err
	}
	heads, err := repo.BranchHeads(ctx, DeployBranchPrefix)
	if err != nil {
		return DeployHead{}, err
	}
	sha, ok := heads[b.Name()]
	if !ok {
		return w.head(ctx, repo, b)
	}
	return w.headAt(ctx, repo, b, sha)
}

func (w *Writer) head(ctx context.Context, repo *github.Repo, b DeployBranch) (DeployHead, error) {
	sha, err := repo.BranchSHA(ctx, b.Name())
	if errors.Is(err, github.ErrRefNotFound) {
		return DeployHead{}, fmt.Errorf("%w: %s in %s", ErrNoDeployBranch, b.Name(), b.Repository)
	}
	if err != nil {
		return DeployHead{}, err
	}
	return w.headAt(ctx, repo, b, sha)
}

func (w *Writer) headAt(ctx context.Context, repo *github.Repo, b DeployBranch, sha string) (DeployHead, error) {
	commit, err := w.commits.get(ctx, repo, sha)
	if err != nil {
		return DeployHead{}, err
	}
	h := DeployHead{SHA: sha, Tree: commit.Tree, Committed: commit.Committed}
	if t := ParseMessage(commit.Message); b.Owns(t) {
		h.Trailers, h.Doorstep, h.Carries = t, true, t.AppCommit
		return h, nil
	}
	h.Carries = core.Commit{Repository: b.Repository, SHA: sha}
	onMain, err := w.commits.onMain(ctx, repo, b.Main, sha)
	if err != nil {
		return DeployHead{}, err
	}
	h.Foreign = !onMain
	return h, nil
}

func (w *Writer) ReadCommit(ctx context.Context, b DeployBranch, sha string) (github.GitCommit, error) {
	repo, err := w.deployRepo(ctx, b)
	if err != nil {
		return github.GitCommit{}, err
	}
	return w.commits.get(ctx, repo, sha)
}

func (w *Writer) ReadTree(ctx context.Context, b DeployBranch, sha string) ([]github.TreeEntry, error) {
	repo, err := w.deployRepo(ctx, b)
	if err != nil {
		return nil, err
	}
	return w.trees.get(ctx, repo, sha)
}

func (w *Writer) CreateDeployBranch(ctx context.Context, b DeployBranch, sha string) error {
	repo, err := w.deployRepo(ctx, b)
	if err != nil {
		return err
	}
	err = repo.CreateBranch(ctx, b.Name(), sha)
	if errors.Is(err, github.ErrRefExists) {
		return nil
	}
	if err == nil {
		w.logger.InfoContext(ctx, "deploy branch created", slog.String("app", b.App), slog.String("branch", b.Name()), slog.String("commit", sha))
	}
	return err
}

func (w *Writer) Promote(ctx context.Context, req PromoteRequest) (PromoteResult, error) {
	if err := req.Validate(); err != nil {
		return PromoteResult{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	repo, err := w.deployRepo(ctx, req.Branch)
	if err != nil {
		return PromoteResult{}, err
	}
	var result PromoteResult
	err = w.retryFastForward(ctx, "promote "+req.Branch.App, func() error {
		head, err := w.head(ctx, repo, req.Branch)
		if err != nil {
			return err
		}
		if head.writtenFor(req) {
			result = PromoteResult{Commit: core.Commit{Repository: repo.FullName(), SHA: head.SHA}, Carried: head.Trailers.blockTrailers()}
			return nil
		}
		if head.Foreign && !req.BuildOnForeign {
			return fmt.Errorf("%w: %s is at %s, which carries no %s trailer for %s and is not on %s",
				ErrForeignHead, req.Branch.Name(), head.SHA, TrailerApp, req.Branch.App, req.Branch.Main)
		}
		subject, body, err := w.promotionMessage(req)
		if err != nil {
			return err
		}
		tree, err := deployTree(ctx, repo, head, req.AppCommit.SHA, req.Files)
		if err != nil {
			return err
		}
		if req.Kind == core.KindRollback && tree == head.Tree && !req.AlwaysCommit {
			result = PromoteResult{Commit: core.Commit{Repository: repo.FullName(), SHA: head.SHA}, Previous: head.Carries}
			return nil
		}
		sha, err := commitOnto(ctx, repo, req.Branch, head, tree, subject+"\n\n"+body)
		if err != nil {
			return err
		}
		result = PromoteResult{Commit: core.Commit{Repository: repo.FullName(), SHA: sha}, Previous: head.Carries, Changed: true}
		return nil
	})
	if err != nil {
		return PromoteResult{}, fmt.Errorf("promote %s for deployment %d: %w", req.Branch.App, req.Deployment, err)
	}
	w.logger.InfoContext(ctx, "promotion written",
		slog.String("app", req.Branch.App),
		slog.Int64("deployment", int64(req.Deployment)),
		slog.String("app_commit", req.AppCommit.SHA),
		slog.String("commit", result.Commit.SHA),
		slog.Bool("changed", result.Changed))
	return result, nil
}

func (w *Writer) Track(ctx context.Context, b DeployBranch, main core.Commit) (bool, error) {
	if err := errors.Join(b.Validate(), main.Validate()); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	repo, err := w.deployRepo(ctx, b)
	if err != nil {
		return false, err
	}
	written := false
	err = w.retryFastForward(ctx, "track "+b.App, func() error {
		head, err := w.head(ctx, repo, b)
		if err != nil {
			return err
		}
		if head.Carries.SHA == main.SHA {
			return nil
		}
		switch {
		case head.Foreign:
			return fmt.Errorf("%w: %s is at %s", ErrForeignHead, b.Name(), head.SHA)
		case head.Trailers.Deployment != 0:
			return fmt.Errorf("%w: %s is at %s, written by deployment %d", ErrPromoted, b.Name(), head.SHA, head.Trailers.Deployment)
		}
		newer, err := repo.Compare(ctx, head.Carries.SHA, main.SHA)
		if err != nil {
			return err
		}
		if !newer.HeadContainsBase() {
			return nil
		}
		trailers, err := Trailers{App: b.App, AppCommit: main}.Format()
		if err != nil {
			return err
		}
		subject := "track(" + b.App + "): " + shortCommit(main)
		message := subject + "\n\nTrack " + formatAppCommit(main) + ", which the Argo CD Application of " + b.App + " runs from " + b.Main + ".\n\n" + trailers
		if _, err := w.writeOnto(ctx, repo, b, head, main.SHA, message); err != nil {
			return err
		}
		written = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("track %s at %s: %w", b.App, main.SHA, err)
	}
	if written {
		w.logger.InfoContext(ctx, "deploy branch tracked", slog.String("app", b.App), slog.String("app_commit", main.SHA))
	}
	return written, nil
}

func (w *Writer) promotionMessage(req PromoteRequest) (string, string, error) {
	t := Trailers{App: req.Branch.App, Deployment: req.Deployment, Kind: req.Kind, AppCommit: req.AppCommit, BlockCommits: req.Blocks, UnblockCommits: req.Unblocks}
	if req.RollbackOf != nil {
		t.RollbackOf = *req.RollbackOf
	}
	if w.opts.DeploymentURL != nil && req.Number > 0 {
		t.URL = w.opts.DeploymentURL(req.Branch.App, req.Number)
	}
	trailers, err := t.Format()
	if err != nil {
		return "", "", err
	}
	subject := "promote(" + req.Branch.App + "): " + shortCommit(req.AppCommit)
	explanation := "Promote " + formatAppCommit(req.AppCommit) + " to " + req.Branch.App + asDeployment(req.Number) + "."
	if req.Kind == core.KindRollback {
		subject = "rollback(" + req.Branch.App + "): " + shortCommit(req.AppCommit)
		explanation = "Roll " + req.Branch.App + " back to " + formatAppCommit(req.AppCommit) + asDeployment(req.Number) + ", reverting " +
			deploymentName(req.RollbackOfNumber, t.RollbackOf) + "."
	}
	var pins strings.Builder
	for _, image := range req.Images {
		pins.WriteString("\nPin " + image + ".")
	}
	return subject, explanation + pins.String() + "\n\n" + trailers, nil
}

func (w *Writer) writeOnto(ctx context.Context, repo *github.Repo, b DeployBranch, head DeployHead, mainSHA, message string) (string, error) {
	tree, err := deployTree(ctx, repo, head, mainSHA, nil)
	if err != nil {
		return "", err
	}
	return commitOnto(ctx, repo, b, head, tree, message)
}

func deployTree(ctx context.Context, repo *github.Repo, head DeployHead, mainSHA string, files []File) (string, error) {
	main, err := repo.GitCommit(ctx, mainSHA)
	if err != nil {
		return "", err
	}
	tree, err := carryWorkflows(ctx, repo, main.Tree, head.Tree)
	if err != nil || len(files) == 0 {
		return tree, err
	}
	return repo.CreateTree(ctx, tree, overlayEntries(files))
}

func commitOnto(ctx context.Context, repo *github.Repo, b DeployBranch, head DeployHead, tree, message string) (string, error) {
	sha, err := repo.CreateCommit(ctx, message, tree, []string{head.SHA})
	if err != nil {
		return "", err
	}
	if err := repo.FastForwardBranch(ctx, b.Name(), sha); err != nil {
		return "", err
	}
	return sha, nil
}

func carryWorkflows(ctx context.Context, repo *github.Repo, mainTree, headTree string) (string, error) {
	want, err := subtreeSHA(ctx, repo, headTree, workflowsPath)
	if err != nil {
		return "", err
	}
	have, err := subtreeSHA(ctx, repo, mainTree, workflowsPath)
	if err != nil {
		return "", err
	}
	if want == have {
		return mainTree, nil
	}
	return repo.CreateTree(ctx, mainTree, []github.TreeEntry{{
		Path: strings.Join(workflowsPath, "/"),
		Mode: github.TreeModeDirectory,
		Type: github.TreeTypeTree,
		SHA:  want,
	}})
}

func subtreeSHA(ctx context.Context, repo *github.Repo, tree string, path []string) (string, error) {
	for _, name := range path {
		entries, err := repo.Tree(ctx, tree)
		if err != nil {
			return "", err
		}
		tree = ""
		for _, e := range entries {
			if e.Path == name && e.Type == github.TreeTypeTree {
				tree = e.SHA
			}
		}
		if tree == "" {
			return "", nil
		}
	}
	return tree, nil
}

func (w *Writer) retryFastForward(ctx context.Context, what string, attempt func() error) error {
	for n := 1; ; n++ {
		err := attempt()
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, github.ErrNotFastForward):
			return err
		case n >= w.opts.MaxAttempts:
			return fmt.Errorf("%w: %s after %d attempts: %w", ErrConflict, what, n, err)
		}
		delay := backoff(n)
		w.logger.DebugContext(ctx, "deploy branch moved, retrying",
			slog.String("write", what), slog.Int("attempt", n), slog.Duration("delay", delay), slog.Any("error", err))
		if err := w.opts.Wait(ctx, delay); err != nil {
			return err
		}
	}
}

func (w *Writer) deployRepo(ctx context.Context, b DeployBranch) (*github.Repo, error) {
	if err := b.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	owner, name := b.owner()
	return w.repos.Repo(ctx, owner, name, github.WriteGitOps)
}

const (
	commitCacheSize = 256
	treeCacheSize   = 1024
)

type commitCache struct {
	mu      sync.Mutex
	entries map[string]github.GitCommit
	merged  map[string]bool
}

func (c *commitCache) onMain(ctx context.Context, repo *github.Repo, branch, sha string) (bool, error) {
	key := strings.ToLower(repo.FullName()) + "@" + sha + ":" + branch
	c.mu.Lock()
	merged := c.merged[key]
	c.mu.Unlock()
	if merged {
		return true, nil
	}
	main, err := repo.BranchSHA(ctx, branch)
	if err != nil {
		return false, err
	}
	comparison, err := repo.Compare(ctx, sha, main)
	if github.HasStatus(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !comparison.HeadContainsBase() {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.merged) >= commitCacheSize {
		clear(c.merged)
	}
	c.merged[key] = true
	return true, nil
}

func (c *commitCache) get(ctx context.Context, repo *github.Repo, sha string) (github.GitCommit, error) {
	key := strings.ToLower(repo.FullName()) + "@" + sha
	c.mu.Lock()
	cached, ok := c.entries[key]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}
	commit, err := repo.GitCommit(ctx, sha)
	if err != nil {
		return github.GitCommit{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= commitCacheSize {
		clear(c.entries)
	}
	c.entries[key] = commit
	return commit, nil
}

type treeCache struct {
	mu      sync.Mutex
	entries map[string][]github.TreeEntry
}

func (c *treeCache) get(ctx context.Context, repo *github.Repo, sha string) ([]github.TreeEntry, error) {
	key := strings.ToLower(repo.FullName()) + "@" + sha
	c.mu.Lock()
	cached, ok := c.entries[key]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}
	entries, err := repo.Tree(ctx, sha)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= treeCacheSize {
		clear(c.entries)
	}
	c.entries[key] = entries
	return entries, nil
}

func shortCommit(c core.Commit) string {
	return c.Repository + "@" + c.SHA[:min(len(c.SHA), shortSHALength)]
}
