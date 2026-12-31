package apps

import (
	"encoding/json"
	"slices"
	"strings"
)

// What the registry says about an image before it is pulled. The helper pulls
// exactly the digest picked here, so the tag is read once.

// SizeForeign is an image with parts that are fetched from addresses of its own,
// past the list of registries. It is never pulled.
const SizeForeign SizeVerdict = "foreign"

type blob struct {
	Size      *int64   `json:"size"`
	MediaType string   `json:"mediaType"`
	URLs      []string `json:"urls"`
}

func (b blob) foreign() bool {
	return len(b.URLs) > 0 || strings.Contains(b.MediaType, ".foreign.") || strings.Contains(b.MediaType, ".nondistributable.")
}

type manifest struct {
	Config blob   `json:"config"`
	Layers []blob `json:"layers"`
}

// One entry of "docker manifest inspect -v".
type manifestEntry struct {
	Descriptor struct {
		Digest   string   `json:"digest"`
		URLs     []string `json:"urls"`
		Platform struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	}
	SchemaV2Manifest, OCIManifest *manifest
}

func (e manifestEntry) manifest() *manifest {
	if e.SchemaV2Manifest != nil {
		return e.SchemaV2Manifest
	}
	return e.OCIManifest
}

func (e manifestEntry) foreign() bool {
	m := e.manifest()
	return len(e.Descriptor.URLs) > 0 || m != nil && (m.Config.foreign() || slices.ContainsFunc(m.Layers, blob.foreign))
}

func (e manifestEntry) kib() int64 {
	m := e.manifest()
	if m == nil || len(m.Layers) == 0 {
		return -1
	}
	var sum int64
	for _, l := range append(m.Layers, m.Config) {
		if l.Size == nil || *l.Size < 0 || *l.Size > 1<<50 {
			return -1
		}
		sum += *l.Size
	}
	return (sum + 1023) / 1024
}

// PickImage returns the digest of the image for Linux on arch, and judges its
// compressed size against the limit of an app (0 = no limit). Without a digest
// the verdict is SizeUnknown.
func PickImage(raw []byte, arch string, limitKB int64) (string, SizeVerdict) {
	var list []manifestEntry
	if json.Unmarshal(raw, &list) != nil {
		var one manifestEntry
		if json.Unmarshal(raw, &one) != nil {
			return "", SizeUnknown
		}
		list = []manifestEntry{one}
	}
	for _, e := range list {
		p, digest := e.Descriptor.Platform, e.Descriptor.Digest
		if p.OS != "linux" || p.Architecture != arch || !imageID.MatchString(digest) {
			continue
		}
		if e.foreign() {
			return "", SizeForeign
		}
		if limitKB <= 0 {
			return digest, SizeOK
		}
		return digest, JudgeSize([]int64{e.kib()}, limitKB)
	}
	return "", SizeUnknown
}
