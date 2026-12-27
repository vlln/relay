package chat

import "unicode"

const multilineContIndent = 3 // visual indent for continuation lines (matches " › ")

// layoutCellPos simulates terminal cell wrapping for promptW + rs on a terminal of width w,
// supporting explicit '\n' line breaks with multilineContIndent spaces on continuation lines.
// A wide rune (width 2) starting at col == w-1 wraps to the next row before drawing.
// Returning col == w represents VT100 deferred-wrap state at the right margin of row.
func layoutCellPos(promptW int, rs []rune, w int) (row, col int) {
	if w < 1 {
		w = 80
	}
	row = promptW / w
	col = promptW % w
	cont := multilineContIndent
	if cont >= w {
		cont = 0
	}
	for _, r := range rs {
		if r == '\n' {
			row++
			col = cont
			continue
		}
		rw := runeDisplayWidth(r)
		if rw == 0 {
			continue
		}
		if col >= w || col+rw > w {
			row++
			col = 0
		}
		col += rw
	}
	return row, col
}

func isWordSpace(r rune) bool { return unicode.IsSpace(r) }

func runesDisplayWidth(rs []rune) int {
	w := 0
	for _, r := range rs {
		w += runeDisplayWidth(r)
	}
	return w
}

func visibleStringWidth(s string) int {
	rs := []rune(s)
	w := 0
	for i := 0; i < len(rs); i++ {
		if rs[i] == 0x1b && i+1 < len(rs) {
			if rs[i+1] == '[' { // CSI ... final byte
				j := i + 2
				for j < len(rs) && !(rs[j] >= 0x40 && rs[j] <= 0x7e) {
					j++
				}
				if j < len(rs) {
					i = j
					continue
				}
			} else if rs[i+1] == ']' { // OSC ... BEL or ST
				j := i + 2
				for j < len(rs) {
					if rs[j] == 0x07 {
						break
					}
					if rs[j] == 0x1b && j+1 < len(rs) && rs[j+1] == '\\' {
						j++
						break
					}
					j++
				}
				i = j
				continue
			}
		}
		w += runeDisplayWidth(rs[i])
	}
	return w
}

// runeDisplayWidth approximates terminal cell width (wcwidth): combining marks 0,
// East Asian wide/fullwidth and common emoji 2, everything else 1.
func runeDisplayWidth(r rune) int {
	if r == 0 || r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if r >= 0x1100 && (r <= 0x115f ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1faff) ||
		(r >= 0x20000 && r <= 0x3fffd)) {
		return 2
	}
	return 1
}
