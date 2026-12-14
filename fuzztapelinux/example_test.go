package linux_test

import (
	"fmt"
	"testing"

	base "github.com/tmc/go-linux"
	linux "github.com/tmc/go-linux/fuzztapelinux"
	"github.com/tmc/go-linux/fuzztapelinux/net"
	"github.com/tmc/go-linux/fuzztapelinux/oci"
	basenet "github.com/tmc/go-linux/net"
	baseoci "github.com/tmc/go-linux/oci"
)

func Example() {
	sig, err := linux.ParseSignal("TERM")
	fmt.Println(sig == linux.SIGTERM, err)
	// Output: true <nil>
}

func TestCompatibility(t *testing.T) {
	var _ func(base.Config) (*base.Machine, error) = linux.New
	var _ func(*linux.Snapshot, linux.Config) (*linux.Machine, error) = base.Restore
	var _ *basenet.AllowPolicy = net.Allow("example.org")
	var _ func(string, baseoci.Options) (*baseoci.Image, error) = oci.Open
	if linux.ErrStepLimit != base.ErrStepLimit || oci.ErrNotCached != baseoci.ErrNotCached {
		t.Fatal("error identity changed")
	}
}
