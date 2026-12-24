package githubtest

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

const treeMode = "040000"

type fakeTree struct {
	files map[string][]byte
}

func (r *Repo) Tree(sha string) (map[string]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.resolveLocked(sha)
	if !ok {
		return nil, false
	}
	out := make(map[string]string, len(c.files))
	for path, content := range c.files {
		out[path] = string(content)
	}
	return out, true
}

func (r *Repo) treeLocked(files map[string][]byte) string {
	var b strings.Builder
	for _, path := range slices.Sorted(maps.Keys(files)) {
		b.WriteString(path)
		b.WriteByte(0)
		b.WriteString(blobSHA(files[path]))
		b.WriteByte(0)
		r.blobs[blobSHA(files[path])] = files[path]
	}
	sha := objectID([]byte("tree\x00" + b.String()))
	r.trees[sha] = &fakeTree{files: files}
	return sha
}

func subtree(files map[string][]byte, dir string) map[string][]byte {
	out := map[string][]byte{}
	for path, content := range files {
		if rest, ok := strings.CutPrefix(path, dir+"/"); ok {
			out[rest] = content
		}
	}
	return out
}

func gitCommitJSON(r *Repo, c *fakeCommit) map[string]any {
	parents := make([]map[string]string, 0, len(c.parents))
	for _, p := range c.parents {
		parents = append(parents, map[string]string{"sha": p})
	}
	return map[string]any{
		"sha":       c.sha,
		"message":   c.message,
		"tree":      map[string]string{"sha": r.treeLocked(c.files)},
		"parents":   parents,
		"committer": map[string]string{"date": c.committed.UTC().Format(time.RFC3339)},
	}
}

func (r *Repo) handleGetGitCommit(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.commits[req.PathValue("sha")]
	if !ok {
		WriteError(w, http.StatusNotFound, "Not Found")
		return
	}
	WriteJSON(w, http.StatusOK, gitCommitJSON(r, c))
}

func (r *Repo) handleCreateGitCommit(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		WriteError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tree, ok := r.trees[body.Tree]
	if body.Tree == emptyTreeSHA {
		tree, ok = &fakeTree{files: map[string][]byte{}}, true
	}
	if !ok || body.Message == "" {
		WriteError(w, http.StatusUnprocessableEntity, "Tree SHA does not exist")
		return
	}
	for _, p := range body.Parents {
		if _, ok := r.commits[p]; !ok {
			WriteError(w, http.StatusUnprocessableEntity, "Parent SHA does not exist or is not a commit object")
			return
		}
	}
	c := r.newCommitLocked(body.Message, slices.Clone(body.Parents), maps.Clone(tree.files))
	WriteJSON(w, http.StatusCreated, gitCommitJSON(r, c))
}

func (r *Repo) handleGetTree(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref := req.PathValue("ref")
	tree, ok := r.trees[ref]
	if !ok {
		c, found := r.resolveLocked(ref)
		if !found {
			WriteError(w, http.StatusNotFound, "Not Found")
			return
		}
		tree = &fakeTree{files: c.files}
	}
	if req.URL.Query().Get("recursive") != "" {
		WriteJSON(w, http.StatusOK, map[string]any{"sha": ref, "tree": recursiveEntries(tree.files), "truncated": false})
		return
	}
	entries := []map[string]string{}
	dirs := map[string]bool{}
	for _, path := range slices.Sorted(maps.Keys(tree.files)) {
		name, _, nested := strings.Cut(path, "/")
		switch {
		case !nested:
			entries = append(entries, map[string]string{"path": name, "mode": "100644", "type": "blob", "sha": blobSHA(tree.files[path])})
		case !dirs[name]:
			dirs[name] = true
			entries = append(entries, map[string]string{"path": name, "mode": treeMode, "type": "tree", "sha": r.treeLocked(subtree(tree.files, name))})
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"sha": ref, "tree": entries, "truncated": false})
}

func (r *Repo) handleGetBlob(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sha := req.PathValue("sha")
	content, ok := r.blobs[sha]
	if !ok {
		WriteError(w, http.StatusNotFound, "Not Found")
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"sha": sha, "size": len(content), "encoding": "base64", "content": wrapBase64(content)})
}

func recursiveEntries(files map[string][]byte) []map[string]string {
	entries := []map[string]string{}
	dirs := map[string]bool{}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		for dir := range parentDirs(path) {
			if !dirs[dir] {
				dirs[dir] = true
				entries = append(entries, map[string]string{"path": dir, "mode": treeMode, "type": "tree", "sha": objectID([]byte("tree " + dir))})
			}
		}
		entries = append(entries, map[string]string{"path": path, "mode": "100644", "type": "blob", "sha": blobSHA(files[path])})
	}
	return entries
}

func (r *Repo) handleCreateTree(w http.ResponseWriter, req *http.Request) {
	var body struct {
		BaseTree string `json:"base_tree"`
		Tree     []struct {
			Path    string  `json:"path"`
			Mode    string  `json:"mode"`
			Type    string  `json:"type"`
			SHA     *string `json:"sha"`
			Content *string `json:"content"`
		} `json:"tree"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		WriteError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	files := map[string][]byte{}
	if body.BaseTree != "" {
		base, ok := r.trees[body.BaseTree]
		if !ok {
			WriteError(w, http.StatusUnprocessableEntity, "base_tree is not a valid tree oid")
			return
		}
		files = maps.Clone(base.files)
	}
	for _, e := range body.Tree {
		for path := range files {
			if path == e.Path || strings.HasPrefix(path, e.Path+"/") {
				delete(files, path)
			}
		}
		switch {
		case e.Content != nil:
			files[e.Path] = []byte(*e.Content)
		case e.SHA == nil:
		case e.Type == "tree":
			sub, ok := r.trees[*e.SHA]
			if !ok {
				WriteError(w, http.StatusUnprocessableEntity, "tree.sha "+*e.SHA+" is not a valid tree")
				return
			}
			for path, content := range sub.files {
				files[e.Path+"/"+path] = content
			}
		default:
			content, ok := r.blobs[*e.SHA]
			if !ok {
				WriteError(w, http.StatusUnprocessableEntity, "tree.sha "+*e.SHA+" is not a valid blob")
				return
			}
			files[e.Path] = content
		}
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"sha": r.treeLocked(files)})
}
