package config

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zclconf/go-cty/cty"
)

// bombAllocBound is what a REFUSED bomb may allocate in total: the budget plus
// the parser's own working set, with a wide margin. The reviewer measured
// 237 MiB to 2.7 GiB (nested-for: 8 GiB) for these inputs when nothing bounded
// them; the bombs of the second review ran 4 s to 17 h, see bombTimeBound.
const bombAllocBound = 192 << 20

// bombTimeBound is what a refusal may take: the reviewed bombs ran 4 s to 17 h
// before they were refused (a legitimate document takes milliseconds).
const bombTimeBound = 3 * time.Second

// doublingLocals is a chain of n locals that each double the previous one,
// starting from a base string of 1000 bytes; the last one is never used.
func doublingLocals(n int, last string) string {
	var b strings.Builder
	b.WriteString("#guest-init\nlocals {\n  a0 = \"" + strings.Repeat("x", 1000) + "\"\n")
	for i := 1; i < n; i++ {
		fmt.Fprintf(&b, "  a%d = \"${local.a%d}${local.a%d}\"\n", i, i-1, i-1)
	}
	b.WriteString("}\n" + last)
	return b.String()
}

// bombs are the inputs of the review of feat/hcl2: each returned err == nil
// before the evaluation budget existed.
func bombs() map[string]string {
	return map[string]string{
		"doubling-locals": doublingLocals(18, "hostname = \"web\"\n"),
		// The second review: one call that does unbounded work before any
		// result exists to be charged.
		"huge-number":  "#guest-init\nhostname = jsonencode(1e30000000)\n",
		"format-float": "#guest-init\nhostname = format(\"%f\", 1e10000000)\n",
		"regex-loop": doublingLocals(11, "hostname = \"h${length([for i in range(1024) : regexall(\""+
			strings.Repeat("a?", 300)+"\", local.a10)])}\"\n"),
		"format-width": "#guest-init\nhostname = format(\"%200000000s\", \"\")\n",
		"setproduct":   "#guest-init\nhostname = \"h${length(setproduct(range(1000), range(1000)))}\"\n",
		"nested-for": "#guest-init\nlocals {\n  a = range(1000)\n}\n" +
			"hostname = \"h${length([for i in local.a : [for j in local.a : \"${i}-${j}\"]])}\"\n",
	}
}

// TestValueSizeUnread is first in the file on purpose: a null or unknown value
// costs its overhead only and is never read, and a regression must fail HERE,
// by assertion, before a later test crashes on it.
func TestValueSizeUnread(t *testing.T) {
	for name, v := range map[string]cty.Value{
		"null string":     cty.NullVal(cty.String),
		"unknown string":  cty.UnknownVal(cty.String),
		"null list":       cty.NullVal(cty.List(cty.String)),
		"unknown object":  cty.UnknownVal(cty.EmptyObject),
		"null in a tuple": cty.TupleVal([]cty.Value{cty.NullVal(cty.String), cty.UnknownVal(cty.Number)}),
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: valueSize read a value it must not: %v", name, r)
				}
			}()
			got := valueSize(v, 1<<30)
			want := int64(valueOverhead / 8)
			if v.Type().IsTupleType() {
				want *= 3
			}
			if got != want {
				t.Errorf("%s: size %d, want %d", name, got, want)
			}
		}()
	}
}

// TestBombsAreRefused asserts a REFUSAL, in bounded memory, under a memory
// limit: a regression must show as a failed test, not as a killed runner.
func TestBombsAreRefused(t *testing.T) {
	old := debug.SetMemoryLimit(1 << 30)
	t.Cleanup(func() { debug.SetMemoryLimit(old) })
	for name, doc := range bombs() {
		t.Run(name, func(t *testing.T) {
			if len(doc) > MaxInput {
				t.Fatalf("test input is %d bytes", len(doc))
			}
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			_, err := Parse([]byte(doc), nil)
			took := time.Since(start)
			runtime.ReadMemStats(&after)
			if took > bombTimeBound {
				t.Errorf("a refused bomb took %v, bound is %v", took, bombTimeBound)
			}
			if err == nil {
				t.Fatal("the bomb was evaluated, want a refusal")
			}
			if !strings.Contains(err.Error(), "budget") && !strings.Contains(err.Error(), "width or precision") &&
				!strings.Contains(err.Error(), "product") && !strings.Contains(err.Error(), "pattern longer") {
				t.Errorf("refused for another reason: %v", err)
			}
			if d := after.TotalAlloc - before.TotalAlloc; d > bombAllocBound {
				t.Errorf("a refused bomb allocated %d MiB, bound is %d MiB", d>>20, bombAllocBound>>20)
			}
		})
	}
}

