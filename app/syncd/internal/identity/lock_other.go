//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly)

package identity

import "sync"

var identityLockMu sync.Mutex

func lockIdentityDir(string) (func(), error) {
	identityLockMu.Lock()
	return identityLockMu.Unlock, nil
}
