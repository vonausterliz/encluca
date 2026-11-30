package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// F303: un hubUrl http:// scritto a mano in config.json scavalcherebbe la verifica del NAS
// (che esiste solo dentro TLS) e manderebbe il token in chiaro. Nessuna richiesta deve partire.
func TestClientRefusesPlainHTTPHub(t *testing.T) {
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-Encluca-Proto", "2")
		w.Write([]byte("{}"))
	}))
	defer plain.Close()
	c, err := newClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.cfg.HubURL, c.cfg.Token = plain.URL, "segreto"
	c.mu.Unlock()
	if _, err := c.req(context.Background(), http.MethodGet, "/api/v1/index", nil, nil, -1); err == nil {
		t.Fatal("req verso un NAS http:// deve fallire")
	}
	if _, err := c.claimPair(context.Background(), "chiave"); err == nil {
		t.Fatal("claimPair verso un NAS http:// deve fallire")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("il NAS http:// ha ricevuto %d richieste (token in chiaro)", n)
	}
}

// F305: valori fuori dai limiti dell'API in hub-config.json (scritti a mano) vengono riportati
// nei limiti al caricamento; un maxAgeDays enorme altrimenti trabocca e cancella ogni versione.
func TestHubClampsVersionsConfig(t *testing.T) {
	dir := t.TempDir()
	h, err := newHub(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.cfg.Versions = &VersionsConfig{Keep: 500, MaxAgeDays: 999999}
	err = h.saveCfg()
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	h2, err := newHub(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	h2.mu.Lock()
	got := h2.versionsCfgLocked()
	h2.mu.Unlock()
	if got.Keep != maxVersionsKeep || got.MaxAgeDays != maxVersionsAgeDays {
		t.Fatalf("configurazione versioni non riportata nei limiti: %+v", got)
	}
}

// F203: a cassaforte già creata, il PUT dei metadati risponde 409 senza leggere il corpo
// (un corpo non valido non arriva più alla validazione JSON).
func TestMetaPutChecksStateFirst(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	if code, out := env.apiCall(t, http.MethodPut, "/api/v1/meta", tok, "2", strings.NewReader(`{"v":1}`)); code != 200 {
		t.Fatalf("prima creazione: %d %s", code, out)
	}
	if code, out := env.apiCall(t, http.MethodPut, "/api/v1/meta", tok, "2", strings.NewReader("non json")); code != http.StatusConflict {
		t.Fatalf("cassaforte esistente: atteso 409, ottenuto %d %s", code, out)
	}
}
