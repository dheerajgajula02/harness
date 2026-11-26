package termwidth

// Rune is the terminal columns a rune takes: 0 for combining marks and format characters,
// 2 for CJK, fullwidth forms and emoji, else 1 (tables in tables.go, generated from Unicode data).
func Rune(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case inRanges(zeroWidthRanges[:], r):
		return 0
	case r >= 0x1100 && inRanges(wideRanges[:], r):
		return 2
	}
	return 1
}

func inRanges(t [][2]rune, r rune) bool {
	lo, hi := 0, len(t)
	for lo < hi {
		mid := (lo + hi) / 2
		switch {
		case r < t[mid][0]:
			hi = mid
		case r > t[mid][1]:
			lo = mid + 1
		default:
			return true
		}
	}
	return false
}

// wrapsBefore reports whether the rune at i (or the cursor at pos, at the end) starts a new row.
// Layout and cursor placement both use it, so they always agree.