// The bomb seeds of the fuzz corpus are the inputs above, as written files:
// the fuzzer starts from them and replays them in every `go test`.
func TestBombCorpusIsCurrent(t *testing.T) {
	for name, doc := range bombs() {
		file := "testdata/fuzz/FuzzParse/seed-bomb-" + name
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		want := "go test fuzz v1\n[]byte(" + strconv.Quote(doc) + ")\n"
		if string(got) != want {
			t.Errorf("%s is not the %s bomb of budget_test.go", file, name)
		}
		if len(doc) > 4096 {
			t.Errorf("%s: %d bytes, FuzzParse skips inputs above 4096", name, len(doc))
		}
	}
}

func TestFunctionGuards(t *testing.T) {
	big := strings.Repeat("x", 60000) // the source cap is 64 KiB
	cases := map[string]struct{ expr, want string }{
		"format width":       {`format("%5000s", "")`, "width or precision"},
		"format precision":   {`format("%.5000f", 1.5)`, "width or precision"},
		"formatlist width":   {`formatlist("%99999s", ["a"])`, "width or precision"},
		"formatlist amplify": {`formatlist("%4000s%4000s", range(1000))`, "budget"},
		"setproduct":         {`setproduct(range(65), range(64))`, "product"},
		"replace":            {`replace(local.big, "x", local.big)`, "budget"},
		"regex_replace":      {`regex_replace(local.big, "x", local.big)`, "budget"},
		"indent":             {`indent(100000000, "a\nb")`, "budget"},
		"join":               {`join(local.big, range(100))`, "budget"},
		"value too large":    {`"` + strings.Repeat("${local.big}", 40) + `"`, "budget"},
		"output only":        {`length(concat([local.b2], [local.b2]))`, "budget"},
		"function error":     {`jsondecode("{")`, "jsondecode"},
		"total":              {`"` + strings.Repeat("${local.b2}", 18) + `"`, "budget"},
		"huge number":        {`jsonencode(1e400)`, "budget"},
		"huge negative exp":  {`jsonencode(1e-400)`, "budget"},
		"huge number arg":    {`format("%f", 1e400)`, "budget"},
		"huge number sum":    {`1e400 + 1`, "budget"},
		"huge number neg":    {`-1e400`, "budget"},
		"regex pattern":      {`regex(local.big, "x")`, "pattern longer"},
		"regexall pattern":   {`length(regexall("` + strings.Repeat("a", MaxPattern+1) + `", "x"))`, "pattern longer"},
		"regex subject":      {`regex("x", local.b2)`, "pattern longer"},
		"regex_replace pat":  {`regex_replace("x", "` + strings.Repeat("a", MaxPattern+1) + `", "y")`, "pattern longer"},
		"regex_replace subj": {`regex_replace(local.b2, "x", "y")`, "pattern longer"},
		"regex work":         {`length([for i in range(1024) : regexall("` + strings.Repeat("a", 500) + `", local.big)])`, "regular expression work"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := "#guest-init\nlocals {\n  big = \"" + big + "\"\n  b2 = \"" + strings.Repeat("${local.big}", 30) + "\"\n}\nrun = [[\"echo\", \"${" + c.expr + "}\"]]\n"
			mustRefuse(t, doc, c.want)
		})
	}
}

// What a document may legitimately ask for stays allowed, at the edge of each
// bound.
func TestFunctionGuardsAllow(t *testing.T) {
	cases := []string{
		`format("%4096s", "")`,
		`format("%d-%s-%5.2f", 1, "a", 1.5)`,
		`format("%[1]s %[1]s %%", "a")`,
		`length(formatlist("%s-%s", ["a", "b"], "c"))`,
		`join(",", ["a", "b"])`,
		`replace("a.b.c", ".", "-")`,
		`indent(2, "a\nb")`,
		`indent(0, "a")`,
		`join("", ["a"])`,
		`replace("abc", "", "x")`,
		`regex_replace("abc", "b", "xx")`,
		`length(setproduct(range(64), range(64)))`,
		`jsonencode(1e300)`,
		`jsonencode(1e-300)`,
		`format("%f", 1.5e300)`,
		`1e300 * 10`,
		`regex("[a-z]+", "abc")`,
		`length(regexall("a", "banana"))`,
		`regex_replace("banana", "an", "AN")`,
		`regex("` + strings.Repeat("a", MaxPattern) + `", "` + strings.Repeat("a", MaxPattern) + `")`,
	}
	for _, expr := range cases {
		t.Run(expr, func(t *testing.T) {
			mustParse(t, "#guest-init\nrun = [[\"echo\", \"${"+expr+"}\"]]\n")
		})
	}
}

func TestFormatWidths(t *testing.T) {
	for _, c := range []struct {
		spec string
		want int64
	}{
		{"", 0},
		{"abc", 0},
		{"%s", 0},
		{"%5s", 5},
		{"%5.3f", 8},
		{"%-10s|%+4d", 14},
		{"%%", 0},
		{"%[2]d", 2},
		{"100%", 0},
		{"a%5s b%6s", 11},
	} {
		got, err := formatWidths(c.spec)
		if err != nil || got != c.want {
			t.Errorf("formatWidths(%q) = %d, %v; want %d", c.spec, got, err, c.want)
		}
	}
	if _, err := formatWidths("%4097s"); err == nil {
		t.Error("a width above the cap was accepted")
	}
	if _, err := formatWidths("%.99999999999999999999f"); err == nil {
		t.Error("a precision above the cap was accepted")
	}
	if _, err := formatWidths("%4096s"); err != nil {
		t.Errorf("a width at the cap was refused: %v", err)
	}
}

