package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	StagingRoot = "staging"

	stagingBranchMessage = "Create the doorstep staging branch\n\nThis branch holds one parameter file per staging run, under staging/<app>/, for an ApplicationSet to render. doorstep adds and deletes them; nothing else belongs here."
)

var (
	ErrInvalidStagingRequest = errors.New("invalid staging request")
	ErrStagingFileMismatch   = errors.New("staging file describes a different run")
)

type StagingBranch struct {
	Owner  string
	Repo   string
	Branch string
}

func (b StagingBranch) String() string {
	return b.Owner + "/" + b.Repo + "@" + b.Branch
}

func (b StagingBranch) validate() error {
	var errs []error
	if b.Owner == "" || b.Repo == "" {
		errs = append(errs, errors.New("gitops repository owner and name are required"))
	}
	if err := validateBranch(b.Branch); err != nil {
		errs = append(errs, fmt.Errorf("staging %w", err))
	}
	return errors.Join(errs...)
}

type StagingTarget struct {
	StagingBranch
	GitOpsBranch    string
	Overlay         string
	ImageRepository string
	Images          []string
	PinSourceRef    bool
	Paths           []string
}

func (t StagingTarget) Promoted() bool {
	return len(t.Paths) > 0
}

func (t StagingTarget) repository() string {
	return t.Owner + "/" + t.Repo
}

