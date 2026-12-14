package net_test

import (
	"fmt"
	"net/netip"

	"github.com/tmc/go-linux/fuzztapelinux/net"
)

func Example() {
	fmt.Println(net.IsPrivate(netip.MustParseAddr("127.0.0.1")))
	// Output: true
}
