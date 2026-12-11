package main

import (
	"os"
	"strings"
	"testing"
)

// TestFirewallRule adds a rule for a made-up program twice and removes it,
// on a computer where the test has administrator rights (CI runners do).
func TestFirewallRule(t *testing.T) {
	if !isAdmin() {
		t.Skip("needs administrator rights")
	}
	real := firewallRule
	firewallRule = real + " test"
	t.Cleanup(func() { firewallRule = real })
	exe := `C:\Program Files\Remoter test\remoter.exe`
	t.Cleanup(func() { removeFirewallRule(exe) })

	count := func() int {
		out, _ := netsh(word("show"), word("rule"), [2]string{"name", firewallRule}, word("verbose"))
		return strings.Count(strings.ToLower(out), strings.ToLower(exe))
	}
	for range 2 {
		if err := allowThroughFirewall(exe); err != nil {
			t.Fatal(err)
		}
		if n := count(); n != 1 {
			t.Fatalf("%d rules for %s, want 1", n, exe)
		}
	}
	out, _ := netsh(word("show"), word("rule"), [2]string{"name", firewallRule}, word("verbose"))
	if !strings.Contains(out, "100.64.0.0/10") {
		t.Errorf("rule does not let Tailscale in:\n%s", out)
	}
	if testing.Verbose() {
		os.Stdout.WriteString(out)
	}
	removeFirewallRule(exe)
	if n := count(); n != 0 {
		t.Fatalf("%d rules left after removing", n)
	}
}
