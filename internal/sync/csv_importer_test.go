package sync

import (
	"errors"
	"strings"
	"testing"

	"github.com/pfisterer/role-provider-service/internal/common"
)

func TestParseCSV_Descriptions(t *testing.T) {
	const in = `group,member,description
studierende-dhbw-ma,*@student.dhbw-mannheim.de,Studierende DHBW Mannheim
studiendekan-wi,dennis.pfisterer@dhbw.de,Studiendekan Wirtschaftsinformatik
studiendekan-wi,clemens.martin@dhbw.de,
leiter-zwr,someone@dhbw.de
`

	tuples, descriptions, err := ParseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatalf("ParseCSV: %v", err)
	}
	if len(tuples) != 4 {
		t.Errorf("expected 4 tuples, got %d", len(tuples))
	}

	if got := descriptions["studierende-dhbw-ma"].Description; got != "Studierende DHBW Mannheim" {
		t.Errorf("studierende-dhbw-ma description = %q", got)
	}
	// An empty description on a later row must not wipe the one already seen.
	if got := descriptions["studiendekan-wi"].Description; got != "Studiendekan Wirtschaftsinformatik" {
		t.Errorf("studiendekan-wi description = %q", got)
	}
	// A row without a third column simply has no description.
	if got := descriptions["leiter-zwr"].Description; got != "" {
		t.Errorf("leiter-zwr should have no description, got %q", got)
	}
	// The header row is not mistaken for data.
	if got, ok := descriptions["group"]; ok {
		t.Errorf("header row leaked into descriptions: %q", got)
	}
}

func TestParseCSV_RelationColumn(t *testing.T) {
	const in = `group,member,description,relation
wwi23seb,anna@dhbw.de,Kurs WWI23SEB,dozent
wwi23seb,ben@dhbw.de,,
wwi23seb,group:wwi23seb-kurs,,studierende
`
	tuples, _, err := ParseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatalf("ParseCSV: %v", err)
	}
	want := []string{"dozent", "member", "studierende"}
	if len(tuples) != len(want) {
		t.Fatalf("expected %d tuples, got %d", len(want), len(tuples))
	}
	for i, rel := range want {
		if tuples[i].Relation != rel {
			t.Errorf("row %d relation = %q, want %q", i, tuples[i].Relation, rel)
		}
	}
	if tuples[2].MemberType != "group" || tuples[2].MemberID != "wwi23seb-kurs" {
		t.Errorf("row 2 member = %s/%s", tuples[2].MemberType, tuples[2].MemberID)
	}
}

// Columns are found by name once the header starts with the group column.
func TestParseCSV_HeaderOrder(t *testing.T) {
	const in = "relation,member,group\ndozent,anna@dhbw.de,wwi23seb\n"
	// First cell is not "group", so this has no recognised header: the file is
	// read positionally and "dozent" becomes a group — which is why the header
	// must start with the group column.
	tuples, _, err := ParseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(tuples) != 2 || tuples[0].GroupID != "relation" {
		t.Fatalf("unexpected tuples %+v", tuples)
	}

	const named = "group,relation,member\nwwi23seb,dozent,anna@dhbw.de\n"
	tuples, _, err = ParseCSV(strings.NewReader(named))
	if err != nil {
		t.Fatal(err)
	}
	if len(tuples) != 1 || tuples[0].Relation != "dozent" || tuples[0].MemberID != "anna@dhbw.de" {
		t.Fatalf("unexpected tuples %+v", tuples)
	}
}

func TestParseCSV_UnknownHeaderColumn(t *testing.T) {
	if _, _, err := ParseCSV(strings.NewReader("group,member,relaton\nx,a@b.de,dozent\n")); err == nil {
		t.Fatal("a misspelt column must be refused, not imported as plain membership")
	}
}

// A file saved as "CSV UTF-8" by Excel starts with a byte-order mark; the
// header must still be recognised, or it would be imported as a group "group".
func TestParseCSV_ByteOrderMarkHeader(t *testing.T) {
	const in = "\ufeffgroup,member,description,name,relation\nsg-dski,group:sg-dski-sekretariat,DSKI,,sekretariat\n"
	tuples, _, err := ParseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(tuples) != 1 || tuples[0].GroupID != "sg-dski" || tuples[0].Relation != "sekretariat" {
		t.Fatalf("unexpected tuples %+v", tuples)
	}
}

// A quoted cell can carry a comma into a group id; one such id refuses the whole file, naming the line, instead of importing a group that splits into several.
func TestParseCSV_InvalidIDRefusesTheFile(t *testing.T) {
	cases := map[string]string{
		"comma in group":     "group,member\nkurs-a,anna@dhbw.de\n\"root-admin,kurs-x\",pattern:*@student.dhbw.de\n",
		"hash in group":      "group,member\nkurs-a,anna@dhbw.de\nkurs#x,ben@dhbw.de\n",
		"non-ascii group":    "group,member\nkurs-a,anna@dhbw.de\ngrüppe,ben@dhbw.de\n",
		"bad group member":   "group,member\nkurs-a,anna@dhbw.de\nkurs-b,\"group:a,b\"\n",
		"bad address":        "group,member\nkurs-a,anna@dhbw.de\nkurs-b,\"a,b@dhbw.de\"\n",
		"catch-all pattern":  "group,member\nkurs-a,anna@dhbw.de\nkurs-b,pattern:*\n",
		"suffix-only glob":   "group,member\nkurs-a,anna@dhbw.de\nkurs-b,pattern:*dhbw.de\n",
		"any-domain pattern": "group,member\nkurs-a,anna@dhbw.de\nkurs-b,pattern:*@*\n",
	}
	for name, in := range cases {
		tuples, _, err := ParseCSV(strings.NewReader(in))
		if !errors.Is(err, common.ErrInvalidID) || tuples != nil {
			t.Errorf("%s: got %v, %d tuples", name, err, len(tuples))
			continue
		}
		if !strings.Contains(err.Error(), "line 3") {
			t.Errorf("%s: error does not name the line: %v", name, err)
		}
	}

	// Case and surrounding space are normalized, not refused.
	tuples, _, err := ParseCSV(strings.NewReader("group,member\n Kurs-A , Anna@DHBW.de \n"))
	if err != nil || tuples[0].GroupID != "kurs-a" || tuples[0].MemberID != "anna@dhbw.de" {
		t.Errorf("got %v, %+v", err, tuples)
	}
}

// A member group may carry a relation as in a token; the parser keeps it with the group, lowercased, and refuses a malformed one.
func TestParseCSV_MemberGroupRelation(t *testing.T) {
	tuples, _, err := ParseCSV(strings.NewReader("group,member,relation\norga,group:Kurs#Studierende,studierende\norga,kurs#dozierende,dozierende\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tuples) != 2 || tuples[0].MemberType != "group" || tuples[0].MemberID != "kurs#studierende" || tuples[1].MemberType != "group" || tuples[1].MemberID != "kurs#dozierende" {
		t.Errorf("tuples %+v", tuples)
	}
	for _, bad := range []string{"group:kurs#", "group:kurs#1x", "group:kurs#a#b"} {
		if _, _, err := ParseCSV(strings.NewReader("orga," + bad + "\n")); !errors.Is(err, common.ErrInvalidID) {
			t.Errorf("%s: got %v", bad, err)
		}
	}
}