func TestValueSize(t *testing.T) {
	str := cty.StringVal("abcd")
	for _, c := range []struct {
		name string
		v    cty.Value
		min  int64 // payload bytes it must at least count
	}{
		{"string", str, 4},
		{"number", cty.NumberIntVal(1), 8},
		{"bool", cty.True, 8},
		{"list", cty.ListVal([]cty.Value{str, str}), 8},
		{"tuple", cty.TupleVal([]cty.Value{str, cty.NumberIntVal(2)}), 12},
		{"set", cty.SetVal([]cty.Value{str}), 4},
		{"map", cty.MapVal(map[string]cty.Value{"key": str}), 7},
		{"object", cty.ObjectVal(map[string]cty.Value{"key": str}), 7},
	} {
		if got := valueSize(c.v, 1<<30); got < c.min {
			t.Errorf("%s: size %d, want at least %d", c.name, got, c.min)
		}
	}
	// A big collection stops at the bound instead of walking it all.
	elems := make([]cty.Value, 1000)
	for i := range elems {
		elems[i] = cty.StringVal(strings.Repeat("y", 1000))
	}
	got := valueSize(cty.ListVal(elems), 5000)
	if got <= 5000 || got > 20000 {
		t.Errorf("size of a big list with bound 5000 = %d, want it to stop soon after the bound", got)
	}
}

func TestNumberSize(t *testing.T) {
	for _, c := range []struct {
		s       string
		refused bool
	}{
		{"1", false}, {"0", false}, {"-1", false}, {"1e300", false}, {"-1e300", false},
		{"1e-300", false}, {"1e400", true}, {"-1e400", true}, {"1e-400", true}, {"1e30000000", true},
	} {
		v, err := cty.ParseNumberVal(c.s)
		if err != nil {
			t.Fatal(err)
		}
		got := numberSize(v)
		if (got > MaxValueBytes) != c.refused {
			t.Errorf("numberSize(%s) = %d, refused = %v, want %v", c.s, got, got > MaxValueBytes, c.refused)
		}
	}
	// A number is charged by what it prints: 2^1000 has 302 digits.
	v, _ := cty.ParseNumberVal("1e300")
	if got := numberSize(v); got < 24+300*3/10 {
		t.Errorf("numberSize(1e300) = %d, below its digit count", got)
	}
}

func TestRegexMeter(t *testing.T) {
	var m meter
	if err := m.regex("a", "b", "x"); err != nil {
		t.Fatal(err)
	}
	if m.work != 4 {
		t.Errorf("work = %d, want (1+1)*(1+1) = 4", m.work)
	}
	if err := m.regex(strings.Repeat("a", MaxPattern), strings.Repeat("b", MaxSubject), "x"); err != nil {
		t.Errorf("a call at both caps was refused: %v", err)
	}
	if err := m.regex(strings.Repeat("a", MaxPattern+1), "", "x"); err == nil {
		t.Error("a pattern above the cap was accepted")
	}
	if err := m.regex("", strings.Repeat("b", MaxSubject+1), "x"); err == nil {
		t.Error("a subject above the cap was accepted")
	}
	m = meter{}
	n := 0
	for m.regex(strings.Repeat("a", 100), strings.Repeat("b", 1000), "x") == nil {
		n++
		if n > MaxRegexWork {
			t.Fatal("the work total never refused")
		}
	}
	if want := MaxRegexWork / (101 * 1001); n != want {
		t.Errorf("%d calls allowed, want %d", n, want)
	}
}

func TestMeter(t *testing.T) {
	var m meter
	if err := m.charge(MaxValueBytes, "x"); err != nil {
		t.Errorf("a value at the cap was refused: %v", err)
	}
	if err := m.charge(MaxValueBytes+1, "x"); err == nil {
		t.Error("a value above the cap was accepted")
	}
	m = meter{}
	n := 0
	for m.charge(MaxValueBytes, "x") == nil {
		n++
		if n > 1000 {
			t.Fatal("the total budget never ran out")
		}
	}
	if want := MaxEvalBytes / (MaxValueBytes + valueOverhead); n != want {
		t.Errorf("%d charges fit the budget, want %d", n, want)
	}
	m = meter{used: MaxEvalBytes - 100}
	if err := m.room(100, "x"); err != nil {
		t.Errorf("room for exactly what is left: %v", err)
	}
	if err := m.room(101, "x"); err == nil {
		t.Error("room for more than what is left")
	}
	if err := m.room(MaxValueBytes+1, "x"); err == nil {
		t.Error("room for more than one value")
	}
}
