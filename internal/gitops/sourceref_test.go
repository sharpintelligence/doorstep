package gitops

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	oldSHA   = "1111111111111111111111111111111111111111"
	blogBase = "github.com/acme/blog//deploy/base?ref="
)

var blogSource = sourceRefEditor{host: "github.com", repository: "acme/blog"}

func TestSourceRefMatches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		url  string
		want bool
	}{
		{"https://github.com/acme/blog//deploy/base?ref=v1", true},
		{"github.com/acme/blog//deploy/base?ref=v1", true},
		{"github.com/acme/blog/deploy/base?ref=v1", true},
		{"github.com/acme/blog?ref=v1", true},
		{"https://github.com/acme/blog.git//deploy/base?ref=v1", true},
		{"git::https://github.com/acme/blog//deploy/base?ref=v1", true},
		{"ssh://git@github.com/acme/blog//deploy/base?ref=v1", true},
		{"ssh://git@github.com:22/acme/blog.git//deploy/base?ref=v1", true},
		{"git@github.com:acme/blog.git//deploy/base?ref=v1", true},
		{"https://GitHub.com/Acme/Blog//deploy/base?ref=v1", true},
		{"https://github.com/acme/blog//deploy/base?timeout=2m&ref=v1", true},
		{"https://github.com/acme/blog//deploy/base", true},
		{"https://github.com/acme/blog-docs//deploy/base?ref=v1", false},
		{"https://github.com/acme/blogs//deploy/base?ref=v1", false},
		{"https://github.com/other/blog//deploy/base?ref=v1", false},
		{"https://gitlab.com/acme/blog//deploy/base?ref=v1", false},
		{"https://github.com.evil.example/acme/blog//deploy/base?ref=v1", false},
		{"file://github.com/acme/blog?ref=v1", false},
		{"../../base", false},
		{"deployment.yaml", false},
		{"github.com/acme", false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			t.Parallel()
			if got := blogSource.matches(tt.url); got != tt.want {
				t.Errorf("matches(%q) = %t, want %t", tt.url, got, tt.want)
			}
		})
	}
}

