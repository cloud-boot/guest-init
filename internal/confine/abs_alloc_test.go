package confine

import "testing"

// A root of "/" returns the cleaned path as is: no concatenation, no copy.
func TestAbsRootSlashDoesNotAllocateMoreThanClean(t *testing.T) {
	r, err := Open("/")
	if err != nil {
		t.Skip("cannot open /:", err)
	}
	const p = "/etc/myname"
	base := testing.AllocsPerRun(200, func() { _, _ = Clean(p) })
	got := testing.AllocsPerRun(200, func() { _, _ = r.Abs(p) })
	if got > base {
		t.Fatalf("Abs on / allocates %v, Clean alone %v", got, base)
	}
	if a, _ := r.Abs(p); a != p {
		t.Fatalf("Abs = %q", a)
	}
}
