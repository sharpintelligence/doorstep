package gitops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const refParam = "ref="

var (
	remoteLists     = []string{"resources", "components"}
	unpinnableLists = []string{"bases", "generators", "transformers"}
)

type sourceRefEditor struct {
	host       string
	repository string
}

type remoteEntry struct {
	node   *yaml.Node
	prefix string
	ref    string
	suffix string
}

func (s sourceRefEditor) entries(docs []*yaml.Node) ([]remoteEntry, error) {
	var out []remoteEntry
	for _, doc := range docs {
		root := documentRoot(doc)
		if root == nil || root.Kind != yaml.MappingNode {
			continue
		}
		if err := s.refuseUnpinnable(root); err != nil {
			return nil, err
		}
		for _, key := range remoteLists {
			_, list, err := mappingValue(root, key)
			if err != nil {
				return nil, err
			}
			if list == nil || list.ShortTag() == "!!null" {
				continue
			}
			if list.Kind != yaml.SequenceNode {
				return nil, fmt.Errorf("%w: %s on line %d is not a list", ErrUnsupportedYAML, key, list.Line)
			}
			for _, item := range list.Content {
				if item.Kind == yaml.AliasNode {
					return nil, fmt.Errorf("%w: %s entry on line %d is an alias", ErrUnsupportedYAML, key, item.Line)
				}
				if item.Kind != yaml.ScalarNode || !s.matches(item.Value) {
					continue
				}
				entry, err := splitRef(item)
				if err != nil {
					return nil, err
				}
				out = append(out, entry)
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no resources or components entry is a remote URL of %s/%s", ErrPinNotFound, s.host, s.repository)
	}
	return out, nil
}

func (s sourceRefEditor) refuseUnpinnable(root *yaml.Node) error {
	for _, key := range unpinnableLists {
		_, list, err := mappingValue(root, key)
		if err != nil {
			return err
		}
		if list == nil || list.Kind != yaml.SequenceNode {
			continue
		}
		for _, item := range list.Content {
			if item.Kind == yaml.ScalarNode && s.matches(item.Value) {
				return fmt.Errorf("%w: %s entry %q on line %d cannot be pinned; move it to resources or components", ErrUnsupportedYAML, key, item.Value, item.Line)
			}
		}
	}
	return nil
}

func (s sourceRefEditor) value(docs []*yaml.Node) (string, error) {
	entries, err := s.entries(docs)
	if err != nil {
		return "", err
	}
	for _, e := range entries[1:] {
		if e.ref != entries[0].ref {
			return "", nil
		}
	}
	return entries[0].ref, nil
}

func (s sourceRefEditor) splice(src []byte, docs []*yaml.Node, value string) ([]byte, int, error) {
	entries, err := s.entries(docs)
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(entries, func(a, b remoteEntry) int {
		return cmp.Or(cmp.Compare(b.node.Line, a.node.Line), cmp.Compare(b.node.Column, a.node.Column))
	})
	out := src
	for _, e := range entries {
		if out, err = replaceScalar(out, e.node, e.prefix+value+e.suffix, safeURL); err != nil {
			return nil, 0, err
		}
	}
	return out, 0, nil
}

func (s sourceRefEditor) matches(raw string) bool {
	host, repoPath, ok := remoteLocation(raw)
	if !ok {
		return false
	}
	owner, rest, _ := strings.Cut(strings.TrimLeft(repoPath, "/"), "/")
	name, _, _ := strings.Cut(rest, "/")
	name = strings.TrimSuffix(name, ".git")
	return strings.EqualFold(host, s.host) && strings.EqualFold(owner+"/"+name, s.repository)
}

func remoteLocation(raw string) (string, string, bool) {
	location, _, _ := strings.Cut(raw, "?")
	location = strings.TrimPrefix(location, "git::")
	scheme, rest, hasScheme := strings.Cut(location, "://")
	if hasScheme {
		switch strings.ToLower(scheme) {
		case "https", "http", "ssh", "git":
		default:
			return "", "", false
		}
		location = rest
	}
	authority, repoPath, _ := strings.Cut(location, "/")
	if !hasScheme && strings.Contains(authority, ":") {
		authority, repoPath, _ = strings.Cut(location, ":")
	}
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		authority = authority[i+1:]
	}
	if hasScheme {
		authority, _, _ = strings.Cut(authority, ":")
	}
	return authority, repoPath, authority != ""
}

func splitRef(node *yaml.Node) (remoteEntry, error) {
	raw := node.Value
	base, query, _ := strings.Cut(raw, "?")
	entry := remoteEntry{node: node}
	found := false
	offset := len(base) + 1
	for param := range strings.SplitSeq(query, "&") {
		if strings.HasPrefix(param, refParam) {
			if found {
				return remoteEntry{}, fmt.Errorf("%w: %q on line %d has more than one ref", ErrAmbiguousPin, raw, node.Line)
			}
			found = true
			start, end := offset+len(refParam), offset+len(param)
			entry.prefix, entry.ref, entry.suffix = raw[:start], raw[start:end], raw[end:]
		}
		offset += len(param) + 1
	}
	if !found {
		return remoteEntry{}, fmt.Errorf("%w: %q on line %d has no ref query parameter to pin", ErrPinNotFound, raw, node.Line)
	}
	return entry, nil
}
