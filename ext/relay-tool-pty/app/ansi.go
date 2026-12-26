package app

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// cleanANSI strips terminal escape sequences (CSI, OSC, DCS/APC/PM/SOS, 2/3-byte ESC),
// normalizes CRLF, applies carriage-return line overwrites (e.g. progress bars), and processes backspaces.
func cleanANSI(raw string) string {
	var b []byte
	n := len(raw)
	for i := 0; i < n; {
		c := raw[i]
		if c == 0x1b { // ESC
			if i+1 >= n {
				break
			}
			next := raw[i+1]
			switch next {
			case '[': // CSI: ESC [ ... final byte 0x40..0x7E
				i += 2
				for i < n && (raw[i] < 0x40 || raw[i] > 0x7e) {
					i++
				}
				if i < n {
					i++
				}
				continue
			case ']', 'P', '_', '^', 'X': // OSC / DCS / APC / PM / SOS: terminated by BEL or ST (ESC \)
				i += 2
				for i < n {
					if raw[i] == 0x07 {
						i++
						break
					}
					if raw[i] == 0x1b && i+1 < n && raw[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
				continue
			case '(', ')', '*', '+': // 3-byte charset selection
				i += 3
				if i > n {
					i = n
				}
				continue
			default: // 2-byte ESC sequence
				i += 2
				continue
			}
		}
		if c == '\r' {
			if i+1 < n && raw[i+1] == '\n' {
				b = append(b, '\n')
				i += 2
				continue
			}
			// Standalone CR: rewind to start of current line (overwrite progress bar).
			lastNL := -1
			for j := len(b) - 1; j >= 0; j-- {
				if b[j] == '\n' {
					lastNL = j
					break
				}
			}
			b = b[:lastNL+1]
			i++
			continue
		}
		if c == '\b' {
			if len(b) > 0 && b[len(b)-1] != '\n' {
				_, sz := utf8.DecodeLastRune(b)
				if sz > 0 {
					b = b[:len(b)-sz]
				}
			}
			i++
			continue
		}
		// Drop non-printable C0 controls except \n and \t.
		if c < 0x20 && c != '\n' && c != '\t' {
			i++
			continue
		}
		if c == 0x7f { // DEL
			i++
			continue
		}
		b = append(b, c)
		i++
	}
	return string(b)
}

// encodeKeys converts intuitive key names (e.g. "enter", "ctrl+c", "up") into terminal bytes.
func encodeKeys(keys []string) ([]byte, error) {
	var out []byte
	for _, k := range keys {
		norm := strings.ToLower(strings.TrimSpace(k))
		switch norm {
		case "enter", "return":
			out = append(out, '\r')
		case "tab":
			out = append(out, '\t')
		case "esc", "escape":
			out = append(out, 0x1b)
		case "backspace":
			out = append(out, 0x7f)
		case "space":
			out = append(out, ' ')
		case "up":
			out = append(out, "\x1b[A"...)
		case "down":
			out = append(out, "\x1b[B"...)
		case "right":
			out = append(out, "\x1b[C"...)
		case "left":
			out = append(out, "\x1b[D"...)
		case "home":
			out = append(out, "\x1b[H"...)
		case "end":
			out = append(out, "\x1b[F"...)
		default:
			if strings.HasPrefix(norm, "ctrl+") && len(norm) == 6 {
				ch := norm[5]
				if ch >= 'a' && ch <= 'z' {
					out = append(out, ch-'a'+1)
					continue
				}
			}
			return nil, fmt.Errorf("unsupported key %q", k)
		}
	}
	return out, nil
}