func TestSourceRefWrite(t *testing.T) {
	t.Parallel()

	runEditCases(t, blogSource, []editCase{
		{
			name: "rewrites the ref of a resource and keeps everything else",
			src: "apiVersion: kustomize.config.k8s.io/v1beta1\n" +
				"kind: Kustomization\n" +
				"resources:\n" +
				"  - namespace.yaml\n" +
				"  - " + blogBase + "v0.4.0   # the app\n" +
				"  - https://github.com/acme/other//base?ref=v9\n" +
				"images:\n" +
				"  - name: ghcr.io/acme/blog\n" +
				"    digest: " + string(digestA) + "\n",
			value: appSHA,
			want: "apiVersion: kustomize.config.k8s.io/v1beta1\n" +
				"kind: Kustomization\n" +
				"resources:\n" +
				"  - namespace.yaml\n" +
				"  - " + blogBase + appSHA + "   # the app\n" +
				"  - https://github.com/acme/other//base?ref=v9\n" +
				"images:\n" +
				"  - name: ghcr.io/acme/blog\n" +
				"    digest: " + string(digestA) + "\n",
		},
		{
			name: "rewrites every resource and component of the source repository",
			src: "resources:\n" +
				"- https://github.com/acme/blog//deploy/base?ref=v1\n" +
				"components:\n" +
				"- github.com/acme/blog/deploy/components/a?ref=v1\n" +
				"- \"git@github.com:acme/blog.git//deploy/components/b?ref=" + oldSHA + "\"\n",
			value: appSHA,
			want: "resources:\n" +
				"- https://github.com/acme/blog//deploy/base?ref=" + appSHA + "\n" +
				"components:\n" +
				"- github.com/acme/blog/deploy/components/a?ref=" + appSHA + "\n" +
				"- \"git@github.com:acme/blog.git//deploy/components/b?ref=" + appSHA + "\"\n",
		},
		{
			name:  "keeps other query parameters in place",
			src:   "resources:\n- 'https://github.com/acme/blog//deploy/base?timeout=2m&ref=v1&submodules=false'\n",
			value: appSHA,
			want:  "resources:\n- 'https://github.com/acme/blog//deploy/base?timeout=2m&ref=" + appSHA + "&submodules=false'\n",
		},
		{
			name:  "rewrites several entries on one line",
			src:   "resources: [\"" + blogBase + "v1\", '" + "github.com/acme/blog//deploy/extra?ref=v22']\n",
			value: appSHA,
			want:  "resources: [\"" + blogBase + appSHA + "\", '" + "github.com/acme/blog//deploy/extra?ref=" + appSHA + "']\n",
		},
		{
			name:  "fills an empty ref",
			src:   "resources:\n- " + blogBase + "\n",
			value: appSHA,
			want:  "resources:\n- " + blogBase + appSHA + "\n",
		},
		{
			name:  "keeps CRLF line endings",
			src:   "resources:\r\n- " + blogBase + "v1\r\n- other.yaml\r\n",
			value: appSHA,
			want:  "resources:\r\n- " + blogBase + appSHA + "\r\n- other.yaml\r\n",
		},
		{
			name:    "no entry of the source repository",
			src:     "resources:\n- ../../base\n- https://github.com/acme/other//base?ref=v1\n",
			value:   appSHA,
			wantErr: ErrPinNotFound,
		},
		{
			name:    "no resources or components",
			src:     "images:\n- name: ghcr.io/acme/blog\n",
			value:   appSHA,
			wantErr: ErrPinNotFound,
		},
		{
			name:    "entry without a ref",
			src:     "resources:\n- https://github.com/acme/blog//deploy/base\n",
			value:   appSHA,
			wantErr: ErrPinNotFound,
		},
		{
			name:    "entry with version instead of ref",
			src:     "resources:\n- https://github.com/acme/blog//deploy/base?version=v1\n",
			value:   appSHA,
			wantErr: ErrPinNotFound,
		},
		{
			name:    "one of two entries without a ref",
			src:     "resources:\n- " + blogBase + "v1\ncomponents:\n- github.com/acme/blog//deploy/c\n",
			value:   appSHA,
			wantErr: ErrPinNotFound,
		},
		{
			name:    "entry with two refs",
			src:     "resources:\n- " + blogBase + "v1&ref=v2\n",
			value:   appSHA,
			wantErr: ErrAmbiguousPin,
		},
		{
			name:    "resources is not a list",
			src:     "resources: " + blogBase + "v1\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
		{
			name:    "entry is an alias",
			src:     "x: &base " + blogBase + "v1\nresources:\n- *base\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
		{
			name:    "entry has an anchor",
			src:     "resources:\n- &base " + blogBase + "v1\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
		{
			name:    "source entry under bases",
			src:     "bases:\n- " + blogBase + "v1\nresources:\n- " + blogBase + "v1\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
		{
			name:    "source entry under generators",
			src:     "generators:\n- github.com/acme/blog//gen?ref=v1\nresources:\n- " + blogBase + "v1\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
		{
			name:    "source entry under transformers",
			src:     "transformers:\n- github.com/acme/blog//tr?ref=v1\nresources:\n- " + blogBase + "v1\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
		{
			name:  "other entries under bases, generators and transformers",
			src:   "bases:\n- github.com/acme/other//b?ref=v1\ngenerators:\n- gen.yaml\ntransformers:\n- tr.yaml\nresources:\n- " + blogBase + "v1\n",
			value: appSHA,
			want:  "bases:\n- github.com/acme/other//b?ref=v1\ngenerators:\n- gen.yaml\ntransformers:\n- tr.yaml\nresources:\n- " + blogBase + appSHA + "\n",
		},
		{
			name:    "entry is a block scalar",
			src:     "resources:\n- >-\n  " + blogBase + "v1\n",
			value:   appSHA,
			wantErr: ErrUnsupportedYAML,
		},
	})
}

func TestSourceRefRead(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{"one entry", "resources:\n- " + blogBase + "v1\n", "v1"},
		{"entries agree", "resources:\n- " + blogBase + "v1\ncomponents:\n- github.com/acme/blog//c?ref=v1\n", "v1"},
		{"entries disagree", "resources:\n- " + blogBase + "v1\ncomponents:\n- github.com/acme/blog//c?ref=v2\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := readValue(blogSource, []byte(tt.src))
			if err != nil || got != tt.want {
				t.Errorf("readValue() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func sourceRefRequest() Request {
	req := deployRequest()
	req.Target.SourceRef = &SourceRef{Host: "github.com", Repository: "acme/blog"}
	return req
}

func overlay(d core.Digest, ref string) string {
	return strings.Replace(kustomization(d), "resources:\n", "resources:\n  - "+blogBase+ref+"\n", 1) +
		"components:\n  - https://github.com/acme/blog//deploy/components/x?ref=" + ref + "\n"
}

func TestPinSourceRefCommit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		seed        string
		req         func() Request
		want        string
		wantChanged bool
		wantErr     error
	}{
		{
			name:        "pins the digest and the ref in one commit",
			seed:        overlay(digestA, "v0.4.0"),
			req:         sourceRefRequest,
			want:        overlay(digestB, appSHA),
			wantChanged: true,
		},
		{
			name:        "inserts the first digest and pins the ref",
			seed:        overlay("", "v0.4.0"),
			req:         sourceRefRequest,
			want:        overlay(digestB, appSHA),
			wantChanged: true,
		},
		{
			name:        "pins the ref when only the ref differs",
			seed:        overlay(digestB, oldSHA),
			req:         sourceRefRequest,
			want:        overlay(digestB, appSHA),
			wantChanged: true,
		},
		{
			name:        "pins the digest when only the digest differs",
			seed:        overlay(digestA, appSHA),
			req:         sourceRefRequest,
			want:        overlay(digestB, appSHA),
			wantChanged: true,
		},
		{
			name: "pins the commit of the deployment a rollback returns to",
			seed: overlay(digestB, appSHA),
			req: func() Request {
				req := rollbackRequest()
				req.Target.SourceRef = &SourceRef{Host: "github.com", Repository: "acme/blog"}
				req.AppCommit.SHA = oldSHA
				return req
			},
			want:        overlay(digestA, oldSHA),
			wantChanged: true,
		},
		{
			name:    "refuses an overlay without a remote entry of the source",
			seed:    kustomization(digestA),
			req:     sourceRefRequest,
			wantErr: ErrPinNotFound,
		},
		{
			name:        "leaves the ref alone when the target does not pin it",
			seed:        overlay(digestA, "v0.4.0"),
			req:         deployRequest,
			want:        overlay(digestB, "v0.4.0"),
			wantChanged: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			seed := f.repo.Seed("main", kustomizationPath, tt.seed)
			puts := f.countPuts("/repos/acme/gitops/contents/")

			got, err := f.writer.Pin(t.Context(), tt.req())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Pin() error = %v, want %v", err, tt.wantErr)
				}
				if head := f.mainSHA(t); head != seed || puts.count.Load() != 0 {
					t.Fatalf("Pin() wrote to main: head %s, puts %d", head, puts.count.Load())
				}
				return
			}
			if err != nil {
				t.Fatalf("Pin() error = %v", err)
			}
			if got.Changed != tt.wantChanged || puts.count.Load() != 1 {
				t.Fatalf("Pin() = %+v after %d writes, want one commit", got, puts.count.Load())
			}
			if content := f.mainFile(t, kustomizationPath); content != tt.want {
				t.Fatalf("file =\n%s\nwant\n%s", content, tt.want)
			}
			head := f.mainSHA(t)

			again, err := f.writer.Pin(t.Context(), tt.req())
			if err != nil || again.Changed || again.Commit.SHA != head || f.mainSHA(t) != head {
				t.Fatalf("second Pin() = %+v, %v; want no new commit on %s", again, err, head)
			}
		})
	}
}

func TestCurrentReadsOnlyTheDigest(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"with source refs":    overlay(digestA, oldSHA),
		"without source refs": kustomization(digestA),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", kustomizationPath, content)
			got, err := f.writer.Current(t.Context(), sourceRefRequest().Target)
			if err != nil {
				t.Fatalf("Current() error = %v", err)
			}
			want := Pinned{Digest: digestA, Value: string(digestA), File: kustomizationPath}
			if got.Images = nil; !reflect.DeepEqual(got, want) {
				t.Fatalf("Current() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestSourceRefReadsBranchOrCommit(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	first := f.repo.Seed("main", kustomizationPath, overlay(digestA, oldSHA))
	f.repo.Commit("main", "hand edit", map[string]string{kustomizationPath: overlay(digestA, "main")})
	target := sourceRefRequest().Target

	for revision, want := range map[string]string{"": "main", first: oldSHA} {
		got, err := f.writer.SourceRef(t.Context(), target, revision)
		if err != nil || got != want {
			t.Errorf("SourceRef(%q) = %q, %v; want %q", revision, got, err, want)
		}
	}

	f.repo.Commit("main", "vendored", map[string]string{kustomizationPath: kustomization(digestA)})
	if _, err := f.writer.SourceRef(t.Context(), target, ""); !errors.Is(err, ErrPinNotFound) {
		t.Errorf("SourceRef() without remote entries error = %v, want ErrPinNotFound", err)
	}
	if _, err := f.writer.SourceRef(t.Context(), deployRequest().Target, ""); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("SourceRef() of a target without the option error = %v, want ErrInvalidRequest", err)
	}
}

func TestPinSourceRefPullRequest(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, overlay(digestA, oldSHA))
	req := sourceRefRequest()
	req.Target.Mode = ModePullRequest

	got, err := f.writer.Pin(t.Context(), req)
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if content := f.mainFile(t, kustomizationPath); content != overlay(digestB, appSHA) {
		t.Fatalf("file =\n%s", content)
	}
}

func TestPinSourceRefPullRequestRewritesTamperedRef(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, overlay(digestA, oldSHA))
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == "/repos/acme/gitops/pulls/1" && once.CompareAndSwap(false, true) {
			f.repo.Commit(headBranch, "sneaky", map[string]string{kustomizationPath: overlay(digestB, "main")})
		}
	})
	req := sourceRefRequest()
	req.Target.Mode = ModePullRequest

	got, err := f.writer.Pin(t.Context(), req)
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if content := f.mainFile(t, kustomizationPath); content != overlay(digestB, appSHA) || strings.Contains(content, "ref=main") {
		t.Fatalf("file =\n%s", content)
	}
}

func TestSourceRefTargetValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Target)
		want   string
	}{
		{"kustomize target", func(*Target) {}, ""},
		{"yaml target", func(t *Target) { t.Kustomize, t.YAML = nil, yamlRequest(FormatDigest).Target.YAML }, "kustomize target"},
		{"missing host", func(t *Target) { t.SourceRef.Host = "" }, "host name"},
		{"host with a port", func(t *Target) { t.SourceRef.Host = "github.com:443" }, "host name"},
		{"bad repository", func(t *Target) { t.SourceRef.Repository = "blog" }, "owner/name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			target := sourceRefRequest().Target
			target.SourceRef = &SourceRef{Host: "github.com", Repository: "acme/blog"}
			tt.mutate(&target)
			err := target.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}
