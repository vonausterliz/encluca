package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// deviceToken registra un dispositivo già attivo sull'hub e ne restituisce il token.
func (env *testEnv) deviceToken(name string) string {
	tok := randHex(32)
	env.hub.mu.Lock()
	env.hub.cfg.Devices = append(env.hub.cfg.Devices, &Device{ID: randHex(6), Name: name, TokenHash: sha256Hex([]byte(tok))})
	env.hub.mu.Unlock()
	return tok
}

// apiCall chiama l'API dei dispositivi con il protocollo indicato ("" = nessuna intestazione).
func (env *testEnv) apiCall(t *testing.T, method, path, tok, proto string, body io.Reader) (int, string) {
	t.Helper()
	return env.apiCallV(t, method, path, tok, proto, "", body)
}

// apiCallV è apiCall con la versione dichiarata dal client ("" = nessuna intestazione).
func (env *testEnv) apiCallV(t *testing.T, method, path, tok, proto, version string, body io.Reader) (int, string) {
	t.Helper()
	r, _ := http.NewRequest(method, env.srv.URL+path, body)
	if version != "" {
		r.Header.Set("X-Encluca-Version", version)
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	if proto != "" {
		r.Header.Set("X-Encluca-Proto", proto)
	}
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := hc.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestHubRejectsOldProtocol(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("vecchio")
	for _, p := range []string{"", "1", "abc"} {
		code, body := env.apiCall(t, http.MethodGet, "/api/v1/changes?since=0", tok, p, nil)
		if code != http.StatusUpgradeRequired || !strings.Contains(body, "0.2.2") {
			t.Fatalf("proto %q: %d %s", p, code, body)
		}
	}
	if code, body := env.apiCall(t, http.MethodGet, "/api/v1/changes?since=0", tok, "2", nil); code != http.StatusOK {
		t.Fatalf("proto 2: %d %s", code, body)
	}
}

func TestClientSendsProtoAndVersion(t *testing.T) {
	env := newTestEnv(t)
	pc := env.newClient("PC1")
	if err := pc.CreateVault("una password lunga e sicura"); err != nil {
		t.Fatal(err)
	}
	writeWork(t, pc, "a.txt", "ciao")
	waitFor(t, "upload", func() bool { return pendingCount(pc) == 0 && env.hubFiles() == 1 })
	env.hub.mu.Lock()
	defer env.hub.mu.Unlock()
	for _, d := range env.hub.cfg.Devices {
		if d.Name == "PC1" && d.Version != Version {
			t.Fatalf("versione registrata %q, voglio %q", d.Version, Version)
		}
	}
}

func TestClientShowsUpgradeError(t *testing.T) {
	env := newTestEnv(t)
	inner := env.hub.handler()
	old := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/changes" {
			writeErr(w, http.StatusUpgradeRequired, "NAS nuovo: aggiorna encluca")
			return
		}
		inner.ServeHTTP(w, r)
	}))
	startHubTLS(old, env.hub)
	defer old.Close()
	env.srv.Close()
	env.srv = old
	dir := t.TempDir()
	c, err := newClient(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	c.cfg.WorkDir = filepath.Join(dir, "w")
	if err := c.Pair(env.pairCode("PC"), "", "PC"); err != nil {
		t.Fatal(err)
	}
	c.run(env.ctx)
	waitFor(t, "errore di aggiornamento", func() bool {
		s, _ := c.Status()["lastError"].(string)
		return strings.Contains(s, "aggiorna")
	})
	time.Sleep(300 * time.Millisecond)
	if c.Status()["revoked"] == true {
		t.Fatal("il client non deve risultare revocato")
	}
}

