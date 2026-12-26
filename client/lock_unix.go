//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

// writerBusy 线程是否正被某个 codex 进程持有写锁。
func writerBusy(threadID string) bool {
	p := filepath.Join(lockDir, threadID+".lock")
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
