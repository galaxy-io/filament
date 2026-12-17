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

func TestNumberedEnum(t *testing.T) {
	labels, err := EnumLabels(`Enum8('it\'s' = -2, 'a,b' = 4)`)
	if err != nil || len(labels) != 2 || labels[0] != "it's" || labels[1] != "a,b" {
		t.Fatalf("%q %v", labels, err)
	}
}
