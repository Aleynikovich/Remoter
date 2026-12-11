//go:build !windows

package main

// Only Windows blocks Remoter until someone allows it; elsewhere the
// firewall, if any, is left to the user.

func ensureFirewall(string)     {}
func removeFirewallRule(string) {}
