package core

import (
	"reflect"
	"strings"
	"testing"
)

func TestContentVersion(t *testing.T) {
	t.Parallel()

	a := Content{"apps/ntfy/Chart.yaml": strings.Repeat("a", 40), "apps/ntfy/values.yaml": strings.Repeat("b", 40)}
	same := Content{"apps/ntfy/values.yaml": strings.Repeat("b", 40), "apps/ntfy/Chart.yaml": strings.Repeat("a", 40)}
	renamed := Content{"apps/ntfy/chart.yaml": strings.Repeat("a", 40), "apps/ntfy/values.yaml": strings.Repeat("b", 40)}
	if a.Version() != same.Version() {
		t.Error("the same files give different versions")
	}
	if a.Version() == renamed.Version() || a.Version() == (Content{}).Version() {
		t.Error("different files give the same version")
	}
	if err := ValidateContentVersion(a.Version()); err != nil {
		t.Errorf("ValidateContentVersion(%q) = %v", a.Version(), err)
	}
	if err := ValidateContentVersion("abc"); err == nil {
		t.Error("ValidateContentVersion accepted a short version")
	}
}

func TestContentChangeAndHolds(t *testing.T) {
	t.Parallel()

	kept := Content{"chart": strings.Repeat("1", 40), "values": strings.Repeat("2", 40), "old": strings.Repeat("3", 40)}
	bad := Content{"chart": strings.Repeat("4", 40), "values": strings.Repeat("2", 40), "new": strings.Repeat("5", 40)}
	files := ContentChange(kept, bad)
	want := []BlockFile{{Path: "chart", Blob: strings.Repeat("4", 40)}, {Path: "new", Blob: strings.Repeat("5", 40)}, {Path: "old"}}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("ContentChange() = %+v, want %+v", files, want)
	}
	block := Block{Files: files}
	tests := []struct {
		name    string
		content Content
		want    bool
	}{
		{name: "the blocked content", content: bad, want: true},
		{name: "an unrelated change beside it", content: Content{"chart": strings.Repeat("4", 40), "values": strings.Repeat("6", 40), "new": strings.Repeat("5", 40)}, want: true},
		{name: "one blocked file changed", content: Content{"chart": strings.Repeat("7", 40), "new": strings.Repeat("5", 40)}},
		{name: "a deleted file back", content: Content{"chart": strings.Repeat("4", 40), "new": strings.Repeat("5", 40), "old": strings.Repeat("3", 40)}},
		{name: "the kept content", content: kept},
	}
	for _, tt := range tests {
		if got := block.Holds(tt.content); got != tt.want {
			t.Errorf("%s: Holds() = %v, want %v", tt.name, got, tt.want)
		}
	}
	if (Block{}).Holds(bad) {
		t.Error("a block without files holds content")
	}
}

func TestContentBlockValidate(t *testing.T) {
	t.Parallel()

	valid := Block{
		Target:    Target{App: "ntfy", Environment: "production"},
		Commit:    Commit{Repository: "acme/homelab", SHA: testBlockSHA},
		Files:     []BlockFile{{Path: "apps/ntfy/Chart.yaml", Blob: strings.Repeat("a", 40)}, {Path: "apps/ntfy/old.yaml"}},
		CreatedBy: "system:doorstep",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	tests := map[string]func(*Block){
		"with a digest":  func(b *Block) { b.Digest = testBlockDigest },
		"without commit": func(b *Block) { b.Commit = Commit{} },
		"bad blob":       func(b *Block) { b.Files[0].Blob = "abc" },
		"absolute path":  func(b *Block) { b.Files[0].Path = "/etc/passwd" },
		"empty path":     func(b *Block) { b.Files[1].Path = "" },
	}
	for name, mutate := range tests {
		b := valid
		b.Files = append([]BlockFile(nil), valid.Files...)
		mutate(&b)
		if err := b.Validate(); err == nil {
			t.Errorf("%s: Validate() accepted %+v", name, b)
		}
	}
	err := (&BlockedError{Block: valid}).Error()
	if !strings.HasSuffix(err, "; it still has the blocked content of apps/ntfy/Chart.yaml, apps/ntfy/old.yaml") {
		t.Errorf("BlockedError = %q, want it to name the files", err)
	}
}
