package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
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
	PinSourceRef    bool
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
	if err := validateImageRepository(t.ImageRepository); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

type StagingFile struct {
	App         string         `json:"app"`
	Deployment  int64          `json:"deployment"`
	Environment string         `json:"environment"`
	Nonce       string         `json:"nonce"`
	Namespace   string         `json:"namespace"`
	Image       StagingImage   `json:"image"`
	Overlay     StagingOverlay `json:"overlay"`
	Source      StagingSource  `json:"source"`
}

type StagingCandidate struct {
	Digest core.Digest
	Commit core.Commit
}

func (c StagingCandidate) validate() error {
	return errors.Join(c.Digest.Validate(), c.Commit.Validate())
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
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	PinRef     bool   `json:"pin_ref"`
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
	if err := errors.Join(t.Validate(), run.Validate(), candidate.validate()); err != nil {
		return Staged{}, fmt.Errorf("%w: %w", ErrInvalidStagingRequest, err)
	}
	repo, err := w.repos.Repo(ctx, t.Owner, t.Repo)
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
		revision, err := repo.BranchSHA(ctx, t.GitOpsBranch)
		if err != nil {
			return fmt.Errorf("read the head of %s: %w", t.GitOpsBranch, err)
		}
		content, err := stagingFile(t, run, candidate, revision)
		if err != nil {
			return err
		}
		message, err := stagingMessage("stage", "Stage", run.App, run.Deployment, run.Environment(), t.ImageRepository, candidate.Digest)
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

func checkStagingFile(content []byte, run core.StagingRun, candidate StagingCandidate) error {
	var f StagingFile
	if err := json.Unmarshal(content, &f); err != nil {
		return fmt.Errorf("%w: the existing file is not a staging file: %w", ErrStagingFileMismatch, err)
	}
	if f.App != run.App || f.Deployment != int64(run.Deployment) || f.Nonce != run.Nonce || f.Image.Digest != string(candidate.Digest) {
		return fmt.Errorf("%w: it stages %s of deployment %d (nonce %q), not %s of deployment %d",
			ErrStagingFileMismatch, f.Image.Digest, f.Deployment, f.Nonce, candidate.Digest, run.Deployment)
	}
	if f.Source.Commit != "" && f.Source.Commit != candidate.Commit.SHA {
		return fmt.Errorf("%w: it stages commit %s, not %s", ErrStagingFileMismatch, f.Source.Commit, candidate.Commit.SHA)
	}
	return nil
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
		Image: StagingImage{
			Repository: t.ImageRepository,
			Digest:     string(candidate.Digest),
			Reference:  t.ImageRepository + "@" + string(candidate.Digest),
		},
		Overlay: StagingOverlay{Repository: t.Owner + "/" + t.Repo, Path: t.Overlay, Revision: revision},
		Source:  StagingSource{Repository: candidate.Commit.Repository, Commit: candidate.Commit.SHA, PinRef: t.PinSourceRef},
	}
	content, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode staging file: %w", err)
	}
	return append(content, '\n'), nil
}

func stagingMessage(verb, title, app string, id core.DeploymentID, environment, image string, digest core.Digest) (string, error) {
	trailers, err := Trailers{App: app, Deployment: id, Image: image, Digest: digest}.Format()
	if err != nil {
		return "", err
	}
	subject := verb + "(" + app + "): " + environment
	if image != "" && digest != "" {
		subject = verb + "(" + app + "): " + image + "@" + string(digest)[:min(len(digest), shortDigestLength)]
	}
	explanation := title + " staging environment " + environment
	if id > 0 {
		explanation += " of deployment " + strconv.FormatInt(int64(id), 10)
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
	repo, err := w.repos.Repo(ctx, b.Owner, b.Repo)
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
	digest, err := core.ParseDigest(f.Image.Digest)
	if err != nil || validateImageRepository(f.Image.Repository) != nil {
		return stagingMessage("unstage", "Tear down", run.App, run.Deployment, environment, "", "")
	}
	return stagingMessage("unstage", "Tear down", run.App, run.Deployment, environment, f.Image.Repository, digest)
}

func (w *Writer) StagingFiles(ctx context.Context, b StagingBranch) ([]StagedFile, error) {
	if err := b.validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidStagingRequest, err)
	}
	repo, err := w.repos.Repo(ctx, b.Owner, b.Repo)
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