// Un hub vecchio (0.2.1) non conosce le cartelle: il client non deve sincronizzare con lui,
// altrimenti una cartella vuota diventerebbe un file vuoto sul NAS.
func TestClientRefusesOldHub(t *testing.T) {
	env := newTestEnv(t)
	inner := env.hub.handler()
	var oldHub atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !oldHub.Load() {
			inner.ServeHTTP(w, r)
			return
		}
		r.Header.Set("X-Encluca-Proto", "2") // l'hub vecchio non controlla il protocollo...
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			if k != "X-Encluca-Proto" { // ...e non lo dichiara nelle risposte
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	}))
	startHubTLS(srv, env.hub)
	defer srv.Close()
	env.srv.Close()
	env.srv = srv
	dir := t.TempDir()
	c, err := newClient(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	c.cfg.WorkDir = filepath.Join(dir, "w")
	if err := c.Pair(env.pairCode("PC"), "", "PC"); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateVault("una password lunga e sicura"); err != nil {
		t.Fatal(err)
	}
	// il client si riavvia (es. dopo l'aggiornamento alla 0.2.2) mentre l'hub è ancora vecchio
	oldHub.Store(true)
	c, err = newClient(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Open("una password lunga e sicura"); err != nil {
		t.Fatal(err) // la cassaforte si apre anche con il NAS da aggiornare (metadati in cache)
	}
	// il client va fermato prima di srv.Close (i defer girano al contrario): altrimenti Close
	// aspetta la fine della sua richiesta /changes in attesa, fino a ~20 secondi
	ctx, cancel := context.WithCancel(env.ctx)
	defer func() { cancel(); c.loops.Wait() }()
	c.run(ctx)
	os.MkdirAll(filepath.Join(c.cfg.WorkDir, "Vuota"), 0o700)
	waitFor(t, "errore NAS da aggiornare", func() bool {
		s, _ := c.Status()["lastError"].(string)
		return strings.Contains(s, "NAS") && strings.Contains(s, "0.2.2")
	})
	time.Sleep(3 * time.Second)
	if n := env.hubFiles(); n != 0 {
		t.Fatalf("il client ha scritto %d voci su un hub vecchio", n)
	}
	// e non ci si abbina a un hub vecchio
	c2, _ := newClient(filepath.Join(dir, "data2"))
	if err := c2.Pair(env.pairCode("PC2"), "", "PC2"); err == nil || !strings.Contains(err.Error(), "aggiorn") {
		t.Fatalf("abbinamento con hub vecchio: %v", err)
	}
}

// La versione dichiarata dal client finisce nella configurazione dell'hub e nella pagina
// dei dispositivi: si accetta solo una versione ben formata.
func TestHubStoresOnlyValidVersion(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("X")
	call := func(v string) {
		r, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/changes?since=0", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Encluca-Proto", "2")
		r.Header.Set("X-Encluca-Version", v)
		hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := hc.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	ver := func() string {
		env.hub.mu.Lock()
		defer env.hub.mu.Unlock()
		for _, d := range env.hub.cfg.Devices {
			if d.Name == "X" {
				return d.Version
			}
		}
		return "?"
	}
	call("0.2.2")
	if ver() != "0.2.2" {
		t.Fatalf("versione valida non registrata: %q", ver())
	}
	call("<script>alert(1)</script>" + strings.Repeat("A", 5000))
	if ver() != "0.2.2" {
		t.Fatalf("versione non valida registrata: %.40q", ver())
	}
}

func setMinClient(t *testing.T, v string) {
	old := minClientVersion
	minClientVersion = v
	t.Cleanup(func() { minClientVersion = old })
}

func TestHubRejectsBelowMinClientVersion(t *testing.T) {
	setMinClient(t, "0.2.12")
	env := newTestEnv(t)
	tok := env.deviceToken("PC")
	if code, body := env.apiCallV(t, http.MethodGet, "/api/v1/changes?since=0", tok, "2", "0.2.11", nil); code != http.StatusUpgradeRequired || !strings.Contains(body, "0.2.12") {
		t.Fatalf("0.2.11: %d %s", code, body)
	}
	for _, v := range []string{"0.2.12", "0.3.0", ""} {
		if code, body := env.apiCallV(t, http.MethodGet, "/api/v1/changes?since=0", tok, "2", v, nil); code != http.StatusOK {
			t.Fatalf("versione %q: %d %s", v, code, body)
		}
	}
}

func TestDeviceOutdatedUsesMinVersion(t *testing.T) {
	setMinClient(t, "0.2.12")
	env := newTestEnv(t)
	env.hub.mu.Lock()
	env.hub.cfg.Devices = append(env.hub.cfg.Devices,
		&Device{ID: "a", Name: "vecchio", TokenHash: "x", Version: "0.2.11"},
		&Device{ID: "b", Name: "nuovo", TokenHash: "y", Version: "0.2.12"})
	env.hub.mu.Unlock()
	rec := httptest.NewRecorder()
	env.hub.adminStatus(rec, httptest.NewRequest(http.MethodGet, "/admin/api/status", nil))
	var s struct {
		Devices []struct {
			Name     string
			Outdated bool
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range s.Devices {
		got[d.Name] = d.Outdated
	}
	if !got["vecchio"] || got["nuovo"] {
		t.Fatalf("outdated: %v", got)
	}
}
