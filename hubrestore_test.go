package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func waitHubRestore(t *testing.T, c *Client) string {
	t.Helper()
	waitFor(t, "fine del ripristino del NAS", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.hubRest.running
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hubRest.err
}

func hubRestoreAvailable(c *Client) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hubRestoreStatusLocked()["available"].(bool)
}

// Il NAS si rompe: il computer abbinato al NAS nuovo lo ripopola con un pulsante, senza
// password e senza copiare cartelle a mano. Un secondo computer ritrova tutto.
func TestRestoreHubFromPC(t *testing.T) {
	env1 := newTestEnv(t)
	pc := env1.newClient("PC1")
	if err := pc.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	writeWork(t, pc, "Documenti/tasse.txt", "730 del 2026")
	writeWork(t, pc, "foto.jpg", strings.Repeat("x", 200000))
	os.MkdirAll(workPath(pc, "Vuota"), 0o700)
	waitFor(t, "invio al NAS", func() bool { return env1.hubFiles() == 3 && pendingCount(pc) == 0 })
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	oldMeta, _ := os.ReadFile(env1.hub.metaPath())

	env2 := newTestEnv(t)
	t.Cleanup(env1.cancel)
	if hubRestoreAvailable(pc) {
		t.Fatal("ripristino offerto con il NAS che ha già la cassaforte")
	}
	if err := pc.Pair(env2.pairCode("PC1"), "", "PC1"); err != nil {
		t.Fatal(err)
	}
	if !hubRestoreAvailable(pc) {
		t.Fatal("ripristino non offerto: NAS nuovo vuoto e copia della cassaforte presente")
	}
	if err := pc.RestoreHub(); err != nil {
		t.Fatal(err)
	}
	if e := waitHubRestore(t, pc); e != "" {
		t.Fatal(e)
	}
	if meta, _ := os.ReadFile(env2.hub.metaPath()); string(meta) != string(oldMeta) {
		t.Fatal("parametri della cassaforte non ripristinati sul NAS")
	}
	if n := env2.hubFiles(); n != 3 {
		t.Fatalf("voci sul NAS ripristinato: %d, attese 3", n)
	}
	if hubRestoreAvailable(pc) || hasAlert(pc, "prevVault") {
		t.Fatal("dopo il ripristino il pulsante o l'avviso restano")
	}

	// ripetere (es. dopo un'interruzione) non duplica e non crea revisioni nuove
	env2.hub.mu.Lock()
	seq := env2.hub.idx.Seq
	env2.hub.mu.Unlock()
	pc.mu.Lock()
	arch, _ := filepath.Glob(filepath.Join(pc.dir, "nas-precedente-*"))
	pc.cfg.RestoringFrom = arch[0]
	pc.mu.Unlock()
	if err := pc.RestoreHub(); err != nil {
		t.Fatal(err)
	}
	if e := waitHubRestore(t, pc); e != "" {
		t.Fatal(e)
	}
	env2.hub.mu.Lock()
	seq2 := env2.hub.idx.Seq
	env2.hub.mu.Unlock()
	if seq2 != seq {
		t.Fatalf("la ripresa ha riscritto %d voci già presenti", seq2-seq)
	}

	if err := pc.Open(testPw); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "file tornati su PC1", func() bool {
		return readWork(pc, "Documenti/tasse.txt") == "730 del 2026" && isDir(pc, "Vuota")
	})
	pc2 := env2.newClient("PC2")
	if err := pc2.Open(testPw); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "file su PC2", func() bool {
		return readWork(pc2, "Documenti/tasse.txt") == "730 del 2026" && len(readWork(pc2, "foto.jpg")) == 200000 && isDir(pc2, "Vuota")
	})
}

// Un NAS con un'altra cassaforte non si "ripristina": si rischierebbe di mescolare due casseforti.
func TestRestoreHubRefusesOtherVault(t *testing.T) {
	env1 := newTestEnv(t)
	pc := env1.newClient("PC1")
	if err := pc.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	writeWork(t, pc, "a.txt", "a")
	waitFor(t, "invio al NAS", func() bool { return env1.hubFiles() == 1 && pendingCount(pc) == 0 })
	pc.Close()

	env2 := newTestEnv(t)
	t.Cleanup(env1.cancel)
	if err := pc.Pair(env2.pairCode("PC1"), "", "PC1"); err != nil {
		t.Fatal(err)
	}
	other := env2.newClient("ALTRO")
	if err := other.CreateVaultForce(testPw, true); err != nil {
		t.Fatal(err)
	}
	other.Close()
	pc.mu.Lock()
	arch, _ := filepath.Glob(filepath.Join(pc.dir, "nas-precedente-*"))
	pc.cfg.RestoringFrom = arch[0] // anche forzando la ripresa
	pc.mu.Unlock()
	if err := pc.RestoreHub(); err != nil {
		t.Fatal(err)
	}
	if e := waitHubRestore(t, pc); !strings.Contains(e, "un'altra cassaforte") {
		t.Fatalf("ripristino su un NAS con un'altra cassaforte: %q", e)
	}
	if n := env2.hubFiles(); n != 0 {
		t.Fatalf("file caricati su un NAS con un'altra cassaforte: %d", n)
	}
}
