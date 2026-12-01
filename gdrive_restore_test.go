package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// waitRestore aspetta la fine del ripristino da Drive e ne restituisce l'errore ("" se riuscito).
func waitRestore(t *testing.T, g *GDrive) string {
	t.Helper()
	waitFor(t, "fine del ripristino da Drive", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return !g.restoring
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.restoreErr
}

// Il NAS si rompe: un NAS nuovo collegato allo stesso Drive (stesso Client ID) si ripopola dal
// backup con un pulsante; i computer riabbinati ritrovano i file e il backup riparte nella
// stessa cartella di Drive, senza doppioni.
func TestGDriveRestoreNewNAS(t *testing.T) {
	env1, pc, drive := setupBackup(t, 6)
	writeWork(t, pc, "Sotto/cartella/profondo.txt", "nel profondo")
	os.MkdirAll(workPath(pc, "Vuota"), 0o700)
	waitFor(t, "upload al NAS", func() bool { return pendingCount(pc) == 0 && env1.hubFiles() == 8 })
	g1 := env1.hub.gd
	g1.runBackup(context.Background(), g1.cfg())
	if g1.lastErr != "" {
		t.Fatal(g1.lastErr)
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	oldMeta, _ := os.ReadFile(env1.hub.metaPath())

	// NAS nuovo, collegato a Drive: il backup automatico non deve creare una cartella vuota
	env2 := newTestEnv(t)
	t.Cleanup(env1.cancel)
	env2.hub.mu.Lock()
	env2.hub.cfg.GDrive = GDriveConfig{ClientID: "id", ClientSecret: "s", RefreshToken: "r"}
	env2.hub.mu.Unlock()
	g2 := env2.hub.gd
	go g2.loop(env2.ctx)
	g2.kick()
	time.Sleep(300 * time.Millisecond)
	if n := len(drive.rootFolders("Encluca")); n != 1 {
		t.Fatalf("il NAS senza cassaforte ha creato una cartella di backup: %d cartelle Encluca", n)
	}

	// un computer collegato al NAS vuoto: poi il ripristino
	if err := pc.Pair(env2.pairCode("PC1"), "", "PC1"); err != nil {
		t.Fatal(err)
	}
	if err := g2.startRestore(); err != nil {
		t.Fatal(err)
	}
	if e := waitRestore(t, g2); e != "" {
		t.Fatal(e)
	}
	if meta, _ := os.ReadFile(env2.hub.metaPath()); string(meta) != string(oldMeta) {
		t.Fatal("parametri della cassaforte non ripristinati")
	}
	if n := env2.hubFiles(); n != 8 {
		t.Fatalf("voci sul NAS ripristinato: %d, attese 8", n)
	}
	// un secondo ripristino non si può fare: il NAS ora ha una cassaforte
	if err := g2.startRestore(); err == nil {
		t.Fatal("ripristino ripetuto su un NAS con cassaforte")
	}

	if err := pc.Open(testPw); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "file ritrovati sul computer", func() bool {
		return readWork(pc, "Sotto/cartella/profondo.txt") == "nel profondo" && readWork(pc, "file 03.txt") == "contenuto 3" && isDir(pc, "Vuota")
	})

	// il backup successivo continua nella stessa cartella di Drive
	writeWork(t, pc, "nuovo.txt", "dopo il ripristino")
	waitFor(t, "upload al NAS", func() bool { return pendingCount(pc) == 0 && env2.hubFiles() == 9 })
	g2.runBackup(context.Background(), g2.cfg())
	if g2.lastErr != "" {
		t.Fatal(g2.lastErr)
	}
	if n := len(drive.rootFolders("Encluca")); n != 1 {
		t.Fatalf("cartelle Encluca su Drive dopo il ripristino: %d, attesa 1", n)
	}
	if g2.st.RootID != g1.st.RootID {
		t.Fatal("il backup dopo il ripristino non usa la cartella di prima")
	}
	checkNoDuplicates(t, drive, g2, 7) // 6 file + nuovo.txt nella radice della cassaforte
}

// Senza un backup su Drive (o con un Client ID diverso) il ripristino lo dice chiaramente.
func TestGDriveRestoreNothingFound(t *testing.T) {
	newFakeDrive(t)
	env := newTestEnv(t)
	env.hub.mu.Lock()
	env.hub.cfg.GDrive = GDriveConfig{ClientID: "id", ClientSecret: "s", RefreshToken: "r"}
	env.hub.mu.Unlock()
	if err := env.hub.gd.startRestore(); err != nil {
		t.Fatal(err)
	}
	if e := waitRestore(t, env.hub.gd); !strings.Contains(e, "Client ID") {
		t.Fatalf("errore poco chiaro: %q", e)
	}
	if _, err := os.Stat(env.hub.metaPath()); err == nil {
		t.Fatal("cassaforte creata da un ripristino fallito")
	}
}

// Il ripristino da Drive si rifiuta su un NAS che ha già una cassaforte.
func TestGDriveRestoreRefusedWithVault(t *testing.T) {
	env, _, _ := setupBackup(t, 1)
	if err := env.hub.gd.startRestore(); err == nil || !strings.Contains(err.Error(), "già una cassaforte") {
		t.Fatalf("ripristino su un NAS con cassaforte: %v", err)
	}
}

func (d *fakeDrive) rootFolders(name string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, f := range d.files {
		if f.Mime == folderMime && f.Name == name && contains(f.Parents, "root") && !f.Trashed {
			out = append(out, fmt.Sprint(f.ID))
		}
	}
	return out
}
