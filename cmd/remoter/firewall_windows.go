package main

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/aleynikovich/remoter/internal/update"
)

// Windows Firewall keeps other computers away from a program until someone
// allows it. It asks on screen the first time a program listens, but never
// for the boot service's host, which runs as the system account, and the
// answer only covers the file that asked: a copy from another folder, or
// the installed one, is blocked again. Remoter then still ran and listened,
// but nothing on the home network could find or reach it. So whenever it
// runs with administrator rights it allows itself in.

// firewallRule names Remoter's rule; tests use their own. It must not be
// what Windows names the rules it makes when someone answers its question
// ("remoter", "remoter.exe"): netsh matches names ignoring case, so those
// would pass for this one.
var firewallRule = "Remoter (home network and Tailscale)"

// firewallFrom is who the rule lets in: the networks this computer is on,
// the private and link-local ranges and Tailscale (100.64.0.0/10; its IPv6
// addresses are in fc00::/7), which is what the device list covers. The
// internet stays out, so a public IPv6 address or a forwarded port does not
// put the password prompt in front of everyone.
const firewallFrom = "localsubnet,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10,fc00::/7,fe80::/10"

// netsh runs "netsh advfirewall firewall" with args: a lone word, or a key
// and a value written key="value", the way netsh's own help quotes paths and
// names with spaces (Go would quote the whole "key=value").
func netsh(args ...[2]string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	line := "netsh advfirewall firewall"
	for _, a := range args {
		if a[1] == "" {
			line += " " + a[0]
		} else {
			line += " " + a[0] + `="` + a[1] + `"`
		}
	}
	cmd := exec.CommandContext(ctx, "netsh")
	update.HideWindow(cmd)
	cmd.SysProcAttr.CmdLine = line
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func word(w string) [2]string { return [2]string{w, ""} }

// allowThroughFirewall lets other computers on the home network and
// Tailscale reach exe. A rule already there for exe is left alone, even if
// someone turned it off.
func allowThroughFirewall(exe string) error {
	if strings.Contains(exe, `"`) {
		return fmt.Errorf("unusual program path %s", exe)
	}
	name := [2]string{"name", firewallRule}
	// The listing is in the system's language, but the path is not.
	out, err := netsh(word("show"), word("rule"), name, word("verbose"))
	if err == nil && strings.Contains(strings.ToLower(out), strings.ToLower(exe)) {
		return nil
	}
	// Not there, or not recognisably (a path the console code page
	// garbles): replace it, so repeated starts never pile up copies.
	netsh(word("delete"), word("rule"), name, [2]string{"program", exe})
	out, err = netsh(word("add"), word("rule"), name,
		word("dir=in"), word("action=allow"), word("enable=yes"), word("profile=any"),
		[2]string{"program", exe},
		[2]string{"remoteip", firewallFrom},
		[2]string{"description", "Lets computers on your home network and Tailscale find and reach Remoter."})
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// removeFirewallRule takes away the rule allowThroughFirewall added for exe.
func removeFirewallRule(exe string) {
	netsh(word("delete"), word("rule"), [2]string{"name", firewallRule}, [2]string{"program", exe})
}

// ensureFirewall allows this copy in when it can, logging why not.
func ensureFirewall(exe string) {
	if !isAdmin() || exe == "" {
		return
	}
	if err := allowThroughFirewall(exe); err != nil {
		log.Printf("could not let the home network through Windows Firewall: %v", err)
	}
}
