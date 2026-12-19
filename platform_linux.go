package main

import (
	"os"
	"os/exec"
	"syscall"
)

func lockJob(path string) (*os.File, error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}
func publishNoReplace(from, to string) error {
	if e := os.Link(from, to); e != nil {
		return e
	}
	// The final name is already a verified hard link. Keeping a redundant part is safe.
	_ = os.Remove(from)
	return nil
}
func openBrowser(address string) error { return exec.Command("xdg-open", address).Start() }
