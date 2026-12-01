package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runExtCopyWait(t *testing.T, c *Client, dest string) string {
	t.Helper()
	if err := c.StartExtCopy(dest); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "fine della copia esterna", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.extCopy.running
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.extCopy.err
}

// La copia su disco esterno contiene tutta la cassaforte cifrata, si aggiorna solo con le
// differenze, non cancella mai niente e basta da sola a rimettere in piedi un NAS.
func TestExtCopy(t *testing.T) {
	env := newTestEnv(t)
	pc := env.newClient("PC1")
	if err := pc.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	writeWork(t, pc, "Documenti/tasse.txt", "730 del 2026")
	writeWork(t, pc, "via.txt", "da cancellare")
	writeWork(t, pc, "resta.txt", "sempre uguale")
	os.MkdirAll(workPath(pc, "Vuota"), 0o700)
	waitFor(t, "invio al NAS", func() bool { return env.hubFiles() == 4 && pendingCount(pc) == 0 })

	usb := t.TempDir()
	if e := runExtCopyWait(t, pc, usb); e != "" {
		t.Fatal(e)
	}
	root := filepath.Join(usb, extCopyFolder)
	if n := countFiles(t, filepath.Join(root, "vault")); n != 3 {
		t.Fatalf("file cifrati nella copia: %d, attesi 3", n)
	}
	for _, f := range []string{"encluca-vault.json", "LEGGIMI-RECUPERO.txt", extCopyManifest} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("manca %s", f)
		}
	}
	pc.mu.Lock()
	last := pc.cfg.ExtCopyAt
	pc.mu.Unlock()
	if last.IsZero() {
		t.Fatal("data dell'ultima copia non registrata")
	}

	// seconda copia senza modifiche: niente da copiare, niente in _versioni
	if e := runExtCopyWait(t, pc, usb); e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(pc.extCopy.info, ": 0 file copiati, 0 spostati") {
		t.Fatalf("copia senza modifiche: %s", pc.extCopy.info)
	}

	// modifiche: una sostituzione e una cancellazione finiscono in _versioni
	time.Sleep(10 * time.Millisecond)
	writeWork(t, pc, "Documenti/tasse.txt", "730 corretto")
	os.Remove(workPath(pc, "via.txt"))
	waitFor(t, "invio al NAS", func() bool { return pendingCount(pc) == 0 && readHubLive(env) == 3 })
	if e := runExtCopyWait(t, pc, usb); e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(pc.extCopy.info, ": 1 file copiati, 2 spostati") {
		t.Fatalf("copia dopo le modifiche: %s", pc.extCopy.info)
	}
	if n := countFiles(t, filepath.Join(root, "_versioni")); n != 2 {
		t.Fatalf("file in _versioni: %d, attesi 2", n)
	}
	if n := countFiles(t, filepath.Join(root, "vault")); n != 2 {
		t.Fatalf("file cifrati nella copia: %d, attesi 2", n)
	}

	// la copia da sola rimette in piedi un NAS: vault/ + encluca-vault.json
	pc.Close()
	dir := t.TempDir()
	if err := os.Rename(filepath.Join(root, "vault"), filepath.Join(dir, "vault")); err != nil {
		t.Fatal(err)
	}
	meta, _ := os.ReadFile(filepath.Join(root, "encluca-vault.json"))
	os.WriteFile(filepath.Join(dir, "vault-meta.json"), meta, 0o600)
	env2 := newTestEnvAt(t, dir)
	t.Cleanup(env.cancel)
	pc2 := env2.newClient("PC2")
	if err := pc2.Open(testPw); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "file dalla copia esterna", func() bool {
		return readWork(pc2, "Documenti/tasse.txt") == "730 corretto" && readWork(pc2, "resta.txt") == "sempre uguale" &&
			isDir(pc2, "Vuota") && !exists(pc2, "via.txt")
	})
}

func readHubLive(env *testEnv) int {
	env.hub.mu.Lock()
	defer env.hub.mu.Unlock()
	n := 0
	for _, e := range env.hub.idx.Entries {
		if !e.Del {
			n++
		}
	}
	return n
}

// Cartelle sbagliate: inesistente (disco non collegato), dentro i dati di encluca, o con la
// copia di un'altra cassaforte.
func TestExtCopyRefusesBadFolders(t *testing.T) {
	env := newTestEnv(t)
	pc := env.newClient("PC1")
	if err := pc.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	if err := pc.StartExtCopy(filepath.Join(t.TempDir(), "non-collegato")); err == nil {
		t.Fatal("copia avviata su una cartella inesistente")
	}
	if err := pc.StartExtCopy(pc.dir); err == nil {
		t.Fatal("copia avviata dentro la cartella dati")
	}
	if err := pc.StartExtCopy("relativo"); err == nil {
		t.Fatal("copia avviata su un percorso relativo")
	}
	usb := t.TempDir()
	os.MkdirAll(filepath.Join(usb, extCopyFolder), 0o700)
	saveJSON(filepath.Join(usb, extCopyFolder, extCopyManifest), &extManifest{V: 1, Salt: "un altro salt"})
	if e := runExtCopyWait(t, pc, usb); !strings.Contains(e, "un'altra cassaforte") {
		t.Fatalf("copia sopra quella di un'altra cassaforte: %q", e)
	}
}

// Dopo 30 giorni dall'ultima copia la pagina lo ricorda.
func TestExtCopyReminder(t *testing.T) {
	c := &Client{}
	if hasAlert(c, "extCopy") {
		t.Fatal("promemoria senza nessuna copia fatta")
	}
	c.cfg.ExtCopyAt = time.Now().Add(-31 * 24 * time.Hour)
	if !hasAlert(c, "extCopy") {
		t.Fatal("nessun promemoria dopo 31 giorni")
	}
}