func (t StagingTarget) Validate() error {
	errs := []error{t.validate()}
	if err := validateBranch(t.GitOpsBranch); err != nil {
		errs = append(errs, fmt.Errorf("gitops %w", err))
	}
	if t.GitOpsBranch == t.Branch {
		errs = append(errs, fmt.Errorf("staging branch %s must differ from the gitops branch", t.Branch))
	}
	if err := validateRelative(t.Overlay); err != nil || t.Overlay == "" {
		errs = append(errs, fmt.Errorf("staging overlay %q must be a relative path", t.Overlay))
	}
	if !t.Promoted() {
		repositories := t.Images
		if len(repositories) == 0 {
			repositories = []string{t.ImageRepository}
		} else if t.ImageRepository != "" {
			errs = append(errs, errors.New("a staging target has one image or several, not both"))
		}
		for _, repository := range repositories {
			if err := validateImageRepository(repository); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if t.ImageRepository != "" || t.PinSourceRef {
		errs = append(errs, errors.New("a promoted app's staging target has no image and no source ref to pin"))
	}
	for _, p := range t.Paths {
		if err := validateRelative(p); err != nil || p == "" {
			errs = append(errs, fmt.Errorf("promoted path %q must be a relative path", p))
		}
	}
	return errors.Join(errs...)
}

type StagingFile struct {
	App         string         `json:"app"`
	Deployment  int64          `json:"deployment"`
	Environment string         `json:"environment"`
	Nonce       string         `json:"nonce"`
	Namespace   string         `json:"namespace"`
	Image       StagingImage   `json:"image,omitzero"`
	Images      []StagingImage `json:"images,omitempty"`
	Overlay     StagingOverlay `json:"overlay"`
	Source      StagingSource  `json:"source"`
}

type StagingCandidate struct {
	Digest core.Digest
	Commit core.Commit
	Images []StagingImage
}

func (c StagingCandidate) validateFor(t StagingTarget) error {
	if !t.Promoted() && len(t.Images) == 0 {
		if len(c.Images) > 0 {
			return errors.New("the candidate holds several images, but the app is configured with one")
		}
		return errors.Join(c.Digest.Validate(), c.Commit.Validate())
	}
	errs := []error{c.Commit.Validate()}
	if c.Digest != "" {
		errs = append(errs, errors.New("a candidate with a list of images, or of a promoted app, has no digest of its own"))
	}
	for _, img := range c.Images {
		if err := core.Digest(img.Digest).Validate(); err != nil || img.Repository == "" || img.Reference != img.Repository+"@"+img.Digest {
			errs = append(errs, fmt.Errorf("staged image %q is not repository@digest", img.Reference))
		}
	}
	if !t.Promoted() {
		staged := make([]string, 0, len(c.Images))
		for _, img := range c.Images {
			staged = append(staged, img.Repository)
		}
		if !slices.Equal(slices.Sorted(slices.Values(staged)), slices.Sorted(slices.Values(t.Images))) {
			errs = append(errs, fmt.Errorf("the candidate holds images %v, but the app is configured with %v", staged, t.Images))
		}
		return errors.Join(errs...)
	}
	if !strings.EqualFold(c.Commit.Repository, t.repository()) {
		errs = append(errs, fmt.Errorf("a promoted app's candidate commit must be in %s, not %s", t.repository(), c.Commit.Repository))
	}
	return errors.Join(errs...)
}

func (c StagingCandidate) label(image string) string {
	if c.Digest != "" {
		return image + "@" + string(c.Digest)[:min(len(c.Digest), shortDigestLength)]
	}
	return shortCommit(c.Commit)
}

type StagingImage struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
	Reference  string `json:"reference"`
}

type StagingOverlay struct {
	Repository string `json:"repository"`
	Path       string `json:"path"`
	Revision   string `json:"revision"`
}

type StagingSource struct {
	Repository string   `json:"repository"`
	Commit     string   `json:"commit"`
	PinRef     bool     `json:"pin_ref"`
	Paths      []string `json:"paths,omitempty"`
}

type Staged struct {
	Path    string
	Commit  core.Commit
	Changed bool
}

type StagedFile struct {
	Branch StagingBranch
	Path   string
	Run    core.StagingRun
	Valid  bool
}

func StagingPath(run core.StagingRun) string {
	return path.Join(StagingRoot, run.App, run.Environment()+".json")
}

func (w *Writer) Stage(ctx context.Context, t StagingTarget, run core.StagingRun, candidate StagingCandidate) (Staged, error) {
	if err := errors.Join(t.Validate(), run.Validate(), candidate.validateFor(t)); err != nil {
		return Staged{}, fmt.Errorf("%w: %w", ErrInvalidStagingRequest, err)
	}
	repo, err := w.repos.Repo(ctx, t.Owner, t.Repo, github.WriteGitOps)
	if err != nil {
		return Staged{}, err
	}
	result := Staged{Path: StagingPath(run)}
	err = w.retryConflicts(ctx, "stage on "+t.Branch, func() error {
		if err := w.ensureStagingBranch(ctx, repo, t.Branch); err != nil {
			return err
		}
		existing, err := repo.GetFile(ctx, result.Path, t.Branch)
		switch {
		case err == nil:
			if err := checkStagingFile(existing.Content, run, candidate); err != nil {
				return fmt.Errorf("%s on %s: %w", result.Path, t.Branch, err)
			}
			result.Commit, err = lastCommit(ctx, repo, t.Branch, result.Path)
			return err
		case !github.HasStatus(err, http.StatusNotFound):
			return err
		}
		revision, err := overlayRevision(ctx, repo, t, candidate)
		if err != nil {
			return err
		}
		content, err := stagingFile(t, run, candidate, revision)
		if err != nil {
			return err
		}
		message, err := stagingMessage("stage", "Stage", run, run.Environment(), t.ImageRepository, candidate)
		if err != nil {
			return err
		}
		sha, err := repo.PutFile(ctx, github.PutFileRequest{Path: result.Path, Branch: t.Branch, Message: message, Content: content})
		if err != nil {
			return err
		}
		result.Commit = core.Commit{Repository: repo.FullName(), SHA: sha}
		result.Changed = true
		return nil
	})
	if err != nil {
		return Staged{}, fmt.Errorf("stage %s for deployment %d: %w", run.App, run.Deployment, err)
	}
	if result.Changed {
		w.logger.InfoContext(ctx, "staging run committed",
			slog.String("app", run.App),
			slog.Int64("deployment", int64(run.Deployment)),
			slog.String("environment", run.Environment()),
			slog.String("commit", result.Commit.SHA))
	}
	return result, nil
}

func overlayRevision(ctx context.Context, repo *github.Repo, t StagingTarget, candidate StagingCandidate) (string, error) {
	if t.Promoted() {
		return candidate.Commit.SHA, nil
	}
	revision, err := repo.BranchSHA(ctx, t.GitOpsBranch)
	if err != nil {
		return "", fmt.Errorf("read the head of %s: %w", t.GitOpsBranch, err)
	}
	return revision, nil
}

func checkStagingFile(content []byte, run core.StagingRun, candidate StagingCandidate) error {
	var f StagingFile
	if err := json.Unmarshal(content, &f); err != nil {
		return fmt.Errorf("%w: the existing file is not a staging file: %w", ErrStagingFileMismatch, err)
	}
	if f.App != run.App || f.Deployment != int64(run.Deployment) || f.Nonce != run.Nonce || f.Image.Digest != string(candidate.Digest) {
		return fmt.Errorf("%w: it stages %s of deployment %d (nonce %q), not %s of deployment %d",
			ErrStagingFileMismatch, f.candidate().label(f.Image.Repository), f.Deployment, f.Nonce, candidate.label(f.Image.Repository), run.Deployment)
	}
	if f.Source.Commit != "" && f.Source.Commit != candidate.Commit.SHA {
		return fmt.Errorf("%w: it stages commit %s, not %s", ErrStagingFileMismatch, f.Source.Commit, candidate.Commit.SHA)
	}
	if !slices.Equal(f.Images, candidate.Images) {
		return fmt.Errorf("%w: it stages images %v, not %v", ErrStagingFileMismatch, f.Images, candidate.Images)
	}
	return nil
}

func (f StagingFile) candidate() StagingCandidate {
	return StagingCandidate{Digest: core.Digest(f.Image.Digest), Commit: core.Commit{Repository: f.Source.Repository, SHA: f.Source.Commit}}
}

func lastCommit(ctx context.Context, repo *github.Repo, branch, filePath string) (core.Commit, error) {
	commits, err := repo.ListCommits(ctx, branch, filePath, 1)
	if err != nil {
		return core.Commit{}, err
	}
	if len(commits) == 0 {
		return core.Commit{}, fmt.Errorf("no commit on %s touches %s", branch, filePath)
	}
	return core.Commit{Repository: repo.FullName(), SHA: commits[0].SHA}, nil
}

func (w *Writer) ensureStagingBranch(ctx context.Context, repo *github.Repo, branch string) error {
	_, err := repo.BranchSHA(ctx, branch)
	if !errors.Is(err, github.ErrRefNotFound) {
		return err
	}
	root, err := repo.CreateCommit(ctx, stagingBranchMessage, github.EmptyTreeSHA, []string{})
	if err != nil {
		return fmt.Errorf("create the staging branch %s: %w", branch, err)
	}
	err = repo.CreateBranch(ctx, branch, root)
	if err != nil && !errors.Is(err, github.ErrRefExists) {
		return fmt.Errorf("create the staging branch %s: %w", branch, err)
	}
	if err == nil {
		w.logger.InfoContext(ctx, "staging branch created", slog.String("repository", repo.FullName()), slog.String("branch", branch))
	}
	return nil
}

func stagingFile(t StagingTarget, run core.StagingRun, candidate StagingCandidate, revision string) ([]byte, error) {
	f := StagingFile{
		App:         run.App,
		Deployment:  int64(run.Deployment),
		Environment: run.Environment(),
		Nonce:       run.Nonce,
		Namespace:   run.Environment(),
		Overlay:     StagingOverlay{Repository: t.repository(), Path: t.Overlay, Revision: revision},
		Source:      StagingSource{Repository: candidate.Commit.Repository, Commit: candidate.Commit.SHA, PinRef: t.PinSourceRef, Paths: t.Paths},
	}
	if t.Promoted() || len(t.Images) > 0 {
		f.Images = candidate.Images
	} else {
		f.Image = StagingImage{
			Repository: t.ImageRepository,
			Digest:     string(candidate.Digest),
			Reference:  t.ImageRepository + "@" + string(candidate.Digest),
		}
	}
	content, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode staging file: %w", err)
	}
	return append(content, '\n'), nil
}

