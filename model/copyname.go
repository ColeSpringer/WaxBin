package model

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/internal/pathx"
)

// CopyNamed reports whether two paths in one folder carry the names organize gives the
// files of one book part (organize.CopyRelPath): the same name but for the extension and a
// " (n)" copy mark on either or both, compared as a filesystem that ignores case and
// Unicode form compares names. A title may end in a number in parentheses of its own
// ("Book (2005)"), so each name counts with its mark and without it.
func CopyNamed(a, b string) bool {
	if pathx.CollisionKey(filepath.Dir(a)) != pathx.CollisionKey(filepath.Dir(b)) {
		return false
	}
	names := copyNames(b)
	for _, x := range copyNames(a) {
		if slices.Contains(names, x) {
			return true
		}
	}
	return false
}

// copyNames is a path's file name without its extension, folded, and without its copy mark
// too when it carries one.
func copyNames(path string) []string {
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if bare := CopyStem(path); bare != stem {
		return []string{pathx.FoldName(stem), pathx.FoldName(bare)}
	}
	return []string{pathx.FoldName(stem)}
}

// CopyStem is a path's file name without its extension and without the " (n)" mark, n from
// 2 to 999, that organize gives a book part's copies and other encodings. A larger number
// in parentheses (a year) is the title's.
func CopyStem(path string) string {
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	open := strings.LastIndex(stem, " (")
	if open < 0 || !strings.HasSuffix(stem, ")") {
		return stem
	}
	digits := stem[open+2 : len(stem)-1]
	if n, err := strconv.Atoi(digits); err != nil || n < 2 || n > 999 || strconv.Itoa(n) != digits {
		return stem
	}
	return stem[:open]
}
