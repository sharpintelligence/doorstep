package gitops

import (
	"context"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const commitWriteTimeout = 30 * time.Second

func (w *Writer) pinCommit(ctx context.Context, repo *github.Repo, req Request) (Result, error) {
	t := req.Target
	desired := req.desired()
	var result Result
	err := w.retryConflicts(ctx, "commit to "+t.Branch, func() error {
		file, current, err := w.load(ctx, repo, t, t.Branch)
		if err != nil {
			return err
		}
		if current.equal(desired) {
			result, err = w.alreadyPinned(ctx, repo, req, file.Path)
			return err
		}
		if !req.Repin {
			if err := w.checkNotOverwritten(ctx, repo, req, file.Path); err != nil {
				return err
			}
		}
		replacing, previous := req.replacing(current)
		edited, err := writePin(t, file.Content, desired)
		if err != nil {
			return err
		}
		subject, body, err := w.message(replacing, previous)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitWriteTimeout)
		defer cancel()
		sha, err := repo.PutFile(writeCtx, github.PutFileRequest{
			Path:    file.Path,
			Branch:  t.Branch,
			Message: subject + "\n\n" + body,
			Content: edited,
			SHA:     file.SHA,
		})
		if err != nil {
			return err
		}
		result = Result{Commit: core.Commit{Repository: repo.FullName(), SHA: sha}, Previous: previous, Images: replacing.Images, Changed: true}
		return nil
	})
	return result, err
}
