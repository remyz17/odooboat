//go:build !darwin && !linux

package file

import (
	"fmt"
	"os"
)

// heldLock mirrors the supported platforms' type so shared code compiles.
// file is never set: acquireLock and tryLock always fail here, so locking
// stays unsupported on this operating system.
type heldLock struct {
	file *os.File
}

func acquireLock(string) (*heldLock, error) {
	return nil, fmt.Errorf("state locking is unsupported on this operating system")
}

func (*heldLock) close() {}

func tryLock(string) (*heldLock, error) {
	return nil, fmt.Errorf("environment locking is unsupported on this operating system")
}
