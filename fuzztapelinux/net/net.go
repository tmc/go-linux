package net

import (
	"net/netip"

	base "github.com/tmc/go-linux/net"
)

type (
	AllowPolicy = base.AllowPolicy
	DenyPolicy  = base.DenyPolicy
	Destination = base.Destination
)

// IsPrivate reports whether an address requires AllowPrivateIP.
func IsPrivate(ip netip.Addr) bool {
	return base.IsPrivate(ip)
}

// Allow returns an allow rule for a host pattern.
func Allow(host string) *AllowPolicy {
	return base.Allow(host)
}

// AllowAll matches all hosts. Private addresses still require AllowPrivateIP.
func AllowAll() *AllowPolicy {
	return base.AllowAll()
}

// Deny returns a deny rule for a host pattern.
func Deny(host string) *DenyPolicy {
	return base.Deny(host)
}
