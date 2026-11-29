//go:build !windows

package main

import "syscall"

// diskFree restituisce lo spazio libero (per un utente normale) del disco che contiene dir;
// false se non si riesce a saperlo. Variabile per i test.
var diskFree = func(dir string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true
}
