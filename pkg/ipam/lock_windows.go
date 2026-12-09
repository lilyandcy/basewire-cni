//go:build windows

package ipam

import "sync"

var (
	winLockMapMu sync.Mutex
	winLocks     = map[string]*sync.Mutex{}
)

type fileLock struct {
	mu *sync.Mutex
}

func acquireFileLock(lockPath string) (*fileLock, error) {
	winLockMapMu.Lock()
	mu, ok := winLocks[lockPath]
	if !ok {
		mu = &sync.Mutex{}
		winLocks[lockPath] = mu
	}
	winLockMapMu.Unlock()

	mu.Lock()
	return &fileLock{mu: mu}, nil
}

func (l *fileLock) Release() {
	if l == nil || l.mu == nil {
		return
	}
	l.mu.Unlock()
	l.mu = nil
}
