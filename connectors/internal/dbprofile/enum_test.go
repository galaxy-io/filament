package dbprofile

import "testing"

func TestEnumLabels(t *testing.T) {
	got, err := EnumLabels("enum('Alpha','can''t','b,c','')")
	if err != nil || len(got) != 4 || got[0] != "Alpha" || got[1] != "can't" || got[2] != "b,c" || got[3] != "" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := EnumLabels("enum('incomplete)"); err == nil {
		t.Fatal("accepted broken label")
	}
}

func TestEnumDialects(t *testing.T) {
	const typ = `enum('a\\b','can''t','F\\N','a\0b','a\nb')`
	mysql, err := MySQLEnumLabels(typ)
	if err != nil || len(mysql) != 5 || mysql[0] != `a\b` || mysql[1] != "can't" || mysql[2] != `F\N` || mysql[3] != "a\x00b" || mysql[4] != "a\nb" {
		t.Fatalf("%q %v", mysql, err)
	}
	duck, err := EnumLabels(typ)
	if err != nil || len(duck) != 5 || duck[0] != `a\\b` || duck[4] != `a\nb` {
		t.Fatalf("%q %v", duck, err)
	}
}

func TestNumberedEnum(t *testing.T) {
	labels, err := EnumLabels(`Enum8('it\'s' = -2, 'a,b' = 4, 'a\0b' = 5, '\\0' = 6, '\xC3\xA9' = 7, '\u00e9' = 8)`)
	if err != nil || len(labels) != 6 || labels[4] != "é" || labels[5] != "é" || labels[0] != "it's" || labels[1] != "a,b" || labels[2] != "a\x00b" || labels[3] != "\\0" {
		t.Fatalf("%q %v", labels, err)
	}
}
