package main

import "golang.org/x/sys/windows"

// diskFree restituisce lo spazio libero (per l'utente in uso) del disco che contiene dir;
// false se non si riesce a saperlo. Variabile per i test.
var diskFree = func(dir string) (uint64, bool) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, false
	}
	return free, true
}
