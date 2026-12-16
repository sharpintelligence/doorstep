package githubtest

import (
	"bytes"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const noCommitSHA = "0000000000000000000000000000000000000000"

// Account is a GitHub account as the API names it on commits, pull requests and pushes.
type Account struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// CommitIdentity is what GitHub reports about who made a commit.
type CommitIdentity struct {
	Author    Account
	Committer Account
	Verified  bool
}

type branchUpdate struct {
	kind   string
	before string
	after  string
	actor  Account
}

func (r *Repo) IdentifyCommit(sha string, identity CommitIdentity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.commits[sha]; ok {
		c.identity = &identity
	}
}

// RecordBranchCreation adds the creation of a branch at sha to its activity.
func (r *Repo) RecordBranchCreation(branch, sha string, actor Account) {
	r.RecordBranchUpdate(branch, "branch_creation", noCommitSHA, sha, actor)
}

// RecordBranchUpdate adds the newest change of a branch to its activity.
func (r *Repo) RecordBranchUpdate(branch, kind, before, after string, actor Account) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activity == nil {
		r.activity = make(map[string][]branchUpdate)
	}
	r.activity[branch] = append(r.activity[branch], branchUpdate{kind: kind, before: before, after: after, actor: actor})
}

func (r *Repo) ForgetBranchActivity(branch string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.activity, branch)
}

func (r *Repo) SetPullAuthor(number int, author Account) {
	r.updatePull(number, func(p *fakePull) { p.author = author })
}

func (r *Repo) SetPullDraft(number int, draft bool) {
	r.updatePull(number, func(p *fakePull) { p.draft = draft })
}

func (r *Repo) SetPullBase(number int, base string) {
	r.updatePull(number, func(p *fakePull) { p.base = base })
}

func (r *Repo) SetPullText(number int, title, body string) {
	r.updatePull(number, func(p *fakePull) { p.title, p.body = title, body })
}

// MergePull squash-merges a pull request the way a person does on the website.
func (r *Repo) MergePull(number int, message string) {
	r.updatePull(number, func(p *fakePull) {
		base, head := r.branches[p.base], r.headLocked(p)
		if tree, ok := r.mergeLocked(base, head); ok {
			r.finishMergeLocked(p, head, r.newCommitLocked(message, []string{base}, tree))
		}
	})
}

// FailPullReads makes reads of single pull requests fail.
func (r *Repo) FailPullReads(fail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failPullReads = fail
}

func (r *Repo) finishMergeLocked(p *fakePull, head string, c *fakeCommit) {
	r.branches[p.base] = c.sha
	p.headSHA = head
	p.state = "closed"
	p.merged = true
	p.mergeCommit = c.sha
}

// SetChangedFiles overrides the number of changed files the pull request reports.
func (r *Repo) SetChangedFiles(number, changedFiles int) {
	r.updatePull(number, func(p *fakePull) { p.changedFiles = &changedFiles })
}

// HoldTestMerge keeps the pull request's current test merge, or none at all, however its branches move.
func (r *Repo) HoldTestMerge(number int, computed bool) {
	r.updatePull(number, func(p *fakePull) {
		held := ""
		if computed {
			held = r.testMergeLocked(p)
		}
		p.heldTestMerge = &held
	})
}

// ChangeTestMerge makes the pull request's test merge also write files, as a merge that follows a rename on the base does.
func (r *Repo) ChangeTestMerge(number int, files map[string]string) {
	r.updatePull(number, func(p *fakePull) {
		merge := r.commits[r.testMergeLocked(p)]
		tree := maps.Clone(merge.files)
		for path, content := range files {
			tree[path] = []byte(content)
		}
		p.heldTestMerge = &r.newCommitLocked(merge.message, merge.parents, tree).sha
	})
}

func (r *Repo) updatePull(number int, update func(*fakePull)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.pullLocked(number); p != nil {
		update(p)
	}
}

func (r *Repo) testMergeLocked(p *fakePull) string {
	if p.heldTestMerge != nil {
		return *p.heldTestMerge
	}
	base, head := r.branches[p.base], r.headLocked(p)
	key := base + "..." + head
	if sha, ok := r.testMerges[key]; ok {
		return sha
	}
	tree, ok := r.mergeLocked(base, head)
	if !ok {
		return ""
	}
	if r.testMerges == nil {
		r.testMerges = make(map[string]string)
	}
	c := r.newCommitLocked("Merge "+head+" into "+base, []string{base, head}, tree)
	r.testMerges[key] = c.sha
	return c.sha
}

func (r *Repo) describeOpenPullLocked(p *fakePull, out map[string]any) {
	sha := r.testMergeLocked(p)
	_, clean := r.mergeLocked(r.branches[p.base], r.headLocked(p))
	if sha != "" {
		out["merge_commit_sha"] = sha
	}
	if sha != "" || !clean {
		out["mergeable"] = clean
	}
}

func (r *Repo) handleActivity(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	query := req.URL.Query()
	branch := strings.TrimPrefix(query.Get("ref"), "refs/heads/")
	updates := slices.Clone(r.activity[branch])
	slices.Reverse(updates)
	perPage := defaultPerPage
	if n, err := strconv.Atoi(query.Get("per_page")); err == nil && n > 0 {
		perPage = min(n, maxPerPage)
	}
	out := []map[string]any{}
	for _, u := range updates[:min(len(updates), perPage)] {
		out = append(out, map[string]any{
			"activity_type": u.kind,
			"before":        u.before,
			"after":         u.after,
			"ref":           "refs/heads/" + branch,
			"actor":         u.actor,
		})
	}
	WriteJSON(w, http.StatusOK, out)
}

func diffFiles(before, after map[string][]byte) []any {
	var removed []string
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if _, kept := after[name]; !kept {
			removed = append(removed, name)
		}
	}
	files := []any{}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		old, existed := before[name]
		if existed {
			if !bytes.Equal(old, after[name]) {
				files = append(files, map[string]string{"filename": name, "status": "modified"})
			}
			continue
		}
		source := slices.IndexFunc(removed, func(candidate string) bool { return bytes.Equal(before[candidate], after[name]) })
		if source < 0 {
			files = append(files, map[string]string{"filename": name, "status": "added"})
			continue
		}
		files = append(files, map[string]string{"filename": name, "status": "renamed", "previous_filename": removed[source]})
		removed = slices.Delete(removed, source, source+1)
	}
	for _, name := range removed {
		files = append(files, map[string]string{"filename": name, "status": "removed"})
	}
	return files
}
