package media

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// TextRepairVersion names what RepairText does. The index stores it, and
// repairs the tag values it already holds when it changes.
const TextRepairVersion = "1"

// RepairText undoes the two commonest misreadings of tag text, which
// players show as mojibake:
//
//   - Cyrillic written in Windows-1251 (as Russian Windows tools did) in
//     an ID3 frame marked Latin-1, or carried on into another format as
//     if it were Latin-1: "Íàñ íå äîãîíÿò" for "Нас не догонят".
//   - UTF-8 in a frame marked Latin-1: "BjÃ¶rk" for "Björk".
//
// Only text whose every character is one Latin-1 or Windows-1252 can
// hold is looked at, so text in any other script is returned as it is.
// Of that, UTF-8 is taken when the bytes are valid UTF-8, and
// Windows-1251 only when it reads as Cyrillic words (see cyrillicWords);
// anything else is returned as it is.
func RepairText(s string) string {
	b, ok := singleBytes(s)
	if !ok {
		return s
	}
	if utf8.Valid(b) {
		// Windows-1251 Cyrillic is hardly ever valid UTF-8, so valid UTF-8
		// is either UTF-8 mojibake or right as it is.
		if utf8Mojibake(b) {
			return string(b)
		}
		return s
	}
	if d, ok := cyrillicWords(b); ok {
		return d
	}
	return s
}

// utf8Mojibake reports whether b, valid UTF-8, is UTF-8 text read as
// Latin-1: whether its every multi-byte sequence is one such text
// commonly leaves. Those are a Latin-1 sign or letter ("Ã¶" for "ö"),
// Cyrillic letters ("Ð¯" for "Я"; two or more, as one alone may be
// Latin-1 "Ñ" before a sign), common punctuation ("â€™" for "’"), "€",
// "№" and "™". Other valid sequences are as likely to be right as they
// are ("Ö²", "CAFÉ…"), so are left.
func utf8Mojibake(b []byte) bool {
	cyrillic := 0
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		c := b[i]
		i += n
		switch {
		case n == 1 || c == 0xc2:
		case c == 0xc3:
			if !unicode.IsLetter(r) { // × ÷
				return false
			}
		case c >= 0xd0 && c <= 0xd2:
			if !unicode.Is(unicode.Cyrillic, r) || !unicode.IsLetter(r) {
				return false
			}
			cyrillic++
		case r >= 0x2010 && r <= 0x2026, r == '€', r == '№', r == '™':
		default:
			return false
		}
	}
	return cyrillic != 1
}

// repairTags applies RepairText to each tag value.
func repairTags(tags []Tag) {
	for i := range tags {
		tags[i].Value = RepairText(tags[i].Value)
	}
}

// cp1252Bytes maps the characters Windows-1252 puts at 0x80-0x9F back to
// their bytes, for text a Windows-1252 decoder made (cue sheets).
var cp1252Bytes = func() map[rune]byte {
	m := map[rune]byte{}
	for c := 0x80; c < 0xa0; c++ {
		if r := charmap.Windows1252.DecodeByte(byte(c)); r != utf8.RuneError && r != rune(c) {
			m[r] = byte(c)
		}
	}
	return m
}()

// singleBytes gives the bytes s was decoded from, if it was decoded one
// byte to a character as Latin-1 or Windows-1252, and holds at least one
// byte that isn't ASCII. ok is false otherwise.
func singleBytes(s string) (b []byte, ok bool) {
	high := false
	b = make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r < 0x80:
			b = append(b, byte(r))
		case r < 0x100:
			b, high = append(b, byte(r)), true
		default:
			c, found := cp1252Bytes[r]
			if !found {
				return nil, false
			}
			b, high = append(b, c), true
		}
	}
	return b, high
}

// cyrillicWords decodes b as Windows-1251 and reports whether that reads
// as Cyrillic text:
//
//   - no byte is one Windows-1251 leaves undefined;
//   - no word mixes Latin and Cyrillic letters;
//   - no word has two Cyrillic capitals after small letters (one is
//     allowed, for names like "МакКартни" and "НеАнгелы");
//   - some word of three or more Cyrillic letters has a small one and a
//     vowel, or the text is all in capitals, has a word of four or more
//     Cyrillic letters, and has six or more in words of two or more, of
//     which a quarter to two thirds are vowels.
//
// Western text in Latin-1 almost never passes: its accented letters sit
// inside words of plain Latin letters ("Gérard"), and words of accented
// letters alone are short ("à", "Þú") or capitals ("ÆØÅ"). Text too
// short to tell, such as "ÄÄÒ" for "ДДТ", is left as it is.
func cyrillicWords(b []byte) (string, bool) {
	d, err := charmap.Windows1251.NewDecoder().Bytes(b)
	if err != nil {
		return "", false
	}
	s := string(d)
	cyr, latin, small, raised, wordVowels := 0, 0, 0, 0, 0
	lowerWord, longWord, anySmall, letters, vowels := false, false, false, 0, 0
	endWord := func() bool {
		if cyr > 0 && latin > 0 {
			return false
		}
		if cyr >= 3 && small > 0 && wordVowels > 0 {
			lowerWord = true
		}
		if cyr >= 4 {
			longWord = true
		}
		if cyr >= 2 {
			letters += cyr
			vowels += wordVowels
		}
		anySmall = anySmall || small > 0
		cyr, latin, small, raised, wordVowels = 0, 0, 0, 0, 0
		return true
	}
	for _, r := range s {
		if r == utf8.RuneError {
			return "", false
		}
		if !unicode.IsLetter(r) {
			if !endWord() {
				return "", false
			}
			continue
		}
		if !unicode.Is(unicode.Cyrillic, r) {
			latin++
			continue
		}
		cyr++
		if strings.ContainsRune("АЕЁИОУЫЭЮЯІЇЄаеёиоуыэюяіїє", r) {
			wordVowels++
		}
		switch {
		case unicode.IsLower(r):
			small++
		case small > 0:
			if raised++; raised > 1 {
				return "", false
			}
		}
	}
	if !endWord() {
		return "", false
	}
	capitals := !anySmall && longWord && letters >= 6 && vowels*4 >= letters && vowels*3 <= letters*2
	if !lowerWord && !capitals {
		return "", false
	}
	return s, true
}
