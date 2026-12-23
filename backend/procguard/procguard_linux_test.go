package procguard

import (
	"os/exec"
	"testing"
)

func TestProtectHidesTheProcessAndStillStartsPrograms(t *testing.T) {
	if err := Protect(); err != nil {
		t.Fatal(err)
	}
	value, err := dumpable()
	if err != nil {
		t.Fatal(err)
	}
	if value != 0 {
		t.Fatalf("dumpable = %d, want 0", value)
	}
	if out, err := exec.Command("echo", "ok").Output(); err != nil || string(out) != "ok\n" {
		t.Fatalf("starting a program afterwards: %q, %v", out, err)
	}
}
