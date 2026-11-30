package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hasAlert(c *Client, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.alertsLocked(time.Now()) {
		if a.ID == id {
			return true
		}
	}
	return false
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// Il NAS si rompe e il computer viene abbinato a un NAS nuovo e vuoto: la sua copia cifrata
// (tutto in regola, niente in coda) non va cancellata, perché può ripopolare il NAS nuovo.
// Seguendo la procedura del LEGGIMI ("Se il NAS si rompe") la cassaforte torna com'era.
func TestPairNewEmptyNASKeepsVaultCopy(t *testing.T) {
	env1 := newTestEnv(t)
	pc := env1.newClient("PC1")
	if err := pc.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	writeWork(t, pc, "Documenti/tasse.txt", "730 del 2026")
	waitFor(t, "invio al NAS", func() bool { return env1.hubFiles() == 1 && pendingCount(pc) == 0 })
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}

	// il NAS muore; un NAS nuovo, vuoto
	env2 := newTestEnv(t)
	if err := pc.Pair(env2.pairCode("PC1"), "", "PC1"); err != nil {
		t.Fatal(err)
	}
	arch, _ := filepath.Glob(filepath.Join(pc.dir, "nas-precedente-*"))
	if len(arch) != 1 {
		t.Fatalf("copia della cassaforte non archiviata: %v", arch)
	}
	if n := countFiles(t, filepath.Join(arch[0], "mirror")); n != 1 {
		t.Fatalf("file cifrati archiviati: %d, atteso 1", n)
	}
	if _, err := os.Stat(filepath.Join(arch[0], "vault-meta.json")); err != nil {
		t.Fatal("metadati della cassaforte non archiviati")
	}
	if !hasAlert(pc, "prevVault") {
		t.Fatal("nessun avviso: il NAS nuovo è vuoto e questo computer ha la copia della cassaforte")
	}
	// creare una cassaforte nuova qui farebbe perdere di vista quella vecchia: serve la conferma
	if err := pc.CreateVault(testPw); err == nil || !strings.Contains(err.Error(), "nas-precedente-") {
		t.Fatalf("cassaforte nuova creata senza conferma: %v", err)
	}

	// procedura del LEGGIMI: NAS nuovo con vault/ e vault-meta.json presi dall'archivio
	dir := t.TempDir()
	if err := os.Rename(filepath.Join(arch[0], "mirror"), filepath.Join(dir, "vault")); err != nil {
		t.Fatal(err)
	}
	meta, _ := os.ReadFile(filepath.Join(arch[0], "vault-meta.json"))
	os.WriteFile(filepath.Join(dir, "vault-meta.json"), meta, 0o600)
	env3 := newTestEnvAt(t, dir)
	t.Cleanup(env1.cancel) // ferma il client (legato a env1) prima di chiudere i NAS successivi
	if err := pc.Pair(env3.pairCode("PC1"), "", "PC1"); err != nil {
		t.Fatal(err)
	}
	if hasAlert(pc, "prevVault") {
		t.Fatal("avviso rimasto con il NAS ripopolato")
	}
	waitFor(t, "file dal NAS ripopolato", func() bool { return countFiles(t, pc.mirrorDir()) == 1 })
	if err := pc.Open(testPw); err != nil {
		t.Fatal(err)
	}
	if got := readWork(pc, "Documenti/tasse.txt"); got != "730 del 2026" {
		t.Fatalf("contenuto ripristinato: %q", got)
	}
}

// Con la conferma esplicita si può creare comunque una cassaforte nuova; l'avviso sparisce
// e la copia della vecchia resta nell'archivio.
func TestCreateVaultForceWithPrevCopy(t *testing.T) {
	env1 := newTestEnv(t)
	pc := env1.newClient("PC1")
	if err := pc.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	writeWork(t, pc, "a.txt", "a")
	waitFor(t, "invio al NAS", func() bool { return env1.hubFiles() == 1 && pendingCount(pc) == 0 })
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	env2 := newTestEnv(t)
	t.Cleanup(env1.cancel) // ferma il client (legato a env1) prima di chiudere env2
	if err := pc.Pair(env2.pairCode("PC1"), "", "PC1"); err != nil {
		t.Fatal(err)
	}
	if err := pc.CreateVaultForce(testPw, true); err != nil {
		t.Fatal(err)
	}
	if hasAlert(pc, "prevVault") {
		t.Fatal("avviso rimasto dopo la creazione confermata")
	}
	arch, _ := filepath.Glob(filepath.Join(pc.dir, "nas-precedente-*", "mirror"))
	if len(arch) != 1 || countFiles(t, arch[0]) != 1 {
		t.Fatalf("archivio della vecchia cassaforte: %v", arch)
	}
}

// Primo abbinamento: nessuna copia da conservare, nessun archivio.
func TestFirstPairNoArchive(t *testing.T) {
	pc := newTestEnv(t).newClient("PC1")
	if arch, _ := filepath.Glob(filepath.Join(pc.dir, "nas-precedente-*")); len(arch) != 0 {
		t.Fatalf("archivio creato al primo abbinamento: %v", arch)
	}
	if hasAlert(pc, "prevVault") {
		t.Fatal("avviso al primo abbinamento")
	}
}
