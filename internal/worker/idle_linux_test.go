package worker

import (
	"testing"
	"time"
)

func TestParseMutter(t *testing.T) {
	if d, ok := parseMutter("(uint64 14249,)\n"); !ok || d != 14249*time.Millisecond {
		t.Fatalf("%v %v", d, ok)
	}
	if _, ok := parseMutter("Error: GDBus.Error"); ok {
		t.Fatal("parsed an error")
	}
}

func TestLogindRules(t *testing.T) {
	if got := sinceUsec("0", time.Now()); got != 0 {
		t.Fatal(got)
	}
	m := parseProps("Id=3\nClass=user\nIdleHint=yes\n")
	if m["Id"] != "3" || m["IdleHint"] != "yes" {
		t.Fatal(m)
	}
}
