package bundle

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var semanticVersionPattern = regexp.MustCompile(`^v?((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

type semanticVersion struct {
	name       string
	core       string
	prerelease string
}

// sortVersions orders versions for display, breaking precedence ties by name.
func sortVersions(versions []string) {
	var semantic []semanticVersion
	var other []string
	for _, name := range versions {
		if parsed, ok := parseSemanticVersion(name); ok {
			semantic = append(semantic, parsed)
		} else {
			other = append(other, name)
		}
	}
	slices.SortFunc(semantic, func(a, b semanticVersion) int {
		if order := compareSemanticVersions(a, b); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	slices.SortFunc(other, compareNaturalNames)

	// Merge the lists without using a mixed-name comparator to sort, since
	// the pairwise rules in a mixed bundle can form a cycle.
	for i := range versions {
		if len(other) == 0 || (len(semantic) > 0 && compareNaturalNames(semantic[0].name, other[0]) < 0) {
			versions[i] = semantic[0].name
			semantic = semantic[1:]
		} else {
			versions[i] = other[0]
			other = other[1:]
		}
	}
}

// NextVersion finds the immediate strictly newer layer. Comparisons must
// agree across the split at version, and the successor must precede the
// rest of the newer layers. Order within the rest is immaterial.
func NextVersion(versions []string, version string) (string, error) {
	var earlier, newer []string
	var next string
	for _, candidate := range versions {
		if CompareVersions(candidate, version) <= 0 {
			if candidate != version {
				earlier = append(earlier, candidate)
			}
			continue
		}
		newer = append(newer, candidate)
		if next == "" || CompareVersions(candidate, next) < 0 {
			next = candidate
		}
	}
	for _, later := range newer {
		if later != next && CompareVersions(next, later) >= 0 {
			return "", fmt.Errorf("no consistent version order for retiring %q: cannot choose a successor between %q and %q", version, next, later)
		}
		for _, prior := range earlier {
			if CompareVersions(prior, later) >= 0 {
				return "", fmt.Errorf("no consistent version order for retiring %q: %q does not precede %q", version, prior, later)
			}
		}
	}
	return next, nil
}

// CompareVersions compares two versions using semantic precedence when both
// names are semantic versions and numeric digit runs otherwise.
func CompareVersions(a, b string) int {
	left, leftSemantic := parseSemanticVersion(a)
	right, rightSemantic := parseSemanticVersion(b)
	if leftSemantic && rightSemantic {
		return compareSemanticVersions(left, right)
	}
	return compareNaturalNames(a, b)
}

func compareSemanticVersions(a, b semanticVersion) int {
	if order := compareNatural(a.core, b.core); order != 0 {
		return order
	}
	return comparePrereleases(a.prerelease, b.prerelease)
}

func compareNaturalNames(a, b string) int {
	if order := compareNatural(a, b); order != 0 {
		return order
	}
	return strings.Compare(a, b)
}

func compareNatural(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		if isDigit(a[0]) && isDigit(b[0]) {
			i, j := digitRun(a), digitRun(b)
			if order := compareNumbers(a[:i], b[:j]); order != 0 {
				return order
			}
			a, b = a[i:], b[j:]
			continue
		}
		if order := cmp.Compare(a[0], b[0]); order != 0 {
			return order
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

func parseSemanticVersion(version string) (semanticVersion, bool) {
	parts := semanticVersionPattern.FindStringSubmatch(version)
	if parts == nil {
		return semanticVersion{}, false
	}
	for part := range strings.SplitSeq(parts[2], ".") {
		if len(part) > 1 && part[0] == '0' && digitRun(part) == len(part) {
			return semanticVersion{}, false
		}
	}
	return semanticVersion{name: version, core: parts[1], prerelease: parts[2]}, true
}

func comparePrereleases(a, b string) int {
	// An empty prerelease is a release and follows any prerelease.
	if a == "" || b == "" {
		return cmp.Compare(len(b), len(a))
	}
	for a != "" && b != "" {
		left, nextA, _ := strings.Cut(a, ".")
		right, nextB, _ := strings.Cut(b, ".")
		leftNumeric := digitRun(left) == len(left)
		rightNumeric := digitRun(right) == len(right)
		switch {
		case leftNumeric && rightNumeric:
			if order := compareNumbers(left, right); order != 0 {
				return order
			}
		case leftNumeric:
			return -1
		case rightNumeric:
			return 1
		default:
			if order := strings.Compare(left, right); order != 0 {
				return order
			}
		}
		a, b = nextA, nextB
	}
	return cmp.Compare(len(a), len(b))
}

func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if order := cmp.Compare(len(a), len(b)); order != 0 {
		return order
	}
	return strings.Compare(a, b)
}

func digitRun(s string) int {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return i
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
