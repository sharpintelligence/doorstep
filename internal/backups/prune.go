package backups

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/kube"
)

var ErrCurrentNotListed = errors.New("current backup is not among the listed backups")

type Prune struct {
	Namespace string
	Cluster   string
	Current   string
	Selector  map[string]string
	Keep      int
}

type PruneResult struct {
	Deleted []string
	Skipped string
}

func (r *Runner) Prune(ctx context.Context, p Prune) (PruneResult, error) {
	if err := p.validate(); err != nil {
		return PruneResult{}, err
	}
	if p.Keep == 0 {
		return PruneResult{Skipped: "keep is 0"}, nil
	}
	collection := Run{Kind: KindCNPG, Namespace: p.Namespace}.collection()
	var list struct {
		Items []listedBackup `json:"items"`
	}
	if err := r.client.Get(ctx, collection, url.Values{"labelSelector": {p.selector()}}, &list); err != nil {
		return PruneResult{}, fmt.Errorf("list Backups in %s: %w", p.Namespace, err)
	}
	current := slices.IndexFunc(list.Items, func(b listedBackup) bool { return b.Metadata.Name == p.Current })
	if current < 0 {
		return PruneResult{}, fmt.Errorf("current Backup %s/%s: %w", p.Namespace, p.Current, ErrCurrentNotListed)
	}
	if method := list.Items[current].Spec.Method; !prunableMethod(method) {
		return PruneResult{Skipped: "method " + orUnset(method) + " is not pruned"}, nil
	}
	candidates := slices.DeleteFunc(list.Items, func(b listedBackup) bool { return !p.prunable(b) })
	slices.SortStableFunc(candidates, func(a, b listedBackup) int {
		return cmp.Or(b.Metadata.CreationTimestamp.Compare(a.Metadata.CreationTimestamp), strings.Compare(b.Metadata.Name, a.Metadata.Name))
	})
	var (
		result PruneResult
		errs   []error
	)
	for i, b := range candidates {
		if i < p.Keep || b.Metadata.Name == p.Current {
			continue
		}
		path := collection + "/" + url.PathEscape(b.Metadata.Name)
		err := r.client.Delete(ctx, path, deleteOptions{PropagationPolicy: "Orphan", Preconditions: preconditions{UID: b.Metadata.UID}})
		switch {
		case kube.IsNotFound(err):
		case err != nil:
			errs = append(errs, fmt.Errorf("delete Backup %s/%s: %w", p.Namespace, b.Metadata.Name, err))
		default:
			result.Deleted = append(result.Deleted, b.Metadata.Name)
		}
	}
	return result, errors.Join(errs...)
}

func (p Prune) validate() error {
	for _, s := range []string{p.Namespace, p.Cluster, p.Current} {
		if s == "" || s == "." || s == ".." || strings.Contains(s, "/") {
			return fmt.Errorf("backups: invalid prune of %q/%q keeping %q", p.Namespace, p.Cluster, p.Current)
		}
	}
	if p.Keep < 0 {
		return fmt.Errorf("backups: keep %d is negative", p.Keep)
	}
	if len(p.Selector) == 0 {
		return errors.New("backups: pruning needs a label selector")
	}
	for key, value := range p.Selector {
		if key == "" || value == "" || strings.ContainsAny(key+value, ",=!() ") {
			return fmt.Errorf("backups: invalid selector label %q=%q", key, value)
		}
	}
	return nil
}

func (p Prune) selector() string {
	keys := slices.Sorted(maps.Keys(p.Selector))
	parts := make([]string, len(keys))
	for i, key := range keys {
		parts[i] = key + "=" + p.Selector[key]
	}
	return strings.Join(parts, ",")
}

func (p Prune) prunable(b listedBackup) bool {
	for key, want := range p.Selector {
		if b.Metadata.Labels[key] != want {
			return false
		}
	}
	return b.Metadata.UID != "" &&
		b.Metadata.DeletionTimestamp == nil &&
		b.Spec.Cluster.Name == p.Cluster &&
		b.Status.Phase == phaseCompleted &&
		prunableMethod(b.Spec.Method)
}

func prunableMethod(method string) bool {
	return method == pluginMethod || method == barmanMethod
}

func orUnset(s string) string {
	if s == "" {
		return "unset"
	}
	return s
}

type listedBackup struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
		DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
		Labels            map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Cluster localReference `json:"cluster"`
		Method  string         `json:"method"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type deleteOptions struct {
	PropagationPolicy string        `json:"propagationPolicy"`
	Preconditions     preconditions `json:"preconditions"`
}

type preconditions struct {
	UID string `json:"uid"`
}
