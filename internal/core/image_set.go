package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	MinImages = 2
	MaxImages = 10
)

type DeployedImage struct {
	Repository     string `json:"repository"`
	Tag            string `json:"tag"`
	Digest         Digest `json:"digest"`
	PreviousDigest Digest `json:"previous_digest,omitempty"`
}

func (i DeployedImage) Reference() string {
	return i.Repository + "@" + string(i.Digest)
}

type ImageSet []DeployedImage

func (s ImageSet) Digest() Digest {
	return s.digestOf(func(i DeployedImage) Digest { return i.Digest })
}

func (s ImageSet) PreviousDigest() Digest {
	return s.digestOf(func(i DeployedImage) Digest { return i.PreviousDigest })
}

func (s ImageSet) digestOf(digest func(DeployedImage) Digest) Digest {
	if len(s) == 0 {
		return ""
	}
	lines := make([]string, 0, len(s))
	for _, i := range s {
		d := digest(i)
		if d == "" {
			return ""
		}
		lines = append(lines, i.Repository+"@"+string(d)+"\n")
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte("doorstep images\n" + strings.Join(lines, "")))
	return Digest(digestAlgorithm + hex.EncodeToString(sum[:]))
}

func (s ImageSet) Repositories() []string {
	repositories := make([]string, 0, len(s))
	for _, i := range s {
		repositories = append(repositories, i.Repository)
	}
	slices.Sort(repositories)
	return repositories
}

func (s ImageSet) Of(repository string) (DeployedImage, bool) {
	for _, i := range s {
		if i.Repository == repository {
			return i, true
		}
	}
	return DeployedImage{}, false
}

func (s ImageSet) Unpinned() ImageSet {
	out := slices.Clone(s)
	for i := range out {
		out[i].PreviousDigest = ""
	}
	return out
}

func (s ImageSet) Validate() error {
	if len(s) == 0 {
		return nil
	}
	var errs []error
	if len(s) < MinImages || len(s) > MaxImages {
		errs = append(errs, fmt.Errorf("a set of images holds %d to %d images, got %d", MinImages, MaxImages, len(s)))
	}
	seen := make(map[string]bool, len(s))
	for _, i := range s {
		if strings.TrimSpace(i.Repository) == "" {
			errs = append(errs, errors.New("image repository must not be empty"))
		} else if seen[i.Repository] {
			errs = append(errs, fmt.Errorf("image %s is listed twice", i.Repository))
		}
		seen[i.Repository] = true
		errs = append(errs, prefixError("image "+i.Repository+" tag", ValidateCommitSHA(i.Tag)), prefixError("image "+i.Repository, i.Digest.Validate()))
		if i.PreviousDigest != "" {
			errs = append(errs, prefixError("image "+i.Repository+" previous digest", i.PreviousDigest.Validate()))
		}
	}
	return errors.Join(errs...)
}

func (d Deployment) Deployed() ImageSet {
	switch {
	case len(d.Images) > 0:
		return d.Images
	case d.Digest == "":
		return nil
	}
	return ImageSet{{Repository: d.Image.Repository, Tag: d.Image.Tag, Digest: d.Digest, PreviousDigest: d.PreviousDigest}}
}

func (d Deployment) Digests() []Digest {
	if len(d.Images) == 0 {
		if d.Digest == "" {
			return nil
		}
		return []Digest{d.Digest}
	}
	digests := []Digest{d.Digest}
	for _, i := range d.Images {
		digests = append(digests, i.Digest)
	}
	return digests
}

func (d Deployment) NewDigests() []Digest {
	var changed, all []Digest
	for _, i := range d.Deployed() {
		all = append(all, i.Digest)
		if i.Digest != i.PreviousDigest {
			changed = append(changed, i.Digest)
		}
	}
	if len(changed) == 0 {
		return all
	}
	return changed
}

func (d Deployment) ReplacedDigests() []Digest {
	var replaced []Digest
	for _, i := range d.Deployed() {
		if i.PreviousDigest != "" && i.PreviousDigest != i.Digest {
			replaced = append(replaced, i.PreviousDigest)
		}
	}
	return replaced
}
