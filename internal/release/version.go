package release

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"familyhub/internal/i18n"
)

// The same expression as valid_version in scripts/hub.d/common.sh.
var versionPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.]+)?$`)

const maxVersion = 64

// ValidVersion tells whether ./hub would take s as a version.
func ValidVersion(s string) bool { return len(s) <= maxVersion && versionPattern.MatchString(s) }

// CompareVersions orders two versions by the rules of semantic versioning: a
// pre-release precedes its release, numeric identifiers compare as numbers and
// precede textual ones. So rc.2 < rc.10, but rc10 < rc9 (one textual
// identifier).
func CompareVersions(a, b string) (int, error) {
	for _, v := range []string{a, b} {
		if !ValidVersion(v) {
			return 0, fmt.Errorf(i18n.T("neplatné číslo verze %q"), v[:min(len(v), maxVersion)])
		}
	}
	x, y := versionPattern.FindStringSubmatch(a), versionPattern.FindStringSubmatch(b)
	for i := 1; i <= 3; i++ {
		if c := compareNumbers(x[i], y[i]); c != 0 {
			return c, nil
		}
	}
	switch {
	case x[4] == y[4]:
		return 0, nil
	case x[4] == "":
		return 1, nil
	case y[4] == "":
		return -1, nil
	}
	return slices.CompareFunc(strings.Split(x[4][1:], "."), strings.Split(y[4][1:], "."), compareIdentifiers), nil
}

// compareNumbers works on digits of any length, so nothing overflows.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

func compareIdentifiers(a, b string) int {
	numeric := func(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
	switch na, nb := numeric(a), numeric(b); {
	case na && nb:
		return compareNumbers(a, b)
	case na:
		return -1
	case nb:
		return 1
	}
	return strings.Compare(a, b)
}
