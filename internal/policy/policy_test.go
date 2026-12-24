package policy

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// parseFloorCase is one ParseFloor input and what it must parse to.
type parseFloorCase struct {
	in      string
	wantErr bool
	pct     bool
	count   int32
	percent int32
	raw     string
}

func (tc parseFloorCase) run(t *testing.T) {
	f, err := ParseFloor(tc.in)
	if tc.wantErr {
		if err == nil {
			t.Fatalf("ParseFloor(%q) = %+v, want error", tc.in, f)
		}
		if !strings.Contains(err.Error(), AnnotationOnDemand) {
			t.Errorf("error %q does not name the annotation", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("ParseFloor(%q): %v", tc.in, err)
	}
	if f.isPct != tc.pct || f.count != tc.count || f.percent != tc.percent {
		t.Errorf("ParseFloor(%q) = %+v, want pct=%v count=%d percent=%d", tc.in, f, tc.pct, tc.count, tc.percent)
	}
	if f.String() != tc.raw {
		t.Errorf("String() = %q, want %q", f.String(), tc.raw)
	}
}

func TestParseFloor(t *testing.T) {
	cases := []parseFloorCase{
		{in: "2", count: 2, raw: "2"},
		{in: "0", count: 0, raw: "0"},
		{in: "  3 ", count: 3, raw: "3"},
		{in: "\t7\n", count: 7, raw: "7"},
		{in: "30%", pct: true, percent: 30, raw: "30%"},
		{in: " 30% ", pct: true, percent: 30, raw: "30%"},
		{in: "30 %", pct: true, percent: 30, raw: "30%"},
		{in: "007", count: 7, raw: "7"},
		{in: "050%", pct: true, percent: 50, raw: "50%"},
		{in: strings.Repeat("0", MaxAnnotationValue-1) + "2", count: 2, raw: "2"},
		{in: strings.Repeat("0", MaxAnnotationValue) + "2", wantErr: true}, // too long, even though it would parse
		{in: "0%", pct: true, percent: 0, raw: "0%"},
		{in: "100%", pct: true, percent: 100, raw: "100%"},
		{in: "101%", wantErr: true},
		{in: "250%", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "-5%", wantErr: true},
		{in: "", wantErr: true},
		{in: "   ", wantErr: true},
		{in: "%", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "2.5", wantErr: true},
		{in: "2.5%", wantErr: true},
		{in: "30%%", wantErr: true},
		{in: "two", wantErr: true},
		{in: "0x10", wantErr: true},
		{in: "99999999999", wantErr: true}, // overflows int32
	}
	for _, tc := range cases {
		t.Run(tc.in, tc.run)
	}
}

func TestTruncate(t *testing.T) {
	short := strings.Repeat("a", MaxQuotedValue)
	if Truncate(short) != short {
		t.Errorf("Truncate(%d bytes) changed the value", len(short))
	}
	if got := Truncate(short + "b"); got != short+"…" {
		t.Errorf("Truncate = %q", got)
	}
	// A multi-byte rune straddling the cut is dropped whole.
	v := strings.Repeat("a", MaxQuotedValue-1) + "é" + "tail"
	got := Truncate(v)
	if got != strings.Repeat("a", MaxQuotedValue-1)+"…" || !utf8.ValidString(got) {
		t.Errorf("Truncate cut a rune: %q", got)
	}
	// Invalid UTF-8 still comes back bounded.
	bad := strings.Repeat("\x80", 1000)
	if got := Truncate(bad); len(got) > MaxQuotedValue+len("…") {
		t.Errorf("Truncate(invalid UTF-8) = %d bytes", len(got))
	}
}

// Errors quote at most MaxQuotedValue bytes of the value, so the
// InvalidAnnotation Event note stays far below the 1 KiB limit.
func TestParseErrorsQuoteTruncatedValue(t *testing.T) {
	for _, v := range []string{
		strings.Repeat("\U000f0000", 10000), // non-printable: %q expands each rune to 10 bytes
		strings.Repeat("\xff", 10000),
		strings.Repeat("x", 10000),
		"+" + strings.Repeat("x", 200),
		strings.Repeat("9", 200) + "%",
		strings.Repeat("9", 200),
	} {
		_, ferr := ParseFloor(v)
		_, oerr := ParseOthers(v)
		for _, err := range []error{ferr, oerr} {
			if err == nil {
				t.Fatalf("no error for a %d-byte value", len(v))
			}
			if n := len(err.Error()); n > 400 {
				t.Errorf("error is %d bytes: %.120q", n, err.Error())
			}
		}
	}
}

func mustFloor(t *testing.T, v string) Floor {
	t.Helper()
	f, err := ParseFloor(v)
	if err != nil {
		t.Fatalf("ParseFloor(%q): %v", v, err)
	}
	return f
}

func TestFloorFor(t *testing.T) {
	cases := []struct {
		floor    string
		replicas int32
		want     int32
	}{
		{"30%", 3, 1},
		{"30%", 4, 2},
		{"50%", 3, 2},
		{"50%", 4, 2},
		{"10%", 10, 1},
		{"10%", 11, 2},
		{"1%", 1, 1},
		{"1%", 100, 1},
		{"1%", 101, 2},
		{"0%", 10, 0},
		{"0%", math.MaxInt32, 0},
		{"100%", 7, 7},
		{"100%", math.MaxInt32, math.MaxInt32},
		{"1%", math.MaxInt32, 21474837},
		{"33%", math.MaxInt32, 708669604},
		{"33%", 100, 33},
		{"2", 5, 2},
		{"2", 2, 2},
		{"5", 3, 3}, // capped at replicas
		{"0", 3, 0},
		{"2", 0, 0},
		{"50%", 0, 0},
		{"2", -1, 0},
		{"100%", -4, 0},
	}
	for _, tc := range cases {
		got := mustFloor(t, tc.floor).For(tc.replicas)
		if got != tc.want {
			t.Errorf("Floor(%q).For(%d) = %d, want %d", tc.floor, tc.replicas, got, tc.want)
		}
	}
}

func TestFloorForPercentNeverExceedsReplicas(t *testing.T) {
	for pct := 0; pct <= 100; pct++ {
		f := mustFloor(t, strconv.Itoa(pct)+"%")
		for r := int32(0); r <= 200; r++ {
			got := f.For(r)
			if got > r || got < 0 {
				t.Fatalf("%d%% of %d = %d, outside [0, %d]", pct, r, got, r)
			}
			// ceil(r*pct/100) in integer arithmetic.
			want := (r*int32(pct) + 99) / 100
			if got != want {
				t.Fatalf("%d%% of %d = %d, want %d", pct, r, got, want)
			}
		}
	}
}

func TestParseOthers(t *testing.T) {
	cases := []struct {
		in      string
		want    Others
		wantErr bool
	}{
		{"", OthersSpotPreferred, false},
		{"  ", OthersSpotPreferred, false},
		{"spot-preferred", OthersSpotPreferred, false},
		{"spot-only", OthersSpotOnly, false},
		{" spot-only ", OthersSpotOnly, false},
		{"Spot-Only", OthersSpotPreferred, true},
		{"on-demand", OthersSpotPreferred, true},
		{"spot", OthersSpotPreferred, true},
	}
	for _, tc := range cases {
		got, err := ParseOthers(tc.in)
		if got != tc.want {
			t.Errorf("ParseOthers(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseOthers(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), AnnotationOthers) {
			t.Errorf("error %q does not name the annotation", err)
		}
	}
	if DefaultOthers != OthersSpotPreferred {
		t.Errorf("DefaultOthers = %q, want spot-preferred", DefaultOthers)
	}
}

func TestNames(t *testing.T) {
	// The contract fixes these strings; the chart and docs depend on them.
	cases := [][2]string{
		{AnnotationOnDemand, "ballast.io/on-demand"},
		{AnnotationOthers, "ballast.io/others"},
		{SchedulingGate, "ballast.io/capacity"},
		{LabelCapacity, "ballast.io/capacity"},
		{DeletionCostAnnotation, "controller.kubernetes.io/pod-deletion-cost"},
		{RevisionAnnotation, "deployment.kubernetes.io/revision"},
	}
	for _, c := range cases {
		if c[0] != c[1] {
			t.Errorf("constant = %q, want %q", c[0], c[1])
		}
	}
}
