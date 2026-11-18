package timingshapes

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestTheClauseIndexIsGathered holds Clauses and SpecReds (#1679): every
// clause of REQUIREMENTS.md's TIME table with a code anchor (its unbuilt
// block, held by make conventions, lists the rest) and C1 to C16 has a row, and every
// row a law, a named shape or the reason it has neither; every law it cites
// is judged in the file that holds it; every shape it cites is named, and
// every named shape is cited. Each spec red's shapes are members of an
// expected-red class of its issue that records them red under its law.
func TestTheClauseIndexIsGathered(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	requirements := read("../../../REQUIREMENTS.md")
	_, unbuilt, _ := strings.Cut(requirements, "<!-- BEGIN UNBUILT")
	unbuilt, _, _ = strings.Cut(unbuilt, "<!-- END UNBUILT")
	var want []string
	for _, m := range regexp.MustCompile(`(?m)^\| (TIME-[0-9]+) \|`).FindAllStringSubmatch(requirements, -1) {
		if !regexp.MustCompile(`\b` + m[1] + `\b`).MatchString(unbuilt) {
			want = append(want, m[1])
		}
	}
	for n := 1; n <= 16; n++ {
		want = append(want, fmt.Sprintf("C%d", n))
	}
	var got []string
	for _, c := range Clauses {
		got = append(got, c.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the index's clauses are %v, want REQUIREMENTS.md's TIME rows and C1 to C16: %v", got, want)
	}

	// Where each law and invariant is judged: oracle_test.go names its laws,
	// identity_test.go and extinf_law_test.go theirs, invariants.go its IDs.
	judgedIn := map[string]string{"3": "../../packager/identity_test.go", "7": "../../packager/identity_test.go",
		"8": "../../hls/extinf_law_test.go"}
	timing, invariants := read("../../timing/oracle_test.go"), read("../../timing/invariants.go")
	judged := func(law string) bool {
		if file, elsewhere := judgedIn[law]; elsewhere {
			return strings.Contains(read(file), `Report(t, "`+law+`"`)
		}
		return regexp.MustCompile(`name: +"`+law+`"`).MatchString(timing) || strings.Contains(timing, `Report(t, "`+law+`"`) ||
			regexp.MustCompile(`(?s)var invariantIDs = \[\]string\{[^}]*"`+law+`"`).MatchString(invariants)
	}
	named := Named()
	var cited []string
	for _, c := range Clauses {
		if len(c.Laws) == 0 && len(c.Shapes) == 0 && c.None == "" {
			t.Errorf("%s: no law, no named shape and no reason for neither", c.ID)
		}
		for _, law := range c.Laws {
			if !judged(law) {
				t.Errorf("%s: law or invariant %q is judged nowhere", c.ID, law)
			}
		}
		for _, shape := range c.Shapes {
			cited = append(cited, shape)
			if !slices.ContainsFunc(named, func(f Feed) bool { return strings.HasPrefix(f.Name, shape) }) {
				t.Errorf("%s: no named shape starts %q", c.ID, shape)
			}
		}
	}
	for _, f := range named {
		if !slices.ContainsFunc(cited, func(s string) bool { return strings.HasPrefix(f.Name, s) }) {
			t.Errorf("named shape %q cites no clause of the index", f.Name)
		}
	}

	for _, s := range SpecReds {
		i := slices.IndexFunc(Clauses, func(c Clause) bool { return c.ID == s.Clause })
		if i < 0 || !slices.Contains(Clauses[i].Laws, s.Law) || !slices.Contains(Clauses[i].Shapes, s.Shape) {
			t.Errorf("%s: clause %s does not cite both %q and the shape %q", s.Issue, s.Clause, s.Law, s.Shape)
		}
		var members []Feed
		for _, f := range named {
			if strings.HasPrefix(f.Name, s.Shape) {
				members = append(members, f)
			}
		}
		class := slices.IndexFunc(ExpectedRed, func(c RedClass) bool { _, listed := c.Red[s.Law]; return c.Issue == s.Issue && listed })
		switch {
		case len(members) == 0:
			t.Errorf("%s: no named shape starts %q", s.Issue, s.Shape)
		case class < 0:
			t.Errorf("%s: no expected-red class of the issue is listed under %q", s.Issue, s.Law)
		case ExpectedRed[class].Red[s.Law][NamedDraw].Red == 0:
			t.Errorf("%s: its class records no named shape red under %q", s.Issue, s.Law)
		default:
			for _, f := range members {
				if !ExpectedRed[class].Member(f) {
					t.Errorf("%s: named shape %q is no member of its class under %q", s.Issue, f.Name, s.Law)
				}
			}
		}
	}
}

// TestOutsideCitesTheUserGuidesClauses is TC-F6 (#1650): every clause of the
// user guide that Outside cites is named in the guide's "Input requirements"
// section, as a table row's first cell or a bold bullet. Only the names are
// held, not the prose (the lead's decision of 2026-11-07 on #1650). It holds
// guideClauses, the constants Outside's reasons are built from, not the
// reasons' strings: a reason that cites a guide clause literally, without a
// constant, is not held.
func TestOutsideCitesTheUserGuidesClauses(t *testing.T) {
	guide, err := os.ReadFile("../../../docs/user-guide.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(guide), "\n### Input requirements\n")
	if !found {
		t.Fatal(`docs/user-guide.md has no "### Input requirements" section`)
	}
	section, _, _ = strings.Cut(section, "\n### ")
	for _, clause := range guideClauses {
		if !strings.Contains(section, "\n| "+clause+" |") && !strings.Contains(section, "**"+clause+"**") {
			t.Errorf("Outside cites the user guide's %q clause, which its Input requirements section does not name", clause)
		}
	}
}

// TestOutsideReadsAudioLag is #1770: the #1109 reason reads audio against its
// video as the feed sends it, AudioLead and each track's Lag at media 0, so
// #1102's first arm (both 1.2 s late) is inside, as TIME-4 and C6 rely on, and
// so is its second (video 1.1 s late, audio on time: audio 1.1 s ahead, inside
// d + DriftTolerance at d = 2 s since #1465). The second arm with its audio sent
// 2 s later than that is 3.1 s ahead, outside; sent 1.1 s earlier than the
// video's lag it is level, inside; sent 2.2 s earlier it is 1.1 s behind,
// outside: Lag counts against AudioLead, not with it.
func TestOutsideReadsAudioLag(t *testing.T) {
	named := Named()
	for _, c := range []struct {
		prefix    string
		audioLead time.Duration
		outside   bool
	}{
		{"#1102 torn return, phase 700ms", 0, false},
		{"#1102 torn return, phase 500ms", 0, false},
		{"#1102 torn return, phase 500ms", 2 * time.Second, true},
		{"#1102 torn return, phase 500ms", -1100 * time.Millisecond, false},
		{"#1102 torn return, phase 500ms", -2200 * time.Millisecond, true},
	} {
		i := slices.IndexFunc(named, func(f Feed) bool { return strings.HasPrefix(f.Name, c.prefix) })
		if i < 0 {
			t.Fatalf("no named shape starts %q", c.prefix)
		}
		f := named[i]
		f.AudioLead = c.audioLead
		got := f.Outside()
		if c.outside && !strings.Contains(got, "#1109") || !c.outside && got != "" {
			t.Errorf("%s, AudioLead %v: Outside() = %q, want the #1109 reason: %v", f.Name, c.audioLead, got, c.outside)
		}
	}
}
