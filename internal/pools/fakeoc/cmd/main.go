// The command oc of the tests: FAKE_OC names the cluster file.
package main

import (
	"os"

	"github.com/fwissem/opengpuaas/internal/pools/fakeoc"
)

func main() { os.Exit(fakeoc.Run(os.Getenv("FAKE_OC"), os.Args[1:])) }
