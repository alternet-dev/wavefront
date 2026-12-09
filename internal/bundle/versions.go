package bundle

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// TemporaryEntryPrefix is reserved for staging files and backing up layers.
const TemporaryEntryPrefix = ".wavefront-tmp-"

var semanticVersion = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// SortVersions orders version names from oldest to newest. Non-semantic
// names compare lexically with digit runs compared by numeric value.
func SortVersions(versions []string) {
	// Both directory listings and unordered map keys start from the same
	// order before applying the semantic and natural comparisons.
	slices.Sort(versions)
	slices.SortStableFunc(versions, compareVersions)
}

func compareVersions(a, b string) int {
	left, right := parseSemanticVersion(a), parseSemanticVersion(b)
	if left != nil && right != nil {
		for i := 1; i <= 3; i++ {
			if order := compareNumbers(left[i], right[i]); order != 0 {
				return order
			}
		}
		return comparePrereleases(left[4], right[4])
	}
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

func parseSemanticVersion(version string) []string {
	parts := semanticVersion.FindStringSubmatch(version)
	if parts == nil {
		return nil
	}
	for part := range strings.SplitSeq(parts[4], ".") {
		if len(part) > 1 && part[0] == '0' && digitRun(part) == len(part) {
			return nil
		}
	}
	return parts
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