func stagingMessage(verb, title string, run core.StagingRun, environment, image string, candidate StagingCandidate) (string, error) {
	t := Trailers{App: run.App, Deployment: run.Deployment, AppCommit: candidate.Commit}
	if candidate.Digest != "" {
		t = Trailers{App: run.App, Deployment: run.Deployment, Image: image, Digest: candidate.Digest}
	}
	trailers, err := t.Format()
	if err != nil {
		return "", err
	}
	subject := verb + "(" + run.App + "): " + environment
	if candidate.Digest != "" || candidate.Commit.SHA != "" {
		subject = verb + "(" + run.App + "): " + candidate.label(image)
	}
	explanation := title + " staging environment " + environment
	if run.Deployment > 0 {
		explanation += " of deployment id " + strconv.FormatInt(int64(run.Deployment), 10)
	}
	return subject + "\n\n" + explanation + ".\n\n" + trailers, nil
}

func (w *Writer) Unstage(ctx context.Context, b StagingBranch, filePath string) (bool, error) {
	if err := b.validate(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidStagingRequest, err)
	}
	if !isStagingPath(filePath) {
		return false, fmt.Errorf("%w: %s is not a staging file", ErrInvalidStagingRequest, filePath)
	}
	repo, err := w.repos.Repo(ctx, b.Owner, b.Repo, github.WriteGitOps)
	if err != nil {
		return false, err
	}
	var removed bool
	err = w.retryConflicts(ctx, "unstage on "+b.Branch, func() error {
		file, err := repo.GetFile(ctx, filePath, b.Branch)
		if github.HasStatus(err, http.StatusNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		message, err := unstageMessage(filePath, file.Content)
		if err != nil {
			return err
		}
		_, err = repo.DeleteFile(ctx, github.DeleteFileRequest{Path: filePath, Branch: b.Branch, Message: message, SHA: file.SHA})
		switch {
		case github.HasStatus(err, http.StatusNotFound):
			return nil
		case err != nil:
			return err
		}
		removed = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("unstage %s on %s: %w", filePath, b, err)
	}
	if removed {
		w.logger.InfoContext(ctx, "staging run removed", slog.String("branch", b.String()), slog.String("path", filePath))
	}
	return removed, nil
}

func unstageMessage(filePath string, content []byte) (string, error) {
	run, _ := runOfPath(filePath)
	environment := strings.TrimSuffix(path.Base(filePath), ".json")
	var f StagingFile
	if err := json.Unmarshal(content, &f); err != nil || f.App != run.App {
		f = StagingFile{}
	}
	if digest, err := core.ParseDigest(f.Image.Digest); err == nil && validateImageRepository(f.Image.Repository) == nil {
		return stagingMessage("unstage", "Tear down", run, environment, f.Image.Repository, StagingCandidate{Digest: digest})
	}
	if commit := (core.Commit{Repository: f.Source.Repository, SHA: f.Source.Commit}); f.Image == (StagingImage{}) && (len(f.Source.Paths) > 0 || len(f.Images) > 0) && commit.Validate() == nil {
		return stagingMessage("unstage", "Tear down", run, environment, "", StagingCandidate{Commit: commit})
	}
	return stagingMessage("unstage", "Tear down", run, environment, "", StagingCandidate{})
}

func (w *Writer) StagingFiles(ctx context.Context, b StagingBranch) ([]StagedFile, error) {
	if err := b.validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidStagingRequest, err)
	}
	repo, err := w.repos.Repo(ctx, b.Owner, b.Repo, github.WriteGitOps)
	if err != nil {
		return nil, err
	}
	entries, err := repo.ListTree(ctx, b.Branch)
	if errors.Is(err, github.ErrRefNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list staging files on %s: %w", b, err)
	}
	var files []StagedFile
	for _, e := range entries {
		if e.Type != "blob" || !isStagingPath(e.Path) {
			continue
		}
		run, err := runOfPath(e.Path)
		files = append(files, StagedFile{Branch: b, Path: e.Path, Run: run, Valid: err == nil})
	}
	return files, nil
}

func isStagingPath(p string) bool {
	segments := strings.Split(p, "/")
	return len(segments) == 3 && segments[0] == StagingRoot && segments[1] != "" &&
		strings.HasSuffix(segments[2], ".json") && segments[2] != ".json" && validateRelative(p) == nil
}

func runOfPath(p string) (core.StagingRun, error) {
	segments := strings.Split(p, "/")
	if len(segments) != 3 {
		return core.StagingRun{}, fmt.Errorf("%w: %s", core.ErrInvalidStagingRun, p)
	}
	app := segments[1]
	run, err := core.ParseStagingEnvironment(app, strings.TrimSuffix(segments[2], ".json"))
	if err != nil {
		return core.StagingRun{App: app}, err
	}
	return run, nil
}
