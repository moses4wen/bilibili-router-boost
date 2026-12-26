//go:build !linux

package main

import "net"

func startSmartPort80Listener(rawLn net.Listener, _ string) net.Listener {
	return rawLn
}
