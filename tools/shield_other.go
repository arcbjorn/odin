//go:build !linux

package tools

// ShieldProcess does nothing here: there is no /proc that shows the environment of a process.
func ShieldProcess() error { return nil }
