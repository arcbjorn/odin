package tools

import "syscall"

// ShieldProcess keeps other processes of the same user from reading this one: its memory, and the
// environment that /proc shows, with every credential in it. A command that the shell tool runs is such a
// process. It is called before the first command.
func ShieldProcess() error {
	const setDumpable = 4 // PR_SET_DUMPABLE
	if _, _, failed := syscall.Syscall(syscall.SYS_PRCTL, setDumpable, 0, 0); failed != 0 {
		return failed
	}
	return nil
}
