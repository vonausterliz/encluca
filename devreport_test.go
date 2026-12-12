package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// hubView è lo stato di un computer come lo calcola il NAS.
func hubView(env *testEnv, name string) (string, *deviceReport) {
	env.hub.mu.Lock()
	defer env.hub.mu.Unlock()
	for _, d := range env.hub.cfg.Devices {
		if d.Name == name {
			return env.hub.deviceViewLocked(d, time.Now())["state"].(string), d.Report
		}
	}
	return "", nil
}

func TestClientReportsStatus(t *testing.T) {
	env := newTestEnv(t)
	env.hub.cfg.StatusEvery = 5
	c := env.newClient("PC1")
	if err := c.CreateVault(dirPw); err != nil {
		t.Fatal(err)
	}
	writeWork(t, c, "nota.txt", "ciao")
	waitFor(t, "il NAS conosce lo stato del computer", func() bool {
		state, r := hubView(env, "PC1")
		return state == "aligned" && r.Files == 1 && r.Pending == 0 && r.Open
	})
}

// Al NAS arrivano solo numeri: nessun nome di file.
func TestReportHasNoNames(t *testing.T) {
	c := newBareClient(t)
	c.mu.Lock()
	c.st.Seq = 9
	c.st.Files = map[string]*fstate{"a": {Rev: 1}, "b": {Rev: 1, Pending: "put"}, "c": {Rev: 1, Pending: "put", Conflict: 2}, "d": {Dir: true}}
	c.st.Conflicts = []conflictRec{{Copy: "segreto (conflitto).txt", Orig: "segreto.txt"}}
	c.problems = map[string]string{"altro/segreto.txt": "errore su segreto.txt"}
	c.renames = map[string]string{"segreto-lungo.txt": "segreto.txt"}
	c.massDel, c.massRecvDel = 2, 3
	c.sendProg = &progress{Done: 1, Total: 4, DoneBytes: 10, TotalBytes: 40}
	c.mu.Unlock()
	r := reportFrom(c.Status())
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "segreto") {
		t.Fatalf("il riepilogo contiene un nome: %s", b)
	}
	if r.Seq != 9 || r.Files != 3 || r.Pending != 1 || r.Conflicts != 2 || r.Problems != 2 || r.HeldDeletes != 5 || r.Open ||
		r.Send == nil || r.Send.DoneBytes != 10 || r.Recv != nil || !r.valid() {
		t.Fatalf("conteggi sbagliati: %s", b)
	}
}

func TestReportWhileLocked(t *testing.T) {
	c := newBareClient(t)
	statusWithin(t, c, 2*time.Second)
	c.mu.Lock()
	c.setBusyLocked("chiusura")
	r := reportFrom(statusWithin(t, c, 2*time.Second))
	c.setBusyLocked("")
	c.mu.Unlock()
	if r.Busy != "chiusura" {
		t.Fatalf("busy: %q", r.Busy)
	}
}

// NAS non ancora aggiornato: il computer resta connesso e il registro non si riempie.
func TestReportOldHub(t *testing.T) {
	env := newTestEnv(t)
	env.notFound = "/api/v1/status"
	c := env.newClient("PC1")
	online := func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.online }
	waitFor(t, "computer connesso", online)
	before := len(c.log.Lines())
	_, err := c.sendReport(env.ctx, c.hubLink(hubLink{}), deviceReport{})
	var he *httpStatusErr
	if !errors.As(err, &he) || he.Code != http.StatusNotFound {
		t.Fatalf("errore: %v", err)
	}
	c.mu.Lock()
	lastErr := c.lastErr
	c.mu.Unlock()
	if !online() || lastErr != "" || len(c.log.Lines()) != before {
		t.Fatalf("online=%v lastErr=%q registro=%v", online(), lastErr, c.log.Lines())
	}
}

// Il riepilogo viaggia solo su HTTPS.
func TestReportRefusesPlainHTTP(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c := newBareClient(t)
	c.cfg.HubURL, c.cfg.Token = srv.URL, "x"
	if _, err := c.sendReport(t.Context(), c.hubLink(hubLink{}), deviceReport{}); err == nil || hits.Load() != 0 {
		t.Fatalf("err=%v, richieste in chiaro: %d", err, hits.Load())
	}
}

// Apertura di una cassaforte grande: il lock resta preso per minuti, ma il NAS deve saperlo.
func TestReportDuringOpening(t *testing.T) {
	env, c := openClient(t)
	writeWork(t, c, "nota.txt", "ciao")
	waitFor(t, "primo riepilogo", func() bool { _, r := hubView(env, "PC1"); return r != nil && r.Files == 1 })
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "cassaforte chiusa sul NAS", func() bool { _, r := hubView(env, "PC1"); return !r.Open && r.Busy == "" })
	seen := false
	openFileDone = func() { // con il lock preso, come durante un'apertura lunga
		for end := time.Now().Add(5 * time.Second); !seen && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			state, _ := hubView(env, "PC1")
			seen = state == "opening"
		}
	}
	defer func() { openFileDone = nil }()
	if err := c.Open(dirPw); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Fatal("il NAS non ha saputo dell'apertura in corso")
	}
	waitFor(t, "cassaforte aperta sul NAS", func() bool { _, r := hubView(env, "PC1"); return r.Open && r.Busy == "" })
}

// Spegnimento del PC a cassaforte aperta: l'arresto la chiude e il NAS deve saperlo, anche
// dopo un suo riavvio.
func TestReportAfterShutdown(t *testing.T) {
	env, c := openClient(t)
	waitFor(t, "cassaforte aperta sul NAS", func() bool { _, r := hubView(env, "PC1"); return r != nil && r.Open })
	env.cancel()
	c.loops.Wait()
	c.shutdownVault()
	if isOpen(c) {
		t.Fatal("cassaforte ancora aperta")
	}
	if _, r := hubView(env, "PC1"); r.Open || r.Busy != "" {
		t.Fatalf("il NAS la crede ancora aperta: %+v", r)
	}
	h, err := newHub(env.hub.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if h.cfg.Devices[0].Report.Open {
		t.Fatal("dopo il riavvio il NAS la crede ancora aperta")
	}
}

// Durante apertura e chiusura /changes è fermo: il riepilogo tiene vivo il contatto anche
// con l'intervallo di 5 minuti.
func TestReportWait(t *testing.T) {
	for _, c := range []struct {
		every int
		busy  string
		want  time.Duration
	}{{300, "", 300 * time.Second}, {300, "apertura", 30 * time.Second}, {5, "chiusura", 5 * time.Second}} {
		if got := reportWait(c.every, c.busy); got != c.want {
			t.Errorf("%d %q: %v, atteso %v", c.every, c.busy, got, c.want)
		}
	}
}
