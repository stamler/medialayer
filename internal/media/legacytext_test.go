package media

import (
	"reflect"
	"testing"

	"golang.org/x/text/encoding/charmap"
)

// cp1251AsLatin1 is what a Latin-1 reader makes of s written in Windows-1251.
func cp1251AsLatin1(t *testing.T, s string) string {
	t.Helper()
	b, err := charmap.Windows1251.NewEncoder().Bytes([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func TestRepairTextCyrillic(t *testing.T) {
	// As t.A.T.u.'s "200 km/h in the Wrong Lane" MP3s were shown.
	if got := RepairText("ß ñîøëà ñ óìà"); got != "Я сошла с ума" {
		t.Errorf("got %q", got)
	}
	if got := RepairText("Íàñ íå äîãîíÿò"); got != "Нас не догонят" {
		t.Errorf("got %q", got)
	}
	for _, s := range []string{
		"Нас не догонят (Remix)", "НАС НЕ ДОГОНЯТ", "Кино", "НеАнгелы", "Пол МакКартни", "ВИА ГрА",
		"Жуки — Батарейка", "Ще не вмерла Україна", "Їжак", "Хубава си, моя горо", "Ой, у лузі червона калина", "Звёзды № 1 — «Хит»",
		"Мумий Тролль - Владивосток 2000",
	} {
		if got := RepairText(cp1251AsLatin1(t, s)); got != s {
			t.Errorf("%q: got %q", s, got)
		}
	}
	// Text too short to tell from Latin-1 is left.
	for _, s := range []string{"Я", "ДДТ", "Ой"} {
		if l := cp1251AsLatin1(t, s); RepairText(l) != l {
			t.Errorf("%q: repaired to %q", s, RepairText(l))
		}
	}
	// Read as Windows-1252 (cue sheets): 0x97 is "—" in both.
	b, _ := charmap.Windows1251.NewEncoder().Bytes([]byte("Ария — Штиль"))
	cp, _ := charmap.Windows1252.NewDecoder().Bytes(b)
	if got := RepairText(string(cp)); got != "Ария — Штиль" {
		t.Errorf("1252: got %q", got)
	}
}

func TestRepairTextUTF8AsLatin1(t *testing.T) {
	for in, want := range map[string]string{
		"BjÃ¶rk": "Björk", "Ã‰dith Piaf": "Édith Piaf",
		"Donâ€™t Stop": "Don’t Stop",
	} {
		if got := RepairText(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	// Cyrillic in UTF-8, read as Latin-1.
	for _, want := range []string{"Я сошла с ума", "Ґанок і їжак", "Симфония №5", "Ціна 5 €"} {
		r := []rune{}
		for _, c := range []byte(want) {
			r = append(r, rune(c))
		}
		if got := RepairText(string(r)); got != want {
			t.Errorf("%q: got %q", want, got)
		}
	}
}

// Text that is right as it is stays so.
func TestRepairTextLeavesWesternText(t *testing.T) {
	for _, s := range []string{
		"", "t.A.T.u.", "200 km/h in the Wrong Lane", "De l'aube à midi sur la mer", "Gérard Poulet",
		"Björk", "Sigur Rós", "Ça plane pour moi", "Motörhead", "Beyoncé", "À la claire fontaine",
		"Señor", "Œuvres complètes", "Für Elise", "Ó", "é", "Où", "Dvořák", "Нас не догонят",
		"Ænima", "1999 ©", "Mötley Crüe", "Les Misérables", "naïve", "Hôtel Costes",
		"Ólafur Arnalds", "Ásgeir", "Ég", "Él", "Sí", "Ñ", "½", "Dÿb",
		"CAFÉ…", "BEYONCÉ™", "Straß…", "CAFÉ\u00a0!", "Ü°C", "Ä€", "Ö²",
		"Þú", "Þá", "Àé", "ÓÓ", "Öö", "²³", "€€", "ÆØÅ", "ÅÄÖ", "ÁÉÍÓÚ", "ÁÉÍÓÚ ÁÉÍÓÚ", "Þú ert", "Ó, þú",
		"™ © ® ° ± ² ³ µ ¶ · ¹ º ¼ ½ ¾", "ÀÉÈ ÔÛÎ ÏËÜ", "GUÐ…", "Ñ°", "nº 5", "x²", "¿Qué?",
		"SÃO PAULO", "Größe", "Œuvre — “live”", "£5 ¥10 €3", "Привет", "Ґуґл", "東京",
	} {
		if got := RepairText(s); got != s {
			t.Errorf("%q changed to %q", s, got)
		}
	}
}

func TestParseMP3RepairsCP1251(t *testing.T) {
	b, _ := charmap.Windows1251.NewEncoder().Bytes([]byte("Я сошла с ума"))
	tag := id3Tag(3,
		id3Frame(3, "TIT2", append([]byte{0}, b...)),
		id3Frame(3, "TPE1", append([]byte{0}, "t.A.T.u."...)),
	)
	file := append(tag, mpegFrames(0, 20)...)
	info, err := ParseMP3(fetchAll(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	want := []Tag{{"TITLE", "Я сошла с ума"}, {"ARTIST", "t.A.T.u."}}
	if !reflect.DeepEqual(info.Tags, want) {
		t.Errorf("tags = %v, want %v", info.Tags, want)
	}
}

func TestParseCueCP1251(t *testing.T) {
	text := "PERFORMER \"Кино\"\r\nTITLE \"Группа крови\"\r\nFILE \"Кино - Группа крови.flac\" WAVE\r\n" +
		"TRACK 01 AUDIO\r\nTITLE \"Группа крови\"\r\nINDEX 01 00:00:00\r\n" +
		"TRACK 02 AUDIO\r\nTITLE \"Закрой за мной дверь, я ухожу\"\r\nINDEX 01 04:00:00\r\n"
	b, _ := charmap.Windows1251.NewEncoder().Bytes([]byte(text))
	s, err := ParseCue(b)
	if err != nil {
		t.Fatal(err)
	}
	if s.Performer != "Кино" || s.Tracks[1].Title != "Закрой за мной дверь, я ухожу" ||
		s.CueFileStem() != "кино - группа крови" {
		t.Errorf("sheet: %+v", s)
	}
}
