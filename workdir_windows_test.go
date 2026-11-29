//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Su Windows la cartella aperta non eredita le autorizzazioni della cartella padre: solo
// l'utente, SYSTEM e gli amministratori vi accedono, anche fuori dal profilo.
func TestWorkDirRestrictedOnWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Encluca")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedByMe(dir, fi) {
		t.Fatal("una cartella appena creata dall'utente deve risultare sua")
	}
	if err := restrictDir(dir); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	ctl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if ctl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatal("la DACL deve essere protetta (nessuna ereditarietà dalla cartella padre)")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("DACL assente: %v", err)
	}
	want, err := workDirSIDs()
	if err != nil {
		t.Fatal(err)
	}
	if int(dacl.AceCount) != len(want) {
		t.Fatalf("la DACL ha %d voci, ne servono %d", dacl.AceCount, len(want))
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Fatalf("voce %d: tipo %d", i, ace.Header.AceType)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		ok := false
		for _, w := range want {
			ok = ok || sid.Equals(w)
		}
		if !ok {
			t.Fatalf("voce %d: account non previsto %s", i, sid)
		}
	}
	// un file creato dopo eredita le stesse autorizzazioni
	f := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsd, err := windows.GetNamedSecurityInfo(f, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if fdacl, _, err := fsd.DACL(); err != nil || fdacl == nil || int(fdacl.AceCount) != len(want) {
		t.Fatalf("il file non eredita la DACL della cartella: %v", err)
	}
}
