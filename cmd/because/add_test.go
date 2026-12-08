package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func add(t *testing.T, args []string, stdin string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runAdd(&out, args, strings.NewReader(stdin))
	return out.String(), err
}

func TestAddInsertsAboveTheResolvedMarkerSoTheRowMatches(t *testing.T) {
	p := setup(t, sample)
	if _, err := add(t, []string{"newrow", "brand new symptom", "out", "A new cause.", "2026-10-18", "", "", "notes"}, ""); err != nil {
		t.Fatal(err)
	}
	tb, err := load()
	if err != nil {
		t.Fatal(err)
	}
	if hits := tb.Hits("out", "a brand new symptom appeared", today); len(hits) != 1 || hits[0].ID != "newrow" {
		t.Fatalf("added row does not match: %v", hits)
	}
	if len(tb.Stranded) != 0 || len(tb.Resolved) != 1 {
		t.Fatalf("stranded=%d resolved=%d", len(tb.Stranded), len(tb.Resolved))
	}
	b, _ := os.ReadFile(p)
	want := "old\tstale thing\tout\tLong gone.\t2026-08-01\t2026-09-01\t-\tx\n" +
		"newrow\tbrand new symptom\tout\tA new cause.\t2026-10-18\t-\t-\tnotes\n" +
		"\n# resolved\n"
	if !strings.Contains(string(b), want) {
		t.Fatalf("row not placed after the last active row with the blank line kept:\n%s", b)
	}
}

func TestAddTakesOneTabSeparatedRowOnStdinVerbatim(t *testing.T) {
	p := setup(t, sample)
	row := "piped\t(?i)piped thing\tin\tPiped cause.\t2026-10-18\tnever\ttrue\tsrc"
	if _, err := add(t, nil, "\n"+row+"\n"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), row+"\n\n# resolved") {
		t.Fatalf("row not inserted verbatim above the marker:\n%s", b)
	}
}

func TestAddRefusesAMalformedRowAndLeavesTheTableAlone(t *testing.T) {
	p := setup(t, sample)
	for name, c := range map[string]struct {
		args  []string
		stdin string
	}{
		"bad where":        {[]string{"a", "b", "sideways", "c", "2026-10-18", "-", "-", "x"}, ""},
		"bad regex":        {[]string{"a", "(", "out", "c", "2026-10-18", "-", "-", "x"}, ""},
		"bad since":        {[]string{"a", "b", "out", "c", "today", "-", "-", "x"}, ""},
		"missing cause":    {[]string{"a", "b", "out", "", "2026-10-18", "-", "-", "x"}, ""},
		"too few args":     {[]string{"a", "b", "out"}, ""},
		"tab in argument":  {[]string{"a", "b\tc", "out", "c", "2026-10-18", "-", "-", "x"}, ""},
		"duplicate id":     {[]string{"token", "b", "out", "c", "2026-10-18", "-", "-", "x"}, ""},
		"resolved id":      {[]string{"done", "b", "out", "c", "2026-10-18", "-", "-", "x"}, ""},
		"two stdin rows":   {nil, "a\tb\tout\tc\t2026-10-18\t-\t-\tx\nd\te\tout\tf\t2026-10-18\t-\t-\tx\n"},
		"empty stdin":      {nil, ""},
		"short stdin row":  {nil, "a\tb\tout\n"},
		"comment on stdin": {nil, "# a\tb\tout\tc\t2026-10-18\t-\t-\tx\n"},
	} {
		if _, err := add(t, c.args, c.stdin); err == nil {
			t.Errorf("%s: added without error", name)
		}
	}
	b, _ := os.ReadFile(p)
	if string(b) != sample {
		t.Fatalf("a refused row changed the table:\n%s", b)
	}
}

func TestAddWithoutAMarkerAppendsAndCreatesAMissingTable(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "because.tsv")
	t.Setenv("BECAUSE_FILE", p)
	if _, err := add(t, []string{"first", "x y z", "out", "c", "2026-10-18", "-", "-", "-"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := add(t, []string{"second", "a b c", "out", "c", "2026-10-18", "-", "-", "-"}, ""); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "first\tx y z\tout\tc\t2026-10-18\t-\t-\t-\nsecond\ta b c\tout\tc\t2026-10-18\t-\t-\t-\n" {
		t.Fatalf("unexpected table:\n%s", b)
	}
}

func TestAddWritesThroughASymlinkAndKeepsTheMode(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.tsv")
	if err := os.WriteFile(real, []byte(sample), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "because.tsv")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BECAUSE_FILE", link)
	if _, err := add(t, []string{"linked", "abc", "out", "c", "2026-10-18", "-", "-", "-"}, ""); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced")
	}
	fi, _ := os.Stat(real)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(real)
	if !strings.Contains(string(b), "linked\tabc") {
		t.Fatal("row not written to the symlink's target")
	}
}

func TestReviewApplyLeavesATableThatChangedWhileItsChecksRan(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "because.tsv")
	table := "edit\tx y z\tout\tc\t2026-10-18\t-\tprintf 'late\\ta b c\\tout\\tc\\t2026-10-18\\t-\\t-\\t-\\n' >> " + p + "; exit 1\t-\n"
	if err := os.WriteFile(p, []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BECAUSE_FILE", p)
	t.Setenv("BECAUSE_STATE_DIR", filepath.Join(dir, "state"))
	var out bytes.Buffer
	if err := runReview(&out, true, today); err == nil || !strings.Contains(err.Error(), "changed while review ran") {
		t.Fatalf("err = %v", err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "late\ta b c") || strings.Contains(string(b), resolvedMarker) {
		t.Fatalf("review overwrote a concurrent edit:\n%s", b)
	}
}
