package main

import (
	"strings"
	"unicode/utf8"
)

// A byte-for-byte port of how TDLib, under the Bot API server, decides that
// a message's text is empty, the test oracle of the splitter (blind H-A r3
// #1). For a text with no entities, as the bot sends, fix_formatted_text
// (td/telegram/MessageEntity.cpp) cleans it (clean_input_string,
// td/telegram/misc.cpp), refuses it when nothing but spaces and line feeds
// is left (remove_invalid_entities), trims those, and refuses what
// is_empty_string (strip_empty_characters, misc.cpp) calls empty. Read from
// tdlib/td master on 2026-11-18, as data.

// tdlibEmpty reports whether the Bot API server refuses s, a message's text
// with no entities, as empty.
func tdlibEmpty(s string) bool {
	cleaned, ok := tdCleanInputString(s)
	if !ok {
		return false // refused all the same, but as not UTF-8
	}
	text := strings.Trim(cleaned, " \n") // remove_invalid_entities, then fix_formatted_text's rtrim and ltrim
	return text == "" || tdIsEmptyString(text)
}

// tdlibShown is what the Bot API server keeps of s, a message's text with
// no entities that it takes (fix_formatted_text): s cleaned, and trimmed of
// spaces and line feeds.
func tdlibShown(s string) string {
	cleaned, _ := tdCleanInputString(s)
	return strings.Trim(cleaned, " \n")
}

// tdAt is s[i], or 0 past its end, as a C++ std::string reads its
// terminating NUL.
func tdAt(s []byte, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

// tdFirstCodeUnit is TDLib's is_utf8_character_first_code_unit
// (tdutils/td/utils/utf8.h).
func tdFirstCodeUnit(c byte) bool { return c&0xC0 != 0x80 }

// tdCleanInputString is TDLib's clean_input_string (td/telegram/misc.cpp):
// ok is false for a string that is not UTF-8.
func tdCleanInputString(s string) (string, bool) {
	const lengthLimit = 35000 // server-side limit
	if !utf8.ValidString(s) {
		return "", false
	}
	str := []byte(s)
	newSize := 0
	for pos := 0; pos < len(str); pos++ {
		c := str[pos]
		switch {
		case c <= 9 || c == 11 || c == 12 || (c >= 14 && c <= 32): // control characters; '\n' is allowed
			str[newSize] = ' '
			newSize++
		case c == '\r': // ignored
		case c == 0xe2 && pos+2 < len(str) && str[pos+1] == 0x80 && str[pos+2] >= 0xa8 && str[pos+2] <= 0xae:
			pos += 2 // U+2028-U+202E removed
		case c == 0xcc && pos+1 < len(str) && (str[pos+1] == 0xb3 || str[pos+1] == 0xbf || str[pos+1] == 0x8a):
			pos++ // vertical lines U+0333, U+033F, U+030A removed
		default:
			str[newSize] = str[pos]
			newSize++
		}
		if newSize >= lengthLimit-3 && tdFirstCodeUnit(str[newSize-1]) {
			newSize--
			break
		}
	}
	str = str[:newSize]
	tdReplaceOffendingCharacters(str)
	return string(str), true
}

// tdReplaceOffendingCharacters is TDLib's replace_offending_characters
// (td/telegram/misc.cpp): in a run of LRM and RLM marks, all but the last
// become ZWNJ.
func tdReplaceOffendingCharacters(s []byte) {
	mark := func(i int) bool {
		return tdAt(s, i) == 0xe2 && tdAt(s, i+1) == 0x80 && (tdAt(s, i+2) == 0x8e || tdAt(s, i+2) == 0x8f)
	}
	for pos := 0; pos < len(s); pos++ {
		if mark(pos) {
			for mark(pos + 3) {
				s[pos+2] = 0x8c
				pos += 3
			}
			pos += 2
		}
	}
}

// tdIsEmptyString is TDLib's is_empty_string (td/telegram/misc.cpp).
func tdIsEmptyString(s string) bool { return tdStripEmptyCharacters(s, len(s), false) == "" }

// tdSpaceCharacters are what strip_empty_characters takes for spaces, each
// three bytes in UTF-8.
var tdSpaceCharacters = func() []string {
	var out []string
	for _, r := range []rune{0x1680, 0x180E, 0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200A,
		0x202E, 0x202F, 0x205F, 0x2800, 0x3000, 0xFFFC} {
		out = append(out, string(r))
	}
	return out
}()

// tdStripEmptyCharacters is TDLib's strip_empty_characters
// (td/telegram/misc.cpp).
func tdStripEmptyCharacters(s string, maxLength int, stripRTLO bool) string {
	var canBeFirst [256]bool
	for _, sp := range tdSpaceCharacters {
		canBeFirst[sp[0]] = true
	}
	canBeFirst[0xF3] = true

	// Every space character becomes a space.
	str := []byte(s)
	i := 0
	for i < len(str) && !canBeFirst[str[i]] {
		i++
	}
	newLen := i
	for i < len(str) {
		if canBeFirst[str[i]] && i+3 <= len(str) {
			if str[i] == 0xF3 {
				if str[i+1] == 0xA0 && str[i+2]&0xFE == 0x80 && i+4 <= len(str) {
					str[newLen] = ' '
					newLen++
					i += 4
					continue
				}
			} else {
				found := false
				for _, sp := range tdSpaceCharacters {
					if sp[0] == str[i] && sp[1] == str[i+1] && sp[2] == str[i+2] {
						if str[i+2] != 0xAE || str[i+1] != 0x80 || str[i] != 0xE2 || stripRTLO {
							found = true
						}
						break
					}
				}
				if found {
					str[newLen] = ' '
					newLen++
					i += 3
					continue
				}
			}
		}
		str[newLen] = str[i]
		newLen++
		i++
	}
	trimmed := tdTrim(tdUTF8Truncate(tdTrim(str[:newLen]), maxLength))

	// Empty when nothing is left but spaces, line feeds, U+200B-U+200F,
	// U+202E, U+FEFF and U+00A0.
	for i := 0; ; {
		if i == len(trimmed) {
			return ""
		}
		c := trimmed[i]
		switch {
		case c == ' ' || c == '\n':
			i++
			continue
		case c == 0xE2 && tdAt(trimmed, i+1) == 0x80 && ((tdAt(trimmed, i+2) >= 0x8B && tdAt(trimmed, i+2) <= 0x8F) || tdAt(trimmed, i+2) == 0xAE):
			i += 3
			continue
		case c == 0xEF && tdAt(trimmed, i+1) == 0xBB && tdAt(trimmed, i+2) == 0xBF:
			i += 3
			continue
		case c == 0xC2 && tdAt(trimmed, i+1) == 0xA0:
			i += 2
			continue
		}
		return string(trimmed)
	}
}

// tdTrim is TDLib's trim (tdutils/td/utils/misc.h), of what its is_space
// knows: ' ', '\t', '\r', '\n', NUL and '\v'.
func tdTrim(s []byte) []byte {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == 0 || c == '\v' }
	begin, end := 0, len(s)
	for begin < end && isSpace(s[begin]) {
		begin++
	}
	for begin < end && isSpace(s[end-1]) {
		end--
	}
	return s[begin:end]
}

// tdUTF8Truncate is TDLib's utf8_truncate (tdutils/td/utils/utf8.h): s cut
// to length characters.
func tdUTF8Truncate(s []byte, length int) []byte {
	if len(s) > length {
		for i := range s {
			if tdFirstCodeUnit(s[i]) {
				if length == 0 {
					return s[:i]
				}
				length--
			}
		}
	}
	return s
}
