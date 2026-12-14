package oci_test

import (
	"bytes"
	"fmt"

	"github.com/tmc/go-linux/fuzztapelinux/oci"
)

func Example() {
	_, err := oci.Read(bytes.NewReader(nil))
	fmt.Println(err != nil)
	// Output: true
}
