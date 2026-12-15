//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// ignoreSIGPIPE keeps the process alive if stdout is piped into e.g. head, so
// the deferred device Close still sends CloseSession instead of leaving a
// stale MTP session on the device.
func ignoreSIGPIPE() { signal.Ignore(syscall.SIGPIPE) }
