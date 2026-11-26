package termwidth

import (
	"os"
	"testing"
)

func TestRuneWidth(t *testing.T) {
	for r, want := range map[rune]int{'a': 1, 'é': 1, '│': 1, '─': 1, '•': 1, '▌': 1, '…': 1, '⚠': 1, 'ｱ': 1,
		'字': 2, '한': 2, 'Ａ': 2, '🚀': 2, '✅': 2, '❌': 2, '⭐': 2, '😀': 2, '🧪': 2, '、': 2,
		0x301: 0, 0x200d: 0, 0xfe0f: 0, 0x200b: 0, 0x93e: 1, 0x1f3fb: 2} {
		if got := Rune(r); got != want {
			t.Errorf("Rune(%U %q) = %d, want %d", r, r, got, want)
		}
	}
	for _, tab := range [][][2]rune{zeroWidthRanges[:], wideRanges[:]} {
		for i, x := range tab {
			if x[0] > x[1] || i > 0 && x[0] <= tab[i-1][1] {
				t.Fatalf("width table not sorted at %d: %x", i, x)
			}
		}
	}
	if n := testing.AllocsPerRun(100, func() { Rune('🚀'); Rune('字'); Rune(0x301) }); n != 0 {
		t.Errorf("Rune allocates")
	}
}

// Dumps Rune for every code point, for cross-checking against other width tables.
func TestDumpWidths(t *testing.T) {
	path := os.Getenv("WIDTH_DUMP")
	if path == "" {
		t.Skip("set WIDTH_DUMP=file to write the table")
	}
	b := make([]byte, 0x40000)
	for r := range b {
		b[r] = '0' + byte(Rune(rune(r)))
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
