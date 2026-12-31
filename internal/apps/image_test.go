package apps

import (
	"strings"
	"testing"
)

// What "docker manifest inspect -v" prints: one image, or one per platform. The
// digest picked is what is pulled and run.
func TestAnImageIsPickedByDigestAndSize(t *testing.T) {
	digest := "sha256:" + hexOf('d')
	entry := func(os, arch, key, digest string) string {
		return `{"Descriptor":{"digest":"` + digest + `","platform":{"os":"` + os + `","architecture":"` + arch + `"}},"` + key +
			`":{"config":{"size":1024},"layers":[{"size":2048},{"size":1024}]}}`
	}
	other := "sha256:" + hexOf('e')
	for name, c := range map[string]struct {
		raw   string
		limit int64
		want  SizeVerdict
	}{
		"one image":         {entry("linux", "arm64", "SchemaV2Manifest", digest), 4, SizeOK},
		"over":              {entry("linux", "arm64", "OCIManifest", digest), 3, SizeOver},
		"of this platform":  {"[" + entry("linux", "amd64", "OCIManifest", other) + "," + entry("linux", "arm64", "OCIManifest", digest) + "]", 4, SizeOK},
		"no such platform":  {"[" + entry("linux", "amd64", "OCIManifest", digest) + "]", 100, SizeUnknown},
		"one, of another":   {entry("linux", "amd64", "OCIManifest", digest), 100, SizeUnknown},
		"no digest":         {entry("linux", "arm64", "OCIManifest", ""), 100, SizeUnknown},
		"not a digest":      {entry("linux", "arm64", "OCIManifest", "sha256:x y"), 100, SizeUnknown},
		"no layers":         {`{"Descriptor":{"digest":"` + digest + `","platform":{"os":"linux","architecture":"arm64"}},"OCIManifest":{"layers":[]}}`, 100, SizeUnknown},
		"negative":          {strings.Replace(entry("linux", "arm64", "OCIManifest", digest), "2048", "-1", 1), 100, SizeUnknown},
		"a size is missing": {strings.Replace(entry("linux", "arm64", "OCIManifest", digest), `"size":2048`, "", 1), 100, SizeUnknown},
		"nothing":           {``, 100, SizeUnknown},
		"nothing, no limit": {``, 0, SizeUnknown},
		"no limit":          {entry("linux", "arm64", "OCIManifest", digest), 0, SizeOK},
		// A layer with addresses of its own is fetched from there, not from the
		// registry that was allowed: whatever the limit says.
		"layer elsewhere":    {strings.Replace(entry("linux", "arm64", "OCIManifest", digest), `"size":2048`, `"size":2048,"urls":["http://192.168.1.1/x"]`, 1), 100, SizeForeign},
		"config elsewhere":   {strings.Replace(entry("linux", "arm64", "SchemaV2Manifest", digest), `"size":1024},"layers"`, `"size":1024,"urls":["http://x"]},"layers"`, 1), 0, SizeForeign},
		"foreign layer":      {strings.Replace(entry("linux", "arm64", "SchemaV2Manifest", digest), `"size":2048`, `"mediaType":"application/vnd.docker.image.rootfs.foreign.diff.tar.gzip","size":2048`, 1), 0, SizeForeign},
		"nondistributable":   {strings.Replace(entry("linux", "arm64", "OCIManifest", digest), `"size":2048`, `"mediaType":"application/vnd.oci.image.layer.nondistributable.v1.tar+gzip","size":2048`, 1), 100, SizeForeign},
		"manifest elsewhere": {strings.Replace(entry("linux", "arm64", "OCIManifest", digest), `"digest":`, `"urls":["http://x"],"digest":`, 1), 100, SizeForeign},
		"an ordinary layer":  {strings.Replace(entry("linux", "arm64", "OCIManifest", digest), `"size":2048`, `"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","size":2048`, 1), 100, SizeOK},
	} {
		got, verdict := PickImage([]byte(c.raw), "arm64", c.limit)
		if verdict != c.want || verdict == SizeOK && got != digest {
			t.Error(name, got, verdict)
		}
	}
}

// Compose gets the id of what was pulled, no name that could mean something else.
func TestOnlyWhatTheOwnerNamedIsPulledByCompose(t *testing.T) {
	d := good()
	raw, err := Render(RenderInput{Env: "apptest", ID: testID, Revision: 1, Definition: d, HubImage: "hub:1",
		Image: &ImageConfig{ID: "sha256:" + hexOf('a'), RepoDigests: []string{"ghcr.io/x/demo@sha256:" + hexOf('b')},
			Config: ImageRuntime{Entrypoint: []string{"/run"}}}})
	if err != nil || !contains(raw, `"pull_policy": "never"`) ||
		!contains(raw, `"image": "sha256:`+hexOf('a')+`"`) {
		t.Fatal(err, string(raw))
	}
}

func hexOf(c byte) string { return strings.Repeat(string(c), 64) }

func contains(b []byte, s string) bool { return strings.Contains(string(b), s) }
