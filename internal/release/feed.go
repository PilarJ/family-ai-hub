package release

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"familyhub/internal/i18n"
)

// MaxFeed bounds the answer of the release feed, which carries the whole text of
// the release notes.
const MaxFeed = 2 << 20

// DefaultHosts serve the assets of releases on GitHub. Redirects between them
// are followed by whoever downloads; the signature protects the content.
var DefaultHosts = []string{"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}

// ErrFeed means the answer of the release feed cannot be used.
var ErrFeed = errors.New(i18n.T("odpověď zdroje vydání nelze použít"))

// Asset is one file to download.
type Asset struct{ Name, URL string }

// Feed is the newest release as the feed describes it. Nothing here is
// verified yet: that is the job of Open after the download.
type Feed struct {
	Version, NotesURL           string
	Bundle, Manifest, Signature Asset
}

// ParseFeed reads the answer of GET /repos/OWNER/REPO/releases/latest of the
// GitHub API. Unknown fields are ignored; every used one is checked.
func ParseFeed(raw []byte, hosts []string) (Feed, error) {
	var feed Feed
	if len(raw) > MaxFeed {
		return feed, refuse(ErrFeed, "je příliš velká")
	}
	var answer struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Page       string `json:"html_url"`
		Assets     []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return feed, refuse(ErrFeed, "není to očekávaný JSON")
	}
	version, ok := strings.CutPrefix(answer.Tag, "v")
	if !ok || !ValidVersion(version) {
		return feed, refuse(ErrFeed, "chybí značka vydání ve tvaru vX.Y.Z")
	}
	if answer.Draft || answer.Prerelease {
		return feed, refuse(ErrFeed, "koncept ani předběžné vydání se nenabízí")
	}

	allowed := func(address string) error {
		u, err := httpsURL(address)
		if err != nil {
			return refuse(ErrFeed, "%v", err)
		}
		if !slices.Contains(hosts, strings.ToLower(u.Host)) {
			return refuse(ErrFeed, "nepovolený server %q", u.Host)
		}
		return nil
	}
	if answer.Page != "" {
		if err := allowed(answer.Page); err != nil {
			return Feed{}, err
		}
	}
	feed = Feed{Version: version, NotesURL: answer.Page}
	for _, want := range []struct {
		name string
		to   *Asset
	}{
		{BundleName(version), &feed.Bundle},
		{ManifestName(version), &feed.Manifest},
		{SignatureName(version), &feed.Signature},
	} {
		for _, a := range answer.Assets {
			if a.Name != want.name {
				continue
			}
			if want.to.Name != "" {
				return Feed{}, refuse(ErrFeed, "soubor %s je uveden dvakrát", want.name)
			}
			if err := allowed(a.URL); err != nil {
				return Feed{}, err
			}
			*want.to = Asset{Name: a.Name, URL: a.URL}
		}
		if want.to.Name == "" {
			return Feed{}, refuse(ErrFeed, "ve vydání chybí soubor %s", want.name)
		}
	}
	return feed, nil
}
